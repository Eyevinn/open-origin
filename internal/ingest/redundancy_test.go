package ingest

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
	return newGroupUnder(t, switchPolicy, switchBack, inputs...)
}

// newGroupUnder is newGroup under thresholds of its own.
func newGroupUnder(t *testing.T, policy loss.Policy, switchBack string, inputs ...InputSpec) *group {
	t.Helper()
	g := newColdGroupUnder(t, policy, switchBack, inputs...)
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
	return newColdGroupUnder(t, switchPolicy, switchBack, inputs...)
}

// newColdGroupUnder is newColdGroup under thresholds of its own.
func newColdGroupUnder(t *testing.T, policy loss.Policy, switchBack string, inputs ...InputSpec) *group {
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
		Redundancy: Redundancy{Loss: policy, SwitchBack: switchBack},
	}, events, slog.New(slog.DiscardHandler))
	if a == nil {
		t.Fatal("newArbiter built nothing for a channel that declared a standby")
	}
	return &group{t: t, clock: clock, arbiter: a, events: events, reporter: reporter}
}

// deliver offers one unit from a leg and reports whether it was forwarded.
func (g *group) deliver(name string) bool {
	claimed, _, _ := g.arbiter.saw(name, api.MediaUnit{ArrivalTS: g.clock.Now()})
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

// moved reports whether a switch event names, in its typed fields, the input
// the channel left and the input it went to. Detail is free text for people.
func moved(e api.SourceEvent, from, to string) bool {
	return e.Previous == from && e.Input == to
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
// open_origin_input_active is absent rather than pinned at 1.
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
				t.Fatalf("open_origin_input_active has %d series for %s, want none",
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
	if !moved(switches[0], "main", "backup") {
		t.Fatalf("the switch says Previous=%q Input=%q, want main to backup", switches[0].Previous, switches[0].Input)
	}
	if want := "from=main to=backup"; switches[0].Detail != want {
		t.Fatalf("Detail = %q, want %q: the text for people names both inputs", switches[0].Detail, want)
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
	if !moved(switches[1], "backup", "main") {
		t.Fatalf("the return says Previous=%q Input=%q, want backup to main", switches[1].Previous, switches[1].Input)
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
// broken: NFR-3 forbids dropping on the trunk edge, so a non-zero
// open_origin_dropped_units_total{edge="demux-trunk"} is a defect by definition,
// and counting a standby's discarded units there would report the redundancy
// working as one.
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

	// Each leg counts its own DTS sequence, one unit per step and in lockstep:
	// one encoder over two paths, the pair whose switch continues the anchor in
	// force (#763).
	send := func(name string, dts int64) {
		from[name] <- api.MediaUnit{TrackID: "v720", DTS: dts, PTS: dts, ArrivalTS: clock.Now()}
	}

	// Ten units on each leg while the active is healthy: the standby's are
	// discarded and the active's arrive.
	dts := int64(0)
	for range 10 {
		dts++
		clock.Advance(switchInterval)
		send("main", dts)
		send("backup", dts)
	}
	// The active's socket closes, so the arbiter switches at once. From here
	// the standby's units are the channel's.
	decide.observed("main", api.SourceEvent{Kind: api.SourceLost, At: clock.Now()})
	for range 10 {
		dts++
		clock.Advance(switchInterval)
		send("main", dts)
		send("backup", dts)
	}

	for _, units := range from {
		close(units)
	}
	<-done
	close(out)

	var carried []int64
	for unit := range out {
		carried = append(carried, unit.DTS)
	}
	// Forty units offered, and the trunk carries each of the twenty instants
	// exactly once, in order. The switch's own boundary is why that takes the
	// legs' DTS: a send returns when the forwarder has *received* the unit, and
	// the arbiter decides a moment later, so the one unit in flight on either
	// leg when the socket closed may be decided either side of the switch. The
	// active's tenth decided after it is discarded and the standby's tenth
	// decided after it is forwarded, so by count alone the trunk carried 19,
	// 20 or 21 (PR #473 measured both strays in 1,124 runs). The standby
	// continues the trunk by DTS (continuity): it replays the tenth it held
	// when the active's was discarded, and skips its own tenth when the
	// active's was forwarded, so every interleaving carries the same twenty.
	// What matters for the zero below is that discarding happened at all —
	// forty forwarded would mean the arbiter is discarding nothing and the zero
	// would be about a path never taken.
	want := make([]int64, 0, 20)
	for d := int64(1); d <= 20; d++ {
		want = append(want, d)
	}
	if !slices.Equal(carried, want) {
		t.Fatalf("the trunk carried DTS %v of 40 offered units, want each of 1 to 20 once, in order", carried)
	}

	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if dropped := reporter.drops[options.TrunkEdge]; dropped != 0 {
		t.Fatalf("open_origin_dropped_units_total{edge=%q} = %d after a failover; NFR-3 forbids "+
			"dropping on this edge, and a healthy switch may not move it", options.TrunkEdge, dropped)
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
			report{to: g.reporter}, "", new(atomic.Int64), g.arbiter, newContinuity(g.arbiter.window()))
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
			if switches := g.switches(); len(switches) != 1 || !moved(switches[0], "main", "backup") {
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
	if switches := g.switches(); len(switches) != 1 || !moved(switches[0], "main", "backup") {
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

// pair is one active and one standby that both declare these tracks, each
// named "v…" a video track and anything else an audio one.
func pair(tracks ...api.TrackID) []InputSpec {
	var bindings []demux.TrackBinding
	for _, track := range tracks {
		kind := demux.KindAudio
		if track[0] == 'v' {
			kind = demux.KindVideo
		}
		bindings = append(bindings, demux.TrackBinding{ID: track, Kind: kind})
	}
	return []InputSpec{{Name: "main", Tracks: bindings}, {Name: "backup", Standby: true, Tracks: bindings}}
}

// offer hands the arbiter one unit of a track from a leg, at the clock's
// instant, and reports whether it was forwarded.
func (g *group) offer(name string, track api.TrackID, randomAccess bool) bool {
	claimed, _, _ := g.arbiter.saw(name, api.MediaUnit{
		TrackID: track, RandomAccess: randomAccess, ArrivalTS: g.clock.Now(),
	})
	return claimed
}

// returning reads, under the arbiter's lock, whether a switch-back is decided
// and waits for an active's opening unit: a healthy standby carries under the
// preferred policy, every active is believed back, an active has video to open
// on, and the run each was believed on is unbroken (reassess).
func (g *group) returning() bool {
	a := g.arbiter
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.onStandby != "" && !a.down(a.onStandby) && a.switchBack == SwitchBackPreferred &&
		a.firstDown(a.actives) == "" &&
		slices.ContainsFunc(a.actives, func(name string) bool { return len(a.video[name]) > 0 }) &&
		!slices.ContainsFunc(a.actives, func(name string) bool {
			d := a.legs[name]
			return !d.Sustained(name, d.Edge())
		})
}

// believedBack fails the active over and lets it deliver, with no unit that
// could open a switch-back, until it is believed back: a window and one
// interval, which TestPreferredSwitchBackReturnsOnceTheActiveIsBelieved shows
// is past the return. It drains the failover's event.
func (g *group) believedBack() {
	g.t.Helper()
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	g.run(switchWindow+switchInterval, "main", "backup")
	if got := g.switches(); len(got) == 0 || !moved(got[0], "main", "backup") {
		g.t.Fatalf("want the failover first, got %+v", got)
	}
}

// TestASwitchBackWaitsForTheReturningLegsIDRAndIsAnnouncedThereOnce is #825's
// option (b) and its edge 5. Once the active is believed back the standby keeps
// the channel, with nothing announced, until the active delivers a video
// random-access unit; the switch is made on that unit, which is forwarded, and
// is announced once — the event, the gauge — at the instant it is made.
func TestASwitchBackWaitsForTheReturningLegsIDRAndIsAnnouncedThereOnce(t *testing.T) {
	g := newGroup(t, SwitchBackPreferred, pair("v1", "a1")...)
	g.believedBack()

	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s once the active is believed back and before its IDR, want backup", got)
	}
	if !g.returning() {
		t.Fatal("no switch-back is pending once the active is believed back")
	}
	g.clock.Advance(switchInterval / 5)
	if g.offer("main", "a1", true) || g.offer("main", "v1", false) {
		t.Fatal("the active's audio frame or P-frame was forwarded before its IDR")
	}
	if !g.offer("backup", "v1", false) {
		t.Fatal("the standby's unit was discarded while the switch-back waits")
	}
	if got := g.switches(); len(got) != 0 {
		t.Fatalf("%d switch events before the IDR, want none: %+v", len(got), got)
	}
	if !g.gauge("backup") || g.gauge("main") {
		t.Fatalf("input_active reads main=%v backup=%v before the IDR, want the standby live",
			g.gauge("main"), g.gauge("backup"))
	}

	g.clock.Advance(switchInterval / 5)
	at := g.clock.Now()
	if !g.offer("main", "v1", true) {
		t.Fatal("the active's IDR, the unit the switch-back is made on, was discarded")
	}
	if g.offer("backup", "v1", false) {
		t.Fatal("the standby's unit at the switch instant was forwarded")
	}
	if g.returning() {
		t.Fatal("a switch-back is still pending after it was made")
	}
	g.run(2*switchWindow, "main", "backup")

	switches := g.switches()
	if len(switches) != 1 {
		t.Fatalf("%d switch events for the return, want one: %+v", len(switches), switches)
	}
	if !moved(switches[0], "backup", "main") {
		t.Fatalf("the return says Previous=%q Input=%q, want backup to main", switches[0].Previous, switches[0].Input)
	}
	if !switches[0].At.Equal(at) {
		t.Errorf("the return is stamped %v, want the IDR's instant %v", switches[0].At, at)
	}
	if !g.gauge("main") || g.gauge("backup") {
		t.Fatalf("input_active reads main=%v backup=%v after the return", g.gauge("main"), g.gauge("backup"))
	}
}

// TestASwitchBackToAnActiveWithNoVideoTrackIsMadeAtOnce is #825's edge 1: an
// audio-only group has no IDR to wait for, so the return is made when the
// active is believed back, on whatever evaluation reaches that.
func TestASwitchBackToAnActiveWithNoVideoTrackIsMadeAtOnce(t *testing.T) {
	g := newGroup(t, SwitchBackPreferred, pair("a1")...)
	g.believedBack()
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s once an audio-only active is believed back, want main", got)
	}
}

// TestASwitchBackOnSeveralVideoTracksIsMadeOnTheFirstIDROfAny is #825's edge 2.
// The switch is made on the first video random-access unit to arrive on any
// video track the active declared — here the second — and on nothing else: not
// an audio frame, which is random-access too, and not an undeclared track.
func TestASwitchBackOnSeveralVideoTracksIsMadeOnTheFirstIDROfAny(t *testing.T) {
	g := newGroup(t, SwitchBackPreferred, pair("v1", "v2", "a1")...)
	g.believedBack()

	g.clock.Advance(switchInterval / 5)
	if g.offer("main", "a1", true) || g.offer("main", "v2", false) || g.offer("main", "data", true) {
		t.Fatal("a unit that is not a declared video track's random-access unit made the switch-back")
	}
	if !g.offer("main", "v2", true) {
		t.Fatal("the second video track's IDR, the first of any to arrive, did not make the switch-back")
	}
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s after the active's first IDR, want main", got)
	}
}

// TestAReturningLegThatStopsQualifyingBeforeItsIDRLeavesTheChannelOnTheStandby
// is #825's edge 3: the pending switch-back is abandoned, the standby keeps the
// channel, and the return has to be believed afresh — an IDR arriving the
// moment the leg is back, while the verdict is still held by the hysteresis
// spacing, does not make it.
func TestAReturningLegThatStopsQualifyingBeforeItsIDRLeavesTheChannelOnTheStandby(t *testing.T) {
	for _, stop := range []struct {
		name string
		do   func(g *group)
	}{
		{"its socket closes", func(g *group) {
			g.clock.Advance(switchInterval)
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
			g.deliver("backup")
			g.clock.Advance(switchInterval)
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceReconnected, At: g.clock.Now()})
		}},
		{"it goes quiet", func(g *group) { g.run(switchSilence+switchInterval, "backup") }},
	} {
		t.Run(stop.name, func(t *testing.T) {
			g := newGroup(t, SwitchBackPreferred, pair("v1", "a1")...)
			g.believedBack()
			stop.do(g)
			if g.returning() {
				t.Fatal("the switch-back is still pending after the active stopped qualifying")
			}
			if g.offer("main", "v1", true) {
				t.Fatal("the active's IDR was forwarded after it stopped qualifying")
			}
			g.run(switchWindow/2, "main", "backup")
			if g.offer("main", "v1", true) {
				t.Fatal("the active's IDR made a return inside the window it has to be believed again over")
			}
			if got := g.live(); got != "backup" {
				t.Fatalf("live leg is %s, want the standby kept", got)
			}
			if got := g.switches(); len(got) != 0 {
				t.Fatalf("%d switch events after the failover, want none: %+v", len(got), got)
			}

			// Believed afresh, it returns on its next IDR.
			g.run(switchWindow, "main", "backup")
			if !g.offer("main", "v1", true) {
				t.Fatal("the active's IDR did not make the switch-back once it was believed again")
			}
		})
	}
}

// TestACMAFIngestLegsSwitchBackDoesNotWaitAnExtraFragment is #825's edge 4. A
// CMAF-Ingest door's fragment opens on an IDR, and every unit of it carries the
// POST's one arrival. A return believed on a fragment's first unit is made on
// that unit; one believed between fragments, on a heartbeat or the standby's
// unit, is made on the next fragment's first unit and stamped at its arrival.
// Neither waits for the fragment after.
func TestACMAFIngestLegsSwitchBackDoesNotWaitAnExtraFragment(t *testing.T) {
	for _, shape := range []struct {
		name          string
		step          time.Duration
		every         int
		onTheFragment bool
	}{
		// The window is 6 s from the active's first fragment, a whole number of
		// 0.75 s fragments: the return is believed on a fragment's own IDR.
		{"believed on the fragment", 250 * time.Millisecond, 3, true},
		// 0.8 s fragments: 6 s falls half-way between two.
		{"believed between fragments", 200 * time.Millisecond, 4, false},
	} {
		t.Run(shape.name, func(t *testing.T) {
			g := newGroup(t, SwitchBackPreferred, pair("v1", "a1")...)
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})

			believed := func() bool {
				g.arbiter.mu.Lock()
				defer g.arbiter.mu.Unlock()
				return !g.arbiter.down("main")
			}
			fragment := []struct {
				track api.TrackID
				ra    bool
			}{{"v1", true}, {"v1", false}, {"v1", false}, {"a1", true}}
			for i := 1; i < 200; i++ {
				g.clock.Advance(shape.step)
				if i%shape.every == 1 {
					before := believed()
					for j, unit := range fragment {
						if !g.offer("main", unit.track, unit.ra) {
							continue
						}
						if j != 0 {
							t.Fatalf("the switch-back was made on the fragment's unit %d, not its IDR", j)
						}
						if before == shape.onTheFragment {
							t.Fatalf("believed before this fragment = %v, want %v: the switch-back "+
								"waited a fragment past the return", before, !shape.onTheFragment)
						}
						switches := g.switches()
						if len(switches) != 2 || !switches[1].At.Equal(g.clock.Now()) {
							t.Fatalf("want the return stamped at the fragment's arrival %v, got %+v",
								g.clock.Now(), switches)
						}
						return
					}
				}
				g.deliver("backup")
				g.arbiter.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: g.clock.Now()})
			}
			t.Fatal("no switch-back")
		})
	}
}

