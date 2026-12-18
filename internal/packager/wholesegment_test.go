package packager

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A source that delivers whole segments (#1266): a puller of an HLS origin, an
// encoder POSTing one fragment per segment. Every unit of a position arrives
// together, some time after that position's end on the grid. The deadline is
// d·(N+1) + timing.DeadlineGraceSegments·d, and the renderers, the fill and the
// door's warning all count it from the position's end. Before #1266 the
// packager completed a position only on the next position's first unit, which
// such a source sends a whole segment later, so each position had d past its
// end: a pull of SVT's 3.2 s segments missed 47–60 % of its positions, every
// one of them produced (#1245, attempt 1).
//
// internal/channel's wholesegment_test.go (same basename) proves the same
// through the running sink and the channel's verdicts.

// wholeSegmentRun is one whole-segment delivery of the fixture through a
// packager polled on the sink's cadence, twice a segment.
type wholeSegmentRun struct {
	written  *recordingWriter
	reported *recordingReporter
}

// runWholeSegments delivers the fixture's positions whole, each late after its
// own end. stated sets each unit's api.MediaUnit.Duration, which a CMAF
// fragment's trun states and a transport stream does not; from is the first
// position whose media never comes, and pollTo how far the clock runs.
func runWholeSegments(
	t *testing.T, inherited, stated bool, late time.Duration, from int64, pollTo time.Time,
) wholeSegmentRun {
	t.Helper()
	const d = 2 * time.Second

	var units []timing.GridUnit
	for _, unit := range fixtureUnits() {
		if unit.Segment >= from {
			continue
		}
		timescale, step := int64(timing.AudioTimescale), int64(audioStep)
		if unit.Unit.TrackID == "v720" {
			timescale, step = timing.VideoTimescale, videoStep
		}
		trackGrid, err := unit.Grid.Track(timescale)
		if err != nil {
			t.Fatal(err)
		}
		end := unit.Grid.InstantOf(trackGrid.PresentationStart(unit.Segment+1), timescale)
		unit.Unit.ArrivalTS = end.Add(late)
		if stated {
			unit.Unit.Duration = step
		}
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b timing.GridUnit) int {
		return a.Unit.ArrivalTS.Compare(b.Unit.ArrivalTS)
	})

	run := wholeSegmentRun{written: newRecordingWriter(), reported: &recordingReporter{}}
	clk := &steppedClock{at: packagerEpoch}
	media, err := New(Options{
		Writer:            run.written,
		Tracks:            []TrackSpec{videoSpec(), audioSpec()},
		Clock:             clk,
		Report:            run.reported,
		Missing:           run.written,
		InheritedTimeline: inherited,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	poll := packagerEpoch.Add(d / 2)
	check := func(until time.Time) {
		for !poll.After(until) {
			clk.at = poll
			if err := media.CheckDeadlines(poll); err != nil {
				t.Fatalf("CheckDeadlines at %s: %v", poll, err)
			}
			poll = poll.Add(d / 2)
		}
	}
	for _, unit := range units {
		check(unit.Unit.ArrivalTS)
		clk.at = unit.Unit.ArrivalTS
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	check(pollTo)
	return run
}

// TestAWholeSegmentArrivingUpTo2dAfterItsEndIsInTime is #1266's criterion 1
// and the packager's half of criterion 2: on an inherited timeline, a position
// delivered whole up to 2·d after its end is produced and not missed, as long
// as the source stated its last sample's duration.
func TestAWholeSegmentArrivingUpTo2dAfterItsEndIsInTime(t *testing.T) {
	t.Parallel()
	const d = 2 * time.Second

	for _, late := range []time.Duration{d / 2, d + d/4, 2*d - time.Millisecond} {
		t.Run(late.String(), func(t *testing.T) {
			t.Parallel()
			run := runWholeSegments(t, true, true, late, math.MaxInt64, time.Time{})

			if got := len(run.written.completed("v720")) + len(run.written.completed("a-main")); got < 2*wholeSegments {
				t.Fatalf("the fixture completed %d segments, want at least %d — the test's own premise",
					got, 2*wholeSegments)
			}
			if len(run.reported.missed) != 0 {
				t.Errorf("whole segments arriving %v after their end were reported missed: %v — "+
					"each waited for the next position's first unit, a segment later",
					late, run.reported.missed)
			}
			if len(run.written.missing) != 0 {
				t.Errorf("whole segments arriving %v after their end recorded missing spans: %+v",
					late, run.written.missing)
			}
		})
	}
}

// TestAStatedEndCompletesThePositionWithTheBytesTheNextUnitWouldHave: the
// stated duration is the step to the next unit, so completing on it changes
// when a position completes and nothing about what it holds — which two nodes
// fed the same bytes rely on (#328).
func TestAStatedEndCompletesThePositionWithTheBytesTheNextUnitWouldHave(t *testing.T) {
	t.Parallel()
	const d = 2 * time.Second

	stated := runWholeSegments(t, true, true, d/2, math.MaxInt64, time.Time{})
	unstated := runWholeSegments(t, true, false, d/2, math.MaxInt64, time.Time{})
	for _, track := range []api.TrackID{"v720", "a-main"} {
		positions := unstated.written.completed(track)
		if len(positions) < wholeSegments {
			t.Fatalf("track %s completed %d positions without stated durations, want at least %d",
				track, len(positions), wholeSegments)
		}
		for _, seg := range positions {
			want, _ := unstated.written.segment(track, seg)
			got, ok := stated.written.segment(track, seg)
			if !ok || !bytes.Equal(got, want) {
				t.Errorf("track %s position %d: completed on its stated end it holds %d bytes that "+
					"differ from the %d the next unit's arrival gave it", track, seg, len(got), len(want))
			}
		}
	}
}

// TestTheDeadlineStillDecidesWhatCompletingAtTheStatedEndDoesNot is #1266's
// criterion 3. A position whose media never comes — the source stopped — is
// declared missing at its deadline, d·(N+1) + 2·d, and not a poll earlier; media arriving past that
// deadline is missed; and channels the change does not cover — the arrival
// anchor, and a source that states no duration — keep the d past its end a
// whole-segment delivery had before.
func TestTheDeadlineStillDecidesWhatCompletingAtTheStatedEndDoesNot(t *testing.T) {
	t.Parallel()
	const d = 2 * time.Second

	t.Run("a position that never comes", func(t *testing.T) {
		t.Parallel()
		const lost = 2
		position := packagerEpoch.Unix()/2 + lost
		deadline := packagerEpoch.Add((lost+1)*d + 2*d)
		before := runWholeSegments(t, true, true, d/2, position, deadline.Add(-d/2))
		at := runWholeSegments(t, true, true, d/2, position, deadline)

		missed := func(run wholeSegmentRun) bool {
			return slices.Contains(run.reported.missed, fmt.Sprintf("v720/%d", position))
		}
		if missed(before) {
			t.Errorf("position %d was declared missing a poll before its deadline %s: %v",
				position, deadline, before.reported.missed)
		}
		if !missed(at) {
			t.Errorf("position %d, whose media never came, was not declared missing at its deadline %s: %v",
				position, deadline, at.reported.missed)
		}
	})

	for _, row := range []struct {
		name              string
		inherited, stated bool
		late              time.Duration
	}{
		{"inherited, arriving past the deadline", true, true, 2*d + d/4},
		{"arrival anchor, stated", false, true, d + d/4},
		{"inherited, unstated", true, false, d + d/4},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			run := runWholeSegments(t, row.inherited, row.stated, row.late, math.MaxInt64, time.Time{})
			if len(run.reported.missed) == 0 {
				t.Errorf("whole segments %v after their end were all in time; this channel's bound "+
					"is unchanged by #1266 and they should have missed", row.late)
			}
		})
	}
}
