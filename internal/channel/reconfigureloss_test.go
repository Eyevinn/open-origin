package channel

import (
	"sort"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A Configuration boundary and an input loss at the same instant is the one
// combination that used to leave a channel reporting LIVE while producing
// nothing — the failure the m2-operability milestone is named for, found in a
// live run at 1-in-13 and reproduced here in scripted time (#63).
//
// # What made it reachable
//
// A Configuration can open having received nothing at all. Its handover is
// pushed past its predecessor's when the two collide inside one grid cell
// (ADR-0004's push-forward, timing.PushPast), and Sink.push then drops every
// unit that lands below it — including the very units whose new paramset epoch
// opened it. Two ffmpeg restarts inside one d, which chunkDuration=500ms makes
// ordinary, is all it takes; the live run that found this minted three
// Configurations inside one millisecond.
//
// Nothing was wrong with GEN-7's detector, which is the part the issue's own
// hypothesis pointed at. It is deliberately not rebuilt across a
// reconfiguration (see generation.go), it kept the true last-real-unit stamp
// for every track, and it sat thirty seconds past its own loss timeout — gated
// shut behind presence's verdict, which is its entry condition and which could
// never arrive. presence's three clauses each need a first unit *in this
// generation*: the relative one compares against a leading edge no track has
// reached, the absolute one walks a lastSeen map that was empty, and the
// packager's backstop has no expected position for a track that never opened a
// segment. A track lost across the boundary was therefore invisible to all
// three at once, and the channel read LIVE with every track flagged present for
// as long as it was left running.
//
// The seed in newPresence is the whole fix: every declared track has a
// last-seen instant from the moment the tracker exists, exactly as every
// declared track has a last-real instant from the moment the detector does.

// reconfigureInsideTheOpeningCell is a channel that describes itself, produces
// for a second, restates its video parameter sets while still inside its first
// grid cell, and then goes silent for good.
//
// Inside the cell is the whole of the fixture's design. The first Configuration
// has already claimed that cell — both declared tracks wrote into it, which is
// what sets the handover floor — so the second one's anchor collides with it
// and is pushed a whole cell forward, past every unit that exists. A change one
// cell later reconfigures just as truthfully and is not this test's case: the
// new Configuration receives the units that opened it, presence gets its first
// unit, and the channel fills the ordinary way.
func reconfigureInsideTheOpeningCell(base time.Time) []api.MediaUnit {
	const frames = 26 // 0 s through 1 s at 25 fps, all inside the 2 s opening cell

	var units []api.MediaUnit
	for frame := range frames {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		switch frame {
		case 0:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		case frames - 1:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
		}
		units = append(units, unit)
	}

	for frame := range frames * reconfVideoStep / reconfAudioStep {
		pts := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool { return units[i].ArrivalTS.Before(units[j].ArrivalTS) })
	return units
}

// reconfigureThenRecover is the same channel that keeps producing across the
// boundary instead of dying at it — eight seconds of media rather than one, with
// the same in-cell paramset change. It is the control the negative case needs:
// the identical Configuration boundary, with the input still there.
func reconfigureThenRecover(base time.Time) []api.MediaUnit {
	const frames = 200 // 8 s at 25 fps, well past the pushed handover

	var units []api.MediaUnit
	for frame := range frames {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		switch frame {
		case 0:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		case 25:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
		}
		units = append(units, unit)
	}

	for frame := range frames * reconfVideoStep / reconfAudioStep {
		pts := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool { return units[i].ArrivalTS.Before(units[j].ArrivalTS) })
	return units
}

// startReconfiguringChannel puts the two declared tracks on air with the
// generator behind them and a max-filler bound, which is the declaration MON-11's
// alarm needs to be armable at all.
func startReconfiguringChannel(t *testing.T, maxDuration time.Duration) *starvedRun {
	t.Helper()

	return startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Tracks = declaredFixtureTracks()
		o.Filler.MaxDuration = maxDuration
	})
}

