package ingest

import (
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/loss"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The arbiter is four thresholds and one question — which declared input is
// carrying the channel — and every one of them is a statement about time
// passing, so these tests move an injected clock by hand and read the decision
// off it (AD-4, NFR-5). The arbiter is driven here exactly as merge drives it:
// saw for a unit, observed for a transport event, and nothing else.
//
// What is not here is the composite. A lane that starts two encoders and cuts
// one is internal/live's; this file stops at the verdict and the event.

var (
	switchEpoch    = time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC)
	switchSegment  = 2 * time.Second
	switchTimeout  = 2 * switchSegment
	switchWindow   = 6 * time.Second
	switchSilence  = switchSegment / 2
	switchPolicy   = loss.Policy{LossTimeout: switchTimeout, Hysteresis: switchWindow, Silence: switchSilence}
	switchInterval = switchSilence / 2
)

// group is an arbiter driven by hand, with the event channel and the gauge it
// publishes to.
type group struct {
	t        *testing.T
	clock    *timing.ScriptedClock
	arbiter  *arbiter
	events   chan api.SourceEvent
	reporter *recordingReporter
}

// newGroup opens one active and one standby — the shape the pairing rule admits
// for a single-rendition channel, and the shape the live lane runs.
func newGroup(t *testing.T, switchBack string, inputs ...InputSpec) *group {
	t.Helper()
	g := newColdGroup(t, switchBack, inputs...)
	// One unit each at the epoch: a leg that has never produced has no silence
	// to measure.
	g.deliver("main")
	g.deliver("backup")
	return g
}

// newColdGroup is newGroup at the instant the arbiter is built, before any leg
// has delivered: a channel's cold start, or the first instant after a restart.
func newColdGroup(t *testing.T, switchBack string, inputs ...InputSpec) *group {
	t.Helper()
	if len(inputs) == 0 {
		inputs = []InputSpec{{Name: "main"}, {Name: "backup", Standby: true}}
	}
	clock := timing.NewScriptedClock(switchEpoch)
	reporter := &recordingReporter{}
	// Buffered well past what any case here emits, so a dropped event is a
	// finding rather than a property of the harness.
	events := make(chan api.SourceEvent, 64)
	a := newArbiter(CompositeOptions{
		Inputs:     inputs,
		Clock:      clock,
		Report:     reporter,
		Redundancy: Redundancy{Loss: switchPolicy, SwitchBack: switchBack},
	}, events, slog.New(slog.DiscardHandler))
	if a == nil {
		t.Fatal("newArbiter built nothing for a channel that declared a standby")
	}
	return &group{t: t, clock: clock, arbiter: a, events: events, reporter: reporter}
}

// deliver offers one unit from a leg and reports whether it was forwarded.
func (g *group) deliver(name string) bool {
	claimed, _ := g.arbiter.saw(name, g.clock.Now())
	return claimed
}

// run advances the clock in silence-sized steps for d, delivering on every
// named leg at each step. A leg not named is a leg receiving nothing.
func (g *group) run(d time.Duration, legs ...string) {
	for elapsed := time.Duration(0); elapsed < d; elapsed += switchInterval {
		g.clock.Advance(switchInterval)
		for _, leg := range legs {
			g.deliver(leg)
		}
		// One evaluation even when nothing is arriving anywhere, which is what
		// the merge gets from a branch's heartbeat ticker (MEDIA-2).
		g.arbiter.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: g.clock.Now()})
	}
}

// live is the leg the arbiter is forwarding, read through the decision itself.
func (g *group) live() string {
	g.arbiter.mu.Lock()
	defer g.arbiter.mu.Unlock()
	if g.arbiter.onStandby != "" {
		return g.arbiter.onStandby
	}
	return g.arbiter.actives[0]
}

// switches is every api.SourceSwitched emitted so far.
func (g *group) switches() []api.SourceEvent {
	var out []api.SourceEvent
	for {
		select {
		case event := <-g.events:
			if event.Kind == api.SourceSwitched {
				out = append(out, event)
			}
		default:
			return out
		}
	}
}

func (g *group) gauge(name string) bool {
	g.reporter.mu.Lock()
	defer g.reporter.mu.Unlock()
	return g.reporter.active[name]
}