// The switch on one clock (#763, #742 item 1's option c). A pair fed by one
// encoder over two paths carries the same DTS on both legs, so a switch
// continues the anchor in force and the trunk has to carry every instant once,
// in order: a standby a unit ahead has had the unit after the active's last
// discarded, one a unit behind delivers again a unit the trunk carried, and the
// packager cuts the rest of the position at either (GEN-8). These drive each
// leg's forwarder by hand, one unit at a time, so every interleaving of the
// switch with the two legs' units is a case and not a race.

// trunkRig is the trunk edge of a group, driven unit by unit.
type trunkRig struct {
	g    *group
	cont *continuity
	out  chan api.MediaUnit
	legs map[string]*legForwarder
	sets map[string]*api.ParamSets
}

// forward builds a forwarder per leg over one continuity, as merge does, and
// gives each leg the parameter sets its first unit announces.
func (g *group) forward(sets map[string]*api.ParamSets) *trunkRig {
	f := &trunkRig{
		g: g, cont: newContinuity(g.arbiter.window()), out: make(chan api.MediaUnit, 1024),
		legs: map[string]*legForwarder{}, sets: sets,
	}
	for _, name := range []string{"main", "backup"} {
		f.legs[name] = &legForwarder{
			ctx: g.t.Context(), name: name, out: f.out, to: report{to: g.reporter},
			waiting: new(atomic.Int64), decide: g.arbiter, cont: f.cont, door: name,
		}
	}
	return f
}

