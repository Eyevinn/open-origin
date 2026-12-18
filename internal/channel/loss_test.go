package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-7 is four thresholds and one question — is this track fed by the ingest or
// by the generator — and every one of them is a statement about time passing.
// That is exactly what makes them worth scripting rather than sleeping through:
// a detector with a timer of its own would report a slow test and a slow channel
// identically, so these tests move an injected clock by hand and read the verdict
// off it (AD-4).
//
// They run the real presence tracker beside the detector rather than a stub of
// it, because the seam between the two is the part that can quietly rot: the
// detector's clock-driven clauses are gated on presence's verdict, and a stub
// would let this file believe in a verdict presence would never have produced.
// What is not here is the sink — the switch that makes filler actually play is
// #7, and this file stops at the decision.

// lossRun is a presence tracker and a loss detector wired the way the sink will
// wire them, driven by hand.
type lossRun struct {
	t        *testing.T
	clock    *timing.ScriptedClock
	report   *recordingStates
	presence *presence
	detector *lossDetector
	tracks   []trackSpec

	// silence is the sink's own operational threshold, d minus its poll
	// interval. The detector's loss timeout is deliberately longer, and the two
	// being different numbers is half of what these tests are checking.
	silence time.Duration

	// seg is each track's next segment number. presence's relative clause reads
	// them, so a test that feeds one track and not another moves the channel's
	// leading edge past the one it starved — without touching the clock.
	seg map[api.TrackID]int64
}

// newLossRun opens both trackers on the declared set and gives every track one
// unit at the epoch, because a track that has never produced has no silence to
// measure: presence starts neither clause until a first unit establishes there
// was something to lose.
func newLossRun(t *testing.T, policy fillerPolicy, tracks ...trackSpec) *lossRun {
	t.Helper()
	if len(tracks) == 0 {
		tracks = []trackSpec{
			{id: "v1", kind: kindOf("video"), timescale: timing.VideoTimescale},
			{id: "a1", kind: kindOf("audio"), timescale: timing.AudioTimescale},
		}
	}
	clock := timing.NewScriptedClock(sinkEpoch)
	report := &recordingStates{clk: clock}
	silence := sinkSegment - pollStep
	// The detector is handed presence's threshold the way the sink hands it
	// (NewSink), rather than the policy spelling one of its own (#71).
	policy.Silence = silence
	run := &lossRun{
		t:        t,
		clock:    clock,
		report:   report,
		presence: newPresence(report, tracks, nil, nil, clock.Now(), false, 0, 0),
		detector: newLossDetector(policy, report, nil, tracks, clock.Now()),
		tracks:   tracks,
		silence:  silence,
		seg:      map[api.TrackID]int64{},
	}
	run.feed(run.ids()...)
	return run
}

func (r *lossRun) ids() []api.TrackID {
	ids := make([]api.TrackID, 0, len(r.tracks))
	for _, track := range r.tracks {
		ids = append(ids, track.id)
	}
	return ids
}

// feed delivers one real unit per named track, stamped now.
func (r *lossRun) feed(tracks ...api.TrackID) {
	now := r.clock.Now()
	for _, track := range tracks {
		r.feedAt(now, track)
	}
}

// feedAt is the same with the arrival stamp given explicitly, which is how the
// frozen-clock cases move the channel's leading edge without moving the clock.
// Arrival stamps are the units' own, exactly as the sink reads them.
func (r *lossRun) feedAt(at time.Time, track api.TrackID) {
	r.seg[track]++
	r.presence.saw(track, r.seg[track], at)
	r.detector.saw(track, at)
}

// evaluate is one tick of the sink's existing cadence, without advancing.
func (r *lossRun) evaluate() fill {
	now := r.clock.Now()
	r.presence.checkStarvation(now, r.silence)
	verdict := r.detector.evaluate(now, r.presence.starving())
	r.presence.fill(verdict.Tracks)
	return verdict
}

// tick advances the clock by one poll interval and evaluates, which is what the
// sink's consume loop does with the same tick.
func (r *lossRun) tick() fill {
	r.clock.Advance(pollStep)
	return r.evaluate()
}

