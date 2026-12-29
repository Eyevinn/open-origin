package channel

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// What a process that resumes the same ConfigID over a log that outlived the run
// before it owes that run's unfinished business (dev-123, dev-124).
//
// internal/packager's closeMissingSpan settles every position a Configuration is
// leaving unruled, and it settles them in two shapes. A span it *amends* is
// closed at an exact extent — two rows sharing one From, which every renderer
// projects at exactly that extent. A span it *opens* at the teardown is recorded
// once, and one row is a span still open: timing.MissingSegments extends it to
// min(liveEdge+1, frontier) for a Configuration that is Current. Both are right
// where they are — the second is what stops an ended Configuration's last
// positions being listed bare — and both leave something for a resumer:
//
//   - the open row, which nothing amended, so every position the resumed run
//     produced rendered EXT-X-GAP while the store held the media (dev-123);
//   - the cell the predecessor *ended* in, which endingAt deliberately gives to
//     whatever takes over — right for a reconfiguration's successor, wrong for a
//     resumer of the same ConfigID, which opens later and leaves that cell owned
//     by nobody: not written, not ruled, listed bare (dev-124).
//
// Both runs here share one store and one in-process timeline, which is the shape
// an internal/hub supervise rebuild and a SIGHUP ReconcileRestart both have, and
// the fill is off so nothing writes the outage positions.

// startTrunkOn is startLadderWith over a store and timeline the caller keeps, at
// a stated instant, with the fixture's own two tracks and no filler policy — the
// ordinary trunk declaration (sinkOptions) run live so the clock can be moved.
// adjust changes the declaration before the sink is built.
func startTrunkOn(t *testing.T, at time.Time, segments *store.Memory, events *timeline.InProcess,
	adjust ...func(*SinkOptions)) *starvedRun {
	t.Helper()

	clock := timing.NewScriptedClock(at)
	states := &recordingStates{clk: clock}

	options := sinkOptions(segments, events, at)
	options.Clock = clock
	options.Report = states
	for _, change := range adjust {
		change(&options)
	}

	run := &starvedRun{
		states:   states,
		events:   events,
		segments: segments,
		clock:    clock,
		in:       make(chan api.MediaUnit),
		said:     make(chan api.SourceEvent),
		drained:  make(chan error, 1),
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	sink := NewSink(options)
	run.sink, run.t, run.cancel = sink, t, cancel
	go func() { run.drained <- sink.Drain(ctx, run.in, run.said) }()
	return run
}

// missingRows is every api.SegmentsMissing row the log holds for one track under
// one Configuration, in log order and NOT deduplicated — one row is an open span
// and a second row with the same From is what closes it, and that difference is
// the whole subject of this file.
func missingRows(t *testing.T, events *timeline.InProcess, configID api.ConfigID, track api.TrackID) []api.SegmentsMissing {
	t.Helper()

	var rows []api.SegmentsMissing
	for _, event := range channelEvents(t, events) {
		row, ok := event.(api.SegmentsMissing)
		if ok && row.ConfigID == configID && row.Track == track {
			rows = append(rows, row)
		}
	}
	return rows
}

// resumedRuns is what the two runs left behind: what each wrote for v720, the
// rows the first run's teardown recorded, and an origin over the shared state.
type resumedRuns struct {
	firstWrote, secondWrote []int64
	teardownAt              time.Time
	teardownPosition        int64
	rows                    []api.SegmentsMissing
	events                  *timeline.InProcess
	grid                    api.GridConfig
	origin                  *output.Origin
}

// resumeOverSurvivingLog runs the fixture (6 s of media, fill off), starves the
// channel until the clock reads teardown, stops it, restarts it one segment
// later over the same store and log, feeds the fixture again shifted to the
// restart instant, and stops it again without moving the clock.
func resumeOverSurvivingLog(t *testing.T, teardown time.Duration) resumedRuns {
	t.Helper()

	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)

	first := startTrunkOn(t, sinkEpoch, segments, events)
	first.feed(units)
	first.starve(teardown)
	teardownAt := first.clock.Now()
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	if got := first.sink.ConfigID(); got != 1 {
		t.Fatalf("the first run wrote under Configuration %d, want 1", got)
	}
	firstWrote := storedPositions(first.written(), "v720")
	rows := missingRows(t, events, 1, "v720")

	restartAt := restartInstantAfter(first)
	second := startTrunkOn(t, restartAt, segments, events)
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}
	if got := second.sink.ConfigID(); got != 1 {
		t.Fatalf("the restarted run opened Configuration %d, want the same 1 it resumes over a "+
			"surviving log (nextConfigID's matches branch); this test is about that branch", got)
	}

	var secondWrote []int64
	for _, seg := range storedPositions(second.written(), "v720") {
		if seg > slices.Max(firstWrote) {
			secondWrote = append(secondWrote, seg)
		}
	}
	if len(secondWrote) < 2 {
		t.Fatalf("the restarted run wrote %v above the first run's %v; this test needs several "+
			"positions above the span", secondWrote, firstWrote)
	}
	grid := second.written().grid(t).Config()
	return resumedRuns{
		firstWrote: firstWrote, secondWrote: secondWrote,
		teardownAt: teardownAt, teardownPosition: timing.SegmentAt(grid, teardownAt),
		rows: rows, events: events, grid: grid, origin: originOver(t, second),
	}
}