// TestASingleInputChannelBuildsNoArbiter is the negative the whole design rests
// on: a channel that declared no standby reaches merge with nothing to consult,
// so the forward is the unconditional forward it has always been and
// fluxpackr_input_active is absent rather than pinned at 1.
func TestASingleInputChannelBuildsNoArbiter(t *testing.T) {
	for _, shape := range []struct {
		name   string
		inputs []InputSpec
	}{
		{"one input", []InputSpec{{Name: "hi"}}},
		{"a ladder of actives", []InputSpec{{Name: "hi"}, {Name: "mid"}, {Name: "lo"}}},
		{"standbys with no active", []InputSpec{{Name: "a", Standby: true}, {Name: "b", Standby: true}}},
	} {
		t.Run(shape.name, func(t *testing.T) {
			reporter := &recordingReporter{}
			a := newArbiter(CompositeOptions{
				Inputs: shape.inputs,
				Clock:  timing.NewScriptedClock(switchEpoch),
				Report: reporter,
				// A policy is declared, so what is being tested is the roles
				// and not a missing threshold.
				Redundancy: Redundancy{Loss: switchPolicy, SwitchBack: SwitchBackPreferred},
			}, make(chan api.SourceEvent, 1), slog.New(slog.DiscardHandler))
			if a != nil {
				t.Fatalf("an arbiter was built for %s", shape.name)
			}
			reporter.mu.Lock()
			defer reporter.mu.Unlock()
			if len(reporter.active) != 0 {
				t.Fatalf("fluxpackr_input_active has %d series for %s, want none",
					len(reporter.active), shape.name)
			}
		})
	}
}

// TestTheActiveCarriesTheChannelAndTheStandbyIsDiscarded is the steady state,
// and the gauge beside it.
func TestTheActiveCarriesTheChannelAndTheStandbyIsDiscarded(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	for range 10 {
		g.clock.Advance(switchInterval)
		if !g.deliver("main") {
			t.Fatal("the active leg's unit was not forwarded")
		}
		if g.deliver("backup") {
			t.Fatal("an inactive standby's unit was forwarded")
		}
	}
	if !g.gauge("main") || g.gauge("backup") {
		t.Fatalf("input_active reads main=%v backup=%v, want the active live", g.gauge("main"), g.gauge("backup"))
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events on a healthy channel, want none: %+v", len(got), got)
	}
}

// TestTheStarvationVerdictSwitchesAfterTheLossTimeoutAndNotBefore is the
// clock-driven clause, two-sided: switching early would mean the configured
// timeout is decorative, and switching late by more than one evaluation would
// mean the arbiter is measuring against something other than the cadence it
// rides.
func TestTheStarvationVerdictSwitchesAfterTheLossTimeoutAndNotBefore(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	// The active goes silent with its socket open — the wedged-encoder case,
	// which is the one no transport event reports. The standby keeps arriving,
	// and its arrivals are what carry the leading edge forward: the gap on the
	// silent leg is measured off its neighbour, with the clock agreeing.
	deadline := switchEpoch.Add(switchTimeout)
	concluding := false
	for g.clock.Now().Before(deadline) {
		g.clock.Advance(switchInterval)
		concluding = g.deliver("backup")
		if g.clock.Now().Before(deadline) {
			if got := g.live(); got != "main" {
				t.Fatalf("switched to %s at %s, inside the %s loss timeout",
					got, g.clock.Now().Sub(switchEpoch), switchTimeout)
			}
		}
	}

	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s at the %s timeout exactly, want backup", got, switchTimeout)
	}
	// The unit whose own evaluation concluded the switch is itself forwarded,
	// which is the ordering inside saw: the claim is read after the verdict, so
	// the standby's media starts at the instant the arbiter moved rather than
	// one unit later, and the two legs' media meet with nothing in between.
	if !concluding {
		t.Fatal("the standby unit that concluded the switch was discarded")
	}
	if !g.gauge("backup") || g.gauge("main") {
		t.Fatalf("input_active reads main=%v backup=%v after the switch", g.gauge("main"), g.gauge("backup"))
	}
}

// TestSourceLostSwitchesWithoutWaitingOutTheTimeout: a closed socket is a fact
// and not an inference, so it satisfies the loss timeout outright.
func TestSourceLostSwitchesWithoutWaitingOutTheTimeout(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	g.clock.Advance(10 * time.Millisecond)
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})

	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s ten milliseconds into a %s timeout, want backup", got, switchTimeout)
	}
	switches := g.switches()
	if len(switches) != 1 {
		t.Fatalf("%d switch events, want exactly one: %+v", len(switches), switches)
	}
	if want := "from=main to=backup"; switches[0].Detail != want {
		t.Fatalf("Detail = %q, want %q: the event has to name both inputs", switches[0].Detail, want)
	}
	if !switches[0].At.Equal(g.clock.Now()) {
		t.Errorf("the switch is stamped %v, want the instant it happened %v", switches[0].At, g.clock.Now())
	}
}