// runFor ticks for d and returns the last verdict.
func (r *lossRun) runFor(d time.Duration) fill {
	var verdict fill
	for elapsed := time.Duration(0); elapsed < d; elapsed += pollStep {
		verdict = r.tick()
	}
	return verdict
}

// since is how long the run has been going on the scripted clock.
func (r *lossRun) since() time.Duration { return r.clock.Now().Sub(sinkEpoch) }

// on delivers media on every tick for d, both boundary ticks included: an
// input that is up for a span delivers from the instant it was restored to the
// instant it is cut.
func (r *lossRun) on(d time.Duration) {
	r.feed(r.ids()...)
	r.evaluate()
	for elapsed := time.Duration(0); elapsed < d; elapsed += pollStep {
		r.clock.Advance(pollStep)
		r.feed(r.ids()...)
		r.evaluate()
	}
}

// fillerTransitions counts the published states that enter and leave FILLER,
// and returns the instant of the last exit. LIVE↔DEGRADED churn is presence
// reporting the input honestly and is not a switchover, which is why it is not
// counted — the live lane's fillerTransitions draws the same line.
func (r *lossRun) fillerTransitions() (into, outOf int, lastExit time.Time) {
	previous := api.ChannelState("")
	for i, state := range r.report.states {
		switch {
		case state == monitor.ChannelFiller && previous != monitor.ChannelFiller:
			into++
		case previous == monitor.ChannelFiller && state != monitor.ChannelFiller:
			outOf++
			lastExit = r.report.stamps[i]
		}
		previous = state
	}
	return into, outOf, lastExit
}

// defaultPolicy is the shape the schema defaults to: a loss timeout of two
// segments, a hysteresis window well past it, and no bound on how long a channel
// may stay on slate.
func defaultPolicy() fillerPolicy {
	return fillerPolicy{Policy: loss.Policy{LossTimeout: 2 * sinkSegment, Hysteresis: 5 * time.Second}}
}

// TestAKilledInputIsDeclaredDownWithinOneTickOfTheLossTimeout is the timeout
// clause on the case only a clock can see: every track dies at once, so no track
// falls behind any other and presence's relative clause is blind.
//
// The assertion is two-sided on purpose. Filling early would mean the
// configurable timeout is decorative — presence's own threshold is a whole
// segment earlier and would otherwise carry the decision — and filling late by
// more than one tick would mean the detector is measuring against something
// other than the cadence it rides.
func TestAKilledInputIsDeclaredDownWithinOneTickOfTheLossTimeout(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())

	deadline := 2 * sinkSegment
	var verdict fill
	for !verdict.Filled("v1") && run.since() < deadline+pollStep {
		verdict = run.tick()
		if verdict.Filled("v1") && run.since() < deadline {
			t.Fatalf("filled at %s, before the %s loss timeout", run.since(), deadline)
		}
	}

	if !verdict.Filled("v1") || !verdict.Filled("a1") {
		t.Fatalf("not filled by %s, a whole %s tick past the %s deadline", run.since(), pollStep, deadline)
	}
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("channel state = %q, want FILLER with every track filled", verdict.State)
	}
}

// TestPartialLossFillsOnlyTheTrackThatLostItsInput is AD-5, and it runs under a
// clock that never advances.
//
// That is not a convenience. presence's relative clause reads segment numbers
// and needs no clock, and the detector's edge is the later of the clock and the
// media's own arrival stamps — so a channel whose video keeps arriving measures
// its dead audio against the video, exactly as presence does. If this ever needs
// the clock to move, the media half of the edge has been lost and every
// deterministic test in the package that survives a frozen clock is next.
func TestPartialLossFillsOnlyTheTrackThatLostItsInput(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())

	// Video keeps arriving, on its own stamps, while the scripted clock stands
	// still. Audio produces nothing after the epoch.
	var verdict fill
	for at := time.Second; at <= 6*time.Second; at += time.Second {
		run.feedAt(sinkEpoch.Add(at), "v1")
		verdict = run.evaluate()
	}

	if run.clock.Now() != sinkEpoch {
		t.Fatalf("the clock moved to %s; this case must hold with it frozen", run.clock.Now())
	}
	if verdict.Filled("v1") {
		t.Fatal("filled the track that never stopped producing")
	}
	if !verdict.Filled("a1") {
		t.Fatal("did not fill the track whose input died")
	}
	if verdict.State != monitor.ChannelDegraded {
		t.Fatalf("channel state = %q, want DEGRADED with one track of two filled", verdict.State)
	}
	if run.presence.State() != monitor.ChannelDegraded {
		t.Fatalf("presence state = %q, want DEGRADED", run.presence.State())
	}
}

