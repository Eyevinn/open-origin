package live

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the discard and re-anchor declarations a lane makes to the teardown
// sweep, untagged so a replay that needs no node builds them through the lane's
// own calls and runs in `make check` (dev-2185). The sweep that reads them is
// quiet_live_test.go's; Harness's declaration methods write through
// sweepDeclarations onto its own list.

// sweepDeclarations is a list of declarations and the test that makes them: a
// Harness's (Harness.declarations), or a replay's own.
type sweepDeclarations struct {
	t      testing.TB
	moving *[]quietDeclaration
}

// discardBound is how a discard declaration holds its edge's size.
type discardBound int

const (
	// anyAmount permits the edge to move by any amount: the lane has a cause
	// the timeline cannot count (a hole in the input, a corrupt parameter set,
	// a handover pushed, several returns into one open span) or one measured
	// past the event's size, and the declaration's reason names it.
	anyAmount discardBound = iota
	// boundedByEvents permits the edge to move by at most its event's size
	// times the times the event is on the lane's timeline. It need not move:
	// whether a re-anchor's or a return's media lands where it is discarded
	// can depend on its phase against the grid.
	boundedByEvents
	// requiredAtEvents is boundedByEvents, and the edge must also have moved
	// once its event is on the timeline: a lane whose event discards media
	// every time it happens, measured so in every archived run of the lane. A run
	// with the event nowhere on its timeline fails it (dev-955).
	requiredAtEvents
)

// declareDiscards is every discard declaration's one path: per is the event
// whose size bounds the edge, unless bound is anyAmount.
func (d sweepDeclarations) declareDiscards(edge string, per discardEvent, bound discardBound, reason string) {
	d.t.Helper()
	if !slices.Contains(discardEdges, edge) {
		d.t.Fatalf("%s is not one of the discard edges %v", edge, discardEdges)
	}
	if reason == "" {
		d.t.Fatalf("the expectation for %s carries no reason", discards(edge))
	}
	if bound != anyAmount && !boundable(edge) {
		d.t.Fatalf("%s has no per-track series to bound or require, so it is declared with any amount", discards(edge))
	}
	declaration := quietDeclaration{match: discards(edge), reason: reason}
	if bound != anyAmount {
		declaration.per, declaration.required = per, bound == requiredAtEvents
	}
	*d.moving = append(*d.moving, declaration)
}

// expectsReanchorDiscards declares that this scenario re-anchors and that the
// re-anchor may discard media (dev-645): at most a position of each track's media
// a re-anchor, unless bound is anyAmount.
func (d sweepDeclarations) expectsReanchorDiscards(bound discardBound, reason string) {
	d.t.Helper()
	d.declareDiscards("timing-reanchor", eachReanchor, bound, reason)
}

// expectsFillerReturnDiscards declares that this scenario's feed returns into
// positions the fill already wrote, whose media for them is dropped on the sink
// edge (live-wins, dev-79, dev-658): at most two positions of each track's media a
// return, unless bound is anyAmount. reason says what returns.
func (d sweepDeclarations) expectsFillerReturnDiscards(bound discardBound, reason string) {
	d.t.Helper()
	d.declareDiscards("sink", eachReturn, bound, "the fill's positions are the fill's, so the returning feed's "+
		"media for them is dropped (live-wins): "+reason)
}

// expectsReanchors declares that this scenario re-anchors channel at an event
// it makes times (an encoder restart, a splice, a switch; dev-1674): bounded, at
// most one re-anchor an event; required, exactly one; anyAmount, any number,
// and the reason then says why the count is not the event's. An undeclared
// channel is held at zero. Each bound is read off the lane's archived runs
// (AGENTS.md rule 20), and the reason says which.
func (d sweepDeclarations) expectsReanchors(channel string, times int, event string, bound discardBound, reason string) {
	d.t.Helper()
	if event == "" || reason == "" {
		d.t.Fatalf("the expectation for channel %s's re-anchors names no event or carries no reason", channel)
	}
	declaration := quietDeclaration{match: reanchorsFamily + ":" + channel, times: times, reason: event + ": " + reason}
	if bound != anyAmount {
		declaration.per, declaration.required = discardEvent(event), bound == requiredAtEvents
		declaration.reason = fmt.Sprintf("%d %s(s): %s", times, event, reason)
	}
	*d.moving = append(*d.moving, declaration)
}