// TestManualSwitchBackStaysOnTheStandby is the default policy: a failover has
// moved an audience once already, and moving it back unattended on the strength
// of a threshold is the flapping the hysteresis exists to prevent, one level up.
func TestManualSwitchBackStaysOnTheStandby(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup after SourceLost", got)
	}

	// The active returns and stays healthy for four windows, which is well past
	// anything a preferred return would wait for.
	g.run(4*switchWindow, "main", "backup")

	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s under %q after four windows of healthy active, want backup",
			got, SwitchBackManual)
	}
	if got := g.switches(); len(got) != 1 {
		t.Fatalf("%d switch events under %q, want the failover alone: %+v", len(got), SwitchBackManual, got)
	}
}

// TestPreferredSwitchBackReturnsOnceTheActiveIsBelieved is NFR-5's other half,
// and the assertion is two-sided for the same reason the failover's is: the
// return is believed at max(the run, the spacing), which is the hysteresis in
// both directions and not a second threshold.
func TestPreferredSwitchBackReturnsOnceTheActiveIsBelieved(t *testing.T) {
	g := newGroup(t, SwitchBackPreferred)

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup after SourceLost", got)
	}

	// One window short of the floor, with the active delivering the whole time.
	g.run(switchWindow-switchInterval, "main", "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("returned to %s inside the %s window, which is the flap the window exists to prevent",
			got, switchWindow)
	}

	// And past it.
	g.run(2*switchInterval, "main", "backup")
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s a window past the active's return, want main under %q",
			got, SwitchBackPreferred)
	}
	switches := g.switches()
	if len(switches) != 2 {
		t.Fatalf("%d switch events, want the failover and the return: %+v", len(switches), switches)
	}
	if want := "from=backup to=main"; switches[1].Detail != want {
		t.Fatalf("the return's Detail = %q, want %q", switches[1].Detail, want)
	}
	if !g.gauge("main") || g.gauge("backup") {
		t.Fatalf("input_active reads main=%v backup=%v after the return", g.gauge("main"), g.gauge("backup"))
	}
}

// TestAnInputFlappingFasterThanTheWindowSwitchesOnce is the hysteresis floor as
// an operator experiences it: a contribution feed whose socket closes and
// reopens twice a second is the exact input hysteresis exists for, and
// honouring every one of those closures would be flapping with better
// citations.
func TestAnInputFlappingFasterThanTheWindowSwitchesOnce(t *testing.T) {
	g := newGroup(t, SwitchBackPreferred)

	const toggle = 500 * time.Millisecond
	for elapsed := time.Duration(0); elapsed < 4*switchWindow; elapsed += toggle {
		g.clock.Advance(toggle)
		if int(elapsed/toggle)%2 == 0 {
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
		} else {
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceReconnected, At: g.clock.Now()})
			g.deliver("main")
		}
		g.deliver("backup")
	}

	// One switch away, and no return: the active never sustains a run long
	// enough to be believed, so the audience is moved exactly once in the four
	// windows this ran for.
	switches := g.switches()
	if len(switches) != 1 {
		t.Fatalf("%d switch events across %s of flapping at %s, want one: %+v",
			len(switches), 4*switchWindow, toggle, switches)
	}
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup: nothing sustained a run", got)
	}
}

// TestAStandbyThatDiesReturnsToAHealthyActiveWhateverThePolicy: the policy
// governs a *preference*, not a failover. The choice here is between a leg that
// is producing and one that is not, and switchBack has nothing to say about it.
func TestAStandbyThatDiesReturnsToAHealthyActiveWhateverThePolicy(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	// The active comes back and is believed; manual keeps the channel on the
	// standby, which is TestManualSwitchBackStaysOnTheStandby's assertion.
	g.run(2*switchWindow, "main", "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup under manual", got)
	}

	g.arbiter.observed("backup", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s after the standby's socket closed, want the healthy active", got)
	}
}

