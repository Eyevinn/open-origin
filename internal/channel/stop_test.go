package channel

import (
	"errors"
	"io"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// NFR-13 asks a draining node to complete the media it has in flight, and a
// channel has two ways of being stopped that answer that differently.
// Cancelling its context stops it where it stands, so whatever position it was
// writing is concluded short of its boundary — that is what dev-45 measured and
// could not fix by reordering the drain. The graceful request these tests drive
// is the other one: finish the position, then stop. Cancellation is still there
// underneath, because the drain deadline has to be able to end a channel that
// cannot reach a boundary at all.
//
// They run the sink live, like the starvation tests beside them and for the same
// reason: a stop is a statement about time passing, so the channel has to be
// open, and the clock it reads has to be the injected one.

// The longest these tests wait for a sink to stop at its boundary is
// testsupport.WaitCap: a cap on a wait for an observed fact rather than a sleep
// (a passing run spends almost none of it), there so that a sink which never
// stops fails by name before the test binary's deadline (dev-1433).

// midPosition is where these tests interrupt the six-second capture: half way
// into the second grid position, so the boundary the channel has to reach is a
// second of media away and the capture still holds the media to reach it with.
const midPosition = 3 * time.Second

// TestAGracefulStopCompletesThePositionItWasWriting is NFR-13's own sentence for
// a channel whose input is still arriving: the position in flight at the stop is
// finished from that input and published whole, and nothing of the position
// after it is.
func TestAGracefulStopCompletesThePositionItWasWriting(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run, graceful := startStoppableLadder(t, func(*SinkOptions) {})

	before, after := splitAtArrival(units, midPosition)
	run.feed(before)

	// The sink is idle in its select and nothing else is ready, so the request
	// is taken here — with the second position open and half written.
	close(graceful)
	run.feedWhileRunning(after)

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop returned %v; a channel that stopped as it was asked to has not failed", err)
	}

	written := run.written()
	grid := written.grid(t)
	var last int64
	for i, track := range ladderTracks() {
		positions := storedPositions(written, track.id)
		if len(positions) < 2 {
			t.Fatalf("%s published %v; the capture is three positions long and the stop lands in the second",
				track.id, positions)
		}
		final := positions[len(positions)-1]
		if i == 0 {
			last = final
		} else if final != last {
			t.Errorf("%s ends at position %d but %s ends at %d; the stop boundary is the channel's, "+
				"so the renditions of a ladder end level", track.id, final, ladderTracks()[0].id, last)
		}
		assertPositionIsWhole(t, written, grid, track.id, final)
	}

	if rows := concealedPositions(t, run); len(rows) != 0 {
		t.Errorf("the drain concealed %v; a position completed at its boundary is short of nothing (NFR-13)", rows)
	}
	closedInterval := false
	for _, event := range channelEvents(t, run.events) {
		_, isClosed := event.(api.IntervalClosed)
		closedInterval = closedInterval || isClosed
	}
	if !closedInterval {
		t.Error("a stop that finished at its boundary left its Interval open; only one the deadline cut " +
			"short ends as a kill (dev-2318)")
	}
	// The capture runs a whole position past the boundary, so a channel that
	// kept writing after it would have published one. Nothing past the boundary
	// is this stop's to publish: the next position belongs to whoever takes the
	// channel over.
	for _, track := range ladderTracks() {
		for _, position := range storedPositions(run.written(), track.id) {
			if position > last {
				t.Errorf("%s published position %d, past the boundary %d the channel stopped at",
					track.id, position, last)
			}
		}
	}
}