// shape is how a leg's PTS sit against its DTS.
type shape func(dts int64) int64

// presentedInOrder is a stream with no B-frames: PTS is DTS.
func presentedInOrder(dts int64) int64 { return dts }

// withBFrames reorders presentation as I P B B over decode order, so PTS is
// not monotonic and only DTS orders the stream.
func withBFrames(dts int64) int64 { return dts + [4]int64{0, 3, 1, 2}[dts%4] }

// take hands a leg one video unit at the clock's instant. A DTS below one is a
// unit the leg has not reached yet, and nothing is sent.
func (f *trunkRig) take(leg string, dts int64, pts shape, randomAccess bool) {
	if dts < 1 {
		return
	}
	unit := api.MediaUnit{
		TrackID: "v1", DTS: dts, PTS: pts(dts), RandomAccess: randomAccess, ArrivalTS: f.g.clock.Now(),
		Payload: []byte(leg),
	}
	if f.legs[leg].announced == nil {
		unit.ParamSets = f.sets[leg]
	}
	f.legs[leg].take(unit)
}

// carried is everything the trunk has carried so far.
func (f *trunkRig) carried() []api.MediaUnit {
	var units []api.MediaUnit
	for {
		select {
		case unit := <-f.out:
			units = append(units, unit)
		default:
			return units
		}
	}
}

func dtsOf(units []api.MediaUnit) []int64 {
	out := make([]int64, len(units))
	for i, unit := range units {
		out[i] = unit.DTS
	}
	return out
}

// run delivers n steps of both legs, the standby lead units ahead of the
// active (behind, when lead is negative), from the active's DTS next, and
// returns the active's next DTS.
func (f *trunkRig) run(n int, next, lead int64, pts shape, legs ...string) int64 {
	for range n {
		f.g.clock.Advance(switchInterval)
		for _, leg := range legs {
			dts := next
			if leg == "backup" {
				dts += lead
			}
			f.take(leg, dts, pts, false)
		}
		next++
	}
	return next
}

// failover is the active lost at a step's end, the standby lead units ahead of
// it, and returns what the trunk carried. In codeOrder the loss is reported
// right after the active's last unit was sent and reaches the arbiter before
// that unit is decided (#466's race): the standby's unit of the same step has
// been decided, held, and the active's is decided after the switch. Otherwise
// the loss lands mid-gap, after both.
func failover(t *testing.T, lead int64, codeOrder bool, pts shape) []api.MediaUnit {
	t.Helper()
	g := newGroup(t, SwitchBackManual)
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
	next := f.run(5, 1, lead, pts, "main", "backup")
	g.clock.Advance(switchInterval)
	lost := api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()}
	if codeOrder {
		f.take("backup", next+lead, pts, false)
		g.arbiter.observed("main", lost)
		f.take("main", next, pts, false)
	} else {
		f.take("main", next, pts, false)
		f.take("backup", next+lead, pts, false)
		g.arbiter.observed("main", lost)
	}
	next++
	f.run(5, next, lead, pts, "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s after the active was lost, want backup", got)
	}
	if got := g.recurrences(); len(got) != 0 {
		t.Errorf("open_origin_ingest_dts_recurrences_total read %v on a failover where every DTS occurs once, "+
			"want nothing", got)
	}
	return f.carried()
}

// TestAFailoverOnOneClockCarriesEveryInstantOnceInOrder is the matrix the
// issue owes: {lockstep, standby ahead, standby behind} × {loss mid-gap, loss
// in code order} × {DTS = PTS, B-frames}. Whichever leg's unit was decided on
// whichever side of the switch, the trunk carries DTS 1 to the standby's last,
// each once and in order, and every unit's PTS is its own.
func TestAFailoverOnOneClockCarriesEveryInstantOnceInOrder(t *testing.T) {
	for _, lead := range []struct {
		name string
		by   int64
	}{{"lockstep", 0}, {"standby ahead", 1}, {"standby ahead by two", 2}, {"standby behind", -1}} {
		for _, order := range []struct {
			name      string
			codeOrder bool
		}{{"loss mid-gap", false}, {"loss in code order", true}} {
			for _, pts := range []struct {
				name  string
				shape shape
			}{{"DTS = PTS", presentedInOrder}, {"B-frames", withBFrames}} {
				t.Run(lead.name+"/"+order.name+"/"+pts.name, func(t *testing.T) {
					carried := failover(t, lead.by, order.codeOrder, pts.shape)
					last := 11 + lead.by
					var want []int64
					for dts := int64(1); dts <= last; dts++ {
						want = append(want, dts)
					}
					if got := dtsOf(carried); !slices.Equal(got, want) {
						t.Fatalf("the trunk carried DTS %v, want 1 to %d once each, in order", got, last)
					}
					for _, unit := range carried {
						if unit.PTS != pts.shape(unit.DTS) {
							t.Errorf("DTS %d carries PTS %d, want %d", unit.DTS, unit.PTS, pts.shape(unit.DTS))
						}
					}
				})
			}
		}
	}
}

// TestAUnitOnItsWayToTheTrunkIsNotSentAgainAtTheFailover: the active's socket
// can close while its last unit is claimed and not yet taken by the sink, and
// the standby then takes the channel over on what the trunk is recorded to
// carry. The unit is on the record from its claim, so the standby neither
// replays its own copy nor sends it live: every DTS is carried once. In which
// order the sink takes the two legs' sends at that instant is not held here.
func TestAUnitOnItsWayToTheTrunkIsNotSentAgainAtTheFailover(t *testing.T) {
	for _, lead := range []struct {
		name string
		by   int64
	}{{"lockstep", 0}, {"standby ahead", 1}, {"standby behind", -1}} {
		t.Run(lead.name, func(t *testing.T) {
			g := newGroup(t, SwitchBackManual)
			sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
			f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
			next := f.run(5, 1, lead.by, presentedInOrder, "main", "backup")
			g.clock.Advance(switchInterval)

			main := f.legs["main"]
			last := api.MediaUnit{TrackID: "v1", DTS: next, PTS: next, ArrivalTS: g.clock.Now(), Payload: []byte("main")}
			if _, _, _, forwards := main.claim(&last); !forwards {
				t.Fatal("the active's last unit was not claimed, so this checks nothing")
			}
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
			f.take("backup", next+lead.by, presentedInOrder, false)
			main.send(last)

			f.run(5, next+1, lead.by, presentedInOrder, "backup")
			if got := g.live(); got != "backup" {
				t.Fatalf("live leg is %s after the active was lost, want backup", got)
			}
			got := dtsOf(f.carried())
			slices.Sort(got)
			var want []int64
			for dts := int64(1); dts <= next+5+lead.by; dts++ {
				want = append(want, dts)
			}
			if !slices.Equal(got, want) {
				t.Errorf("the trunk carried DTS %v, want 1 to %d once each", got, next+5+lead.by)
			}
			if got := g.recurrences(); len(got) != 0 {
				t.Errorf("open_origin_ingest_dts_recurrences_total read %v, want nothing", got)
			}
		})
	}
}