// TestAStandbysSocketClosingDoesNotMoveTheActivesVerdict is why there is one
// detector per leg and not one over the group. internal/loss latches the
// transport's verdict detector-wide — "a source speaks for the contribution
// feed, not for one of the subjects behind it" — and here the subjects are the
// sources, so one detector over both legs would let the spare feed blinking
// switch a healthy channel away from its active.
func TestAStandbysSocketClosingDoesNotMoveTheActivesVerdict(t *testing.T) {
	g := newGroup(t, SwitchBackPreferred)

	for range 6 {
		g.clock.Advance(switchInterval)
		g.deliver("main")
		g.arbiter.observed("backup", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
		g.arbiter.observed("backup", api.SourceEvent{Kind: api.SourceReconnected, At: g.clock.Now()})
	}

	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s after the standby flapped under a healthy active, want main", got)
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events, want none: nothing happened to the active: %+v", len(got), got)
	}
}

// TestAUnitOnTheStandbyAtTheInstantOfTheSwitchIsForwarded is the ordering inside
// saw: the claim is read after the verdict, so the two legs' media meet at the
// switch with nothing dropped in between.
func TestAUnitOnTheStandbyAtTheInstantOfTheSwitchIsForwarded(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	g.clock.Advance(switchInterval)
	if !g.deliver("backup") {
		t.Fatal("the standby's first unit after the switch was discarded")
	}
}

// TestAStandbyThatIsAlreadyDownIsNotSwitchedTo: both legs gone is a channel with
// no input, which is the filler's problem and not the arbiter's. Switching to a
// leg that is not producing would move the audience for nothing and cost an
// Interval.
func TestAStandbyThatIsAlreadyDownIsNotSwitchedTo(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	g.arbiter.observed("backup", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})

	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s with both legs lost, want the active it was already on", got)
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events with nothing healthy to switch to: %+v", len(got), got)
	}
}

// TestAStandbysDiscardedUnitsAreNeverCountedOnTheTrunk is NFR-3's assertion
// held across a failover, and it is the one this task could most easily have
// broken: A9 (FluxpackrTrunkDroppedUnits) pages on the first increment of
// fluxpackr_dropped_units_total{edge="demux-trunk"}, so counting a standby's
// discarded units there would page an operator for the redundancy working.
//
// It runs the real merge over two legs whose channels this test owns, because
// the claim is about merge and not about the arbiter: the discard happens in
// forwardLeg, and what has to be true is that nothing on that path reports it
// on the trunk edge, before the switch or after it.
func TestAStandbysDiscardedUnitsAreNeverCountedOnTheTrunk(t *testing.T) {
	log := slog.New(slog.DiscardHandler)
	clock := timing.NewScriptedClock(switchEpoch)
	reporter := &recordingReporter{}
	events := make(chan api.SourceEvent, eventBuffer)

	options := CompositeOptions{
		Channel:    "ladder",
		Inputs:     []InputSpec{{Name: "main"}, {Name: "backup", Standby: true}},
		Clock:      clock,
		Report:     reporter,
		Edge:       "ingest-demux",
		TrunkEdge:  "demux-trunk",
		Redundancy: Redundancy{Loss: switchPolicy, SwitchBack: SwitchBackManual},
	}
	decide := newArbiter(options, events, log)
	if decide == nil {
		t.Fatal("no arbiter for a channel that declared a standby")
	}

	from := map[string]chan api.MediaUnit{
		"main": make(chan api.MediaUnit), "backup": make(chan api.MediaUnit),
	}
	legs := []leg{
		{units: from["main"], events: make(chan api.SourceEvent), name: "main", log: log},
		{units: from["backup"], events: make(chan api.SourceEvent), name: "backup", log: log},
	}

	out := make(chan api.MediaUnit, 64)
	done := make(chan struct{})
	go func() {
		defer close(done)
		merge(t.Context(), legs, out, report{to: reporter}, options.TrunkEdge, decide)
	}()

	send := func(name string) {
		from[name] <- api.MediaUnit{TrackID: "v720", ArrivalTS: clock.Now()}
	}

	// Ten units on each leg while the active is healthy: the standby's are
	// discarded and the active's arrive.
	for range 10 {
		clock.Advance(switchInterval)
		send("main")
		send("backup")
	}
	// The active's socket closes, so the arbiter switches at once. From here
	// the standby's units are the channel's.
	decide.observed("main", api.SourceEvent{Kind: api.SourceLost, At: clock.Now()})
	for range 10 {
		clock.Advance(switchInterval)
		send("main")
		send("backup")
	}

	for _, units := range from {
		close(units)
	}
	<-done
	close(out)

	forwarded := 0
	for range out {
		forwarded++
	}
	// Forty units offered, ten claimed from each leg in turn. The count is
	// bounded rather than exact, and the reason is the switch's own boundary:
	// a send returns when the forwarder has *received* the unit, and the
	// arbiter decides a moment later, so the one unit in flight on either leg
	// when the socket closed may be decided either side of the switch. It is
	// at most one per leg: the legs are unbuffered and forwardLeg takes one
	// unit at a time, so once the send of a leg's tenth returns, its ninth has
	// been decided, and its eleventh is sent after the switch. The active's
	// tenth decided after the switch is discarded (19), the standby's tenth
	// decided after it is forwarded (21), and both at once is 20, so those are
	// the only counts. PR #473 measured it: in 1,124 runs off twenty, the unit
	// missing or added was always one of those two. What matters for the zero
	// below is that discarding happened at all — forty forwarded would mean
	// the arbiter is discarding nothing and the zero would be about a path
	// never taken.
	if forwarded < 19 || forwarded > 21 {
		t.Fatalf("%d of 40 offered units reached the trunk, want about the 20 the channel claimed",
			forwarded)
	}

	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if dropped := reporter.drops[options.TrunkEdge]; dropped != 0 {
		t.Fatalf("fluxpackr_dropped_units_total{edge=%q} = %d after a failover; A9 pages on the "+
			"first increment, and a healthy switch may not move it", options.TrunkEdge, dropped)
	}
	if dropped := reporter.drops[options.Edge]; dropped != 0 {
		t.Errorf("the branch edge reports %d drops, and nothing on this path drops there either",
			dropped)
	}
}