// TestAGracefulStopWhoseInputDiedStopsAtTheFilledBoundary is the same request
// over a channel that has nothing left to finish the position from.
//
// The stop changes when the channel stops and never what it emits, so the
// position is concluded by exactly the rules a running channel would have
// applied to it: the starvation threshold elapses, the generator takes the track
// over at the position after, and that is what closes the one in flight — padded
// to its boundary under the channel's GOP policy, which is what a running
// channel does with media that stopped mid-position (GEN-8). Then the channel
// stops, rather than filling on for as long as the clock runs.
func TestAGracefulStopWhoseInputDiedStopsAtTheFilledBoundary(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run, graceful := startStoppableLadder(t, func(o *SinkOptions) {
		filled(o)
		o.Filler.GOPPolicy = "pad"
	})

	before, _ := splitAtArrival(units, midPosition)
	run.feed(before)
	close(graceful)

	// Far longer than the stop may take: the loss timeout is two positions and
	// the fill takes the next position over on the first poll past it, so a
	// channel that is still running at the end of this span is one that never
	// noticed it was asked to stop.
	const starveSpan = 10 * sinkSegment
	run.starve(starveSpan)

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop over a dead input returned %v", err)
	}
	if waited := run.clock.Now().Sub(sinkEpoch); waited >= starveSpan {
		t.Errorf("the channel ran the whole %s of scripted time; it was asked to stop at a boundary, "+
			"and the generator reached one after %s", starveSpan, waited)
	}

	written := run.written()
	grid := written.grid(t)
	for _, track := range ladderTracks() {
		positions := storedPositions(written, track.id)
		if len(positions) < 2 {
			t.Fatalf("%s published %v", track.id, positions)
		}
		final := positions[len(positions)-1]
		assertPositionIsWhole(t, written, grid, track.id, final)

		filledPositions := run.states.filled[track.id]
		if len(filledPositions) == 0 {
			t.Errorf("%s published %v with nothing from the generator; what closes the position an "+
				"input died inside is the fill taking the next one over", track.id, positions)
		}
	}
}

// TestACancelledGracefulStopAbandonsTheOpenPosition is the deadline's half of
// NFR-13. A channel cancelled before it reaches its boundary used to conclude the
// position where it stood (dev-45), and a restart then served that concealed
// position as media. dev-2315 makes it a gap instead, never served half-built, so
// the stop ends as a SIGKILL would have (dev-2318): nothing is concealed, and the
// Interval stays open for the next process to hold the position as
// killedBuilding does. The cancellation is still what makes the drain deadline
// a real bound and not an aspiration.
func TestACancelledGracefulStopAbandonsTheOpenPosition(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run, graceful := startStoppableLadder(t, func(*SinkOptions) {})

	before, _ := splitAtArrival(units, midPosition)
	run.feed(before)
	close(graceful)

	// Nothing further arrives, so the boundary is out of reach: this is the
	// deadline expiring on a channel that cannot finish what it holds.
	run.cancel()

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a cancelled stop returned %v; cancelling a channel is how it is stopped, not a failure", err)
	}
	if rows := concealedPositions(t, run); len(rows) != 0 {
		t.Errorf("a cancelled stop concealed %v; a position the stop could not finish is a gap, never "+
			"served half-built (dev-2315, dev-2318)", rows)
	}
	for _, event := range channelEvents(t, run.events) {
		if row, closed := event.(api.IntervalClosed); closed {
			t.Errorf("a cancelled stop closed Interval %d (%s); it stays open, so the next process holds "+
				"the position the stop could not finish as missing (dev-2318)", row.IntervalID, row.Reason)
		}
	}
	// The log's last row stays the open word by design, but the gauge does not:
	// an abandoned channel reads STOPPED beside lifecycle stopped (SM1.C10).
	if states := run.states.states; len(states) == 0 || states[len(states)-1] != monitor.ChannelStopped {
		t.Errorf("the gauge reads %v after an abandoned stop, want it to end %s", states, monitor.ChannelStopped)
	}
}