// TestAFailoverReplaysOnlyWhatTheStandbyHeldPastTheTrunk: the standby ahead
// carries the instant after the active's last only in what it discarded, so the
// failover replays that one unit from the held window, from the standby, and
// carries its parameter sets on it: the first unit the standby forwards.
func TestAFailoverReplaysOnlyWhatTheStandbyHeldPastTheTrunk(t *testing.T) {
	carried := failover(t, 1, false, presentedInOrder)
	first := slices.IndexFunc(carried, func(u api.MediaUnit) bool { return string(u.Payload) == "backup" })
	if first < 0 || carried[first].DTS != 7 {
		t.Fatalf("the standby's first forwarded unit is %v, want the DTS 7 it held past the active's 6",
			dtsOf(carried[max(first, 0):]))
	}
	if carried[first].ParamSets == nil {
		t.Error("the replayed unit, the standby's first on the trunk, does not carry its parameter sets")
	}
}

// TestATwoEncoderPairIsStillReAnchored: two encoders are two clocks, so the
// standby's DTS never meet the trunk's. Nothing it held is replayed and
// nothing it sends is skipped: the trunk carries the active's media to the
// switch and the standby's from it, and the step between them is TIME-8's
// re-anchor, as it was before #763.
func TestATwoEncoderPairIsStillReAnchored(t *testing.T) {
	const otherClock = 1 << 40
	carried := failover(t, otherClock, false, presentedInOrder)
	want := []int64{1, 2, 3, 4, 5, 6}
	for dts := int64(7); dts <= 11; dts++ {
		want = append(want, dts+otherClock)
	}
	if got := dtsOf(carried); !slices.Equal(got, want) {
		t.Fatalf("the trunk carried DTS %v, want the active's 1 to 6 and then the standby's live units "+
			"from the switch, %v", got, want)
	}
}

// TestAGenlockedPairIsContinuedNotReAnchored is the risk the user accepted
// (#742's decision, risk 1): two encoders genlocked to one timeline carry the
// same DTS with their own bytes, and where they describe their media with the
// same sets they are continued by DTS like one encoder over two paths, not
// re-anchored.
func TestAGenlockedPairIsContinuedNotReAnchored(t *testing.T) {
	g := newGroup(t, SwitchBackManual)
	f := g.forward(map[string]*api.ParamSets{
		"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
		"backup": {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
	})
	next := f.run(6, 1, 1, presentedInOrder, "main", "backup")
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	f.run(5, next, 1, presentedInOrder, "backup")

	carried := f.carried()
	want := []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	if got := dtsOf(carried); !slices.Equal(got, want) {
		t.Fatalf("the trunk carried DTS %v, want %v: the genlocked standby continued by DTS", got, want)
	}
	if got := carried[6]; string(got.Payload) != "backup" || got.ParamSets != f.sets["backup"] {
		t.Fatalf("DTS 7 came from %s carrying %v, want the standby's replayed unit carrying its own sets",
			got.Payload, got.ParamSets)
	}
}

// TestAFailoverThatChangesTheConfigurationReplaysNothing is #855's gate
// finding: a genlocked pair whose SPS differ (#762's lane) fails over into a
// Configuration of its own. A unit replayed from the held window would open
// that Configuration on media from before the switch, in a position the
// Configuration being left had already concealed and published, so a takeover
// whose sets differ from the trunk's forwards the standby's live units only, as
// before #763, and the first of them carries its sets.
func TestAFailoverThatChangesTheConfigurationReplaysNothing(t *testing.T) {
	g := newGroup(t, SwitchBackManual)
	f := g.forward(map[string]*api.ParamSets{
		"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
		"backup": {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68}}},
	})
	next := f.run(6, 1, 1, presentedInOrder, "main", "backup")
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	f.run(5, next, 1, presentedInOrder, "backup")

	carried := f.carried()
	if got := fromLeg(carried, "backup", ""); !slices.Equal(got, span(8, 12)) {
		t.Fatalf("the standby forwarded DTS %v, want its live units 8 to 12 and nothing it held", got)
	}
	if got := carried[6]; got.ParamSets != f.sets["backup"] {
		t.Fatalf("the standby's first forwarded unit carries %v, want its own sets", got.ParamSets)
	}
}

// TestAFailoverThatChangesTheConfigurationOpensItOnTheStandbysIDR is #855's
// third review (Q1): #762's locked pair fails over at once, the standby two
// units behind, and its IDR is at an instant the trunk already carried from the
// active. Skipped as a repeat, it left the new Configuration to open on a
// P-frame, with no head to decode from (#719). A takeover that changes the
// Configuration stops skipping a video track at its random-access unit, so the
// standby's units are forwarded from its IDR, as before #763.
func TestAFailoverThatChangesTheConfigurationOpensItOnTheStandbysIDR(t *testing.T) {
	g := newGroup(t, SwitchBackManual, pair("v1")...)
	f := g.forward(map[string]*api.ParamSets{
		"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
		"backup": {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68}}},
	})
	idr := func(dts int64) bool { return dts%6 == 1 }
	for d := int64(1); d <= 8; d++ {
		g.clock.Advance(switchInterval)
		f.take("main", d, presentedInOrder, idr(d))
		f.take("backup", d-2, presentedInOrder, idr(d-2))
	}
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	for d := int64(7); d <= 12; d++ {
		g.clock.Advance(switchInterval)
		f.take("backup", d, presentedInOrder, idr(d))
	}

	carried := f.carried()
	if got := fromLeg(carried, "backup", ""); !slices.Equal(got, span(7, 12)) {
		t.Fatalf("the standby forwarded DTS %v, want its IDR at 7 and every unit after it", got)
	}
	if got := carried[8]; !got.RandomAccess || got.ParamSets != f.sets["backup"] {
		t.Fatalf("the standby's first forwarded unit is DTS %d random-access=%v carrying %v, want its IDR "+
			"carrying its own sets", got.DTS, got.RandomAccess, got.ParamSets)
	}
	if got := g.recurrences(); len(got) != 0 {
		t.Errorf("open_origin_ingest_dts_recurrences_total read %v, want nothing: the IDR at DTS 7 opens the "+
			"standby's Configuration, and its DTS 8 continues it (#1096)", got)
	}
}

// TestARecurrenceBelowAConfigurationsOpeningIsCounted is #1096's review
// finding 1. A takeover that changes the Configuration opens it on the
// standby's IDR, at DTS 5, which the trunk never carried; the standby's encoder
// then restarts to base 1 inside the window. Its DTS 1 to 3 are ones the trunk
// carried from the active before the opening, so they recur: the opening
// excuses what continues it, DTS at or past its own, and nothing below.
func TestARecurrenceBelowAConfigurationsOpeningIsCounted(t *testing.T) {
	g := newGroup(t, SwitchBackManual, pair("v1")...)
	f := g.forward(map[string]*api.ParamSets{
		"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
		"backup": {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68}}},
	})
	idr := func(dts int64) bool { return dts%4 == 1 }
	for d := int64(1); d <= 4; d++ {
		g.clock.Advance(switchInterval)
		f.take("main", d, presentedInOrder, idr(d))
		f.take("backup", d-2, presentedInOrder, idr(d-2))
	}
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	for _, d := range []int64{3, 4, 5, 6, 1, 2, 3} {
		g.clock.Advance(switchInterval)
		f.take("backup", d, presentedInOrder, idr(d))
	}
	if got, want := dtsOf(f.carried()), []int64{1, 2, 3, 4, 5, 6, 1, 2, 3}; !slices.Equal(got, want) {
		t.Fatalf("the trunk carried DTS %v, want %v: the standby opens on its IDR at 5 and restarts to 1", got, want)
	}
	if got, want := g.recurrences(), map[string]map[api.TrackID]int{"backup": {"v1": 3}}; !sameRecurrences(got, want) {
		t.Errorf("open_origin_ingest_dts_recurrences_total read %v, want %v: DTS 1 to 3 recur below the opening",
			got, want)
	}
}