// TestAStandbysWithheldParameterSetsReachTheChannelOnItsFirstForwardedUnit is
// what lets a channel come up on its standby at all (#554). A demuxer announces
// a track's parameter sets once, on the unit where the epoch begins, and the
// standby's was discarded while the active carried the channel. The first unit
// the standby forwards after the switch has to carry it, or the channel never
// learns how the standby's tracks are described.
func TestAStandbysWithheldParameterSetsReachTheChannelOnItsFirstForwardedUnit(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	// The standby's half of the merge, driven directly, so every unit's
	// decision is ordered against the test's own.
	units, out := make(chan api.MediaUnit), make(chan api.MediaUnit, 8)
	done := make(chan struct{})
	log := slog.New(slog.DiscardHandler)
	go func() {
		defer close(done)
		forwardLeg(t.Context(), leg{units: units, name: "backup", log: log}, out,
			report{to: g.reporter}, "", new(atomic.Int64), g.arbiter)
	}()

	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xeb}}}
	g.clock.Advance(switchInterval)
	units <- api.MediaUnit{TrackID: "v720", ArrivalTS: g.clock.Now(), ParamSets: sets}
	// A second unit, whose send returning means the first has been decided:
	// forwardLeg takes one unit at a time. This one may itself be decided either
	// side of the switch below, which is why what is asserted is "the first unit
	// forwarded" and not a position.
	units <- api.MediaUnit{TrackID: "v720", ArrivalTS: g.clock.Now()}

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	for range 2 {
		g.clock.Advance(switchInterval)
		units <- api.MediaUnit{TrackID: "v720", ArrivalTS: g.clock.Now()}
	}
	close(units)
	<-done
	close(out)

	var forwarded []api.MediaUnit
	for unit := range out {
		forwarded = append(forwarded, unit)
	}
	if len(forwarded) < 2 {
		t.Fatalf("%d of the standby's units forwarded after the switch, want at least two", len(forwarded))
	}
	if forwarded[0].ParamSets != sets {
		t.Fatal("the standby's first forwarded unit does not carry the parameter sets its discarded unit announced")
	}
	for _, unit := range forwarded[1:] {
		if unit.ParamSets != nil {
			t.Error("the withheld parameter sets were carried more than once")
		}
	}
}

// The cold-start rule (#554, refined 2026-10-02). A standby that has never
// delivered is never a target. Before the active has delivered, a standby that
// has may take the channel once the active has been silent for a full loss
// timeout from the channel's start, and not before. After the active has
// delivered, a failover is made on its detector's verdict, as it always was.