// renderedGaps is the v720 media playlist at one view instant, as the positions
// it lists and whether each carries EXT-X-GAP, plus the raw body for the message.
func renderedGaps(t *testing.T, r resumedRuns, at time.Time) (map[int64]bool, string) {
	t.Helper()

	body, code := probePlaylist(r.origin, "v720", decimal(at.UnixMilli()))
	if code != http.StatusOK {
		t.Fatalf("the media playlist at %s answered %d:\n%s", at.Format(time.RFC3339), code, body)
	}
	return advertisedGapModes(body), body
}

// viewInstants is when both tests look: one cell past the resumed run's last
// write, and four — far enough that the backstop's own frontier has moved past
// every position in play, which is where an open span's extension reaches its
// widest.
func viewInstants(r resumedRuns) []time.Time {
	last := slices.Max(r.secondWrote)
	var at []time.Time
	for _, cells := range []int64{1, 4} {
		at = append(at, timing.InstantOfSegment(r.grid, last+cells).Add(100*time.Millisecond))
	}
	return at
}

// assertResumedPositionsRenderAsMedia is dev-123's claim: every position the
// restarted run wrote is listed, and none of them carries EXT-X-GAP.
func assertResumedPositionsRenderAsMedia(t *testing.T, r resumedRuns, cause string) {
	t.Helper()

	for _, at := range viewInstants(r) {
		modes, body := renderedGaps(t, r, at)

		var flagged, unlisted []int64
		for _, seg := range r.secondWrote {
			gap, listed := modes[seg]
			switch {
			case !listed:
				unlisted = append(unlisted, seg)
			case gap:
				flagged = append(flagged, seg)
			}
		}
		if len(flagged) > 0 || len(unlisted) > 0 {
			t.Errorf("v720 at %s (grid position %d): the store holds %v under Configuration 1 and "+
				"the media playlist marks %v EXT-X-GAP (and does not list %v); %s\n%s",
				at.Format(time.RFC3339Nano), timing.SegmentAt(r.grid, at),
				r.secondWrote, flagged, unlisted, cause, body)
		}
	}
}