// TestAnAbandonedPositionCountsTheUnitsItDroppedOnTheSinkEdge is the count half
// of the stop above (dev-2323). Abandoning the open position drops the units it
// holds, so each is counted on monitor.EdgeSink as the sink's other teardown
// drops are (dev-764, dev-2318). The hub ledger sees a missing count only when its
// cancel happens to land inside a position that holds units; here the position
// is held open by construction and the stop is overrun at a point the test
// chooses, so the count is read every run.
//
// What the position held is worked out from the feed and the archive, not asked
// of the packager: per track, the units fed less the samples the archive has
// stored. The cut is part way into a chunk, so what is dropped is the unflushed
// chunk and the held sample both.
func TestAnAbandonedPositionCountsTheUnitsItDroppedOnTheSinkEdge(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run, graceful := startStoppableLadder(t, func(*SinkOptions) {})

	// 400 ms past midPosition: the chunks flush on the half second, so on every
	// track the last flush is behind the cut and the next is not yet reached.
	before, _ := splitAtArrival(units, midPosition+400*time.Millisecond)
	run.feed(before)
	// One poll, only to have the sink finished with the last unit it was fed:
	// feed's barrier counts a unit when the sink takes it, not when it has
	// pushed it, and the archive is read next.
	run.starve(pollStep)

	want := map[api.TrackID]int{}
	for _, unit := range before {
		want[unit.track]++
	}
	written := run.written()
	for track := range want {
		for _, position := range storedPositions(written, track) {
			want[track] -= len(storedSamples(t, run, track, position))
		}
		if want[track] <= 0 {
			delete(want, track)
		}
	}
	if len(want) == 0 {
		t.Fatal("the position in flight holds no units, so there is nothing for the stop to drop")
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(want)), func(n int) bool { return n > 1 }) {
		t.Fatalf("no track holds more than its held sample (%v), so the cut at midPosition+400ms no longer "+
			"lands inside a chunk: a flush now falls on it, and the chunk's units are not under test", want)
	}

	close(graceful)
	run.cancel() // the drain deadline: nothing more arrives, so the boundary is out of reach
	if err := run.awaitDrain(); err != nil {
		t.Fatalf("an overrun stop returned %v", err)
	}

	if got := run.states.droppedOnTracks(monitor.EdgeSink); !maps.Equal(got, want) {
		t.Errorf("the abandoned position dropped %v on %q, but the feed less the archive leaves %v; "+
			"the units a stop gives up are counted where the sink counts its other teardown drops (dev-2318)",
			got, monitor.EdgeSink, want)
	}
}

// TestAGracefulStopLevelsTheLadderAtOneBoundary is the decision the snapshot
// makes when the request lands in the instant between one track opening a
// position and its siblings following it.
//
// The boundary is the newest position *any* track has open, so every track
// finishes that one — the lagging renditions write the position the leading one
// had already opened, and the ladder ends level. Per-track boundaries would end
// it a position apart at the very edge a client is playing, which is a hole in
// three renditions out of four for whoever is watching the node go away.
func TestAGracefulStopLevelsTheLadderAtOneBoundary(t *testing.T) {
	t.Parallel()
	// Twice the capture, because the stop lands a position later here than it
	// does above and the media to cross it has to exist.
	units := repeated(ladderFixture(readFixture(t)), 2)
	run, graceful := startStoppableLadder(t, func(*SinkOptions) {})

	const leading = midPosition + 3*sinkSegment/4 // over the next boundary, on one rendition only
	before, after := splitAtArrival(units, midPosition)
	run.feed(before)

	// v1080 alone crosses into the next position: one leg of a ladder is one
	// encoder, and the legs do not arrive in lockstep.
	lead, behind := splitTrackAtArrival(after, "v1080", leading)
	run.feed(lead)

	close(graceful)
	run.feedWhileRunning(behind)

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop over an uneven ladder returned %v", err)
	}

	boundary := run.sink.stop.position
	written := run.written()
	grid := written.grid(t)
	for _, track := range ladderTracks() {
		positions := storedPositions(written, track.id)
		if len(positions) == 0 {
			t.Fatalf("%s published nothing", track.id)
		}
		final := positions[len(positions)-1]
		if final != boundary {
			t.Errorf("%s ends at position %d and the stop boundary is %d; every track finishes the "+
				"newest position any of them had open, so the ladder ends level", track.id, final, boundary)
		}
		if len(positions) != 3 {
			t.Errorf("%s published %v; the capture put three positions on the grid before the stop, and "+
				"a rendition that stopped at its own boundary rather than the channel's would have two",
				track.id, positions)
		}
		assertPositionIsWhole(t, written, grid, track.id, final)
	}
}

