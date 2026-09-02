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
	states   *recordingStates
	events   *timeline.InProcess
	segments *store.Memory
	clock    *timing.ScriptedClock
	in       chan api.MediaUnit
	said     chan api.SourceEvent
	drained  chan error
}

// startLadder puts the four-rendition ladder on air and leaves it there.
func startLadder(t *testing.T) *starvedRun {
	t.Helper()
	return startLadderWith(t, func(*SinkOptions) {})
}

// startLadderWith is startLadder with one hand on the declaration, for the tests
// that need a channel whose filler policy is not the zero one.
func startLadderWith(t *testing.T, adjust func(*SinkOptions)) *starvedRun {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	clock := timing.NewScriptedClock(sinkEpoch)
	states := &recordingStates{clk: clock}
	segments := store.NewMemory(store.Options{})

	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = ladderTracks()
	options.Clock = clock
	options.Report = states
	adjust(&options)

	run := &starvedRun{
		states:   states,
		events:   events,
		segments: segments,
		clock:    clock,
		in:       make(chan api.MediaUnit),
		said:     make(chan api.SourceEvent),
		drained:  make(chan error, 1),
	}
	sink := NewSink(options)
	go func() { run.drained <- sink.Drain(t.Context(), run.in, run.said) }()
	return run
}

// say hands the running sink one transport event, the way internal/hub's tap
// does: unbuffered, so the send returns once the sink has taken it. The barrier
// after it is settle's, for the same reason feed's is — a received event is not
// yet an acted-on one.
func (r *starvedRun) say(kind api.SourceEventKind) {
	r.said <- api.SourceEvent{Kind: kind, At: r.clock.Now(), Detail: "test"}
	settle()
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

// feedUnits hands the running sink a stream that was built as api.MediaUnits
// rather than read off the fixture, for the tests whose case the capture cannot
// express — a resolution change, an encoder restart.
func (r *starvedRun) feedUnits(units []api.MediaUnit) {
	for _, unit := range units {
		r.in <- unit
	}
	settle()
}

// starve advances the clock in the deadline poll's own steps, so each tick is
// delivered and consumed rather than coalesced — the scripted ticker holds one
// value and drops the rest, which would make the channel look slower to react
// than it is.
func (r *starvedRun) starve(d time.Duration) { r.starveWithin(d, settleFor) }

// starveWithin is starve with the barrier stated.
func (r *starvedRun) starveWithin(d, barrier time.Duration) {
	for elapsed := time.Duration(0); elapsed < d; elapsed += pollStep {
		if len(r.drained) > 0 {
			// The channel is already gone. Advancing a clock nothing reads is
			// only real time spent, and a test that stopped it deliberately has
			// already had every tick it is going to get.
			return
		}
		r.clock.Advance(pollStep)
		time.Sleep(barrier)
	}
}

// starveUntilTaken is starveWithin for the tests whose ticks do real work.
// Filling a grid position encodes an IDR per video rendition — the overlay
// clock's digits change with the position, so internal/slate's frame cache
// misses once per position — and the scripted ticker holds one value and drops
// the rest, so a barrier shorter than the work makes the channel look slower to
// react than it is. Nothing about the *assertions* depends on it: every instant
// those read is off the scripted clock.
//
// Its barrier is a *cap on a wait* and not a sleep, and the reason is a real
// failure. Under `-race` the per-position encodes take an order of magnitude
// longer than any duration chosen against an untraced build, so a tick was
// dropped, one grid position was never filled, and TestASlateChannelStaysFresh
// measured a 3 s gap where a live channel measures 2 s — the assertion failing
// for the harness's reason rather than the product's (#20). Waiting on
// ScriptedClock.PendingTicks is that same intent expressed against an observed
// fact: advance again once the tick has been taken, however long that took. The
// cap stays so that a sink which has stopped reading fails an assertion rather
// than hanging the package.
//
// It is deliberately not what starve does. starve's callers include the
// live-preferred rule, whose assertion is about which producer reached a
// position first and is therefore sensitive to the interleaving of a fed unit
// and a tick; changing its barrier changes what it measures. Only the cadence
// tests take this path.
func (r *starvedRun) starveUntilTaken(d, cap time.Duration) {
	for elapsed := time.Duration(0); elapsed < d; elapsed += pollStep {
		if len(r.drained) > 0 {
			return
		}
		r.clock.Advance(pollStep)
		for deadline := time.Now().Add(cap); r.clock.PendingTicks() > 0 && time.Now().Before(deadline); {
			time.Sleep(time.Millisecond)
		}
		settle()
	}
}

// stop closes both of the source's channels, which is a channel being stopped
// the ordinary way — internal/ingest owns both and closes both when it stops —
// and returns what Drain returned.
func (r *starvedRun) stop() error {
	close(r.said)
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
func settle() { time.Sleep(settleFor) }

const settleFor = 20 * time.Millisecond

// lastArrival is when the capture stops. The fixture is six seconds of media.
const lastArrival = 6 * time.Second

// TestAChannelWhoseWholeLadderStopsIsDegraded is success criterion #4 for the case
// it actually describes: every input dies at once.
//
// Nothing relative can see this. The leading edge stops with the tracks, so no
// track falls behind, and before the absolute clause the channel read LIVE with
// only segment_freshness_seconds moving beside it — for eighteen seconds in the
// run that found it. What moves it now is the packager's own deadline verdict, so
// the state now changes on the sink's existing injected-clock cadence, before
// the conservative packager deadline records a missing media span.
func TestAChannelWhoseWholeLadderStopsIsDegraded(t *testing.T) {
	run := startLadder(t)
	run.feed(ladderFixture(readFixture(t)))

	// The operational silence threshold anticipates the next d/2 poll so that
	// the resulting verdict is guaranteed by d after the last accepted unit.
	// Advance farther so the packager's independent media deadline also gets to
	// record its missing span; the exact SLI transition is asserted below.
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
	// injected ticker runs every d/2; the threshold is d minus that cadence, and
	// this fixture's final arrival lands exactly on a tick.
	deadline := sinkEpoch.Add(lastArrival + sinkSegment)
	earliest := sinkEpoch.Add(lastArrival + sinkSegment - pollStep)
	if degradedAt.Before(earliest) || degradedAt.After(deadline) {
		t.Errorf("channel_state moved at %s, want within [%s, %s] — no later than one segment after the last media",
			degradedAt.Sub(sinkEpoch), earliest.Sub(sinkEpoch), deadline.Sub(sinkEpoch))
	}

	// Segment completion remains conservative. Presence should lead the later
	// media deadline, not pull SegmentsMissing forward to satisfy an SLI.
	if !run.states.firstMissed.After(degradedAt) {
		t.Errorf("the media deadline fired at %s, want after the SLI moved at %s",
			run.states.firstMissed.Sub(sinkEpoch), degradedAt.Sub(sinkEpoch))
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