// TestAStandbyUpFirstDoesNotWinTheRaceWithAnActiveStillStarting: the standby's
// encoder is up first and the active's arrives inside the loss timeout. The
// channel waits on the active and never moves.
func TestAStandbyUpFirstDoesNotWinTheRaceWithAnActiveStillStarting(t *testing.T) {
	g := newColdGroup(t, SwitchBackManual)

	g.run(switchTimeout-2*switchInterval, "backup")
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s %s in with only the standby delivering, inside the %s loss timeout",
			got, g.clock.Now().Sub(switchEpoch), switchTimeout)
	}
	if !g.gauge("main") || g.gauge("backup") {
		t.Fatalf("input_active reads main=%v backup=%v, want the active live", g.gauge("main"), g.gauge("backup"))
	}

	g.clock.Advance(switchInterval)
	if !g.deliver("main") {
		t.Fatal("the active's first unit was not forwarded")
	}
	g.run(4*switchWindow, "main", "backup")
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s after the active delivered for %s, want main", got, 4*switchWindow)
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events across a cold start, want none: %+v", len(got), got)
	}
}

// TestAnActiveThatNeverArrivesIsCoveredByADeliveredStandbyAtTheLossTimeout is
// the refinement's reason: a channel started while its active is down comes up
// on a delivering standby. The standby takes over once it has delivered for a
// full loss timeout with the active silent, measured from the later of the
// channel's start and the standby's first unit (#599). Two-sided, as the
// starvation test is: not before that, and at it exactly. Two cases: a standby
// up from the start, and one that first delivers after the channel has already
// been open for two loss timeouts.
func TestAnActiveThatNeverArrivesIsCoveredByADeliveredStandbyAtTheLossTimeout(t *testing.T) {
	for _, shape := range []struct {
		name string
		up   time.Duration
	}{
		{"standby up from the start", 0},
		{"standby up after two loss timeouts", 2 * switchTimeout},
	} {
		t.Run(shape.name, func(t *testing.T) {
			g := newColdGroup(t, SwitchBackManual)
			if shape.up > 0 {
				g.run(shape.up)
			}

			g.clock.Advance(switchInterval)
			first := g.clock.Now()
			g.deliver("backup")
			deadline := first.Add(switchTimeout)
			concluding := false
			for g.clock.Now().Before(deadline) {
				g.clock.Advance(switchInterval)
				concluding = g.deliver("backup")
				if g.clock.Now().Before(deadline) {
					if got := g.live(); got != "main" {
						t.Fatalf("switched to %s %s after the standby's first unit, inside the %s loss timeout",
							got, g.clock.Now().Sub(first), switchTimeout)
					}
				}
			}
			if got := g.live(); got != "backup" {
				t.Fatalf("live leg is %s a loss timeout after the standby's first unit with the active never "+
					"arrived, want backup", got)
			}
			if !concluding {
				t.Fatal("the standby unit that concluded the switch was discarded")
			}
			if switches := g.switches(); len(switches) != 1 || switches[0].Detail != "from=main to=backup" {
				t.Fatalf("switch events %+v, want one from main to backup", switches)
			}
		})
	}
}

// TestBothLegsArrivingTogetherAfterTheLossTimeoutLeaveTheChannelOnTheActive is
// #599's case: both encoders first deliver after the channel has been open for a
// loss timeout, the standby a few milliseconds first, as two wall-clock-paced
// publishers do. The standby has not delivered for a loss timeout without the
// active, so it does not win the race.
func TestBothLegsArrivingTogetherAfterTheLossTimeoutLeaveTheChannelOnTheActive(t *testing.T) {
	g := newColdGroup(t, SwitchBackManual)

	g.run(switchTimeout + switchInterval)
	g.clock.Advance(3 * time.Millisecond)
	g.deliver("backup")
	g.clock.Advance(3 * time.Millisecond)
	if !g.deliver("main") {
		t.Fatal("the active's first unit was not forwarded")
	}
	g.run(4*switchWindow, "main", "backup")
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s, want main: the standby arrived a few milliseconds first", got)
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events, want none: %+v", len(got), got)
	}
}

