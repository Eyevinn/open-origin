package loss

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The machine these tests drive arrived here as a move out of internal/channel,
// and internal/channel/loss_test.go is still where its behaviour is asserted
// end to end: those 18 tests run the real presence tracker beside it, which is
// the seam that can quietly rot, and they came through the move with nothing
// edited but four policy literals and an import. That file is the regression
// suite; this one is what a leaf package owes a second caller.
//
// So these tests assert the two things internal/channel's cannot. First, the
// predicates directly — presence gates Down's clock-driven clause, so a channel
// test can never show what Down does with starved=true and a gap that has not
// yet reached the timeout. Second, that the subject really is a type parameter:
// every case here runs over a string, the shape internal/ingest's arbiter
// instantiates it with (input names), so a rule that had quietly become about
// api.TrackID would not compile.
//
// No clock is injected because there is nothing to inject: the machine reads no
// clock at all, every instant arrives as an argument, and these tests are
// arithmetic on named instants (the property the move had to keep).

var epoch = time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)

const (
	timeout    = 2 * time.Second
	hysteresis = 5 * time.Second
	silence    = 1500 * time.Millisecond
)

// policy is the shape internal/channel's schema defaults to, in this package's
// vocabulary: a loss timeout of two segments and a window well past it.
func policy() Policy {
	return Policy{LossTimeout: timeout, Hysteresis: hysteresis, Silence: silence}
}

// open builds a detector over two named inputs — the arbiter's shape — and
// gives each one a unit at the epoch, because a subject that has never produced
// has no silence to measure.
func open(t *testing.T, p Policy) *Detector[string] {
	t.Helper()
	d := New(p, []string{"main", "backup"}, epoch)
	d.Saw("main", epoch)
	d.Saw("backup", epoch)
	return d
}

// at is an instant this many nanoseconds into the run, spelled the way the
// cases read.
func at(d time.Duration) time.Time { return epoch.Add(d) }

func TestTheEdgeIsTheLaterOfTheClockAndTheLatestArrival(t *testing.T) {
	d := open(t, policy())

	d.Advance(at(time.Second))
	if got := d.Edge(); !got.Equal(at(time.Second)) {
		t.Fatalf("edge = %v after a clock advance, want %v", got, at(time.Second))
	}

	// A unit stamped ahead of the clock moves the edge; one stamped behind it
	// does not, and neither may shorten a gap already measured.
	d.Saw("main", at(3*time.Second))
	if got := d.Edge(); !got.Equal(at(3 * time.Second)) {
		t.Fatalf("edge = %v after an arrival ahead of the clock, want %v", got, at(3*time.Second))
	}
	d.Advance(at(2 * time.Second))
	d.Saw("main", at(time.Second))
	if got := d.Edge(); !got.Equal(at(3 * time.Second)) {
		t.Fatalf("edge = %v after a stale advance and a stale arrival, want the high-water %v",
			got, at(3*time.Second))
	}
}

// TestTheGapIsMeasuredWithNoClockReadingAtAll is the relative clause, and it is
// the property the move had to keep: one subject's neighbours carrying the run
// forward is what measures the silent one, with the injected clock never
// advanced past the epoch.
func TestTheGapIsMeasuredWithNoClockReadingAtAll(t *testing.T) {
	d := open(t, policy())

	// "backup" keeps arriving; "main" says nothing. Only the arrival stamps
	// move the edge.
	for elapsed := 100 * time.Millisecond; elapsed <= timeout; elapsed += 100 * time.Millisecond {
		d.Saw("backup", at(elapsed))
	}

	if !d.Down("main", true) {
		t.Fatal("main is not down after a gap of the whole loss timeout measured off its neighbour")
	}
	if d.Down("backup", true) {
		t.Fatal("backup is down while it is the thing carrying the edge forward")
	}
}

// TestTheTimeoutIsNotReachedEarly is the half a channel test cannot show:
// presence gates the clause, so a channel can only ever see Down called with a
// verdict that already agrees. Here the gap is one nanosecond short.
func TestTheTimeoutIsNotReachedEarly(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout - time.Nanosecond))

	if d.Down("main", true) {
		t.Fatalf("down one nanosecond before the %s timeout", timeout)
	}
	d.Advance(at(timeout))
	if !d.Down("main", true) {
		t.Fatalf("not down at the %s timeout exactly", timeout)
	}
}