// switchBack fails the active over, runs both legs, standby lead units ahead,
// until the active is believed back, and then hands the arbiter the active's
// IDR at DTS idr together with the standby's unit of the same instant, in the
// order given. It returns the trunk's units from the active, and what the
// active's door counted.
func switchBack(t *testing.T, lead int64, idrFirst bool, sets map[string]*api.ParamSets) ([]api.MediaUnit, int) {
	t.Helper()
	g := newGroup(t, SwitchBackPreferred, pair("v1")...)
	f := g.forward(sets)
	next := f.run(4, 1, lead, presentedInOrder, "main", "backup")
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	next = f.run(int(switchWindow/switchInterval)+2, next, lead, presentedInOrder, "main", "backup")
	if !g.returning() {
		t.Fatal("the active is not believed back")
	}
	f.carried()

	g.clock.Advance(switchInterval)
	if idrFirst {
		f.take("main", next, presentedInOrder, true)
		f.take("backup", next+lead, presentedInOrder, false)
	} else {
		f.take("backup", next+lead, presentedInOrder, false)
		f.take("main", next, presentedInOrder, true)
	}
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s after the active's IDR, want main", got)
	}
	f.run(3, next+1, lead, presentedInOrder, "main", "backup")
	var fromMain []api.MediaUnit
	for _, unit := range f.carried() {
		if string(unit.Payload) == "main" {
			fromMain = append(fromMain, unit)
		}
	}
	if got := g.recurrences(); len(got) != 0 {
		t.Errorf("open_origin_ingest_dts_recurrences_total read %v on a switch-back, want nothing: the IDR a "+
			"switch-back that changes the Configuration opens on, and what follows it, are not recurrences", got)
	}
	return fromMain, g.counted("main")
}

// TestASwitchBackOnOneClockStartsAtTheIDRAndReplaysNothingBeforeIt is #825's
// make-before-break meeting #763. A switch-back is made on the returning
// leg's IDR, so it starts there: with the standby behind, the unit the active
// carried just before its IDR was discarded and stays discarded, counted on
// its door as the instant nothing carried (#920), and the IDR is the first unit
// the active forwards, carrying its sets.
func TestASwitchBackOnOneClockStartsAtTheIDRAndReplaysNothingBeforeIt(t *testing.T) {
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	fromMain, counted := switchBack(t, -1, true, map[string]*api.ParamSets{"main": sets, "backup": sets})
	if counted != 1 {
		t.Errorf("the active's door counted %d, want the one unit before its IDR that nothing carried", counted)
	}
	if len(fromMain) == 0 || !fromMain[0].RandomAccess {
		t.Fatalf("the active's first forwarded unit after the switch-back is %v, want its IDR", dtsOf(fromMain))
	}
	if fromMain[0].ParamSets == nil {
		t.Error("the IDR the switch-back is made on does not carry the active's parameter sets")
	}
	if got := dtsOf(fromMain); !slices.Equal(got, []int64{19, 20, 21, 22}) {
		t.Fatalf("the active forwarded DTS %v after the switch-back, want its IDR at 19 and what follows", got)
	}
}

// TestASwitchBackBehindTheTrunkSkipsTheRepeatsWhenTheSetsAgree: with the
// standby ahead, the trunk already carries the instant of the active's IDR and
// the one after it. The leg describes its media with the sets the trunk carries,
// so the IDR opens no Configuration: it and the next unit are repeats, skipped,
// and the active continues the trunk from the instant after. Nothing it held
// was an instant the trunk went without, so its door counts nothing.
func TestASwitchBackBehindTheTrunkSkipsTheRepeatsWhenTheSetsAgree(t *testing.T) {
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	fromMain, counted := switchBack(t, 1, false, map[string]*api.ParamSets{"main": sets, "backup": sets})
	if counted != 0 {
		t.Errorf("the active's door counted %d, want nothing: the trunk carried every instant it held", counted)
	}
	if got := dtsOf(fromMain); !slices.Equal(got, []int64{21, 22}) {
		t.Fatalf("the active forwarded DTS %v after the switch-back, want 21 and 22: the trunk carried "+
			"the standby's 19 and 20", got)
	}
}

// TestASwitchBackWhoseSetsDifferStillOpensOnItsIDR: a genlocked pair whose
// SPS differ (#762's lane) switches back into a Configuration of its own, and
// that Configuration has to open on the IDR (#825) even where the trunk already
// carries its instant. The IDR is forwarded, with the active's sets.
func TestASwitchBackWhoseSetsDifferStillOpensOnItsIDR(t *testing.T) {
	fromMain, _ := switchBack(t, 1, false, map[string]*api.ParamSets{
		"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
		"backup": {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68}}},
	})
	if len(fromMain) == 0 || !fromMain[0].RandomAccess || fromMain[0].DTS != 19 {
		t.Fatalf("the active forwarded DTS %v after the switch-back, want its IDR at 19 first", dtsOf(fromMain))
	}
	if fromMain[0].ParamSets == nil || fromMain[0].ParamSets.Records[0][1] != 0x64 {
		t.Fatalf("the IDR carries %v, want the active's own sets", fromMain[0].ParamSets)
	}
}

// fromLeg is the DTS of the units the trunk carried from one leg, on one track
// or, with an empty track, on every track.
func fromLeg(units []api.MediaUnit, leg string, track api.TrackID) []int64 {
	var dts []int64
	for _, unit := range units {
		if string(unit.Payload) == leg && (track == "" || unit.TrackID == track) {
			dts = append(dts, unit.DTS)
		}
	}
	return dts
}

func span(from, to int64) []int64 {
	var dts []int64
	for d := from; d <= to; d++ {
		dts = append(dts, d)
	}
	return dts
}

// TestAnEncoderRestartedAcrossAFailoverIsForwardedWhole is the review of PR
// #855's first probe. The encoder behind a one-encoder pair restarts across a
// failover, so the standby's new timeline starts near zero, far below every DTS
// the trunk carried. None of it repeats a unit the trunk carried, so all of it
// is forwarded: skipping by "at or below the trunk's last DTS" dropped every unit
// of the new timeline, for as long as the encoder had been up.
func TestAnEncoderRestartedAcrossAFailoverIsForwardedWhole(t *testing.T) {
	for _, silence := range []time.Duration{switchInterval, 60 * time.Second} {
		t.Run("restarted "+silence.String()+" after the failover", func(t *testing.T) {
			g := newGroup(t, SwitchBackManual)
			sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
			f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
			f.run(5, 100000, 0, presentedInOrder, "main", "backup")
			g.clock.Advance(switchInterval)
			g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
			f.carried()
			g.clock.Advance(silence)
			f.run(40, 1, 0, presentedInOrder, "backup")
			if got := fromLeg(f.carried(), "backup", ""); !slices.Equal(got, span(1, 40)) {
				t.Fatalf("the trunk carried %v of the restarted standby's DTS 1 to 40, want all of them", got)
			}
		})
	}
}

// TestATimestampWrapAtAFailoverIsForwarded is the review's second probe: the
// 33-bit MPEG-TS clock wraps just after the active's last unit, with the standby
// behind. The standby's repeat of the active's last unit is skipped, and every
// wrapped unit after it is forwarded.
func TestATimestampWrapAtAFailoverIsForwarded(t *testing.T) {
	g := newGroup(t, SwitchBackManual)
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
	const wrap = int64(1) << 33
	f.run(5, wrap-5, -1, presentedInOrder, "main", "backup")
	g.clock.Advance(switchInterval)
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	f.carried()
	g.clock.Advance(switchInterval)
	f.take("backup", wrap-1, presentedInOrder, false)
	f.run(20, 1, 0, presentedInOrder, "backup")
	if got := fromLeg(f.carried(), "backup", ""); !slices.Equal(got, span(1, 20)) {
		t.Fatalf("the trunk carried %v from the standby across the wrap, want its repeat of the active's last "+
			"unit skipped and the wrapped DTS 1 to 20 forwarded", got)
	}
}