// TestAGracefulStopOverATrackNothingCanFillStillStops is the case the drain
// deadline was the only answer for.
//
// A track whose input has died and whose codec no generator can stand in for has
// nothing that can complete the position it holds. What concludes it is the
// deadline backstop, on the channel's own poll cadence and well inside any
// sensible drain deadline — so the stop ends by itself rather than by the
// cancellation behind it, and a DEGRADED channel does not spend a whole
// drainTimeout per deploy.
func TestAGracefulStopOverATrackNothingCanFillStillStops(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	// No generator at all, which is what a Configuration nothing can fill looks
	// like from here (an AV1 ladder today, api.ErrUnsupportedCodec).
	run, graceful := startStoppableLadder(t, func(o *SinkOptions) { o.Slate = nil })

	before, _ := splitAtArrival(units, midPosition)
	run.feed(before)
	close(graceful)

	// Long enough for the backstop to reach the open position — one segment of
	// lateness plus timing.DeadlineGraceSegments — and far longer than the stop
	// should need.
	const starveSpan = 12 * sinkSegment
	run.starve(starveSpan)

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop over a track nothing can fill returned %v", err)
	}
	// Bounded on both sides, because both bounds are the claim. It has to wait —
	// the backstop reaches an open position one segment of lateness plus
	// timing.DeadlineGraceSegments after the position ends, which is 8 s of this
	// channel's grid — and it has to stop there rather than run on.
	waited := run.clock.Now().Sub(sinkEpoch)
	if floor := 3 * sinkSegment; waited < floor {
		t.Errorf("the channel stopped after %s, inside the %s the deadline backstop needs to reach the "+
			"position it was holding: it left before concluding it", waited, floor)
	}
	if waited >= starveSpan {
		t.Errorf("the channel ran the whole %s of scripted time; a position nothing can complete is "+
			"concluded by the deadline backstop, after %s here", starveSpan, waited)
	}
	// And it was concluded rather than abandoned: the media stopped mid-position,
	// so the row saying by how much is the honest record of it.
	if rows := concealedPositions(t, run); len(rows) == 0 {
		t.Error("the position the input died inside was never concluded; the backstop completes what " +
			"it holds and records the shortfall (GEN-8, PKG-5)")
	}
}

// TestAGracefulStopKeepsSeeingTheTracksItHasFinishedWith is the cost of dropping
// the media past the boundary, paid.
//
// A stop is over in a fraction of a segment when every input is alive, and it is
// three positions long when one track needs the deadline backstop. Everything
// the tick arm evaluates in that window is measured from when a track was last
// *seen* — presence's starvation threshold at one segment, the loss detector's
// timeout at two — so a rendition whose media is being dropped because it has
// already crossed the boundary would be declared starved on the way out, and the
// generator would then write filler positions above the boundary the stop
// declared. Which is the one thing the stop said it would not do.
func TestAGracefulStopKeepsSeeingTheTracksItHasFinishedWith(t *testing.T) {
	t.Parallel()
	units := repeated(ladderFixture(readFixture(t)), 2)
	// v540's input dies at the stop and nothing can stand in for it, so the stop
	// has to wait out the backstop on that one track while its three siblings
	// keep producing into the drop.
	units = withoutTrackAfter(units, "v540", midPosition)
	run, graceful := startStoppableLadder(t, func(o *SinkOptions) {
		filled(o)
		o.Slate = partialSlate{SlateGenerator: o.Slate, refuse: "v540"}
	})

	before, after := splitAtArrival(units, midPosition)
	run.feed(before)
	close(graceful)
	run.feedPaced(after)

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop over a ladder with one dead leg returned %v", err)
	}

	boundary := run.sink.stop.position
	written := run.written()
	for _, track := range ladderTracks() {
		if track.id == "v540" {
			continue
		}
		if filledAt := run.states.filled[track.id]; len(filledAt) != 0 {
			t.Errorf("%s was filled at %v while the channel was stopping. Its input never stopped: the "+
				"units were dropped because it had already crossed the boundary, and a dropped unit is "+
				"still a track being seen — otherwise the stop starves the renditions it is waiting on "+
				"nothing for", track.id, filledAt)
		}
		for _, position := range storedPositions(written, track.id) {
			if position > boundary {
				t.Errorf("%s published position %d, above the boundary %d the stop declared",
					track.id, position, boundary)
			}
		}
	}
	// The units past the boundary are media the stop cost, so they are counted
	// rather than silent (dev-658).
	if got := run.states.droppedOn(monitor.EdgeSink); got == 0 {
		t.Errorf("units arrived past the stop's boundary %d and nothing was counted on %q",
			boundary, monitor.EdgeSink)
	}
}