// TestAShiftedStampIsThatMuchLater is dev-2520's half in this package: a caller
// whose arrival stamps were taken on a clock held back, since let go, moves
// them forward, and the timeout is then measured from where they moved.
func TestAShiftedStampIsThatMuchLater(t *testing.T) {
	d := open(t, policy())
	d.Shift(time.Second)
	d.Advance(at(timeout))
	if d.Down("main", true) {
		t.Fatalf("down at %s on a stamp shifted 1s past the epoch", timeout)
	}
	d.Advance(at(timeout + time.Second))
	if !d.Down("main", true) {
		t.Fatalf("not down at %s, the timeout after the shifted stamp", timeout+time.Second)
	}
}

// TestAHealthyVerdictFromTheCallerSwitchesTheClauseOff is the entry condition:
// the machine never concludes a subject is in trouble its caller has not
// already said so about, however long the gap.
func TestAHealthyVerdictFromTheCallerSwitchesTheClauseOff(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(time.Hour))

	if d.Down("main", false) {
		t.Fatal("down on an hour-old gap the caller calls healthy")
	}
}

func TestANonPositiveLossTimeoutLeavesOnlyTheTransport(t *testing.T) {
	p := policy()
	p.LossTimeout = 0
	d := open(t, p)
	d.Advance(at(time.Hour))

	if d.Down("main", true) {
		t.Fatal("down on the clock with the timeout switched off")
	}
	d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(time.Hour)})
	if !d.Down("main", true) {
		t.Fatal("SourceLost did not carry the verdict on its own")
	}
}

// TestSourceLostSatisfiesTheTimeoutOutrightAndAUnitClearsIt is the latch, both
// faces: a closed socket is a fact and needs no elapsed time, and of two
// contradicting facts the later one wins.
func TestSourceLostSatisfiesTheTimeoutOutrightAndAUnitClearsIt(t *testing.T) {
	d := open(t, policy())

	d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(10 * time.Millisecond)})
	if len(d.lost) == 0 {
		t.Fatal("the latch is clear after SourceLost")
	}
	for _, subject := range []string{"main", "backup"} {
		if !d.Down(subject, false) {
			t.Fatalf("%s is not down on SourceLost, ten milliseconds into a %s timeout", subject, timeout)
		}
	}

	d.Saw("main", at(20*time.Millisecond))
	if len(d.lost) != 0 {
		t.Fatal("a real unit did not clear the latch")
	}
}

// TestASourceLostNamingItsSubjectsLatchesOnlyThem is dev-349: a caller whose
// subjects arrive over several sources names the ones a SourceLost speaks for,
// and the latch, the broken runs and the clearing unit stay inside them. The
// neighbour is not down, keeps its run of real media, and cannot clear a latch
// it was never under.
func TestASourceLostNamingItsSubjectsLatchesOnlyThem(t *testing.T) {
	d := open(t, policy())
	d.Saw("main", at(10*time.Millisecond))
	d.Saw("backup", at(10*time.Millisecond))

	d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(20 * time.Millisecond)}, "backup")
	if !d.Down("backup", false) {
		t.Fatal("the named subject is not down on its SourceLost")
	}
	if d.Down("main", false) {
		t.Fatal("a SourceLost naming backup put main down")
	}
	if !d.Flowing("main") || d.Flowing("backup") {
		t.Fatalf("flowing main=%t backup=%t, want the named subject's run broken and only it",
			d.Flowing("main"), d.Flowing("backup"))
	}

	d.Saw("main", at(30*time.Millisecond))
	if !d.Down("backup", false) {
		t.Fatal("a unit on main cleared the latch its neighbour's source set")
	}
	d.Saw("backup", at(40*time.Millisecond))
	if d.Down("backup", false) {
		t.Fatal("a unit on the lost subject did not clear its own latch")
	}
}

// TestAUnitClearsOnlyTheLatchesOfItsOwnLoss is SM2.A5's "and no other"
// (dev-2666): two losses latch one subject each, and a unit on the first clears
// the first loss's latch and leaves the second's.
func TestAUnitClearsOnlyTheLatchesOfItsOwnLoss(t *testing.T) {
	d := open(t, policy())
	d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(10 * time.Millisecond)}, "main")
	d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(20 * time.Millisecond)}, "backup")

	d.Saw("main", at(30*time.Millisecond))
	if d.Down("main", false) {
		t.Fatal("a unit on main did not clear its own loss's latch")
	}
	if !d.Down("backup", false) {
		t.Fatal("a unit on main cleared the latch another loss set on backup")
	}
}