// TestASwitchBackReplaysTheReturningLegsAudioButNoVideoBeforeItsIDR is #825
// meeting #763 on a leg with audio. The switch-back is made on the active's
// IDR, so no video it sent before the IDR goes on air. Audio is not what the
// switch waits for: with the standby behind, the active's audio that arrived
// ahead of its IDR is past what the trunk carried, and is replayed, so the
// audio track carries every instant once. Before, that audio was a hole — the
// review's third probe, and the 464 ms of a-main the live lane measured.
func TestASwitchBackReplaysTheReturningLegsAudioButNoVideoBeforeItsIDR(t *testing.T) {
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	carried, i := switchBackWithAudio(t, map[string]*api.ParamSets{"main": sets, "backup": sets})
	if got := fromLeg(carried, "main", "v1"); !slices.Equal(got, span(i, i+3)) {
		t.Errorf("the active's video on the trunk is %v, want its IDR at %d first and nothing before it", got, i)
	}
	var audio []int64
	for _, unit := range carried {
		if unit.TrackID == "a1" {
			audio = append(audio, unit.DTS)
		}
	}
	if !slices.Equal(audio, span(i-1, i+6)) {
		t.Errorf("the trunk's audio across the switch-back is %v, want every instant %d to %d once", audio, i-1, i+6)
	}
}

// TestASwitchBackThatChangesTheConfigurationReplaysNoAudio is the switch-back
// half of #855's second review, which only a failover proved (#855's third
// review): #762's locked pair, with audio, switches back into a Configuration
// of its own. The audio the active sent ahead of its IDR is held as before, and
// a held unit would open the Configuration on media from before the switch, so
// none of it is replayed: the active's audio starts with its first live unit
// after the IDR, as before #763.
func TestASwitchBackThatChangesTheConfigurationReplaysNoAudio(t *testing.T) {
	carried, i := switchBackWithAudio(t, map[string]*api.ParamSets{
		"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
		"backup": {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68}}},
	})
	if got := fromLeg(carried, "main", "v1"); !slices.Equal(got, span(i, i+3)) {
		t.Errorf("the active's video on the trunk is %v, want its IDR at %d first", got, i)
	}
	if got := fromLeg(carried, "main", "a1"); !slices.Equal(got, span(i+4, i+6)) {
		t.Errorf("the active's audio on the trunk is %v, want only its live units %d to %d: nothing it held "+
			"before the IDR", got, i+4, i+6)
	}
}

// switchBackWithAudio runs a pair with a video and an audio track, the standby
// one step behind, through a failover and a switch-back made on the active's IDR
// at the returned instant, with the active's audio for that instant and the
// three after it arriving ahead of the IDR. It returns what the trunk carried
// from just before the switch-back on. Each leg's video announces its own sets.
func switchBackWithAudio(t *testing.T, sets map[string]*api.ParamSets) ([]api.MediaUnit, int64) {
	t.Helper()
	g := newGroup(t, SwitchBackPreferred, pair("v1", "a1")...)
	f := g.forward(sets)
	put := func(leg string, track api.TrackID, dts int64, randomAccess bool) {
		unit := api.MediaUnit{TrackID: track, DTS: dts, PTS: dts, RandomAccess: randomAccess,
			ArrivalTS: g.clock.Now(), Payload: []byte(leg)}
		if track == "v1" && f.legs[leg].announced["v1"] == nil {
			unit.ParamSets = sets[leg]
		}
		f.legs[leg].take(unit)
	}
	// The standby one step behind the active on both tracks.
	step := func(i int64) {
		g.clock.Advance(switchInterval)
		put("main", "v1", i, false)
		put("main", "a1", i, false)
		if i > 1 {
			put("backup", "v1", i-1, false)
			put("backup", "a1", i-1, false)
		}
	}
	i := int64(1)
	for ; i <= 4; i++ {
		step(i)
	}
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	for range int(switchWindow/switchInterval) + 2 {
		step(i)
		i++
	}
	if !g.returning() {
		t.Fatal("the active is not believed back")
	}
	f.carried()

	// The standby delivers instant i-1; the active's audio for i to i+3 arrives
	// ahead of its IDR at i, on which the switch-back is made.
	g.clock.Advance(switchInterval)
	put("backup", "v1", i-1, false)
	put("backup", "a1", i-1, false)
	for a := i; a <= i+3; a++ {
		put("main", "a1", a, false)
	}
	put("main", "v1", i, true)
	if got := g.live(); got != "main" {
		t.Fatalf("live leg is %s after the active's IDR, want main", got)
	}
	for n := int64(1); n <= 3; n++ {
		g.clock.Advance(switchInterval)
		put("main", "v1", i+n, false)
		put("main", "a1", i+3+n, false)
		put("backup", "v1", i+n-1, false)
		put("backup", "a1", i+n-1, false)
	}
	return f.carried(), i
}

// segmentGranular is the arbiter's thresholds on a CMAF-Ingest door on a 2 s
// grid, as the channel derives them (redundancyFor): the loss timeout the grid
// defaults to, the default hysteresis, and the silence threshold a
// segment-granular door needs, (2 - 1) + 2 x 2 = 5 s, longer than the loss
// timeout (#920).
var segmentGranular = loss.Policy{
	LossTimeout: 2 * switchSegment, Hysteresis: 5 * time.Second, Silence: switchSegment/2 + 2*switchSegment,
}

// TestTheContinuityWindowHasNoHysteresisTerm is D4.8 on #955: the window is the
// longer of the loss timeout and the silence threshold, and one silence
// threshold more for a standby ahead of the active; the hysteresis is not a
// term. On a 2 s grid at the defaults that is 5 s, where it was 6 s with the
// hysteresis's 5 s standing in for the longer, and 10 s on a segment-granular
// door, where the threshold was already the longer.
func TestTheContinuityWindowHasNoHysteresisTerm(t *testing.T) {
	plain := loss.Policy{LossTimeout: 2 * switchSegment, Hysteresis: 5 * time.Second, Silence: switchSegment / 2}
	for _, row := range []struct {
		name   string
		policy loss.Policy
		want   time.Duration
	}{
		{"a 2 s grid at the defaults", plain, 5 * time.Second},
		{"a segment-granular door", segmentGranular, 10 * time.Second},
	} {
		if got := (&arbiter{thresholds: row.policy}).window(); got != row.want {
			t.Errorf("%s: the window is %s, want %s", row.name, got, row.want)
		}
	}
}

// counted is what a leg's door edge counted.
func (g *group) counted(leg string) int {
	g.reporter.mu.Lock()
	defer g.reporter.mu.Unlock()
	return g.reporter.drops[leg]
}

// silentFailover runs both legs, the standby lead units ahead, until the active
// goes silent, and then the standby alone until the arbiter switches on that
// silence and three steps past it, with a heartbeat at every step as a branch's
// ticker gives the merge. It returns what the trunk carried and the active's
// last DTS.
func silentFailover(f *trunkRig, lead int64) ([]api.MediaUnit, int64) {
	g := f.g
	g.t.Helper()
	heartbeat := func() {
		g.arbiter.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: g.clock.Now()})
	}
	next := int64(1)
	for range 6 {
		next = f.run(1, next, lead, presentedInOrder, "main", "backup")
		heartbeat()
	}
	last := next - 1
	for g.live() != "backup" {
		if next > last+int64(3*switchTimeout/switchInterval)+int64(g.arbiter.window()/switchInterval) {
			g.t.Fatal("no failover on the active's silence")
		}
		next = f.run(1, next, lead, presentedInOrder, "backup")
		heartbeat()
	}
	for range 3 {
		next = f.run(1, next, lead, presentedInOrder, "backup")
	}
	return f.carried(), last
}