// TestAGracefulStopWaitsForATrackThatRecoversInsideTheWindow is the other half of
// the same care, on the other side of the boundary.
//
// A track can have nothing open at the instant of the request: it was late, and
// the deadline backstop concluded what it was holding. That is not a permanent
// answer. If it produces again inside the stop window — and a track that comes
// back on a position boundary, with the random-access unit that opens one, comes
// back publishing — then the position it opens is at or below the boundary, and
// it is one this stop still owes. Writing the track off at the snapshot would
// drop the rest of its media and leave it a position below its siblings: the
// uneven ladder the boundary is levelled to avoid, reached the other way round.
func TestAGracefulStopWaitsForATrackThatRecoversInsideTheWindow(t *testing.T) {
	t.Parallel()
	units := repeated(ladderFixture(readFixture(t)), 2)
	// Silent from the first position until the fourth begins, which is long
	// enough for the backstop to conclude what it held — one segment of lateness
	// plus timing.DeadlineGraceSegments — and short enough that it comes back on
	// the boundary rather than inside a position, so its first unit opens a
	// segment instead of being a lost head (dev-70).
	units = silenceBetween(units, "v540", time.Second, 6*time.Second)
	run, graceful := startStoppableLadder(t, func(*SinkOptions) {})

	before, after := splitAtArrival(units, 6*time.Second)
	run.feedPaced(before)
	// One poll past the position's own deadline, which is where the backstop
	// concludes it and leaves the track with nothing open.
	run.starve(pollStep)

	// The siblings open the fourth position; v540's own first unit of it is held
	// back, so the request lands on a channel where one track is writing nothing.
	opening, rest := splitAtArrival(after, 6200*time.Millisecond)
	recovery, siblings := splitTrackAtArrival(opening, "v540", 24*time.Hour)
	run.feed(siblings)

	if open, writing := run.sink.current.packager.OpenPosition("v540"); writing {
		t.Fatalf("v540 still has position %d open, so the backstop never concluded it and this "+
			"scenario is not the one it is named for", open)
	}
	close(graceful)
	run.feedWhileRunning(append(recovery, rest...))

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop over a recovering track returned %v", err)
	}

	boundary := run.sink.stop.position
	written := run.written()
	grid := written.grid(t)
	for _, track := range ladderTracks() {
		positions := storedPositions(written, track.id)
		if len(positions) == 0 {
			t.Fatalf("%s published nothing", track.id)
		}
		if final := positions[len(positions)-1]; final != boundary {
			t.Errorf("%s ends at position %d and the stop boundary is %d; a track that was late and "+
				"came back inside the stop window is one the stop still owes that position to (%v)",
				track.id, final, boundary, positions)
		}
		assertPositionIsWhole(t, written, grid, track.id, boundary)
	}
}

// --- fixtures -------------------------------------------------------------

// startStoppableLadder puts the four-rendition ladder on air with a graceful-stop
// request wired to it. Closing the returned channel is what hub.Channel.Stop
// raises.
func startStoppableLadder(t *testing.T, adjust func(*SinkOptions)) (*starvedRun, chan struct{}) {
	t.Helper()

	graceful := make(chan struct{})
	run := startLadderWith(t, func(o *SinkOptions) {
		o.Graceful = graceful
		adjust(o)
	})
	return run, graceful
}

// splitAtArrival cuts a capture at an arrival stamp, which is how these tests
// say "the input was still arriving here, and here it was not".
func splitAtArrival(units []fixtureUnit, at time.Duration) (before, after []fixtureUnit) {
	for _, unit := range units {
		if unit.arrivalOffset < at {
			before = append(before, unit)
			continue
		}
		after = append(after, unit)
	}
	return before, after
}

// splitTrackAtArrival cuts one track's units out of a capture at an arrival
// stamp and leaves every other track's alone, which is how a ladder whose legs
// do not arrive in lockstep is expressed.
func splitTrackAtArrival(units []fixtureUnit, track api.TrackID, at time.Duration) (lead, behind []fixtureUnit) {
	for _, unit := range units {
		if unit.track == track && unit.arrivalOffset < at {
			lead = append(lead, unit)
			continue
		}
		behind = append(behind, unit)
	}
	return lead, behind
}

// withoutTrackAfter silences one track from an arrival stamp onwards, which is
// one leg of a ladder dying while its siblings keep going.
func withoutTrackAfter(units []fixtureUnit, track api.TrackID, at time.Duration) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if unit.track == track && unit.arrivalOffset >= at {
			continue
		}
		out = append(out, unit)
	}
	return out
}