// TestEveryTrackFilledIsFILLERAndOneIsDEGRADED walks the two states across the
// same run, because the distinction is a boundary and a test that only ever sees
// one side of it would pass against a machine that had no boundary at all.
func TestEveryTrackFilledIsFILLERAndOneIsDEGRADED(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())

	// Video alone carries the channel for long enough to fill audio.
	for at := time.Second; at <= 6*time.Second; at += time.Second {
		run.clock.Advance(time.Second)
		run.feed("v1")
		run.evaluate()
	}
	if run.presence.State() != monitor.ChannelDegraded {
		t.Fatalf("presence state = %q, want DEGRADED with audio filled", run.presence.State())
	}

	// Now video stops too.
	verdict := run.runFor(2*sinkSegment + pollStep)
	if !verdict.Filled("v1") || !verdict.Filled("a1") {
		t.Fatalf("tracks = %v, want both filled", verdict.Tracks)
	}
	if verdict.State != monitor.ChannelFiller || run.presence.State() != monitor.ChannelFiller {
		t.Fatalf("state = %q / presence %q, want FILLER", verdict.State, run.presence.State())
	}
}

// TestSourceLostAndSilenceReachTheSameState is the one property the two input
// paths owe each other.
//
// A killed process closes its socket and the transport says so; a wedged one
// leaves the socket open and says nothing. Those are the same outage to a viewer
// and they must be the same state here — the transport path is only allowed to
// be faster, which is the second half of what this asserts.
func TestSourceLostAndSilenceReachTheSameState(t *testing.T) {
	t.Parallel()
	silent := newLossRun(t, defaultPolicy())
	closed := newLossRun(t, defaultPolicy())

	closed.detector.observe(api.SourceEvent{Kind: api.SourceLost, At: closed.clock.Now()})
	immediate := closed.evaluate()
	if !immediate.Filled("v1") || !immediate.Filled("a1") || immediate.State != monitor.ChannelFiller {
		t.Fatalf("SourceLost did not fill on the next tick: %+v", immediate)
	}

	if early := silent.evaluate(); early.State != monitor.ChannelLive {
		t.Fatalf("silence declared loss with no time elapsed: %q", early.State)
	}

	slow := silent.runFor(2*sinkSegment + pollStep)
	if slow.State != immediate.State {
		t.Fatalf("silence reached %q and SourceLost reached %q", slow.State, immediate.State)
	}
	for _, track := range silent.ids() {
		if slow.Filled(track) != immediate.Filled(track) {
			t.Fatalf("track %q: silence says %t, SourceLost says %t",
				track, slow.Filled(track), immediate.Filled(track))
		}
	}
}

// TestAHeartbeatIsTimePassingAndNotMediaArriving is why MEDIA-2 has heartbeats.
//
// A source heartbeating into a channel whose encoder died is the "running but
// silent" case: the socket is fine, so nothing reports a loss, and the only
// thing distinguishing it from a wedged channel is that the heartbeats keep
// coming. So they move the leading edge and nothing else — and the fill they
// produce here happens with the sink's own clock frozen, on the source's stamps
// alone.
func TestAHeartbeatIsTimePassingAndNotMediaArriving(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())

	var verdict fill
	for at := time.Second; at <= 3*sinkSegment; at += time.Second {
		run.detector.observe(api.SourceEvent{Kind: api.SourceHeartbeat, At: sinkEpoch.Add(at)})
		// presence needs the sink's clock for its own absolute clause; the
		// detector's timeout is what the heartbeats carry.
		run.clock.Advance(time.Second)
		verdict = run.evaluate()
	}

	if !verdict.Filled("v1") || !verdict.Filled("a1") {
		t.Fatalf("heartbeats over a dead encoder did not fill: %+v", verdict.Tracks)
	}
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER", verdict.State)
	}
}

