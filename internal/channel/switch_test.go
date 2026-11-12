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

// A redundancy switch is a re-anchor, and this is the measurement that says the
// event needs no consumer here either (ING-13, TIME-8, m3-contribution AD-5).
//
// It is #157's republish measurement asked about a different event, and it is
// asked the same way on purpose: the task file for #162 said "SourceSwitched
// primes the stage so the break is reached without canBreakAnchor refusing it",
// and the epic's own correction turned that into a measurement first. The
// finding is the same. Two encoders feeding one channel are two clocks, so the
// standby's media genuinely leaves the anchor in force — which is precisely the
// evidence internal/timing's classify and Sink.reanchor exist to read. The
// switch therefore re-anchors through the generic place → reanchor path with
// exactly one new Interval, with the events delivered and with them withheld,
// and no flag is primed in sourceSaid.
//
// So there is no `case api.SourceSwitched` in this package, and the one line in
// internal/timing's hold/canBreakAnchor that this task was authorised to add is
// not added: nothing required it. What the event is for is the Detail naming
// both inputs and the log line — the operational narrative — and
// internal/ingest's arbiter is what writes both.
//
// # Why canBreakAnchor has nothing to refuse
//
// canBreakAnchor returns false while any *other* video track still agreed with
// the anchor in force at or after the suspect run's first arrival. That is the
// arm that would refuse a per-leg switch on a ladder, drop every unit in the
// run and climb fluxpackr_segments_refused_total — one rendition producing
// nothing instead of failing over. It has nothing to refuse here because the
// pairing rule forbids the shape that would trip it: a standby declares the
// *whole* video track set the channel's actives declare between them
// (checkTrackNames), so every video track switches at once and no track is left
// agreeing with the old anchor. The refusal is at load time and the fixture
// below is the admitted shape.
//
// # What #164 has to assert, and why it cannot be asserted here
//
// The other half of the claim is the pair that must *not* open an Interval. On
// a CMAF-Ingest active/standby pair the two encoders are on the inherited
// timeline and their tfdts agree, so the standby's first fragment lands on the
// grid position the anchor already maps it to — the anchor never moved, so
// there is nothing to break and no Interval opens (m3-contribution AD-6). It is
// the same fact as arm one of the live filler lane's
// TestALostInputFillsAndComesBackWithoutOverlappingANumber, where a tap
// reopening under a running encoder returns PTS that continues the anchor in
// force and the timeline carries no interval.opened at all.
//
// This package cannot assert it, because the CMAF-Ingest anchor is task #159's
// and reaching it needs the inherited-timeline stage that #159 owns. Task #164
// asserts it; this comment is the expectation it asserts against, and the
// reason the two halves are not the same test: one is about a clock that
// differs and one is about a clock that does not.

// switchEventsAt is what a failover produces on the composite's event channel:
// the active leg's socket closing, then the arbiter's own switch naming both
// inputs (internal/ingest's redundancy.go). SourceReconnected is *not* in the
// sequence and its absence is the difference from a republish — the standby was
// already connected, which is the whole point of hot/standby.
func switchEventsAt(base time.Time, switchAt int) []api.SourceEvent {
	at := base.Add(time.Duration(int64(switchAt)*reconfVideoStep) * time.Second / 90000)
	return []api.SourceEvent{
		{Kind: api.SourceConnected, At: base, Detail: "udp://127.0.0.1:5000 input main"},
		{Kind: api.SourceLost, At: at, Detail: "udp://127.0.0.1:5000 input main"},
		// Detail is the arbiter's, carried through unread — which is the point.
		{Kind: api.SourceSwitched, At: at, Detail: "from=main to=backup"},
	}
}