// feedPaced hands the sink a capture with the clock following its arrival
// stamps, which is what a live channel looks like from the sink's side: the
// deadline poll, the starvation threshold and the loss timeout all see time
// passing between units, rather than a capture arriving in one instant.
//
// It gives up when the sink does, like feedWhileRunning, because the whole point
// of the scenarios that need it is that the sink stops in the middle.
func (r *starvedRun) feedPaced(units []fixtureUnit) {
	r.t.Helper()

	for next := 0; next < len(units); {
		// Everything the source has handed over by the instant the next poll
		// fires goes in before the clock reaches it. The ordering is
		// load-bearing, not incidental (dev-122): starvationThreshold is d - d/2,
		// which is exactly pollStep, and checkStarvation's comparison is not
		// strict. Advancing first showed every poll a gap of exactly the
		// threshold, so a healthy ladder flapped LIVE/DEGRADED six times and
		// reported TrackMissing 55 times -- on this fixture and nowhere else,
		// because a real encoder delivers every 40 ms against a 1 s threshold.
		for next < len(units) && units[next].arrivalOffset <= r.clock.Now().Sub(sinkEpoch)+pollStep {
			select {
			case r.in <- units[next].mediaUnit(sinkEpoch):
				next++
			case err := <-r.drained:
				r.drained <- err
				return
			}
		}
		if next == len(units) || len(r.drained) > 0 {
			return
		}
		r.clock.Advance(pollStep)
		if !awaitPoll(r.t, r.clock, r.drained) {
			r.t.Fatalf("the sink did not finish the poll at %s before the test's deadline",
				r.clock.Now().Sub(sinkEpoch))
		}
	}
}

// feedWhileRunning hands the sink units until it stops taking them.
//
// That is what a source does to a channel finishing at its boundary: the units
// for the position after it are never read, because nothing is left to read
// them. feed's own barrier cannot express this — it waits for every unit to be
// placed, and these deliberately are not.
func (r *starvedRun) feedWhileRunning(units []fixtureUnit) {
	r.t.Helper()

	for _, unit := range units {
		select {
		case r.in <- unit.mediaUnit(sinkEpoch):
		case err := <-r.drained:
			// Put it back: the caller joins the run through awaitDrain, and a
			// result read here would be one it could never see.
			r.drained <- err
			return
		}
	}
}

// awaitDrain waits for the sink to return of its own accord, which is the whole
// claim these tests make: nothing cancelled it.
func (r *starvedRun) awaitDrain() error {
	r.t.Helper()

	select {
	case err := <-r.drained:
		return err
	case <-time.After(testsupport.WaitCap(r.t)):
		r.t.Fatal("the sink did not stop before the test's deadline after it was asked to stop at its boundary")
		return nil
	}
}

// written is the run as the store-and-log assertions read it.
func (r *starvedRun) written() trunkRun {
	return trunkRun{sink: r.sink, segments: r.segments, events: r.events}
}

// storedPositions is the grid positions one track has in the store, in order.
func storedPositions(run trunkRun, track api.TrackID) []int64 {
	return run.segments.SegmentNumbers(api.TrackRef{
		Channel: "ch-a", ConfigID: run.sink.ConfigID(), Track: track,
	})
}

// concealedPositions is every position the run concluded short of its boundary,
// as the log recorded it.
func concealedPositions(t *testing.T, run *starvedRun) []api.SegmentConcealed {
	t.Helper()

	var rows []api.SegmentConcealed
	for _, event := range channelEvents(t, run.events) {
		if row, concealed := event.(api.SegmentConcealed); concealed {
			rows = append(rows, row)
		}
	}
	return rows
}

// assertPositionIsWhole fails unless the stored position's samples reach its
// boundary. It is the arithmetic the packager itself conceals a shortfall on —
// where the media ends against where the position does — read back off the
// bytes a client is served.
func assertPositionIsWhole(t *testing.T, run trunkRun, grid timing.Grid, track api.TrackID, position int64) {
	t.Helper()

	trackGrid, err := grid.Track(run.timescale(track))
	if err != nil {
		t.Fatalf("the grid for %s: %v", track, err)
	}

	ref := api.TrackRef{Channel: "ch-a", ConfigID: run.sink.ConfigID(), Track: track}
	reader, size, err := run.segments.Read(ref, position)
	if err != nil {
		t.Fatalf("reading %s position %d: %v", track, position, err)
	}
	body := make([]byte, size)
	if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading %s position %d: %v", track, position, err)
	}

	tfdt, duration := boxTiming(t, body)
	if end := trackGrid.PresentationStart(position + 1); int64(tfdt+duration) < end {
		t.Errorf("%s position %d holds media to %d and its boundary is at %d; the position a graceful "+
			"stop lands in is completed rather than cut short (NFR-13)", track, position, tfdt+duration, end)
	}
}