// TestRecoveryIsNotDeclaredOnASingleUnit is the blip this window exists to
// prevent. A half-dead encoder that emits one packet and stops must not take the
// channel live→filler→live, because every player on it re-buffers each time.
func TestRecoveryIsNotDeclaredOnASingleUnit(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())
	if verdict := run.runFor(2*sinkSegment + pollStep); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER before testing recovery", verdict.State)
	}
	transitions := len(run.report.states)

	// One unit on every track, then silence again.
	run.clock.Advance(pollStep)
	run.feed(run.ids()...)
	if verdict := run.evaluate(); verdict.State != monitor.ChannelFiller {
		t.Fatalf("one unit per track ended the fill: %q", verdict.State)
	}

	verdict := run.runFor(3 * sinkSegment)
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q after a stray packet and more silence, want FILLER throughout", verdict.State)
	}
	if len(run.report.states) != transitions {
		t.Fatalf("published %d state changes over the blip, want none: %v",
			len(run.report.states)-transitions, run.report.states)
	}
}

// TestRecoverySustainedPastTheWindowEndsTheFill is the other side of it: the
// window is a delay and not a refusal, so media that keeps arriving does come
// back on air.
func TestRecoverySustainedPastTheWindowEndsTheFill(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	run := newLossRun(t, policy)
	if verdict := run.runFor(2*sinkSegment + pollStep); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER before testing recovery", verdict.State)
	}
	filledAt := run.since()

	var verdict fill
	for elapsed := time.Duration(0); elapsed < 3*policy.Hysteresis; elapsed += pollStep {
		run.clock.Advance(pollStep)
		run.feed(run.ids()...)
		verdict = run.evaluate()
		if verdict.State == monitor.ChannelLive {
			break
		}
	}

	if verdict.State != monitor.ChannelLive {
		t.Fatalf("state = %q after %s of sustained media, want LIVE", verdict.State, 3*policy.Hysteresis)
	}
	if held := run.since() - filledAt; held < policy.Hysteresis {
		t.Fatalf("came back after %s, less than the %s window", held, policy.Hysteresis)
	}
	if run.presence.State() != monitor.ChannelLive {
		t.Fatalf("presence state = %q, want LIVE", run.presence.State())
	}
}

// TestAUnitStampedBeforeTheOutageDoesNotStartTheRecovery is #72. A demux that
// resumes after an outage first completes the frame it was holding when the
// input died, and stamps it with that frame's pre-outage arrival (deliberately:
// a buffered unit dates from when it arrived). That stamp is a true arrival and
// stays the right clock for the gap's near end; it is not the start of a run of
// real media, and a since seeded from it would credit the recovery with the
// whole outage and end the fill inside one tick of the resume.
func TestAUnitStampedBeforeTheOutageDoesNotStartTheRecovery(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	run := newLossRun(t, policy)
	// The frame's first packet arrived one tick after the epoch; the input died
	// before the frame completed.
	pending := run.clock.Now().Add(pollStep)

	// Fill, and stay filled past a whole window, so that the debounce from the
	// transition itself cannot be what holds the fill below: only the run can.
	if verdict := run.runFor(2*sinkSegment + pollStep + policy.Hysteresis); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER before testing recovery", verdict.State)
	}

	// The resume: the stale frame first, then fresh media on the same tick and
	// on every tick after it.
	run.clock.Advance(pollStep)
	for _, track := range run.ids() {
		run.feedAt(pending, track)
	}
	resumed := run.clock.Now()
	run.feed(run.ids()...)
	verdict := run.evaluate()
	for verdict.State != monitor.ChannelLive && run.clock.Now().Sub(resumed) < 3*policy.Hysteresis {
		if held := run.clock.Now().Sub(resumed); held < policy.Hysteresis && verdict.State != monitor.ChannelFiller {
			t.Fatalf("state = %q %s after the first fresh unit, want FILLER for the whole %s window",
				verdict.State, held, policy.Hysteresis)
		}
		run.clock.Advance(pollStep)
		run.feed(run.ids()...)
		verdict = run.evaluate()
	}

	if verdict.State != monitor.ChannelLive {
		t.Fatalf("state = %q after %s of fresh media, want LIVE", verdict.State, 3*policy.Hysteresis)
	}
	if held := run.clock.Now().Sub(resumed); held < policy.Hysteresis {
		t.Fatalf("came back %s after the first fresh unit, inside the %s window: the stale frame seeded the run",
			held, policy.Hysteresis)
	}
}

