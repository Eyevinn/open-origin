package channel

import (
	"cmp"
	"context"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A channel whose inputs *all* die is the case the leading-edge comparison cannot
// see, and success criterion #4 is about exactly it: kill a live channel's input
// and both segment_freshness_seconds and channel_state move within one segment
// duration of the last media the channel accepted (#1081): not of the last
// arrival, which a paced stage's held media can trail by its lead. One rendition
// dying moves both (10-manual-verification-phase-3.md);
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

	// sink is the running sink itself, held for one reason: Sink.Units counts
	// the placed units it has consumed, which is the only observable that says
	// a fed unit has been *acted on* rather than merely accepted by the
	// anchoring stage in front of it. See feed.
	sink *Sink

	// cancel stops the run the way internal/hub's drain deadline stops a channel
	// that did not reach its boundary in time. Nothing here calls it to end an
	// ordinary run — stop closes the source's channels, which is a source ending
	// — so it is only ever NFR-13's deliberate half (stop_test.go).
	cancel context.CancelFunc

	// t is the test the run belongs to, so a barrier that runs out of patience
	// fails an assertion by name instead of leaving the run to fail an
	// unrelated one later.
	t *testing.T

	// step is the advance starve makes per poll: pollStep, or the cadence of
	// a sink whose d is not sinkSegment's. A step across several of the sink's
	// ticks leaves the last of them to SettleTicks' redelivery, whose handling
	// nothing waits for, so a verdict it reaches lands either side of the next
	// advance (#2278).
	step time.Duration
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
	return startLadderPhased(t, 0, adjust)
}

// startLadderPhased is startLadderWith with the clock, and so every poll,
// started phase after the grid's epoch: a node's ticker starts when Drain does,
// not on a boundary.
func startLadderPhased(t *testing.T, phase time.Duration, adjust func(*SinkOptions)) *starvedRun {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	clock := timing.NewScriptedClock(sinkEpoch.Add(phase))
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
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	sink := NewSink(options)
	run.sink, run.t, run.cancel = sink, t, cancel
	go func() { run.drained <- sink.Drain(ctx, run.in, run.said) }()
	return run
}

// say hands the running sink one transport event, the way internal/hub's tap
// does: unbuffered, so the send returns once the sink has taken it.
//
// Taking it is all this waits for, and that is enough for every caller: what
// follows a say is either a stop, which joins Drain and so joins the event's
// own handling, or an advance, whose own barrier cannot be reached until the
// sink is back in its select.
func (r *starvedRun) say(kind api.SourceEventKind) {
	r.said <- api.SourceEvent{Kind: kind, At: r.clock.Now(), Detail: "test"}
}

// feed hands the fixture to the running sink. The clock does not move: the units
// carry their own arrival stamps, and the grid is built from those.
func (r *starvedRun) feed(units []fixtureUnit) {
	r.feedPlaced(len(units), func() {
		for _, unit := range units {
			r.in <- unit.mediaUnit(sinkEpoch)
		}
	})
}

// feedUnits hands the running sink a stream that was built as api.MediaUnits
// rather than read off the fixture, for the tests whose case the capture cannot
// express — a resolution change, an encoder restart.
func (r *starvedRun) feedUnits(units []api.MediaUnit) {
	r.feedPlaced(len(units), func() {
		for _, unit := range units {
			r.in <- unit
		}
	})
}

// feedPlaced sends a run of units and waits for the sink to have consumed all of
// them.
//
// The wait is the point. A send on r.in returns when the *anchoring stage* took
// the unit, not when the sink placed it — a whole stage and a channel hop
// earlier — so a test that advanced its clock straight afterwards would be
// asking the sink about media it had not seen yet. That is not a theoretical
// window: it is what made the live-preferred rule look broken on a contended
// runner, where the fill reached a grid position while the media for it was
// still in flight between the two goroutines (#20).
//
// Sink.Units is the observed fact that replaces the guess: it counts placed
// units on the sink's own goroutine and is read atomically, so this is the same
// shape as every other barrier here — wait for the thing the caller depends on,
// however long it takes, and fail by name if it never happens.
func (r *starvedRun) feedPlaced(count int, send func()) {
	r.t.Helper()

	before := r.sink.Units()
	send()
	for deadline := time.Now().Add(testsupport.WaitCap(r.t)); r.sink.Units() < before+int64(count); {
		if len(r.drained) > 0 {
			// Drain has returned, so nothing is left to place these. The caller
			// judges that; a barrier that kept waiting would only turn it into
			// a timeout.
			return
		}
		if !time.Now().Before(deadline) {
			r.t.Fatalf("the sink placed %d of %d fed units before the test's deadline",
				r.sink.Units()-before, count)
		}
		time.Sleep(time.Millisecond)
	}
}