// TestAnActiveArrivingAfterTheStandbyTookOverReturnsOnlyOnceBelieved is where
// the detector rebuild meets the refinement. An active whose first unit arrives
// while the standby carries the channel is returning, not starting, so under
// "preferred" it comes back after the hysteresis window like any other return
// and not on its first unit.
func TestAnActiveArrivingAfterTheStandbyTookOverReturnsOnlyOnceBelieved(t *testing.T) {
	g := newColdGroup(t, SwitchBackPreferred)

	g.run(switchTimeout+switchInterval, "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup a loss timeout after its first unit with the active never arrived", got)
	}

	g.clock.Advance(switchInterval)
	if g.deliver("main") {
		t.Fatal("the active's first unit after the standby took over was forwarded: a return on one unit")
	}
	g.run(switchWindow-switchInterval, "main", "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("returned to %s inside the %s window", got, switchWindow)
	}
	g.run(2*switchInterval, "main", "backup")
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s a window past the active's arrival, want main under %q", got, SwitchBackPreferred)
	}
}

// TestAnActivesFirstDialFailureDoesNotSwitchToANeverDeliveredStandby: an
// SRT-caller active whose first dial fails reports SourceLost within
// milliseconds, before either leg has delivered anything.
func TestAnActivesFirstDialFailureDoesNotSwitchToANeverDeliveredStandby(t *testing.T) {
	g := newColdGroup(t, SwitchBackManual)

	g.clock.Advance(10 * time.Millisecond)
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s ten milliseconds in, want main: the standby has never delivered", got)
	}

	// The standby then comes up. The SourceLost does not shorten the wait:
	// inside the loss timeout from the start the channel is still the active's.
	g.run(switchTimeout-2*switchInterval, "backup")
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s %s in, want the active: a failed first dial is not a full loss timeout",
			got, g.clock.Now().Sub(switchEpoch))
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events inside the loss timeout from the start, want none: %+v", len(got), got)
	}
}

// TestAStandbyThatHasNeverDeliveredIsNotSwitchedTo is the standby's half on its
// own: the active has delivered and failed, and the spare has never been seen
// working. The channel stays on the active until the standby delivers, and then
// fails over to it.
func TestAStandbyThatHasNeverDeliveredIsNotSwitchedTo(t *testing.T) {
	g := newColdGroup(t, SwitchBackManual)

	g.run(switchSegment, "main")
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	g.run(2 * switchTimeout)
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s, want main: the standby has never delivered", got)
	}

	g.clock.Advance(switchInterval)
	if !g.deliver("backup") {
		t.Fatal("the standby's first unit did not take over a failed active")
	}
	if switches := g.switches(); len(switches) != 1 || switches[0].Detail != "from=main to=backup" {
		t.Fatalf("switch events %+v, want one from main to backup", switches)
	}
}

// TestASpareStandbyThatHasNeverDeliveredIsNotSwitchedTo is the same rule on the
// "the standby itself has gone" path: with the active down too, the channel does
// not move to a second standby nobody has seen deliver.
func TestASpareStandbyThatHasNeverDeliveredIsNotSwitchedTo(t *testing.T) {
	g := newColdGroup(t, SwitchBackManual,
		InputSpec{Name: "main"}, InputSpec{Name: "backup", Standby: true}, InputSpec{Name: "spare", Standby: true})
	g.deliver("main")
	g.deliver("backup")

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup after the active's SourceLost", got)
	}
	g.clock.Advance(switchInterval)
	g.arbiter.observed("backup", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup: spare has never delivered", got)
	}

	g.clock.Advance(switchInterval)
	g.deliver("spare")
	if got := g.live(); got != "spare" {
		t.Fatalf("live leg is %s after spare delivered with both others down, want spare", got)
	}
}

// TestARestartedChannelIsBackOnTheActive is the way back from a manual hold, as
// the guide documents it: a channel restart builds a new arbiter, and a new
// arbiter starts on the active whatever the old one was on.
func TestARestartedChannelIsBackOnTheActive(t *testing.T) {
	g := newGroup(t, SwitchBackManual)
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	g.run(2*switchWindow, "main", "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s, want backup held under manual", got)
	}

	restarted := newGroup(t, SwitchBackManual)
	restarted.run(2*switchWindow, "main", "backup")
	if got := restarted.live(); got != "main" {
		t.Fatalf("live leg is %s after a restart, want the active", got)
	}
	if !restarted.gauge("main") || restarted.gauge("backup") {
		t.Fatalf("input_active reads main=%v backup=%v after a restart",
			restarted.gauge("main"), restarted.gauge("backup"))
	}
	if got := restarted.switches(); len(got) != 0 {
		t.Fatalf("%d switch events on the restarted channel, want none: %+v", len(got), got)
	}
}
