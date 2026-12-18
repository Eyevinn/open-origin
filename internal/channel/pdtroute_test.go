package channel

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAPulledInputsPDTFactsReachTheTimelineUnderTheOpenConfiguration is the
// route #1249 adds: an hls-pull input tells a PDT step or a missing PDT with
// the track and the position but no ConfigID, which it does not know, and the
// sink appends each once, as api.PDTOffsetChanged or api.PDTMissing, under the
// Configuration it has open.
func TestAPulledInputsPDTFactsReachTheTimelineUnderTheOpenConfiguration(t *testing.T) {
	t.Parallel()
	facts := &ingest.PDTFacts{}
	step := ingest.PDTFact{Track: "v0", Position: 900, Step: -2 * time.Second, At: sinkEpoch.Add(time.Second)}
	missing := ingest.PDTFact{Track: "v0", Missing: true, At: sinkEpoch.Add(2 * time.Second)}
	facts.Add(step)
	facts.Add(missing)

	run, _ := runTrunkWith(t, readFixture(t), func(o *SinkOptions) { o.PDT = facts })

	var got []api.TimelineEvent
	for _, event := range run.timelineEvents(t) {
		if api.KindOf(event.Type()) == api.KindPDT {
			got = append(got, event)
		}
	}
	want := []api.TimelineEvent{
		api.PDTOffsetChanged{ConfigID: run.ConfigID(), Track: "v0", Position: 900, Step: -2 * time.Second,
			Changed: step.At.UTC()},
		api.PDTMissing{ConfigID: run.ConfigID(), Track: "v0", Detected: missing.At.UTC()},
	}
	if len(got) != len(want) {
		t.Fatalf("the timeline holds %d pdt rows, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pdt row %d is %#v, want %#v", i, got[i], want[i])
		}
	}
}

// TestAForwardPDTStepFillsTheSkippedPositionsAndOpensNoInterval is #1249's
// criterion 1 below its lane, as the user decided it on 2026-10-23: a forward
// PDT step of k positions leaves the k positions its media skipped to the
// filler. The video track's media resumes k positions on, by its own tfdt and
// with no Interval; the step told for it before its first unit there fills
// exactly [P−k, P) under one filler span, and none of those positions is a
// missing span. The same gap with no step told is the packager's gap path,
// unchanged.
func TestAForwardPDTStepFillsTheSkippedPositionsAndOpensNoInterval(t *testing.T) {
	t.Parallel()
	const k = 2
	feed, resumed := pdtStepFeed(t, k)
	stepped, events := runStepped(t, feed, resumed,
		ingest.PDTFact{Track: "v720", Position: resumed, Step: k * 2 * time.Second, At: sinkEpoch})
	want := []output.FilledRun{{SpanFrom: stepInstant(resumed - k), From: stepInstant(resumed - k),
		To: stepInstant(resumed)}}
	if got := output.FilledRuns(events, stepped.ConfigID(), "v720"); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("a forward step of %d filled v720's runs %v, want exactly [%d, %d): %v", k, got, resumed-k,
			resumed, want)
	}
	intervals := 0
	for _, event := range events {
		switch row := event.(type) {
		case api.IntervalOpened:
			intervals++
		case api.SegmentsMissing:
			if row.Track == "v720" && row.From < resumed && row.To > resumed-k {
				t.Errorf("a position the step's filler covers is a missing span: %+v", row)
			}
		}
	}
	if intervals != 1 {
		t.Errorf("the run opened %d Intervals, want only the one it opened with", intervals)
	}
	// N10 of #1307's review: the span's close clears the hold its step fill
	// put on it, so no later span is held by a position of an old d.
	if held := stepped.sink.slate.held; held != 0 {
		t.Errorf("the closed span left its step's hold at position %d", held)
	}

	// The control: the same gap with no step told fills nothing, the path
	// every other missing segment keeps.
	unstepped, events := runStepped(t, feed, resumed)
	if got := output.FilledRuns(events, unstepped.ConfigID(), "v720"); len(got) != 0 {
		t.Errorf("the same gap with no step told was filled: %v", got)
	}
}

// TestOnlyAForwardStepOfWholeSegmentsAtItsMediaFills is N7 of #1307's review
// r2: the three guards that keep a step from filling what no forward step
// skipped. A step that is not a whole number of d (a rejoin's) fills nothing;
// a backward step told after a forward one, before the forward one's media,
// leaves the forward one's fill as it was; and media landing past the stepped
// position fills nothing, since the step's own media never came and that loss
// is the gap path's.
func TestOnlyAForwardStepOfWholeSegmentsAtItsMediaFills(t *testing.T) {
	t.Parallel()
	const k = 2
	feed, resumed := pdtStepFeed(t, k)
	forward := ingest.PDTFact{Track: "v720", Position: resumed, Step: k * 2 * time.Second, At: sinkEpoch}
	forwardFill := []output.FilledRun{{SpanFrom: stepInstant(resumed - k), From: stepInstant(resumed - k),
		To: stepInstant(resumed)}}
	for _, row := range []struct {
		name  string
		facts []ingest.PDTFact
		want  []output.FilledRun
	}{
		{"a step of 1.5·d", []ingest.PDTFact{{Track: "v720", Position: resumed, Step: 3 * time.Second,
			At: sinkEpoch}}, nil},
		{"a backward step after a forward one", []ingest.PDTFact{forward, {Track: "v720", Position: resumed,
			Step: -2 * time.Second, At: sinkEpoch}}, forwardFill},
		{"media past the stepped position", []ingest.PDTFact{{Track: "v720", Position: resumed - 1,
			Step: k * 2 * time.Second, At: sinkEpoch}}, nil},
	} {
		run, events := runStepped(t, feed, resumed, row.facts...)
		if got := output.FilledRuns(events, run.ConfigID(), "v720"); fmt.Sprint(got) != fmt.Sprint(row.want) {
			t.Errorf("%s filled v720's runs %v, want %v", row.name, got, row.want)
		}
	}
}