// TestAReturnShorterThanTheWindowFollowedBySilenceDoesNotEndTheFill is #71, at
// the defaults, which is where the hole is: the window is one second longer
// than the loss timeout, so a return that outlives that second and then dies
// reaches the window before its own silence reaches the timeout, and the fill
// ended on a track receiving nothing — then re-opened a span below the one it
// had just closed. presence cannot see the silence on a filled track, because
// the generator's units keep its clock fresh; the detector applies presence's
// threshold to its own input-only clock instead.
func TestAReturnShorterThanTheWindowFollowedBySilenceDoesNotEndTheFill(t *testing.T) {
	t.Parallel()
	const (
		outage = 6 * time.Second
		blip   = 2 * time.Second
	)
	policy := defaultPolicy()
	if policy.Hysteresis <= policy.LossTimeout || policy.Hysteresis-policy.LossTimeout >= blip {
		t.Fatalf("hysteresis %s and loss timeout %s do not bracket a %s return; the schedule would miss the hole",
			policy.Hysteresis, policy.LossTimeout, blip)
	}
	run := newLossRun(t, policy)

	// Up, then cut 6 s / back 2 s three times over, the last return sustained.
	run.on(2 * sinkSegment)
	var final time.Time
	for cycle := range 3 {
		run.runFor(outage)
		if cycle < 2 {
			run.on(blip)
			continue
		}
		final = run.clock.Now()
		run.on(3 * policy.Hysteresis)
	}

	into, outOf, exit := run.fillerTransitions()
	if into != 1 || outOf != 1 {
		t.Fatalf("%d transitions into FILLER and %d out of it over three 6 s cuts, want one of each: %v",
			into, outOf, run.report.states)
	}
	if held := exit.Sub(final); held < policy.Hysteresis {
		t.Fatalf("the fill ended %s after the final return, inside the %s window", held, policy.Hysteresis)
	}
	if run.presence.State() != monitor.ChannelLive {
		t.Fatalf("state = %q after a sustained return, want LIVE", run.presence.State())
	}
}

// TestAnInputTogglingFasterThanTheWindowTransitionsOnce is the flap test,
// scripted.
//
// It toggles the transport itself rather than the media, which is the harsher
// case: SourceLost satisfies the loss timeout outright, so without the debounce
// every one of these sixty closures would be a transition and the channel would
// change what it was serving twice a second for half a minute. The milestone
// allows six over this run at this window; the machine should manage one, and
// the exact number is asserted so that a regression that merely stays under the
// bound is still caught.
func TestAnInputTogglingFasterThanTheWindowTransitionsOnce(t *testing.T) {
	t.Parallel()
	const (
		window = 5 * time.Second
		toggle = 500 * time.Millisecond
		run30  = 30 * time.Second
	)
	run := newLossRun(t, fillerPolicy{Policy: loss.Policy{LossTimeout: 2 * sinkSegment, Hysteresis: window}})

	up := false
	for elapsed := time.Duration(0); elapsed < run30; elapsed += toggle {
		run.clock.Advance(toggle)
		if up {
			run.detector.observe(api.SourceEvent{Kind: api.SourceReconnected, At: run.clock.Now()})
			run.feed(run.ids()...)
		} else {
			run.detector.observe(api.SourceEvent{Kind: api.SourceLost, At: run.clock.Now()})
		}
		up = !up
		run.evaluate()
	}

	transitions := len(run.report.states)
	if allowed := int(run30 / window); transitions > allowed {
		t.Fatalf("%d transitions over %s at a %s window, more than the %d allowed: %v",
			transitions, run30, window, allowed, run.report.states)
	}
	if transitions != 1 {
		t.Fatalf("%d transitions, want exactly one (LIVE to FILLER): %v", transitions, run.report.states)
	}
	if run.presence.State() != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER — the toggle never sustained media", run.presence.State())
	}
}