// TestAChannelThatLosesItsInputWhileReconfiguringStillFills is the negative case
// stated positively: GEN-7 owes a channel that loses its input a fill, and a
// Configuration boundary does not excuse it.
//
// Both halves are asserted, because the state alone is not the requirement.
// FILLER is what says the generator is on air; the max-filler alarm is what
// pages somebody about it (MON-11), and it can only arm from FILLER — so a
// channel that never gets there is a channel whose whole-outage alarm is
// unreachable, which is what the live run measured as thirty seconds of silence.
func TestAChannelThatLosesItsInputWhileReconfiguringStillFills(t *testing.T) {
	t.Parallel()
	const maxFiller = 10 * time.Second

	run := startReconfiguringChannel(t, maxFiller)
	run.feedUnits(reconfigureInsideTheOpeningCell(sinkEpoch))
	waitForConfigurations(t, run, 2)

	// Past the loss timeout, and then past the max-filler bound on top of it.
	run.starve(2*fillTimeout + 2*maxFiller)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	// The precondition, asserted rather than assumed: the second Configuration
	// really did open over a position no unit could reach. Its Interval anchors a
	// whole cell past the last arrival, which is the push (see the fixture), and
	// it is what makes this the boundary case rather than an ordinary outage that
	// happens to follow a format change. A fixture that drifted off it would keep
	// passing while testing something else.
	anchors := intervalAnchors(t, run)
	if len(anchors) != 2 {
		t.Fatalf("the run opened %d Intervals, want two — one per Configuration; anchors: %v",
			len(anchors), anchors)
	}
	lastArrival := sinkEpoch.Add(time.Second)
	if !anchors[1].After(lastArrival) {
		t.Fatalf("the second Configuration anchored at %s, which is not past the last unit's "+
			"arrival at %s — nothing was pushed, so this is not the boundary case",
			anchors[1].Sub(sinkEpoch), lastArrival.Sub(sinkEpoch))
	}

	filledAt, reached := run.states.enteredAt(monitor.ChannelFiller)
	if !reached {
		t.Fatalf("a channel whose input died at a Configuration boundary never reached %s; "+
			"states: %v", monitor.ChannelFiller, run.states.states)
	}

	// And it is a latency, so it is measured rather than assumed. The silence
	// clock starts at the boundary — that is what the seed *is* — so the first
	// verdict a Configuration with no unit in it reaches is DEGRADED, no later
	// than one poll past the operational threshold from the instant it opened.
	// A seed taken from anywhere else, or taken late, shows up here and nowhere
	// else: every other assertion in this file is satisfied by a channel that
	// eventually notices.
	openedAt := configurationsOpened(t, run)[1]
	silence := sinkSegment - pollStep
	degradedAt, degraded := run.states.enteredAt(monitor.ChannelDegraded)
	if !degraded {
		t.Fatalf("the channel reached %s without ever reporting %s; states: %v",
			monitor.ChannelFiller, monitor.ChannelDegraded, run.states.states)
	}
	earliest, latest := openedAt.Add(silence), openedAt.Add(silence+pollStep)
	if degradedAt.Before(earliest) || degradedAt.After(latest) {
		t.Errorf("the second Configuration opened at %s and the channel called its tracks "+
			"silent at %s, want within [%s, %s]", openedAt.Sub(sinkEpoch),
			degradedAt.Sub(sinkEpoch), earliest.Sub(sinkEpoch), latest.Sub(sinkEpoch))
	}

	// MON-11's alarm, which is the half an operator actually hears. It is armed
	// from the fill and nowhere else, so a channel that reads LIVE forever arms
	// nothing however long it produces nothing for.
	if !run.states.exceeded {
		t.Errorf("the channel was wholly on filler from %s for %s past a %s maximum and "+
			"never armed filler_max_duration_exceeded", filledAt.Sub(sinkEpoch), 2*maxFiller, maxFiller)
	}

	// Per track as well, because "which of my renditions lost its input" is the
	// question the gauge exists to answer, and on this channel the answer is both.
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if !run.states.sawMissing(track, true) {
			t.Errorf("track %s was never flagged missing on a channel producing nothing at all; "+
				"flags: %v", track, run.states.missing)
		}
	}

	// And the log says it too. A dashboard that knew the channel had gone dark
	// while the archive did not leaves a view service replaying the log unable to
	// say when — and on a channel with no unit path left there is nothing else to
	// carry the row.
	if !loggedState(t, run.events, monitor.ChannelFiller) {
		t.Errorf("the timeline records no %s row for a channel that filled", monitor.ChannelFiller)
	}
}