// TestAGracefulStopOverALegWhoseInputDiesConcludesItAsARunningChannelWould is
// dev-52's first decision for the case the two dead-input tests above leave between
// them: one leg of the ladder dies during the stop while its siblings keep
// producing, and a generator can stand in for it.
//
// The stop changes when the channel stops and never what it emits, so the dead
// leg is concluded by exactly the rules a running channel applies to it. The loss
// timeout elapses, the fill takes over from the position above the one in flight
// — which is what closes it, concealed under the channel's GOP policy with the
// row that says so (GEN-8) — and the healthy legs finish the boundary position
// from their input, conceal nothing, and end level with each other. Filler never
// owns half a position: everything the input reached is the input's, everything
// above it is the fill's.
//
// Two of the decision's words are pinned to what the channel actually does. The
// fill writes every position from the one above the in-flight one up to the
// position the clock is in when the loss verdict lands (fillTracks), on a stopping
// channel as on a running one — so the dead leg ends at that position, two above
// its siblings at these tests' two-segment loss timeout, rather than the one the
// decision's wording expects. And the policy the row names is the one the channel
// runs under: the schema defaults gopPolicy to pad, but this fixture is below the
// schema, and the sink's zero value is the packager's short — which is why the
// concealed position is the one stored position here that is not whole, exactly
// as a running channel would have published it.
func TestAGracefulStopOverALegWhoseInputDiesConcludesItAsARunningChannelWould(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run, graceful := startStoppableLadder(t, filled)

	before, after := splitAtArrival(units, midPosition)
	run.feed(before)
	close(graceful)
	// v540's input dies at the stop; its three siblings keep producing into the
	// drop, and are seen doing so.
	run.feedWhileRunning(withoutTrackAfter(after, "v540", midPosition))

	// Sized as TestAGracefulStopWhoseInputDiedStopsAtTheFilledBoundary sizes it.
	const starveSpan = 10 * sinkSegment
	run.starve(starveSpan)

	if err := run.awaitDrain(); err != nil {
		t.Fatalf("a graceful stop over a ladder with one dead leg returned %v", err)
	}

	boundary := run.sink.stop.position
	written := run.written()
	grid := written.grid(t)
	for _, track := range ladderTracks() {
		positions := storedPositions(written, track.id)
		if len(positions) == 0 {
			t.Fatalf("%s published nothing", track.id)
		}
		if track.id == "v540" {
			continue
		}
		if final := positions[len(positions)-1]; final != boundary {
			t.Errorf("%s ends at position %d and the stop boundary is %d; a leg whose input is alive "+
				"finishes the boundary position from it and stops there, however long the stop waits on "+
				"its dead sibling (dev-52)", track.id, final, boundary)
		}
		if filledAt := run.states.filled[track.id]; len(filledAt) != 0 {
			t.Errorf("%s was filled at %v; its input never stopped, so nothing on it is the generator's",
				track.id, filledAt)
		}
		for _, position := range positions {
			assertPositionIsWhole(t, written, grid, track.id, position)
		}
	}

	rows := concealedPositions(t, run)
	if len(rows) != 1 || rows[0].Track != "v540" || rows[0].Position != boundary {
		t.Fatalf("the drain concealed %+v; one input died inside the boundary position, so that position "+
			"on that leg is the one concealment, exactly as on a running channel (GEN-8, dev-52)", rows)
	}
	if rows[0].Policy != api.ConcealShort {
		t.Errorf("v540's position %d was concealed by %q; a sink handed no policy runs under the "+
			"packager's zero one, which is short", boundary, rows[0].Policy)
	}

	// What a running channel's fill writes on the poll the loss verdict lands on
	// — the first one once v540 has been silent for the loss timeout: the position
	// above the in-flight one, and every one after it up to the position that
	// poll is in. Derived rather than read off the clock after the drain, which
	// starve can leave one poll past the tick that stopped the channel.
	var lastSeen time.Duration
	for _, unit := range before {
		if unit.track == "v540" {
			lastSeen = unit.arrivalOffset
		}
	}
	verdict := (lastSeen + fillTimeout + pollStep - 1) / pollStep * pollStep // the first poll at or after it
	filledAt := run.states.filled["v540"]
	var want []int64
	for position := boundary + 1; position <= timing.SegmentAt(grid.Config(), sinkEpoch.Add(verdict)); position++ {
		want = append(want, position)
	}
	if !equalInt64s(filledAt, want) {
		t.Errorf("v540 was filled at %v and a running channel would have filled %v. A fill capped at the "+
			"boundary, or one that took the in-flight position itself, is a draining channel producing "+
			"something other than a running one would (dev-52)", filledAt, want)
	}
	positions := storedPositions(written, "v540")
	if siblings := storedPositions(written, "v1080"); !equalInt64s(positions, append(siblings, filledAt...)) {
		t.Errorf("v540 published %v; its input reached the positions its siblings reached (%v) and the "+
			"fill owns everything above them (%v) — one producer to a position, never both",
			positions, siblings, filledAt)
	}
	for _, position := range positions {
		if position != boundary {
			assertPositionIsWhole(t, written, grid, "v540", position)
		}
	}
}