// expectsTheGapLanesDiscards is TestAGapIsNeverTakenBackAtAnyLossTimeout's
// declarations, one place for its arms and for the replay that holds them.
func (d sweepDeclarations) expectsTheGapLanesDiscards() {
	d.t.Helper()
	d.expectsFillerReturnDiscards(anyAmount, "the cut leg returns into positions the fill wrote: 9 to 213 units in the run that first "+
		"counted it")
	// The encoder keeps running through the cut, so the return is a torn
	// session on the timeline the anchor was taken on. A feed that
	// started behind the clock and closed that lag during the cut comes
	// back mapped more than the drift tolerance ahead of where its
	// Interval placed it, and the return is re-anchored on (dev-471, dev-198):
	// its units ahead of the first IDR, and what the pacer held for the
	// old anchor, have no Interval. Whether it re-anchors turns on how
	// late the feed started, which is load (dev-1088). The audio after the
	// video's IDR is the same encoder's and is placed beside it, not read
	// as the closed Interval's tail (dev-1102).
	d.expectsReanchorDiscards(boundedByEvents, "a return the feed's closing lag moved off its anchor is "+
		"re-anchored on, and its units ahead of the first IDR and those the pacer held for the old anchor "+
		"are discarded: 7 units of a-main in the run that first counted it (dev-1088)")
	// A late return held as a break whose IDR still lands in the position the
	// anchor in force maps it to stays on that map and opens no Interval
	// (dev-1421), so neither the timeline nor open_origin_reanchors_total counts
	// it; its video ahead of that IDR is still discarded on timing-reanchor
	// (breakAnchor's same-map branch into releaseFrom). The return is the one
	// event on the timeline it comes with, sized at one position (dev-2057).
	d.declareDiscards("timing-reanchor", eachPartialGOP, boundedByEvents, "a late return whose IDR stays on the "+
		"anchor's map opens no Interval (dev-1421) and still discards the video ahead of the first IDR it delivers "+
		"and no audio: under a GOP when that IDR is the return's first (v720 28, a-main 0, with no re-anchor, in "+
		"the 5·d arm of a run in the night of 2026-11-14, dev-2057), so one position at -g 50 on the 2 s grid at 25 fps, and "+
		"more when it was lost")
	d.expectsReanchors("ladder", 1, "encoder return", boundedByEvents, "the return a closing lag moved off its "+
		"anchor is re-anchored on, once, and a feed that closed no lag is not: one in a run in the night of 2026-11-14 "+
		"and in one repeat of a gate, and one or none in each of the 18 arm-runs of the "+
		"2026-11-10 nights, never two (dev-2024, dev-1674)")
}

// TestTheGapLaneAdmitsAReturnThatStaysOnItsAnchorsMap replays, with no node,
// the teardown sweep of the 5·d arm of a run in the night of 2026-11-14 against
// the lane's declarations: one fill and one return on a 2 s grid at 25 fps, no
// re-anchor on the timeline or the counter, and 28 v720 units on
// timing-reanchor, which a same-map return discards (dev-1421, dev-2057). One
// position of v720 is 50 units, and a unit past it is refused.
func TestTheGapLaneAdmitsAReturnThatStaysOnItsAnchorsMap(t *testing.T) {
	t.Parallel()
	var declared []quietDeclaration
	sweepDeclarations{t, &declared}.expectsTheGapLanesDiscards()
	timeline := readTimeline(t, timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k),
		api.FillerOpened{ConfigID: 1, Tracks: []api.TrackID{"a-main", "v720"}}, api.FillerClosed{ConfigID: 1},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalChannelStopped},
		api.StateChange{ChannelID: "ladder", State: "STOPPED"}))
	reanchor := func(track string) string {
		return `open_origin_dropped_units_total{channel="ladder",edge="timing-reanchor",track="` + track + `"}`
	}
	values := map[string]float64{reanchor("v720"): 28, reanchor("a-main"): 0}
	if findings, _ := discardBoundFindings(values, timeline, declared); len(findings) != 0 {
		t.Errorf("the gap lane refuses the discards of a return that stayed on its anchor's map: %v", findings)
	}
	values[reanchor("v720")] = 51
	if findings, _ := discardBoundFindings(values, timeline, declared); len(findings) != 1 ||
		!strings.Contains(findings[0], "bound of 50") {
		t.Errorf("51 v720 units past a return that stayed on its map: findings %v, want one naming its bound of 50", findings)
	}
}