// runSwitch drains the restart fixture with the switch sequence interleaved at
// the handover.
//
// The fixture is restartUnits, the same one the republish measurement uses, and
// for the same reason: what a switch to a second encoder looks like to this
// package is a run of units whose timestamps have restarted. A standby is not a
// different *kind* of clock from a republished publisher — both are somebody
// else's encoder — so a second fixture would be a second spelling of one fact.
func runSwitch(t *testing.T, deliver bool) (trunkRun, *countingReanchors) {
	t.Helper()

	const switchAt = 100

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	report := &countingReanchors{
		Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a"),
	}
	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = report
	sink := NewSink(options)

	units := restartUnits(sinkEpoch, switchAt, nil)
	sourceEvents := switchEventsAt(sinkEpoch, switchAt)
	handoverPTS := int64(switchAt) * reconfVideoStep

	in := make(chan api.MediaUnit)
	said := make(chan api.SourceEvent)
	go func() {
		defer close(in)
		defer close(said)

		if deliver {
			said <- sourceEvents[0]
		}
		handed := false
		for _, unit := range units {
			// The switch is announced when the standby's first unit is about to
			// go in: its video PTS has returned to zero while the ones before it
			// had climbed past the switch point.
			if !handed && unit.TrackID == "v720" && unit.PTS == 0 &&
				unit.ArrivalTS.After(sinkEpoch.Add(time.Duration(handoverPTS)*time.Second/90000-time.Millisecond)) {
				if deliver {
					for _, event := range sourceEvents[1:] {
						said <- event
					}
				}
				handed = true
			}
			in <- unit
		}
		if !handed {
			t.Error("the fixture never reset its timestamps, so no switch was announced")
		}
	}()

	var told chan api.SourceEvent
	if deliver {
		told = said
	} else {
		// Nothing is sent on it, and Drain is handed nil the way a caller with
		// no event stream hands it nil.
		go func() {
			for range said {
			}
		}()
	}
	if err := sink.Drain(t.Context(), in, told); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}, report
}

