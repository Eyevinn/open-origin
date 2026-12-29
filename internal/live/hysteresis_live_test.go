//go:build live

package live

import (
	"testing"
	"time"
)

// TestAReturnShorterThanTheWindowDoesNotEndTheFill is dev-71's schedule against a
// real node: the tap closed for 6 s and reopened for 2 s, three times over, then
// left open. One outage long enough to fill, a return too short to be believed,
// repeated. internal/channel asserts the rule under a scripted clock; what only
// a running channel can add is a detector tick of nonzero width and a demux
// that flushes the frame it was holding when the input died (dev-72), which is
// the other way the window was being skipped.
//
// The reference instant is the last restore, for the reason filler_live_test.go
// gives: it is the only instant in the run that corresponds to "the input came
// back", and reading it off the channel's own transitions would measure the
// window against a number the same detector produced.
func TestAReturnShorterThanTheWindowDoesNotEndTheFill(t *testing.T) {
	t.Parallel()
	const (
		outage     = 6 * time.Second
		blip       = 2 * time.Second
		hysteresis = 5 * time.Second
	)
	h := newHarness(t, "filler")
	h.expectsFillerReturnDiscards(anyAmount, "the feed returns inside the hysteresis window into positions the fill wrote: 93 to 247 "+
		"units in the run that first counted it")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)

	// The legs move together so that a channel-level span is what is being
	// counted; moving one would measure a partial loss instead.
	var restored time.Time
	for cycle := range 3 {
		h.cutLeg("hi")
		h.cutLeg("mid")
		time.Sleep(outage)
		h.restoreLeg("hi")
		h.restoreLeg("mid")
		restored = time.Now()
		if cycle < 2 {
			time.Sleep(blip)
		}
	}
	waitForLive(t, h, "v720", "a-main")

	records := timelineRecords(t, h)
	opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
	closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
	into, outOf, states := fillerTransitions(records)
	if len(opened) != 1 || len(closed) != 1 || into != 1 || outOf != 1 {
		t.Fatalf("three 6 s cuts with 2 s returns produced %d filler.opened, %d filler.closed, %d transitions into FILLER and %d out of it, want one of each; the state sequence was %v",
			len(opened), len(closed), into, outOf, states)
	}
	// Vacuous over one span and asserted anyway, because it is the shape the
	// issue recorded: a second span whose from lay below the first one's to.
	for i := 1; i < len(opened) && i <= len(closed); i++ {
		from, to := payloadInstant(t, opened[i], "from"), payloadInstant(t, closed[i-1], "to")
		if from.Before(to) {
			t.Fatalf("span %d opens at %s, before span %d closed at %s", i+1, from, i, to)
		}
	}
	// Against the decision instant and not the event's own `to`, which is a
	// grid instant and can round down below the interval it stands for.
	if held := closed[0].Logged.Sub(restored); held < hysteresis {
		t.Fatalf("the span closed %s after the last restore, inside the %s hysteresis", held, hysteresis)
	}
	t.Logf("one span, closed %s after the last restore (to=%s); the state sequence was %v",
		closed[0].Logged.Sub(restored), payloadInstant(t, closed[0], "to"), states)
	assertNoRepeatedPosition(t, h, "v720")
	h.Close()
}