// TestATransportComingBackIsNotMediaComingBack: Connected and Reconnected clear
// the latch and conclude nothing, because the encoder behind the socket may
// still be dead.
func TestATransportComingBackIsNotMediaComingBack(t *testing.T) {
	for _, kind := range []api.SourceEventKind{api.SourceConnected, api.SourceReconnected} {
		t.Run(string(kind), func(t *testing.T) {
			d := open(t, policy())
			d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(time.Second)})
			d.Decide("main", d.Down("main", true))
			if !d.Verdict("main") {
				t.Fatal("main is not down after SourceLost")
			}

			d.Observe(api.SourceEvent{Kind: kind, At: at(2 * time.Second)})
			if d.Down("main", false) {
				t.Fatalf("%s left the latch set", kind)
			}
			d.Advance(at(2*time.Second + hysteresis))
			d.Decide("main", d.Down("main", false))
			if !d.Verdict("main") {
				t.Fatalf("%s ended the loss with no media behind it", kind)
			}
		})
	}
}

// TestAHeartbeatIsTimePassingAndNotMediaArriving: the edge moves, lastReal does
// not, so heartbeats are what keep a wedged encoder's gap measurable.
func TestAHeartbeatIsTimePassingAndNotMediaArriving(t *testing.T) {
	d := open(t, policy())

	for elapsed := 500 * time.Millisecond; elapsed <= timeout; elapsed += 500 * time.Millisecond {
		d.Observe(api.SourceEvent{Kind: api.SourceHeartbeat, At: at(elapsed)})
	}

	if !d.Edge().Equal(at(timeout)) {
		t.Fatalf("edge = %v after heartbeats to %v", d.Edge(), at(timeout))
	}
	if len(d.lost) != 0 {
		t.Fatal("a heartbeat set the transport latch")
	}
	if !d.Down("main", true) {
		t.Fatal("heartbeats alone did not make the gap measurable to the timeout")
	}
}

// TestRecoveryIsNotDeclaredOnASingleUnit and its sibling are the whole of the
// hysteresis: one stray packet starts a run, the window ends it.
func TestRecoveryIsNotDeclaredOnASingleUnit(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))
	if !d.Verdict("main") {
		t.Fatal("main is not down at the timeout")
	}

	// The window has to elapse from the transition before another one is
	// allowed at all, so give it that first — this case is about the run, not
	// about the spacing.
	d.Advance(at(timeout + hysteresis))
	d.Saw("main", at(timeout+hysteresis))
	d.Decide("main", d.Down("main", false))
	if !d.Verdict("main") {
		t.Fatal("one unit ended the loss")
	}
	if !d.Flowing("main") {
		t.Fatal("one unit did not start a run")
	}
}

func TestRecoverySustainedPastTheWindowEndsTheLoss(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))

	// A unit every half-silence so the run is never broken by Quiet, from past
	// the spacing window to past the run window.
	start := timeout + hysteresis
	for elapsed := start; elapsed <= start+hysteresis+silence/2; elapsed += silence / 2 {
		d.Saw("main", at(elapsed))
		d.Decide("main", d.Down("main", false))
	}

	if d.Verdict("main") {
		t.Fatalf("still down after %s of sustained media past a %s window", hysteresis, hysteresis)
	}
}

// TestAUnitStampedBeforeTheBreakDoesNotStartTheRecovery is dev-72: a demux resuming
// after an outage first completes the frame it was holding, stamped with that
// frame's pre-cut arrival, and a run seeded from that stamp would be credited
// with the whole outage.
func TestAUnitStampedBeforeTheBreakDoesNotStartTheRecovery(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))
	if d.Flowing("main") {
		t.Fatal("a run is in progress at the transition into the loss")
	}

	// The held frame: it arrived before the cut, and the cut is the fence.
	d.Saw("main", at(500*time.Millisecond))
	if d.Flowing("main") {
		t.Fatal("a unit stamped before the break started a run")
	}

	// The first genuinely new unit does.
	d.Saw("main", at(timeout+time.Millisecond))
	if !d.Flowing("main") {
		t.Fatal("a unit stamped after the break did not start a run")
	}
}