// pdtStepFeed is the fixture with a gap of k positions in its second half, and
// the position its video resumes at.
func pdtStepFeed(t *testing.T, k int64) ([]fixtureUnit, int64) {
	t.Helper()
	feed := reconnectedFeed(readFixture(t), k)
	var lastVideo int64
	for _, unit := range feed[:len(feed)/2] {
		if unit.track == "v720" {
			lastVideo = max(lastVideo, unit.pts)
		}
	}
	return feed, lastVideo/inheritedD + 1 + k
}

// runStepped runs feed on the PDT anchor, filled, with facts told before its
// first unit and the clock where an hls-pull input's media lands: in the
// position the step resumed at.
func runStepped(t *testing.T, feed []fixtureUnit, resumed int64, facts ...ingest.PDTFact) (
	trunkRun, []api.TimelineEvent,
) {
	t.Helper()
	told := &ingest.PDTFacts{}
	for _, fact := range facts {
		told.Add(fact)
	}
	run, _ := runTrunkWith(t, feed, func(o *SinkOptions) {
		filled(o)
		o.PDT = told
		o.AnchorSource = config.AnchorHLSProgramDateTime
		o.Clock = timing.NewScriptedClock(stepInstant(resumed))
	})
	return run, run.timelineEvents(t)
}

// stepInstant is position's start on the fixture's 2 s grid.
func stepInstant(position int64) time.Time { return time.Unix(position*2, 0).UTC() }

// TestASiblingsStepALoadLaterJoinsTheSpanTheFirstStepOpened is the hold
// fillStep puts on a step's span: each track's follower loads its own
// playlist, so a sibling's step can reach the sink a load after the first, past
// a tick at the stepped position. The span stays open until the clock passes
// the last skipped position's deadline, so the sibling's fill joins it and a
// read names the same [P−k, P) of both tracks. Closed on that tick, the
// sibling's row would open a span no lower than the closed one's end (#1082),
// naming none of the position it filled.
func TestASiblingsStepALoadLaterJoinsTheSpanTheFirstStepOpened(t *testing.T) {
	t.Parallel()
	const k = 1
	feed := reconnectedFeed(ladderFixture(readFixture(t)), k)
	half := len(feed) / 2
	var lastVideo int64
	var lastArrival time.Duration
	for _, unit := range feed[:half] {
		if unit.track == "v720" {
			lastVideo = max(lastVideo, unit.pts)
		}
		lastArrival = max(lastArrival, unit.arrivalOffset)
	}
	resumed := lastVideo/inheritedD + 1 + k
	// The inherited grid counts from the epoch, so the clock and the arrivals
	// are put there too, at the fixture's last arrival.
	epoch := time.Unix(0, 0)
	instant := func(position int64) time.Time { return epoch.Add(time.Duration(position) * sinkSegment).UTC() }
	facts := &ingest.PDTFacts{}
	run := startLadderPhased(t, epoch.Add(lastArrival).Sub(sinkEpoch), func(o *SinkOptions) {
		filled(o)
		// Long enough that the tracks left silent are never found lost here.
		o.Filler.LossTimeout = 10 * sinkSegment
		o.InheritedTimeline, o.FrameRate = true, api.Rational{Num: 25, Den: 1}
		o.AnchorSource, o.PDT = config.AnchorHLSProgramDateTime, facts
	})
	units := func(part []fixtureUnit, track api.TrackID) []api.MediaUnit {
		var out []api.MediaUnit
		for _, unit := range part {
			if track == "" || unit.track == track {
				out = append(out, unit.mediaUnit(epoch))
			}
		}
		return out
	}
	run.feedUnits(units(feed[:half], ""))
	step := func(track api.TrackID) {
		facts.Add(ingest.PDTFact{Track: track, Position: resumed, Step: k * sinkSegment, At: run.clock.Now()})
		run.feedUnits(units(feed[half:], track))
	}
	step("v1080")
	run.starve(instant(resumed).Sub(run.clock.Now()) + pollStep)
	step("v720")
	if err := run.stop(); err != nil {
		t.Fatal(err)
	}

	events := publishedBy(t, run.events, "ch-a")
	want := fmt.Sprint([]output.FilledRun{{SpanFrom: instant(resumed - k), From: instant(resumed - k),
		To: instant(resumed)}})
	for _, track := range []api.TrackID{"v1080", "v720"} {
		if got := output.FilledRuns(events, run.sink.ConfigID(), track); fmt.Sprint(got) != want {
			t.Errorf("track %s's filled runs are %v, want %s", track, got, want)
		}
	}
}