// TestAnOutageAFormatChangeInterruptsIsStillOneOutage is the converse, and it is
// what the detector's deliberate asymmetry exists to protect: GEN-7's machine is
// built once for the sink and not once per generation, precisely so a format
// change arriving mid-outage does not end the fill and re-open it a tick later.
//
// The seed this file's other test needs must not buy that flap back. A tracker
// that reset a channel's silence clock at a boundary and reported it present
// again for one tick would take channel_state through LIVE, which is what the
// state sequence below is for.
//
// The alarm is asserted beside it because it fails independently and one step
// deeper. bound reads the *detector's* channel-level word and not presence's, so
// a flap confined to presence moves the state and leaves the alarm alone —
// measured, by breaking each of them in turn. What clears filler_max_duration_
// exceeded is the fill decision itself lapsing at the boundary, which restarts
// fillingSince from zero and re-arms an alarm an operator is already looking at.
// One outage arms one alarm, so the count is the assertion and not merely the
// value.
func TestAnOutageAFormatChangeInterruptsIsStillOneOutage(t *testing.T) {
	t.Parallel()
	const maxFiller = 6 * time.Second

	run := startReconfiguringChannel(t, maxFiller)
	units := reconfigureInsideTheOpeningCell(sinkEpoch)
	run.feedUnits(units)
	waitForConfigurations(t, run, 2)
	run.starve(2*fillTimeout + 2*maxFiller)

	filledAt, reached := run.states.enteredAt(monitor.ChannelFiller)
	if !reached {
		t.Fatalf("the channel never filled, so there is no outage for a format change to "+
			"interrupt; states: %v", run.states.states)
	}
	if !run.states.exceeded {
		t.Fatalf("the alarm never armed, so a cleared one would prove nothing; states: %v",
			run.states.states)
	}
	statesBefore, alarmsBefore := len(run.states.states), run.states.alarms

	// One stray unit from a half-dead encoder, carrying a paramset epoch this
	// Configuration does not describe: a Configuration boundary lands in the
	// middle of the outage. It is deliberately one unit and not a run — GEN-7
	// ends a fill on media sustained for the hysteresis and never on a single
	// unit, so the fill must still be in force on the far side of the boundary.
	//
	// Its timestamps move with its arrival, which is what makes it an encoder
	// that came back on the same timeline rather than one that restarted: the
	// anchor maps presentation onto the wall clock, so a unit that moved only one
	// of the two would break the anchor and the boundary would be a re-anchor
	// instead of the reconfiguration this test needs.
	elapsed := run.clock.Now().Sub(sinkEpoch)
	stray := api.MediaUnit{
		TrackID:      "v720",
		Payload:      []byte{0x00, 0x00, 0x00, 0x01, 0xff},
		PTS:          timing.TicksIn(elapsed, timing.MPEG2TSTimescale),
		ArrivalTS:    run.clock.Now(),
		RandomAccess: true,
		ParamSets:    &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}},
	}
	stray.DTS = stray.PTS
	run.feedUnits([]api.MediaUnit{stray})
	waitForConfigurations(t, run, 3)
	run.starve(2 * fillTimeout)

	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	// The boundary really happened; without it this asserts nothing.
	if len(intervalAnchors(t, run)) < 3 {
		t.Fatalf("the stray unit did not open a third Interval, so no format change "+
			"interrupted the outage; anchors: %v", intervalAnchors(t, run))
	}

	// Everything the channel said from the fill onward, up to the deliberate stop
	// at the end, must still be FILLER. A restatement of FILLER is not a flap and
	// is expected: a new generation announces its opening condition whether or not
	// it differs from the last one's, which is how a boundary is recorded at all.
	// Anything else is the fill having ended.
	for i, state := range run.states.states[statesBefore:] {
		if state == monitor.ChannelStopped {
			break
		}
		if state == monitor.ChannelFiller {
			continue
		}
		t.Errorf("the channel reported %s at %s, after it had been filling since %s: a format "+
			"change ended the fill and re-opened it", state,
			run.states.stamps[statesBefore+i].Sub(sinkEpoch), filledAt.Sub(sinkEpoch))
	}

	if run.states.alarms != alarmsBefore {
		t.Errorf("filler_max_duration_exceeded moved %d more times across the boundary, want 0 — "+
			"an outage a format change interrupts is one outage and arms one alarm",
			run.states.alarms-alarmsBefore)
	}
	if !run.states.exceeded {
		t.Errorf("the max-filler alarm cleared across the Configuration boundary while the " +
			"channel was still wholly on filler")
	}
}