// assertNothingBetweenTheRunsIsListedBare is dev-124's claim, and it is about the
// positions neither run wrote: the outage between them. A player may be told a
// position is missing (EXT-X-GAP) or not be told about it at all, and both are
// survivable. What is not is a position listed as ordinary media that nothing
// ever wrote — a bare 404 inside a Current Configuration's run, which is the
// shape hls.js escalates to a fatal error.
func assertNothingBetweenTheRunsIsListedBare(t *testing.T, r resumedRuns, cause string) {
	t.Helper()

	for _, at := range viewInstants(r) {
		modes, body := renderedGaps(t, r, at)

		var bare []int64
		for seg := slices.Max(r.firstWrote) + 1; seg < r.secondWrote[0]; seg++ {
			if gap, listed := modes[seg]; listed && !gap {
				bare = append(bare, seg)
			}
		}
		if len(bare) > 0 {
			t.Errorf("v720 at %s (grid position %d): the media playlist lists %v as ordinary media, "+
				"and nothing wrote them — the first run stopped after %d and the second began at "+
				"%d; %s\n%s", at.Format(time.RFC3339Nano), timing.SegmentAt(r.grid, at), bare,
				slices.Max(r.firstWrote), r.secondWrote[0], cause, body)
		}
	}
}

// TestAResumeClosesTheSpanItsPredecessorLeftOpen is dev-123.
//
// The first run's teardown lands d after its last position ended: the backstop
// (deadline d·(N+1) + 2d) has not reached that position, so nothing is open,
// expected is L+1, and SegmentAt(now) is L+2 — closeMissingSpan writes the one
// row [L+1, L+2), which is a span still open. The restarted run resumes
// ConfigID 1 and writes L+3..L+5. Until it amends that row, a player reading
// the playlist one cell later sees the first of those positions as EXT-X-GAP
// and four cells later sees every one of them that way, permanently, while the
// origin serves all three.
func TestAResumeClosesTheSpanItsPredecessorLeftOpen(t *testing.T) {
	t.Parallel()
	// The fixture's last position ends at 6 s; a teardown at 8 s is one d
	// after it and before the backstop's 10 s deadline for that position.
	r := resumeOverSurvivingLog(t, lastArrival+sinkSegment)

	lastCompleted := slices.Max(r.firstWrote)
	if len(r.rows) != 1 {
		t.Fatalf("the first run's teardown at %s (grid position %d; last completed v720 position %d, "+
			"expected %d) left %d SegmentsMissing rows for v720, want exactly 1 — the open span this "+
			"test turns on: %+v", r.teardownAt.Sub(sinkEpoch), r.teardownPosition, lastCompleted,
			lastCompleted+1, len(r.rows), r.rows)
	}
	row := r.rows[0]
	if row.From != lastCompleted+1 || row.To != r.teardownPosition {
		t.Fatalf("the single row is [%d,%d), want [expected=%d, SegmentAt(now)=%d)",
			row.From, row.To, lastCompleted+1, r.teardownPosition)
	}
	t.Logf("run 1 wrote v720 %v, tore down at +%s (position %d) with expected=%d: one open row %+v",
		r.firstWrote, r.teardownAt.Sub(sinkEpoch), r.teardownPosition, lastCompleted+1, row)

	// The amendment itself, stated before what it renders as, so a run that
	// stops writing it fails on the fact rather than on the consequence.
	amended := missingRows(t, r.events, 1, "v720")
	t.Logf("run 2 resumed ConfigID 1 and wrote v720 %v; the log now holds %d row(s) for v720: %+v",
		r.secondWrote, len(amended), amended)

	var rowsAtFrom int
	var closedAt int64
	for _, amendment := range amended {
		if amendment.From == row.From {
			rowsAtFrom++
			closedAt = max(closedAt, amendment.To)
		}
	}
	if rowsAtFrom < 2 || closedAt < r.secondWrote[0] {
		t.Errorf("the span the first run left open at %d carries %d row(s) and reaches %d; the run "+
			"that resumed ConfigID 1 over the same log has to close it at its own handover %d, "+
			"because a span carried by one row is one timing.MissingSegments extends to "+
			"min(liveEdge+1, frontier) — over every position this run then wrote (%v). Rows: %+v",
			row.From, rowsAtFrom, closedAt, r.secondWrote[0], r.secondWrote, amended)
	}

	assertResumedPositionsRenderAsMedia(t, r, fmt.Sprintf(
		"the single open api.SegmentsMissing row {ConfigID:%d Track:%s From:%d To:%d} the first run's "+
			"closeMissingSpan recorded (expected=%d, SegmentAt(now)=%d) has to be amended by the run "+
			"that resumes ConfigID %d over the same log", row.ConfigID, row.Track, row.From, row.To,
		lastCompleted+1, r.teardownPosition, row.ConfigID))
	assertNothingBetweenTheRunsIsListedBare(t, r, "the amendment covers the whole outage, including "+
		"the cell the first run ended in")
}

