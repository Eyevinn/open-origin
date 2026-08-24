package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A channel whose inputs *all* die is the case the leading-edge comparison cannot
// see, and success criterion #4 is about exactly it: kill a live channel's input
// and both segment_freshness_seconds and channel_state move within one segment
// duration. One rendition dying moves both (10-manual-verification-phase-3.md);
// the whole ladder dying used to move only the first.
//
// These run the sink live rather than draining a fixture to completion, because
// starvation is the one content condition that is a statement about time passing:
// nothing arrives to trigger it, so the test has to keep the channel open and move
// its clock. That is also the property that makes it safe — the clock is the
// injected one, so a stalled test and a stalled channel do not read alike.

// starvedRun is a Sink over the ABR ladder that is still running: the test feeds
// its input by hand, moves its clock by hand, and reads what was reported once
// Drain has returned.
type starvedRun struct {
	states  *recordingStates
	events  *timeline.InProcess
	clock   *timing.ScriptedClock
	in      chan api.MediaUnit
	drained chan error
}

// startLadder puts the four-rendition ladder on air and leaves it there.
func startLadder(t *testing.T) *starvedRun {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	clock := timing.NewScriptedClock(sinkEpoch)
	states := &recordingStates{clk: clock}

	options := sinkOptions(store.NewMemory(store.Options{}), events, sinkEpoch)
	options.Tracks = ladderTracks()
	options.Clock = clock
	options.Report = states

	run := &starvedRun{
		states:  states,
		events:  events,
		clock:   clock,
		in:      make(chan api.MediaUnit),
		drained: make(chan error, 1),
	}
	sink := NewSink(options)
	go func() { run.drained <- sink.Drain(t.Context(), run.in) }()
	return run
}

// feed hands the fixture to the running sink. The clock does not move: the units
// carry their own arrival stamps, and the grid is built from those.
func (r *starvedRun) feed(units []fixtureUnit) {
	for _, unit := range units {
		r.in <- unit.mediaUnit(sinkEpoch)
	}
	// The last send returns when the sink received the unit, not when it placed
	// it. settle is the same barrier startdeadline_test.go's waitForVerdict uses
	// between an advance and the verdict it expects from it.
	settle()
}

// starve advances the clock in the deadline poll's own steps, so each tick is
// delivered and consumed rather than coalesced — the scripted ticker holds one
// value and drops the rest, which would make the channel look slower to react
// than it is.
func (r *starvedRun) starve(d time.Duration) {
	for elapsed := time.Duration(0); elapsed < d; elapsed += pollStep {
		if len(r.drained) > 0 {
			// The channel is already gone. Advancing a clock nothing reads is
			// only real time spent, and a test that stopped it deliberately has
			// already had every tick it is going to get.
			return
		}
		r.clock.Advance(pollStep)
		settle()
	}
}

// stop closes the input, which is a channel being stopped the ordinary way, and
// returns what Drain returned.
func (r *starvedRun) stop() error {
	close(r.in)
	return <-r.drained
}

// sinkSegment is the d every sinkOptions carries, and pollStep is the deadline
// cadence the sink derives from it — half a segment.
const (
	sinkSegment = 2 * time.Second
	pollStep    = sinkSegment / 2
)

// settle lets the sink's goroutine run. It is real time and not scripted time, so
// it is only ever a barrier: every instant these tests assert on is read off the
// scripted clock.
func settle() { time.Sleep(20 * time.Millisecond) }

// lastArrival is when the capture stops. The fixture is six seconds of media, and
// the deadline for the position that was open when it stopped is one segment past
// the boundary that would have closed it, plus the backstop's grace.
const lastArrival = 6 * time.Second