// TestAChannelThatJustCameOffFillerDoesNotGoStraightBackOn is the direction the
// sustained-recovery rule cannot cover on its own, and the reason the window is
// held from the last transition rather than only from the first unit.
//
// Coming off filler is the one moment a channel is one immediate SourceLost away
// from two transitions inside a single window — and SourceLost needs no
// threshold, so nothing else would slow it down. Holding it is not doubting the
// socket: it is the recognition that a feed which closes its socket the instant
// it finished proving itself is a flapping feed, which is what the window is for.
func TestAChannelThatJustCameOffFillerDoesNotGoStraightBackOn(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	run := newLossRun(t, policy)
	if verdict := run.runFor(2*sinkSegment + pollStep); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER", verdict.State)
	}

	var verdict fill
	for verdict.State != monitor.ChannelLive && run.since() < 10*policy.Hysteresis {
		run.clock.Advance(pollStep)
		run.feed(run.ids()...)
		verdict = run.evaluate()
	}
	if verdict.State != monitor.ChannelLive {
		t.Fatalf("state = %q, want LIVE before testing the return", verdict.State)
	}
	recoveredAt := run.since()

	run.clock.Advance(pollStep)
	run.detector.observe(api.SourceEvent{Kind: api.SourceLost, At: run.clock.Now()})
	if held := run.evaluate(); held.State != monitor.ChannelLive {
		t.Fatalf("state = %q one tick after coming off filler, want LIVE held for the window", held.State)
	}

	for verdict.State != monitor.ChannelFiller && run.since() < recoveredAt+2*policy.Hysteresis {
		verdict = run.tick()
	}
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER once the window closed", verdict.State)
	}
	if apart := run.since() - recoveredAt; apart < policy.Hysteresis {
		t.Fatalf("two transitions %s apart, inside the %s window", apart, policy.Hysteresis)
	}
}

// TestMaxFillerDeclaresTheChannelDeadAndAlarms is MON-11's half of GEN-7. The
// state stays FILLER because slate is still what is going out; what changes is
// the alarm, which is the thing an operator is actually paged by.
func TestMaxFillerDeclaresTheChannelDeadAndAlarms(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	policy.MaxDuration = 20 * time.Second
	run := newLossRun(t, policy)

	verdict := run.runFor(2*sinkSegment + pollStep)
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER", verdict.State)
	}
	if verdict.Dead {
		t.Fatal("declared dead the instant it reached filler")
	}
	filledAt := run.since()

	for !verdict.Dead && run.since() < filledAt+2*policy.MaxDuration {
		verdict = run.tick()
	}
	if !verdict.Dead {
		t.Fatalf("never declared dead, %s past a %s maximum", run.since()-filledAt, policy.MaxDuration)
	}
	if on := run.since() - filledAt; on > policy.MaxDuration+pollStep {
		t.Fatalf("declared dead %s into the fill, more than one %s tick past the %s maximum",
			on, pollStep, policy.MaxDuration)
	}
	if !run.report.exceeded {
		t.Fatal("the channel is dead and the alarm gauge is clear")
	}
	if run.report.alarms != 1 {
		t.Fatalf("the alarm was written %d times, want once — it is a gauge on a change, not a per-tick report", run.report.alarms)
	}
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER — a channel does not stop serving slate because a threshold elapsed", verdict.State)
	}
}