// TestAPushedHandoverIsDegradedForAPollAndNoLonger is the price of the seed,
// bounded and asserted so that it stays the price rather than becoming a second
// defect.
//
// A Configuration whose handover was pushed owns no position its predecessor
// already holds, so it drops the media arriving below it — for up to one d,
// which is how far a push can ever reach (PushPast moves the anchor to one cell
// past the occupied floor and no further). Before the seed nothing noticed that
// window, which is exactly why an input that died inside it was never noticed
// either. After the seed the node says DEGRADED for it, and that is the honest
// word: no track published anything for that span, and segment_freshness_seconds
// climbs through it whatever channel_state says.
//
// What must not happen is the other two. It must clear on the media that reaches
// the handover, rather than latching; and it must never reach FILLER, because
// the loss timeout defaults to 2·d and a push cannot exceed d — a channel that
// switched to slate over its own format change would be GEN-7 firing on a
// boundary instead of on an outage.
func TestAPushedHandoverIsDegradedForAPollAndNoLonger(t *testing.T) {
	t.Parallel()
	run := startReconfiguringChannel(t, 10*time.Second)

	// The same in-cell reconfiguration, but the feed is paced across it the way a
	// live one is: everything up to the new epoch, a poll, then the rest. Fed in
	// one go the units carry arrival stamps past the handover before any poll
	// runs, and the window this test is about never opens.
	units := reconfigureThenRecover(sinkEpoch)
	boundary := 0
	for i, unit := range units {
		if unit.TrackID == "v720" && unit.PTS > 0 && unit.ParamSets != nil {
			boundary = i + 1
			break
		}
	}
	if boundary == 0 {
		t.Fatal("the fixture carries no second video epoch, so nothing reconfigures")
	}

	run.feedUnits(units[:boundary])
	waitForConfigurations(t, run, 2)
	run.starve(pollStep)
	if !run.states.sawState(monitor.ChannelDegraded) {
		t.Errorf("a Configuration that published nothing for a whole poll reported %v; "+
			"the window a pushed handover drops media in is not visible at all",
			run.states.states)
	}

	run.feedUnits(units[boundary:])
	run.starve(2 * fillTimeout)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if len(intervalAnchors(t, run)) != 2 || !intervalAnchors(t, run)[1].After(sinkEpoch.Add(time.Second)) {
		t.Fatalf("the handover was not pushed, so this asserts nothing; anchors: %v",
			intervalAnchors(t, run))
	}
	if run.states.sawState(monitor.ChannelFiller) {
		t.Errorf("a channel that only crossed its own Configuration boundary reached %s; "+
			"a push is at most one d and the loss timeout is two, so GEN-7 fired on a "+
			"boundary rather than on an outage; states: %v", monitor.ChannelFiller, run.states.states)
	}
	if !run.states.recoveredTo(monitor.ChannelLive) {
		t.Fatalf("the channel never returned to %s once media reached the pushed handover; "+
			"states: %v", monitor.ChannelLive, run.states.states)
	}

	// And no longer, which is the half of the name that is a bound. The window a
	// push can drop media in is one d at most, so a DEGRADED span outlasting one
	// is no longer this window: it is media that stopped arriving, and this test
	// would be quietly asserting the negative case's subject instead of its own.
	degradedAt, liveAgain := degradedSpan(t, run)
	if span := liveAgain.Sub(degradedAt); span > sinkSegment {
		t.Errorf("the channel was %s for %s across a pushed handover, which cannot drop more "+
			"than %s of media; states: %v at %v", monitor.ChannelDegraded, span, sinkSegment,
			run.states.states, run.states.stamps)
	}

	// What the push dropped below the handover is counted rather than silent
	// (#658).
	if got := run.states.droppedOn(monitor.EdgeSink); got == 0 {
		t.Errorf("a pushed handover dropped the media below it and nothing was counted on %q",
			monitor.EdgeSink)
	}
}