// TestSilenceBreaksARunBeforeTheTimeoutWould is dev-71: the window is longer than
// the timeout, so a return that dies again has to be discarded on the silence
// the caller's own liveness tracker would have called, not on a gap that has
// itself reached the timeout.
func TestSilenceBreaksARunBeforeTheTimeoutWould(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))

	start := timeout + hysteresis
	d.Saw("main", at(start))
	if !d.Flowing("main") {
		t.Fatal("the return did not start a run")
	}

	// The caller's own tick, on the unit that just arrived. It is here because
	// the silence clause now reads delivery as well as stamps (dev-197, see
	// Detector.delivered), and delivery expires on a decision: without a tick
	// between the return and the silence below, this fixture would be asserting
	// the one case that fix defers by a tick rather than the dev-71 case it is
	// about. Every caller polls between the two — internal/channel twice a
	// segment, the arbiter on every unit — so this is the shape being measured
	// and not a concession to the machine.
	d.Decide("main", d.Down("main", true))
	if !d.Flowing("main") {
		t.Fatal("a tick on the returning unit discarded its own run")
	}

	// Silence, which is shorter than the timeout. Nothing else changes.
	d.Advance(at(start + silence))
	d.Decide("main", d.Down("main", true))
	if d.Flowing("main") {
		t.Fatalf("a run survived %s of silence with the timeout at %s", silence, timeout)
	}
	if !d.Verdict("main") {
		t.Fatal("the subject came back on a run that was discarded")
	}
}

func TestANonPositiveSilenceLeavesARunToBreakOnTheTimeout(t *testing.T) {
	p := policy()
	p.Silence = 0
	d := open(t, p)

	d.Saw("main", at(time.Second))
	d.Advance(at(time.Second + timeout - time.Nanosecond))
	d.Decide("main", d.Down("main", false))
	if !d.Flowing("main") {
		t.Fatal("a run broke on a silence that is switched off")
	}
	if d.Quiet("main") {
		t.Fatal("Quiet is true with the threshold switched off")
	}
}

// TestAtMostOneTransitionPerWindow is the spacing half of the one knob, and it
// is a property of the machine rather than a hope about the input: a subject
// toggling faster than the window transitions once.
func TestAtMostOneTransitionPerWindow(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))
	if !d.Verdict("main") {
		t.Fatal("main is not down at the timeout")
	}

	// A full window of media, offered one window short of the spacing.
	for elapsed := timeout; elapsed < timeout+hysteresis; elapsed += silence / 2 {
		d.Saw("main", at(elapsed))
		d.Decide("main", d.Down("main", false))
		if !d.Verdict("main") {
			t.Fatalf("came back at %v, inside the %s spacing from the transition at %v",
				at(elapsed), hysteresis, at(timeout))
		}
	}
	if d.Settled("main") {
		t.Fatal("settled inside the spacing window")
	}
}

func TestANonPositiveHysteresisRemovesTheDebounceEntirely(t *testing.T) {
	p := policy()
	p.Hysteresis = 0
	d := open(t, p)

	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))
	if !d.Verdict("main") {
		t.Fatal("main is not down at the timeout")
	}
	d.Saw("main", at(timeout+time.Millisecond))
	d.Decide("main", d.Down("main", false))
	if d.Verdict("main") {
		t.Fatal("one unit did not end the loss with the debounce removed")
	}
	if !d.Settled("main") {
		t.Fatal("not settled with the debounce removed")
	}
}

// TestDeclareRecordsNoTransition is GEN-5's cold start seen from this package:
// an opening condition, so the first sustained run clears it on the hysteresis
// alone and not on the spacing from a transition that never happened.
func TestDeclareRecordsNoTransition(t *testing.T) {
	d := New(policy(), []string{"main"}, epoch)
	d.Declare("main", true)

	if !d.Verdict("main") {
		t.Fatal("Declare did not set the verdict")
	}
	if !d.Settled("main") {
		t.Fatal("Declare recorded a transition, so the subject is not settled")
	}
}

// TestAnUndeclaredSubjectIsInert: Saw over a subject the detector was not
// opened on changes nothing, including the edge — a detector is opened on a
// fixed set, and a unit for something else is not evidence about this one.
func TestAnUndeclaredSubjectIsInert(t *testing.T) {
	d := open(t, policy())

	d.Saw("a-third-input", at(time.Hour))
	if !d.Edge().Equal(epoch) {
		t.Fatalf("edge = %v after a unit for an undeclared subject, want %v", d.Edge(), epoch)
	}
	if d.Flowing("a-third-input") {
		t.Fatal("an undeclared subject has a run in progress")
	}
}