// TestAZeroMaxFillerServesSlateIndefinitely is the default, and it is the right
// one for an always-on channel: unattended slate beats dead air, and an operator
// who wants a bound says so.
func TestAZeroMaxFillerServesSlateIndefinitely(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())

	verdict := run.runFor(10 * time.Minute)
	if verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q after ten minutes, want FILLER", verdict.State)
	}
	if verdict.Dead {
		t.Fatal("declared dead with no maximum configured")
	}
	if run.report.alarms != 0 {
		t.Fatalf("the alarm was written %d times with no maximum configured", run.report.alarms)
	}
}

// TestTheMaxFillerAlarmClearsWhenTheInputComesBack keeps the gauge honest. It is
// the state of a channel and not a record that something once happened, so a
// channel that recovered must stop paging on its own.
func TestTheMaxFillerAlarmClearsWhenTheInputComesBack(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	policy.MaxDuration = 10 * time.Second
	run := newLossRun(t, policy)

	verdict := run.runFor(2*sinkSegment + policy.MaxDuration + 2*pollStep)
	if !verdict.Dead {
		t.Fatalf("not dead after %s on filler with a %s maximum", run.since(), policy.MaxDuration)
	}

	for elapsed := time.Duration(0); elapsed < 3*policy.Hysteresis && verdict.Dead; elapsed += pollStep {
		run.clock.Advance(pollStep)
		run.feed(run.ids()...)
		verdict = run.evaluate()
	}

	if verdict.Dead || run.report.exceeded {
		t.Fatal("the alarm is still set on a channel whose input came back")
	}
	if run.report.alarms != 2 {
		t.Fatalf("the alarm was written %d times, want two — set and cleared", run.report.alarms)
	}
}

// TestOnlyAWhollyFilledChannelCanRunOutOfFillerTime is the choice max-filler
// makes about the partial case. A channel with live video and filled audio is
// contributing real media, and alarming that it is dead would tell an operator
// the programme is off air while most of it is on.
func TestOnlyAWhollyFilledChannelCanRunOutOfFillerTime(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	policy.MaxDuration = 5 * time.Second
	run := newLossRun(t, policy)

	var verdict fill
	for elapsed := time.Duration(0); elapsed < 5*policy.MaxDuration; elapsed += pollStep {
		run.clock.Advance(pollStep)
		run.feed("v1")
		verdict = run.evaluate()
	}

	if !verdict.Filled("a1") || verdict.Filled("v1") {
		t.Fatalf("tracks = %v, want audio filled and video live", verdict.Tracks)
	}
	if verdict.State != monitor.ChannelDegraded {
		t.Fatalf("state = %q, want DEGRADED", verdict.State)
	}
	if verdict.Dead || run.report.exceeded {
		t.Fatalf("a channel still publishing real video was declared dead after %s", run.since())
	}
}

// TestANonPositiveLossTimeoutLeavesOnlyTheTransport is the degenerate
// configuration, and the choice it forces. A zero threshold read as "no
// tolerance" would fill every track in the gap between two units, which is every
// gap; switched off, the channel still reacts to a socket that closes and simply
// stops guessing from silence. The schema rejects the value (#3), so this only
// documents which way a detector handed one anyway falls.
func TestANonPositiveLossTimeoutLeavesOnlyTheTransport(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, fillerPolicy{Policy: loss.Policy{Hysteresis: 5 * time.Second}})

	if verdict := run.runFor(5 * time.Minute); verdict.State != monitor.ChannelLive {
		t.Fatalf("state = %q with the timeout switched off, want LIVE", verdict.State)
	}

	run.detector.observe(api.SourceEvent{Kind: api.SourceLost, At: run.clock.Now()})
	if verdict := run.evaluate(); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER — SourceLost needs no threshold", verdict.State)
	}
}