// degradedSpan is when the channel first entered DEGRADED and when it next left
// it for LIVE. The two are read by position rather than by instant because under
// a scripted clock they can be the same instant — a verdict and the unit that
// clears it can land on one tick — and enteredAtAfter cannot express that.
func degradedSpan(t *testing.T, run *starvedRun) (time.Time, time.Time) {
	t.Helper()

	for i, state := range run.states.states {
		if state != monitor.ChannelDegraded {
			continue
		}
		for j := i + 1; j < len(run.states.states); j++ {
			if run.states.states[j] == monitor.ChannelLive {
				return run.states.stamps[i], run.states.stamps[j]
			}
		}
	}
	t.Fatalf("the channel never went %s and back to %s; states: %v",
		monitor.ChannelDegraded, monitor.ChannelLive, run.states.states)
	return time.Time{}, time.Time{}
}

// waitForConfigurations waits until the log records n Configurations, which is
// the only observable that says a reconfiguration has actually committed.
//
// The feed barrier cannot say it. Sink.Units counts a unit when the consume loop
// takes it — one line before it is placed — so feedPlaced returns while the unit
// that mints the Configuration may still be inside place. A clock advanced in
// that window delivers its poll to the Configuration on the *near* side of the
// boundary, whose presence tracker has real arrival stamps and correctly reports
// nothing; every instant this file measures is relative to the far side. Without
// this barrier all three tests here failed a few runs in fifteen, which is the
// same shape of flake #20 fixed in starve and for the same reason: a wait for a
// send is not a wait for the work the send causes.
func waitForConfigurations(t *testing.T, run *starvedRun, n int) {
	t.Helper()

	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		opened := len(configurationsOpened(t, run))
		if opened >= n {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the log records %d Configurations before the test's deadline, want %d", opened, n)
		}
	}
}

// configurationsOpened is when each Configuration on the log was opened, in
// order. It is the instant the silence clock for a Configuration with no unit in
// it starts from, so it is what the verdict's latency is measured against.
func configurationsOpened(t *testing.T, run *starvedRun) []time.Time {
	t.Helper()

	var instants []time.Time
	for _, event := range channelEvents(t, run.events) {
		if opened, ok := event.(api.ConfigurationOpened); ok {
			instants = append(instants, opened.Opened)
		}
	}
	return instants
}

// intervalAnchors is when each Interval on the log anchored, in the order the
// log records them. The anchor instant is where a Configuration's numbering
// begins, which is the reading both renderers take, so it is also the one that
// says whether a Configuration was pushed past its predecessor.
func intervalAnchors(t *testing.T, run *starvedRun) []time.Time {
	t.Helper()

	var anchors []time.Time
	for _, event := range channelEvents(t, run.events) {
		if opened, ok := event.(api.IntervalOpened); ok {
			anchors = append(anchors, opened.Anchor.At)
		}
	}
	return anchors
}