// TestSourceLostDiscardsEveryRunInProgress: the socket carrying them is gone,
// so no subject can be part-way to recovery.
func TestSourceLostDiscardsEveryRunInProgress(t *testing.T) {
	d := open(t, policy())
	d.Saw("main", at(time.Second))
	d.Saw("backup", at(time.Second))
	if !d.Flowing("main") || !d.Flowing("backup") {
		t.Fatal("no run is in progress before the loss")
	}

	d.Observe(api.SourceEvent{Kind: api.SourceLost, At: at(2 * time.Second)})
	if d.Flowing("main") || d.Flowing("backup") {
		t.Fatal("a run survived SourceLost")
	}
}

// TestTheSubjectSetAndThePolicyAreWhatTheDetectorWasOpenedOn is what New put in
// the detector: internal/channel iterates Subjects in its own tick, and the
// policy is read here rather than through an accessor because no caller outside
// this file ever asked the detector for its own thresholds back.
func TestTheSubjectSetAndThePolicyAreWhatTheDetectorWasOpenedOn(t *testing.T) {
	d := open(t, policy())

	if got := len(d.Subjects()); got != 2 {
		t.Fatalf("Subjects has %d entries, want the 2 it was opened on", got)
	}
	if _, ok := d.Subjects()["main"]; !ok {
		t.Fatal("Subjects does not carry main")
	}
	if got := d.policy; got != policy() {
		t.Fatalf("Policy = %+v, want %+v", got, policy())
	}
	if got := len(d.Verdicts()); got != 0 {
		t.Fatalf("Verdicts has %d entries before any decision, want none", got)
	}
}

// TestASubjectThatJustCameBackDoesNotGoStraightDownAgain is the other direction
// of the spacing, and it is the one the run window cannot stand in for: coming
// back needs max(the run, the spacing), but going down again needs only the
// spacing, so this is where Settled is load-bearing on its own. The defaults are
// where it matters — the timeout is shorter than the window, so a subject that
// dies again the instant it returned would otherwise transition twice inside one
// window.
func TestASubjectThatJustCameBackDoesNotGoStraightDownAgain(t *testing.T) {
	d := open(t, policy())
	d.Advance(at(timeout))
	d.Decide("main", d.Down("main", true))

	// Sustained media past both windows, so the subject is believed back.
	start := timeout + hysteresis
	back := start + hysteresis + silence/2
	for elapsed := start; elapsed <= back; elapsed += silence / 2 {
		d.Saw("main", at(elapsed))
		d.Decide("main", d.Down("main", false))
	}
	if d.Verdict("main") {
		t.Fatal("still down after sustained media past both windows")
	}

	// And now it dies. The gap reaches the timeout well inside the spacing,
	// because the timeout is the shorter of the two.
	d.Advance(at(back + timeout))
	d.Decide("main", d.Down("main", true))
	if d.Verdict("main") {
		t.Fatalf("went down again at %v, inside the %s spacing from coming back at %v",
			at(back+timeout), hysteresis, at(back))
	}

	// Past the spacing it goes down, on the same gap.
	d.Advance(at(back + hysteresis))
	d.Decide("main", d.Down("main", true))
	if !d.Verdict("main") {
		t.Fatalf("did not go down at %v, a whole %s spacing past coming back", at(back+hysteresis), hysteresis)
	}
}

// The three cases below are dev-197: the silence clause reads an arrival stamp
// against a clock edge, and a delay line between the two is a lead and not a
// silence.
//
// The fixture is what dev-185 measured on the eRTMP door and localised inside
// timing.StageOptions.PaceToArrival: a subject delivered to continuously, whose
// newest stamp at every decision is a fixed age behind the caller's clock,
// because the anchoring stage held each unit until the clock reached the grid
// position it landed on. The age is drawn once per run and constant for the
// Interval — 0.04 to 1.48 s across the runs dev-185 took, against a 1 s bound —
// which is why the defect is a per-run coin flip rather than a constant.
//
// They are here and not in internal/channel because this is where the clause
// is, and because internal/ingest's arbiter reaches it with no presence tracker
// in front of it at all.