// discardingWriter is the api.OutputWriter a packager writes through when a test
// asks only what the packager holds open.
type discardingWriter struct{}

func (discardingWriter) WriteInit(api.TrackID, int, []byte) error { return nil }
func (discardingWriter) BeginSegment(api.TrackID, int64) (api.SegmentWriter, error) {
	return discardingSegment{}, nil
}
func (discardingWriter) StartInterval(api.IntervalBoundary) error { return nil }
func (discardingWriter) RemoveSegment(api.TrackID, int64) error   { return nil }
func (discardingWriter) Close() error                             { return nil }
func (discardingWriter) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", nil
}

type discardingSegment struct{}

func (discardingSegment) Append([]byte) error { return nil }
func (discardingSegment) Complete() error     { return nil }

// TestAStopBoundaryBelowZeroIsAPositionNotTheAbsenceOfOne is noBoundary's own
// case. Grid positions are signed, so a stream anchored before 1970 has positions
// below zero, and a stop whose newest open position is -2 owes that position, not
// the sentinel's: with the sentinel at -1 the boundary stayed at -1 and the unit
// of position -1 that followed was placed, opening a position the stopping
// channel was never going to publish.
func TestAStopBoundaryBelowZeroIsAPositionNotTheAbsenceOfOne(t *testing.T) {
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the grid: %v", err)
	}
	media, err := packager.New(packager.Options{
		Writer: discardingWriter{},
		Clock:  timing.NewScriptedClock(sinkEpoch),
		Tracks: []packager.TrackSpec{{
			ID:        "a-main",
			Kind:      paramsets.KindAudio,
			Timescale: timing.AudioTimescale,
			ParamSets: api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}},
		}},
	})
	if err != nil {
		t.Fatalf("packager.New: %v", err)
	}
	sink := &Sink{
		current: &generation{grid: grid, packager: media},
		options: SinkOptions{Tracks: []trackSpec{{id: "a-main"}}},
	}
	// Presented at 3 s before the epoch, which is the middle of position -2.
	unitAt := func(segment int64) timing.GridUnit {
		return timing.GridUnit{
			Unit:    api.MediaUnit{TrackID: "a-main", Payload: []byte{0x01}, RandomAccess: true},
			Grid:    grid,
			Anchor:  timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: timing.Epoch().Add(-3 * time.Second)},
			Segment: segment,
		}
	}

	// Nothing open: the boundary is the sentinel, and every position, the
	// negative ones too, lies above it.
	if !sink.stopAtBoundary() {
		t.Fatal("a stop with nothing open was not finished")
	}
	if got := sink.stop.position; got != noBoundary {
		t.Fatalf("a stop with nothing open has boundary %d, want the sentinel %d", got, noBoundary)
	}
	if !sink.beyondBoundary(unitAt(-1)) {
		t.Error("a unit of position -1 was placed by a stop that had nothing open; it is above the sentinel")
	}

	// Position -2 open: that is the boundary, and the unit of -1 is above it.
	if err := media.Push(unitAt(-2)); err != nil {
		t.Fatalf("Push at -2: %v", err)
	}
	if sink.stopAtBoundary() {
		t.Fatal("a stop with position -2 open was finished")
	}
	if got := sink.stop.position; got != -2 {
		t.Fatalf("a stop with position -2 open has boundary %d, want -2", got)
	}
	if !sink.beyondBoundary(unitAt(-1)) {
		t.Error("a unit of position -1 was placed by a stop whose boundary is -2; it is above it")
	}
}