// TestAChannelWhoseWholeLadderStopsIsDegraded is success criterion #4 for the case
// it actually describes: every input dies at once.
//
// Nothing relative can see this. The leading edge stops with the tracks, so no
// track falls behind, and before the absolute clause the channel read LIVE with
// only segment_freshness_seconds moving beside it — for eighteen seconds in the
// run that found it. What moves it now is the packager's own deadline verdict, so
// the state changes on the same tick the first missing span is recorded rather
// than on a cadence of its own.
func TestAChannelWhoseWholeLadderStopsIsDegraded(t *testing.T) {
	run := startLadder(t)
	run.feed(ladderFixture(readFixture(t)))

	// Two segments past the last deadline, so a rule that fired late still has
	// room to fire. Which tick it happened on is asserted below, off the clock.
	run.starve(4 * lastArrival)

	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	degradedAt, degraded := run.states.enteredAt(monitor.ChannelDegraded)
	if !degraded {
		t.Fatalf("a channel whose whole ladder stopped never reported DEGRADED; states: %v",
			run.states.states)
	}
	if run.states.states[0] != monitor.ChannelLive {
		t.Errorf("the channel opened in %s, want %s — the ladder was healthy for six seconds "+
			"before it stopped", run.states.states[0], monitor.ChannelLive)
	}

	// The criterion is a latency, so it is measured rather than assumed. The
	// backstop calls a position overdue one segment after the boundary that would
	// have closed it, plus its grace of another — so the whole ladder falling
	// silent is visible within two segment durations of the last media, which is
	// the same latency the one-rendition case was measured at.
	deadline := sinkEpoch.Add(lastArrival + 2*sinkSegment)
	if degradedAt.After(deadline) {
		t.Errorf("channel_state moved at %s, want no later than %s — %s after the last media, "+
			"which is the deadline the packager's backstop already applies",
			degradedAt.Sub(sinkEpoch), deadline.Sub(sinkEpoch), 2*sinkSegment)
	}

	// And it moved on the backstop's verdict rather than beside it. One fact,
	// one instant: channel_state and the SegmentsMissing rows cannot come to
	// different conclusions about when the input died.
	if !degradedAt.Equal(run.states.firstMissed) {
		t.Errorf("channel_state moved at %s and the first deadline fired at %s; they are one "+
			"verdict and must be reported on one tick",
			degradedAt.Sub(sinkEpoch), run.states.firstMissed.Sub(sinkEpoch))
	}

	// The log says it too, and that is not a duplicate assertion: the metric is
	// the tracker's to write and the row is the writer's, and on a starved channel
	// there is no unit left to carry the second one. A dashboard that knew the
	// channel had gone dark while the archive did not would leave a view service
	// replaying the log unable to say when the input died.
	if !loggedState(t, run.events, monitor.ChannelDegraded) {
		t.Errorf("the timeline records no %s row for a channel that produced nothing; "+
			"the metric moved and the log did not", monitor.ChannelDegraded)
	}

	// Every rendition is flagged, which is what keeps this one rule rather than
	// two: a channel is degraded when a track is missing, and on a starved channel
	// they all are.
	for _, track := range []api.TrackID{"v1080", "v720", "v540", "a-main"} {
		if !run.states.sawMissing(track, true) {
			t.Errorf("track %s was not flagged missing on a channel that produced nothing at all; "+
				"flags: %v", track, run.states.missing)
		}
	}
}

// TestAStarvedChannelIsLiveAgainWhenItsInputsComeBack. A state that latches is a
// state an operator stops trusting, and the relative clause has reversed on
// recovery since it was written (TestARenditionLostMidStreamDegradesAndRecovers).
// The absolute one has to reverse through the same event — a unit arriving — and
// not through a rule of its own.
//
// The outage is expressed by shifting the capture forward in both presentation and
// arrival, which is the input coming back with the mux still counting. The two
// halves are one continuous timeline with a hole in it, so nothing here is a
// re-anchor or a reconfiguration: the same Configuration resumes on later grid
// positions.
func TestAStarvedChannelIsLiveAgainWhenItsInputsComeBack(t *testing.T) {
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	run := startLadder(t)
	run.feed(units)
	run.starve(outage)

	degradedAt, degraded := run.states.enteredAt(monitor.ChannelDegraded)
	if !degraded {
		t.Fatalf("the ladder stopped for %s and the channel never reported DEGRADED; states: %v",
			outage, run.states.states)
	}

	run.feed(afterOutage(units, outage))
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if !run.states.recoveredTo(monitor.ChannelLive) {
		t.Fatalf("the channel never returned to LIVE after every input came back; states: %v",
			run.states.states)
	}
	liveAgain, _ := run.states.enteredAtAfter(monitor.ChannelLive, degradedAt)
	if !liveAgain.After(degradedAt) {
		t.Errorf("LIVE was reported at %s, which is not after the %s it went DEGRADED at",
			liveAgain.Sub(sinkEpoch), degradedAt.Sub(sinkEpoch))
	}

	// Cleared per track as well as for the channel, because the gauge an operator
	// looks at next is track_missing: a channel back to LIVE with a rendition still
	// flagged would be two answers to one question.
	for _, track := range []api.TrackID{"v1080", "v720", "v540", "a-main"} {
		if !run.states.sawMissing(track, false) {
			t.Errorf("track %s was never cleared after its input came back; flags: %v",
				track, run.states.missing)
		}
	}
}

// afterOutage shifts a fixture forward by an outage, in presentation and in
// arrival alike, so a capture that is continuous by construction can express a
// channel that went silent and came back on the same timeline.
//
// Both, and by the same amount, is what makes it an outage rather than a restart:
// the anchor maps presentation onto the wall clock, so a run that moved only one of
// the two would be an anchor break, which is reanchor_test.go's subject and not
// this one's.
//
// The shift is counted in the 90 kHz the capture's timestamps are in — every unit
// on this edge carries a transport timestamp, whatever media timescale the track
// is later packaged in (StageOptions.SourceTimescale). Converting it into the
// declared timescale instead moves audio and video by different amounts, which is
// an outage that ends at two different instants.
func afterOutage(units []fixtureUnit, by time.Duration) []fixtureUnit {
	shift := timing.TicksIn(by, timing.MPEG2TSTimescale)

	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		unit.pts += shift
		unit.dts += shift
		unit.arrivalOffset += by
		out = append(out, unit)
	}
	return out
}

// loggedState reports whether the channel's own rows record it entering a state.
func loggedState(t *testing.T, events *timeline.InProcess, want api.ChannelState) bool {
	t.Helper()

	for _, event := range channelEvents(t, events) {
		if change, ok := event.(api.StateChange); ok && change.State == want {
			return true
		}
	}
	return false
}