// TestASwitchToAStandbyWithItsOwnClockReAnchorsOnce is the criterion, all five
// halves of it, measured with the events delivered.
func TestASwitchToAStandbyWithItsOwnClockReAnchorsOnce(t *testing.T) {
	t.Parallel()
	run, report := runSwitch(t, true)
	logged := run.timelineEvents(t)

	opened := map[api.IntervalID]api.IntervalOpened{}
	closed := map[api.IntervalID]api.IntervalClosed{}
	configurations := 0
	var grids []api.GridConfig
	for _, event := range logged {
		switch typed := event.(type) {
		case api.IntervalOpened:
			opened[typed.IntervalID] = typed
		case api.IntervalClosed:
			closed[typed.IntervalID] = typed
		case api.ConfigurationOpened:
			configurations++
			grids = append(grids, typed.Grid)
		}
	}

	// **One new Interval**, and exactly one. A second would mean the handover
	// was counted twice — once from the media and once from an event — which is
	// the failure a consumer added here without this measurement would have
	// introduced.
	if len(opened) != 2 {
		t.Fatalf("the switch opened %d Intervals, want 2 — the first and the re-anchored one: %v",
			len(opened), opened)
	}
	first, second := api.IntervalID(1), api.IntervalID(2)
	// The reason is on the *closing* row and not on the opening one:
	// api.IntervalOpened carries ConfigID, IntervalID, Anchor and Opened and no
	// reason at all, because the cause belongs to the boundary and the boundary
	// is what closes. The task file asked for it on interval.opened; this is the
	// correction, and it is the same row #156's SRT restore lane read live
	// (reason="anchor-broken", 14 ms after the re-accept).
	if got := closed[first].Reason; got != api.IntervalAnchorBroken {
		t.Errorf("Interval %d closed with reason %q, want %q: a switch is a broken anchor",
			first, got, api.IntervalAnchorBroken)
	}
	if opened[first].Anchor == opened[second].Anchor {
		t.Error("the standby's Interval opened on the anchor that had just broken")
	}

	// **The same ConfigID.** Both legs of a redundant pair carry the same
	// content at the same preset, so nothing was configured differently and
	// minting a ConfigID would move the storage namespace and orphan every
	// segment written so far (ADR-0004). It is also what makes the switch
	// invisible in a manifest beyond the discontinuity itself.
	if got := run.ConfigID(); got != 1 {
		t.Errorf("the sink ended under Configuration %d, want 1 — the switch changed no format", got)
	}
	if configurations != 1 {
		t.Errorf("the log holds %d ConfigurationOpened rows, want 1", configurations)
	}

	// **availabilityStartTime unmoved.** The grid is arithmetic over an
	// immutable origin, so a switch that moved it would renumber every segment
	// already in a client's playlist (TIME-1).
	if len(grids) == 0 {
		t.Fatal("the log announces no grid")
	}
	lock, err := api.TimingLockAt(logged, sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	if lock.Grid.AvailabilityStart != grids[0].AvailabilityStart {
		t.Errorf("the projected availabilityStartTime is %s, want the announced %s",
			lock.Grid.AvailabilityStart, grids[0].AvailabilityStart)
	}

	// **No number overlap.** The store's cursor is monotonic per Configuration,
	// so a standby placed back where its own timestamps pointed would have every
	// segment after the switch refused for the life of the channel — which is
	// the zero-refusals half of the live lane's criterion, measured here at unit
	// level.
	for _, track := range []api.TrackID{"v720", "a-main"} {
		produced := storedSegmentsUnderConfig(t, run.segments, 1, track)
		if len(produced) < 2 {
			t.Fatalf("%s completed %d segments across the switch, want at least 2", track, len(produced))
		}
		for i := 1; i < len(produced); i++ {
			if produced[i] <= produced[i-1] {
				t.Errorf("%s wrote segment %d after %d; a switch reuses no number",
					track, produced[i], produced[i-1])
			}
		}
	}

	// **The counter advanced by one**, on the Interval the re-anchor opened.
	if report.reanchors != 1 {
		t.Errorf("the reporter saw %d re-anchors across the switch, want exactly 1", report.reanchors)
	}
	if report.intervals != uint64(second) {
		t.Errorf("the re-anchor reported Interval %d, want %d", report.intervals, second)
	}

	// And the channel never stopped. A failover that published a StateChange
	// would make a dashboard and a view service replaying the log both report an
	// outage that the redundancy exists to prevent — which is the risk the
	// SourceLost in the sequence carries.
	stopped := 0
	for _, event := range logged {
		if change, ok := event.(api.StateChange); ok && change.State == monitor.ChannelStopped {
			stopped++
		}
	}
	if stopped != 1 {
		t.Errorf("the log holds %d StateChange rows to %s across a switch, want exactly 1",
			stopped, monitor.ChannelStopped)
	}
}

// TestTheSwitchEventChangesNothingTheMediaDoesNotSay is the control, and it is
// the test that would have to change if a consumer were ever added — which is
// what makes it the right place to record why there is not one.
//
// A future task that primes a re-anchor from SourceSwitched will find this
// failing, and the failure is the question it has to answer: what did the event
// add that the standby's clock did not?
func TestTheSwitchEventChangesNothingTheMediaDoesNotSay(t *testing.T) {
	t.Parallel()
	withEvents, told := runSwitch(t, true)
	withoutEvents, silent := runSwitch(t, false)

	if told.reanchors != silent.reanchors {
		t.Errorf("the switched run re-anchored %d times and the silent one %d; the event is "+
			"supposed to report the failover, not cause it", told.reanchors, silent.reanchors)
	}
	if told.intervals != silent.intervals {
		t.Errorf("the switched run re-anchored into Interval %d and the silent one into %d",
			told.intervals, silent.intervals)
	}
	if withEvents.ConfigID() != withoutEvents.ConfigID() {
		t.Errorf("the switched run ended under Configuration %d and the silent one under %d",
			withEvents.ConfigID(), withoutEvents.ConfigID())
	}
	if got, want := countIntervals(withEvents.timelineEvents(t)),
		countIntervals(withoutEvents.timelineEvents(t)); got != want {
		t.Errorf("the switched run opened %d Intervals and the silent one %d", got, want)
	}
}