// TestAConfigurationOpeningBetweenPollsIsNotCalledSilentEarly is the unit-level
// guard #63's seed did not have, and #64 is the reason it could not (its own
// mutation round: `presence.lastSeen = time.Time{}` passed every scripted test).
//
// # Why no existing test sees it
//
// Sink.starvationThreshold is d − d/2 and the deadline poll is d/2, so the
// silence threshold equals the poll cadence *by construction*. Under a clock
// that only ever stopped on the poll grid, a generation always opened on a poll
// — and a silence clock started at the opening instant and one started at the
// epoch then reach their verdict at the same tick. The seeded and unseeded
// values differ only when a generation opens *between* two polls, which is every
// production reconfiguration and, until timing.ScriptedClock.AdvanceBetweenTicks
// existed, no scripted one.
//
// # The two halves
//
// One poll after opening off-grid, less than the threshold has elapsed since the
// Configuration opened, and a channel that says DEGRADED there is measuring
// silence from somewhere that is not the opening instant — which is the defect,
// stated as a time rather than as a state.
//
// Two polls after it the threshold has passed and the channel must say so. That
// is the silent-LIVE half, and it is the failure this milestone is named for: a
// Configuration that opens having received nothing has no arrival for any of the
// three clauses to measure against, so without the seed it reads LIVE with every
// track flagged present for as long as it is left running.
//
// Both are read after Drain has returned rather than between the polls, because
// the reporter is written on the sink's goroutine (see recordingStates.clk).
func TestAConfigurationOpeningBetweenPollsIsNotCalledSilentEarly(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name     string
		polls    int
		degraded bool
	}{
		// Inside the threshold measured from the opening instant, outside it
		// measured from the poll before — which is what the zero value is.
		{"one_poll_after_opening", 1, false},
		{"two_polls_after_opening", 2, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := startReconfiguringChannel(t, 10*time.Second)

			// The same in-cell reconfiguration the file's other tests use — the
			// second Configuration's handover is pushed a whole cell past every
			// unit that exists, so it opens having received nothing and receives
			// nothing after — split at the unit that carries the new epoch.
			units := reconfigureInsideTheOpeningCell(sinkEpoch)
			boundary := 0
			for i, unit := range units {
				if unit.TrackID == "v720" && unit.PTS > 0 && unit.ParamSets != nil {
					boundary = i
					break
				}
			}
			if boundary == 0 {
				t.Fatal("the fixture carries no second video epoch, so nothing reconfigures")
			}

			run.feedUnits(units[:boundary])
			waitForConfigurations(t, run, 1)

			// The whole of the setup: the clock stops strictly inside the poll
			// interval, so the Configuration the next unit mints opens between
			// two polls, exactly as a production reconfiguration does.
			between := run.clock.AdvanceBetweenTicks()
			run.feedUnits(units[boundary:])
			waitForConfigurations(t, run, 2)

			run.starve(time.Duration(c.polls) * pollStep)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			// Asserted rather than assumed, both of them: a fixture that drifted
			// onto the grid, or a second Configuration that received the units
			// that opened it, would keep passing while testing the case the
			// scripted clock could always express.
			openedAt := configurationsOpened(t, run)[1]
			if !openedAt.Equal(between) {
				t.Fatalf("the second Configuration opened at %s, not at the off-grid instant "+
					"%s — it is not the between-polls case", openedAt.Sub(sinkEpoch),
					between.Sub(sinkEpoch))
			}
			if off := openedAt.Sub(sinkEpoch) % pollStep; off == 0 {
				t.Fatalf("the second Configuration opened at %s, which is on the %s poll grid",
					openedAt.Sub(sinkEpoch), pollStep)
			}

			silence := sinkSegment - pollStep

			// Every instant the two messages below name is a poll's, and a poll
			// lands on the grid rather than at an offset from the opening: the
			// opening is off the grid by construction and starve advances from
			// it, so neither pollStep nor c.polls*pollStep is an instant this
			// run ever polled at. cells is the grid cell the opening landed in,
			// counted from sinkEpoch. The first poll at or after the opening is
			// the end of that cell, and the last of the c.polls that followed
			// is one cell short of cells+c.polls. Both messages are read exactly
			// once, by somebody who has no other number for how long the
			// Configuration had been open when it was judged.
			cells := int64(openedAt.Sub(sinkEpoch)/pollStep) + 1
			if degraded := run.states.sawState(monitor.ChannelDegraded); degraded != c.degraded {
				if c.degraded {
					lastPoll := time.Duration(cells+int64(c.polls)-1) * pollStep
					t.Fatalf("a Configuration that opened at %s and received nothing was still "+
						"not %s at the poll at %s, %d polls later and %s past its %s silence "+
						"threshold; states: %v", openedAt.Sub(sinkEpoch), monitor.ChannelDegraded,
						lastPoll, c.polls, lastPoll-openedAt.Sub(sinkEpoch)-silence, silence,
						run.states.states)
				}
				judged := time.Duration(cells) * pollStep
				t.Fatalf("a Configuration that opened at %s was called silent at the poll at %s, "+
					"only %s later and inside its %s threshold: the silence clock did not start "+
					"at the opening instant; states: %v", openedAt.Sub(sinkEpoch),
					judged, judged-openedAt.Sub(sinkEpoch), silence,
					run.states.states)
			}
		})
	}
}