// TestAResumeMarksTheCellItsPredecessorEndedIn is dev-124, over a span the first
// run CLOSED — so there is nothing open to amend and the only thing left is the
// cell endingAt excluded.
//
// Starving long enough for the backstop to open the span itself (12 s: L+1's
// deadline) and for the audio leg to do the same (14 s) leaves closeMissingSpan
// amending an open span to [L+1, through) — two rows, an exact extent, which
// the renderers read at exactly that extent. `through` is endingAt(teardown),
// the cell the Configuration ends in, and it is excluded on purpose: ADR-0002
// snaps a successor's anchor down to a grid boundary, so a reconfiguration's
// new Interval opens in that very cell and writes it under its own ConfigID. A
// resumer of the same ConfigID is not a successor — it opens after a supervise
// backoff or a StopAtOnce/Start, and its own media begins wherever it begins —
// so that cell, and every cell up to this run's handover, is owned by nobody
// until this run says so.
func TestAResumeMarksTheCellItsPredecessorEndedIn(t *testing.T) {
	t.Parallel()
	r := resumeOverSurvivingLog(t, lastArrival+4*sinkSegment)

	lastCompleted := slices.Max(r.firstWrote)
	if len(r.rows) != 2 || r.rows[0].From != r.rows[1].From {
		t.Fatalf("the first run's teardown at %s (grid position %d; last completed v720 position %d) "+
			"left %d SegmentsMissing rows for v720, want exactly 2 sharing one From — the closed "+
			"span this test turns on: %+v", r.teardownAt.Sub(sinkEpoch), r.teardownPosition,
			lastCompleted, len(r.rows), r.rows)
	}
	ended := r.rows[1].To
	if ended != r.teardownPosition || ended >= r.secondWrote[0] {
		t.Fatalf("the closed span reaches %d; this test needs it to stop at the cell the first run "+
			"ended in (%d) and below where the second run begins (%d): %+v",
			ended, r.teardownPosition, r.secondWrote[0], r.rows)
	}
	t.Logf("run 1 wrote v720 %v, tore down at +%s (position %d): closed span rows %+v",
		r.firstWrote, r.teardownAt.Sub(sinkEpoch), r.teardownPosition, r.rows)
	t.Logf("run 2 resumed ConfigID 1 and wrote v720 %v; the log now holds %+v",
		r.secondWrote, missingRows(t, r.events, 1, "v720"))

	assertNothingBetweenTheRunsIsListedBare(t, r, fmt.Sprintf(
		"the first run ruled [%d,%d) missing and ended in cell %d, which its own endingAt leaves to "+
			"whatever takes over; the run that resumed ConfigID 1 is not a successor, so every cell "+
			"from %d up to its handover %d is its to rule",
		r.rows[0].From, ended, ended, ended, r.secondWrote[0]))

	// And the closed span is still read at an extent of its own: closing what
	// nobody ruled must not reopen what the first run did rule.
	assertResumedPositionsRenderAsMedia(t, r, fmt.Sprintf(
		"the first run's span is closed (%d rows, From %d, To %d) so nothing should extend it over "+
			"the positions the resumed run wrote", len(r.rows), r.rows[0].From, ended))
}