// starve advances the clock in the deadline poll's own steps, waiting at each
// one for the sink to have *finished* the tick.
//
// One step at a time because the scripted ticker holds one value and drops the
// rest, so an advance that crossed several polls would make the channel look
// slower to react than it is. Waiting for the tick to be processed rather than
// merely received is the other half of the same care, and it is the fix for
// #20 — see timing.ScriptedClock.SettleTicks for what the two differ by and for
// the two ways a runner that descheduled the sink mid-poll made the harness lie
// about the product.
//
// Nothing about the assertions depends on how long the wait takes: every
// instant they read is off the scripted clock. awaitPoll's cap is there so that a
// sink which has stopped reading fails an assertion rather than hanging the
// package.
func (r *starvedRun) starve(d time.Duration) {
	r.t.Helper()

	step := cmp.Or(r.step, pollStep)
	for elapsed := time.Duration(0); elapsed < d; elapsed += step {
		if len(r.drained) > 0 {
			// The channel is already gone. Advancing a clock nothing reads is
			// only real time spent, and a test that stopped it deliberately has
			// already had every tick it is going to get.
			return
		}
		r.clock.Advance(step)
		if !awaitPoll(r.t, r.clock, r.drained) {
			r.t.Fatalf("the sink did not finish the poll at %s before the test's deadline",
				r.clock.Now().Sub(sinkEpoch))
		}
	}
}

// awaitPoll waits for a sink to have finished the poll the last advance
// delivered to it, and reports whether it got there before t's deadline, less a
// tenth (testsupport.WaitCap, #1433).
//
// It is two waits and the first is the one no tick barrier can express: a clock
// whose consumer has not asked for its cadence yet has no pending tick to wait
// for, so a run that began stepping before Drain reached its loop would advance
// the whole scripted span before the first tick was ever scheduled. The second
// is timing.ScriptedClock.SettleTicks, which is where the difference between a
// tick received and a tick processed is written down (#20).
//
// done is the run's Drain channel. A channel that has already stopped has no
// cadence left to wait for and has had every tick it is going to get, so this
// answers yes for one rather than turning a deliberate stop into a timeout.
func awaitPoll(t testing.TB, clock *timing.ScriptedClock, done <-chan error) bool {
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for clock.Tickers() == 0 {
		if len(done) > 0 {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return clock.SettleTicks(time.Until(deadline)) || len(done) > 0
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

// The harness's waits for one poll to be processed and for one fed run to be
// placed are capped by testsupport.WaitCap, the test's own deadline less a tenth
// (#1433), not by a constant. They are caps on waits for observed facts and not
// sleeps, so a fast run spends almost none of them and a run under `-race`
// spends what it needs; they exist so that a sink which has stopped reading
// fails an assertion rather than hanging the package.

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
	t.Parallel()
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
	t.Parallel()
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

// TestAHealthyLadderIsNeverCalledDegradedOrMissing pins what #122 measured: a
// four-track ladder fed its own capture, with every track delivering and no stop
// requested, must publish one state and no missing track.
//
// It flapped instead -- LIVE/DEGRADED six times over and 55 TrackMissing
// reports, twelve to sixteen per healthy track, while nothing was ever filled --
// and every transition came from checkStarvation. The cause was the fixture, not
// the detector: starvationThreshold is d - d/2, which is exactly pollStep, and
// feedPaced advanced the clock across a poll before handing over the units whose
// arrival stamps fall in the window it had just crossed. So every poll saw a gap
// of exactly the threshold, and checkStarvation's comparison is not strict.
//
// A real encoder delivers video every 40 ms and audio about every 21 ms against
// a 1 s threshold, so a poll can only see that gap if the input genuinely went
// quiet for a second. The flap was reachable on this fixture and nowhere else,
// which is why nothing outside it ever saw it.
func TestAHealthyLadderIsNeverCalledDegradedOrMissing(t *testing.T) {
	t.Parallel()
	run := startLadder(t)
	run.feedPaced(ladderFixture(readFixture(t)))
	if err := run.stop(); err != nil {
		t.Fatalf("a healthy ladder's run ended with %v", err)
	}

	for _, state := range run.states.states {
		if state == monitor.ChannelDegraded {
			t.Errorf("a ladder whose four tracks all delivered was called %s. The whole sequence was %v, "+
				"and nothing was filled (%v): a healthy channel does not change state at all",
				monitor.ChannelDegraded, run.states.states, run.states.filled)
			break
		}
	}
	for _, flag := range run.states.missing {
		if flag.missing {
			t.Errorf("%s was reported missing on a ladder that never stopped delivering; the %d reports were %v",
				flag.track, len(run.states.missing), run.states.missing)
			break
		}
	}
}