// paced delivers 25 units over the second before now, the newest of them age
// behind it: one second of a live feed as it reaches a caller through a delay
// line.
func paced(d *Detector[string], subject string, now time.Time, age time.Duration) {
	for k := 24; k >= 0; k-- {
		d.Saw(subject, now.Add(-age).Add(-time.Duration(k)*40*time.Millisecond))
	}
}

// TestASubjectStillBeingDeliveredToIsNotCalledQuiet is the arbiter's shape:
// Quiet standing alone, with nothing in front of it.
//
// internal/ingest passes this predicate straight to Down — it has no presence
// tracker below the merge and says so — so an age past the loss timeout is a
// leg declared down while it is handing over twenty-five units a second, and a
// standby carrying a channel whose active never stopped producing.
func TestASubjectStillBeingDeliveredToIsNotCalledQuiet(t *testing.T) {
	d := open(t, policy())

	// Past the silence bound and past the loss timeout, which is the whole
	// distance: this is what the verdict, and not only the run, turns on.
	age := timeout + silence/2

	for poll := 1; poll <= 10; poll++ {
		now := at(time.Duration(poll) * time.Second)
		paced(d, "main", now, age)
		d.Advance(now)
		if d.Quiet("main") {
			t.Fatalf("poll %d: a subject delivered 25 units in the last second reads quiet, "+
				"on a stamp age of %s against a bound of %s", poll, age, silence)
		}
		d.Decide("main", d.Down("main", d.Quiet("main")))
	}

	if d.Verdict("main") {
		t.Fatal("a subject delivered to at every poll for ten seconds is down")
	}
	if !d.Flowing("main") {
		t.Fatal("a subject delivered to at every poll for ten seconds has no run in progress")
	}
}

// TestAFillEndsOnAPacedReturn is internal/channel's shape, and it is the
// consequence the incidental gate did not cover.
//
// presence gates Down, so the verdict cannot be reached wrongly there. Decide's
// run-break arm reads Quiet ungated, so before dev-197 the returning feed's run was
// discarded at every tick and the fence moved past every stamp behind the delay
// line — which means since never starts, the hysteresis window never closes, and
// the channel stays on filler for as long as the lead stands. A filled track is
// flagged missing by presence for as long as it is filled, so starved is true
// throughout: the gate is doing exactly what it is supposed to, and it is no
// help at all.
func TestAFillEndsOnAPacedReturn(t *testing.T) {
	d := open(t, policy())
	d.Declare("main", true)

	// Inside the loss timeout and past the silence bound, which is where a
	// recovery lives: a lead this long is a run that has to survive the tick.
	age := silence + (timeout-silence)/2

	for poll := 1; poll <= 20; poll++ {
		now := at(time.Duration(poll) * time.Second)
		paced(d, "main", now, age)
		d.Advance(now)
		d.Decide("main", d.Down("main", true))
	}

	if d.Verdict("main") {
		t.Fatalf("a filled subject delivered 25 units a second for twenty seconds is still "+
			"filled, on a stamp age of %s against a bound of %s", age, silence)
	}
}

// TestDeliveryStopsCountingAtTheNextDecision is the other direction, and it is
// the one worth having: the fix is a skip, and a skip that never expires would
// buy a quiet caller by turning the clause off.
//
// One delivery, then nothing. The decision that consumed it is the last one it
// counts for, so the gap is measured on stamps from there and the verdict lands
// on the timeout exactly as it did before dev-197.
func TestDeliveryStopsCountingAtTheNextDecision(t *testing.T) {
	d := open(t, policy())

	d.Saw("main", at(time.Second))
	d.Advance(at(time.Second))
	d.Decide("main", d.Down("main", d.Quiet("main")))

	// A whole silence bound later, with nothing delivered since.
	d.Advance(at(time.Second + silence))
	if !d.Quiet("main") {
		t.Fatal("a subject silent for the whole bound since its last delivery still reads " +
			"as being delivered to")
	}

	// And the verdict still lands on the timeout, unmoved.
	d.Advance(at(time.Second + timeout))
	d.Decide("main", d.Down("main", d.Quiet("main")))
	if !d.Verdict("main") {
		t.Fatalf("a subject silent since %v is not down at %v, a whole %s timeout later",
			at(time.Second), at(time.Second+timeout), timeout)
	}
}