// TestTheDetectorNeverFillsATrackPresenceCallsHealthy is the gate between the
// two files, and it needs a configuration the defaults never produce to be
// visible at all: every other test here runs a loss timeout twice presence's
// threshold, so presence has already agreed by the time the timeout expires and
// a detector that had stopped consulting it would pass all of them.
//
// Inverting the two makes the gate the only thing standing between the timeout
// and a fill. What it asserts is the floor named in loss.go: a channel does not
// reach for the generator faster than it can tell an operator why it did. A loss
// timeout shorter than that buys nothing, which is why the schema's default is
// two segments and not a number an operator has to reason about.
func TestTheDetectorNeverFillsATrackPresenceCallsHealthy(t *testing.T) {
	t.Parallel()
	const (
		timeout = 2 * time.Second
		floor   = 10 * time.Second
	)
	run := newLossRun(t, fillerPolicy{Policy: loss.Policy{LossTimeout: timeout, Hysteresis: time.Second}})
	run.silence = floor

	// Nothing arrives ever again. The detector's own timeout expires eight
	// seconds before presence is willing to call either track missing.
	var verdict fill
	for run.since()+pollStep < floor {
		verdict = run.tick()
		if verdict.Filled("v1") {
			t.Fatalf("filled at %s, while presence still reported the track producing (it waits %s)",
				run.since(), floor)
		}
	}

	for !verdict.Filled("v1") && run.since() < floor+2*pollStep {
		verdict = run.tick()
	}
	if !verdict.Filled("v1") || !verdict.Filled("a1") {
		t.Fatalf("never filled, %s after presence called the tracks missing: %v",
			run.since()-floor, verdict.Tracks)
	}
}

// TestAUnitHeldAcrossALaterCutDoesNotStartTheRecoveryEither is #72's second
// face, found by the live arm under a full-suite load. On a 6 s off / 2 s on
// schedule the frame the demux was holding when the *second* cut fell is
// stamped inside the first return — after the fill's transition, so a guard on
// the transition alone let it through — and it seeded the run at the next
// resume, which ended the fill 1.2 s after the restore. A run starts from the
// first unit stamped after the run last broke, whatever broke it.
func TestAUnitHeldAcrossALaterCutDoesNotStartTheRecoveryEither(t *testing.T) {
	t.Parallel()
	policy := defaultPolicy()
	run := newLossRun(t, policy)
	if verdict := run.runFor(2*sinkSegment + pollStep + policy.Hysteresis); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER before the first return", verdict.State)
	}

	// A two-second return, then the input dies again with a frame in flight
	// whose first packet arrived on the return's last tick.
	run.on(2 * time.Second)
	pending := run.clock.Now()
	if verdict := run.runFor(4 * time.Second); verdict.State != monitor.ChannelFiller {
		t.Fatalf("state = %q after a 2 s return and 4 s of silence, want FILLER throughout", verdict.State)
	}

	// The resume: the held frame first, then fresh media every tick.
	run.clock.Advance(pollStep)
	for _, track := range run.ids() {
		run.feedAt(pending, track)
	}
	resumed := run.clock.Now()
	run.feed(run.ids()...)
	verdict := run.evaluate()
	for verdict.State != monitor.ChannelLive && run.clock.Now().Sub(resumed) < 3*policy.Hysteresis {
		if held := run.clock.Now().Sub(resumed); held < policy.Hysteresis && verdict.State != monitor.ChannelFiller {
			t.Fatalf("state = %q %s after the first fresh unit, want FILLER for the whole %s window",
				verdict.State, held, policy.Hysteresis)
		}
		run.clock.Advance(pollStep)
		run.feed(run.ids()...)
		verdict = run.evaluate()
	}
	if verdict.State != monitor.ChannelLive {
		t.Fatalf("state = %q after %s of fresh media, want LIVE", verdict.State, 3*policy.Hysteresis)
	}
	if held := run.clock.Now().Sub(resumed); held < policy.Hysteresis {
		t.Fatalf("came back %s after the first fresh unit, inside the %s window: the frame held across the second cut seeded the run",
			held, policy.Hysteresis)
	}
}