// TestAFailoverOnSilenceContinuesEveryInstantOnce is the failover a datagram
// transport, and CMAF-Ingest, makes: nothing reports the active gone, so the
// arbiter switches once it has been silent for its detection delay, which on a
// segment-granular door is the silence threshold and not the loss timeout
// (#920). By then the trunk's last unit is that delay old, and the standby's
// copy of it older still when the standby is ahead. Continuity's window covers
// both, so the standby in step, behind or ahead still holds the copy, and the
// failover continues from it: every instant once, in order, and nothing counted
// on either door. A window of one loss timeout let the copy go, replayed
// nothing, and discarded the standby's media up to the switch uncounted.
func TestAFailoverOnSilenceContinuesEveryInstantOnce(t *testing.T) {
	for _, thresholds := range []struct {
		name   string
		policy loss.Policy
	}{{"silence under the loss timeout", switchPolicy}, {"a segment-granular door", segmentGranular}} {
		for _, lead := range []struct {
			name string
			by   int64
		}{
			{"standby behind by more than a step", -2}, {"lockstep", 0}, {"standby ahead", 1},
			{"standby ahead by more than a step", 2},
		} {
			t.Run(thresholds.name+"/"+lead.name, func(t *testing.T) {
				g := newGroupUnder(t, thresholds.policy, SwitchBackManual)
				sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
				f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
				carried, _ := silentFailover(f, lead.by)
				got := dtsOf(carried)
				if !slices.Equal(got, span(1, got[len(got)-1])) {
					t.Fatalf("the trunk carried DTS %v, want every instant once, in order", got)
				}
				if main, backup := g.counted("main"), g.counted("backup"); main+backup != 0 {
					t.Fatalf("the doors counted main %d and backup %d, want nothing: nothing was lost", main, backup)
				}
			})
		}
	}
}

// TestAStandbyHoldsOnlyFromItsCopyOfTheTrunksLastUnit is #969's bound. With
// both legs healthy, what the standby holds is its copy of the trunk's last
// unit and what it holds past or behind it, and not a window of its media: on
// a CMAF-Ingest door every held payload is a view into its fragment's mdat,
// so a held window kept that many fragments alive.
func TestAStandbyHoldsOnlyFromItsCopyOfTheTrunksLastUnit(t *testing.T) {
	for _, lead := range []struct {
		name string
		by   int64
	}{{"standby behind by two", -2}, {"lockstep", 0}, {"standby ahead", 1}, {"standby ahead by two", 2}} {
		t.Run(lead.name, func(t *testing.T) {
			g := newGroup(t, SwitchBackManual)
			sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
			f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
			steps := 3 * int(g.arbiter.window()/switchInterval)
			f.run(steps, 1, lead.by, presentedInOrder, "main", "backup")
			// The copy of the trunk's last, the units past or behind it, and the
			// one the standby sent in the step after the trunk's.
			if got, most := len(f.cont.kept["backup"]), int(max(lead.by, -lead.by))+2; got > most {
				t.Fatalf("the standby holds %d units after %d steps, want at most %d", got, steps, most)
			}
		})
	}
}

// TestAStandbyAheadOfAnEncoderRestartedTwiceStillHoldsItsCopy is #979's first
// review finding. The encoder restarts twice within a window to the same DTS
// base, and the standby two units ahead is already in the third life: its
// newest unit repeats a DTS the trunk carried in the second. That unit is not
// the standby's copy of the trunk's last unit, which it holds two units
// earlier, so the prune keeps the copy, and the failover replays the two units
// past it, as takeOver anchors on the copy.
func TestAStandbyAheadOfAnEncoderRestartedTwiceStillHoldsItsCopy(t *testing.T) {
	const lead = 2
	dts := func(content int64) int64 {
		switch {
		case content < 10:
			return 1000 + content
		case content < 14:
			return content - 9 // the second life, from 1
		default:
			return content - 13 // the third, from 1 again
		}
	}
	g := newGroup(t, SwitchBackManual)
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
	for content := int64(1); content <= 13; content++ {
		g.clock.Advance(switchInterval)
		f.take("main", dts(content), presentedInOrder, false)
		f.take("backup", dts(content+lead), presentedInOrder, false)
	}
	g.clock.Advance(switchInterval)
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	for content := int64(14); content <= 18; content++ {
		f.take("backup", dts(content+lead), presentedInOrder, false)
		g.clock.Advance(switchInterval)
	}
	if got := fromLeg(f.carried(), "backup", ""); len(got) < 2 || !slices.Equal(got[:2], []int64{1, 2}) {
		t.Fatalf("the standby forwarded %v, want the DTS 1 and 2 it held past its copy of the active's last "+
			"(DTS 4) first", got)
	}
	// The key was not a key: the trunk carried DTS 1 and 2 of the second life
	// inside the window, and forwards them again from the third (#1096).
	if got, want := g.recurrences(), map[string]map[api.TrackID]int{"backup": {"v1": 2}}; !sameRecurrences(got, want) {
		t.Errorf("open_origin_ingest_dts_recurrences_total read %v, want %v: the replayed DTS 1 and 2 recur", got, want)
	}
}

// TestATakeoverHoldingTwoCopiesOfTheTrunksLastUnitIsCounted is #1096's second
// reading. The encoder restarts to the same base just before the active goes
// silent, and again in the silence before the arbiter switches on it, so the
// standby holds two copies of the trunk's last DTS: the takeover continues from
// the newest, and nothing it forwards repeats a DTS the trunk carried, so only
// the copies say the key was not a key.
func TestATakeoverHoldingTwoCopiesOfTheTrunksLastUnitIsCounted(t *testing.T) {
	g := newGroup(t, SwitchBackManual)
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
	heartbeat := func() {
		g.arbiter.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: g.clock.Now()})
	}
	// The first life, then the second from DTS 1, both legs in step, and the
	// active silent after the second life's DTS 2.
	for _, dts := range []int64{1001, 1002, 1003, 1004, 1, 2} {
		g.clock.Advance(switchInterval)
		f.take("main", dts, presentedInOrder, false)
		f.take("backup", dts, presentedInOrder, false)
		heartbeat()
	}
	// The third life, from DTS 1 again, on the standby alone, until three
	// steps past the switch on the active's silence.
	dts, past := int64(1), 0
	for past < 3 {
		if dts > int64(3*switchTimeout/switchInterval) {
			t.Fatal("no failover on the active's silence")
		}
		if g.live() == "backup" {
			past++
		}
		g.clock.Advance(switchInterval)
		f.take("backup", dts, presentedInOrder, false)
		dts++
		heartbeat()
	}
	if got := fromLeg(f.carried(), "backup", ""); len(got) == 0 || got[0] != 3 {
		t.Fatalf("the standby forwarded %v, want it to continue from its newest copy of DTS 2, at 3", got)
	}
	if got, want := g.recurrences(), map[string]map[api.TrackID]int{"backup": {"v1": 1}}; !sameRecurrences(got, want) {
		t.Errorf("open_origin_ingest_dts_recurrences_total read %v, want %v: the standby held two copies of "+
			"the trunk's last DTS", got, want)
	}
}

// recurrences is what open_origin_ingest_dts_recurrences_total read, per input
// and track (#1096).
func (g *group) recurrences() map[string]map[api.TrackID]int {
	g.reporter.mu.Lock()
	defer g.reporter.mu.Unlock()
	out := map[string]map[api.TrackID]int{}
	for input, byTrack := range g.reporter.recurrences {
		out[input] = maps.Clone(byTrack)
	}
	return out
}

func sameRecurrences(a, b map[string]map[api.TrackID]int) bool {
	return maps.EqualFunc(a, b, maps.Equal)
}

// fragments delivers steps whole fragments of n units each, every unit of a
// fragment at one arrival as a CMAF-Ingest door hands them over, the standby's
// a fragment ahead of the active's and first, and returns the active's next
// DTS.
func (f *trunkRig) fragments(steps, n int, next int64, legs ...string) int64 {
	for range steps {
		f.g.clock.Advance(switchInterval)
		for _, leg := range legs {
			from := next
			if leg == "backup" {
				from += int64(n)
			}
			for dts := from; dts < from+int64(n); dts++ {
				f.take(leg, dts, presentedInOrder, dts == from)
			}
		}
		next += int64(n)
	}
	return next
}

// TestAFailoverWithTheStandbyAFragmentAheadContinuesEveryInstantOnce is the
// fragment burst (#969): a CMAF-Ingest standby a fragment ahead has held all of
// the active's next fragment, at one arrival before the active's last unit.
// It holds that fragment and its copy of the trunk's last, about two fragments
// and not a window of them, and the failover replays the fragment: every
// instant once, in order, and nothing counted on either door.
func TestAFailoverWithTheStandbyAFragmentAheadContinuesEveryInstantOnce(t *testing.T) {
	const n = 4
	g := newGroup(t, SwitchBackManual)
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}, {0x68}}}
	f := g.forward(map[string]*api.ParamSets{"main": sets, "backup": sets})
	steps := 3 * int(g.arbiter.window()/switchInterval)
	next := f.fragments(steps, n, 1, "backup", "main")
	if got := len(f.cont.kept["backup"]); got > 2*n {
		t.Fatalf("the standby holds %d units after %d fragments, want at most two fragments' %d", got, steps, 2*n)
	}
	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	f.fragments(3, n, next, "backup")
	if got := g.live(); got != "backup" {
		t.Fatalf("live leg is %s after the active was lost, want backup", got)
	}
	got := dtsOf(f.carried())
	if !slices.Equal(got, span(1, got[len(got)-1])) || got[len(got)-1] <= next {
		t.Fatalf("the trunk carried DTS %v, want every instant once, in order, past the active's last %d", got, next-1)
	}
	if main, backup := g.counted("main"), g.counted("backup"); main+backup != 0 {
		t.Fatalf("the doors counted main %d and backup %d, want nothing: nothing was lost", main, backup)
	}
}

// TestWhatATakeoverDiscardsThatTheTrunkWentWithoutIsCountedOnItsDoor is #920's
// second half. A takeover that cannot continue the trunk by DTS discards what
// the standby held between the active's last unit and the switch, and nothing
// carried those instants: on a pair whose sets differ (#855's gate) and on two
// encoders, two clocks. Each such unit is counted once on the standby's door,
// and the instant the trunk carried from the active is not: every instant of
// the standby's from the active's last is forwarded or counted.
func TestWhatATakeoverDiscardsThatTheTrunkWentWithoutIsCountedOnItsDoor(t *testing.T) {
	const otherClock = 1 << 40
	for _, pair := range []struct {
		name   string
		clock  int64
		backup []byte
	}{{"sets that differ", 0, []byte{0x67, 0x4d}}, {"two clocks", otherClock, []byte{0x67, 0x64}}} {
		t.Run(pair.name, func(t *testing.T) {
			g := newGroupUnder(t, segmentGranular, SwitchBackManual)
			f := g.forward(map[string]*api.ParamSets{
				"main":   {Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68}}},
				"backup": {Codec: api.CodecAVC, Records: [][]byte{pair.backup, {0x68}}},
			})
			carried, last := silentFailover(f, pair.clock)
			forwarded := fromLeg(carried, "backup", "")
			if len(forwarded) == 0 {
				t.Fatal("the standby forwarded nothing")
			}
			first := forwarded[0] - pair.clock
			if got, want := g.counted("backup"), int(first-last-1); got != want || want == 0 {
				t.Fatalf("the standby's door counted %d, want the %d units it held from DTS %d to %d, "+
					"which the trunk went without", got, want, last+1, first-1)
			}
			if got := g.counted("main"); got != 0 {
				t.Fatalf("the active's door counted %d, want nothing", got)
			}
		})
	}
}

// TestCancelledTrunkCountsEachLegsHeldUnitOnItsDoor pins #887: a redundant pair
// cancelled while both legs' forwarders block on a trunk nobody reads drops the
// unit each holds, and each leg's own door counts it, once, and ingest-demux
// does not.
func TestCancelledTrunkCountsEachLegsHeldUnitOnItsDoor(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rep := &recordingReporter{}
	out := make(chan api.MediaUnit) // nobody reads: every forwarder blocks on it
	legs := make([]leg, 0, 2)
	for name, door := range map[string]string{"main": ERTMPIngestEdge, "backup": TSIngestEdge} {
		units := make(chan api.MediaUnit)
		legs = append(legs, leg{units: units, name: name, log: slog.Default(), door: door})
		go func() { units <- api.MediaUnit{TrackID: "v1", DTS: 1}; close(units) }()
	}
	done := make(chan struct{})
	go func() { merge(ctx, legs, out, report{to: rep}, "trunk", nil); close(done) }()
	// Each leg's unit is held once the trunk edge's depth reads two.
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for rep.maxDepth("trunk") < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	if got := rep.dropped(ERTMPIngestEdge); got != 1 {
		t.Errorf("ertmp-ingest counted %d, want 1", got)
	}
	if got := rep.dropped(TSIngestEdge); got != 1 {
		t.Errorf("ts-ingest counted %d, want 1", got)
	}
	if got := rep.dropped("ingest-demux"); got != 0 {
		t.Errorf("ingest-demux counted %d, want 0", got)
	}
}

// relay hands one leg's transport events to relayEvents, as that leg's relay
// goroutine does, and returns every event that reached the composite's channel
// as "kind input detail".
func (g *group) relay(name string, events ...api.SourceEvent) []string {
	from := make(chan api.SourceEvent, len(events))
	for _, event := range events {
		from <- event
	}
	close(from)
	relayEvents(leg{name: name, events: from, log: slog.New(slog.DiscardHandler)}, g.events, g.arbiter)
	var out []string
	for {
		select {
		case event := <-g.events:
			out = append(out, string(event.Kind)+" "+event.Input+" "+event.Detail)
		default:
			return out
		}
	}
}

// TestAPairSpeaksToTheChannelWithOneVoice is #1723 at the relay. A leg's Lost,
// Connected and Reconnected used to reach the channel, which latched every
// track on a standby's flap and filled them while the active still carried. The
// channel now hears the pair: the switch, a Lost when no leg carries, and a
// Reconnected when one does again, each naming the declared active whichever
// leg it was (the channel maps it to the pair's tracks).
func TestAPairSpeaksToTheChannelWithOneVoice(t *testing.T) {
	inputs := pair("v1")
	inputs[0].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: 5000}
	inputs[1].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: 5001}
	g := newGroup(t, SwitchBackManual, inputs...)
	said := func(leg string, kind api.SourceEventKind) api.SourceEvent {
		return api.SourceEvent{Kind: kind, At: g.clock.Now(), Input: leg, Detail: "udp://" + leg}
	}
	const voice = "udp://127.0.0.1:5000 input main"

	for _, step := range []struct {
		name string
		// healthy runs both legs for a window first, so each is believed up.
		healthy bool
		leg     string
		kind    api.SourceEventKind
		want    []string
	}{
		{"the standby is lost while the active carries", false, "backup", api.SourceLost, nil},
		{"the standby reconnects", false, "backup", api.SourceReconnected, nil},
		{"the active is lost and the standby takes over", true, "main", api.SourceLost,
			[]string{"switched backup from=main to=backup"}},
		{"the standby is lost too, so no leg carries", false, "backup", api.SourceLost,
			[]string{"lost main " + voice}},
		{"the standby reconnects, so a leg carries again", false, "backup", api.SourceReconnected,
			[]string{"reconnected main " + voice}},
	} {
		if step.healthy {
			g.run(switchWindow+switchInterval, "main", "backup")
		}
		g.switches()
		if got := g.relay(step.leg, said(step.leg, step.kind)); !slices.Equal(got, step.want) {
			t.Fatalf("%s: the channel heard %q, want %q", step.name, got, step.want)
		}
	}
}
