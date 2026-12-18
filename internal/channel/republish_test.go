package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A republish is a re-anchor, and this is the measurement that says the event
// needs no consumer here (MEDIA-2, TIME-8, #157).
//
// Under `republish: "replace"` an Enhanced RTMP door closes the incumbent and
// hands the channel to the second publisher, so the branch reports
// SourceConnected → SourceLost → SourceRepublished → SourceReconnected and the
// media that follows is a *different encoder's clock*. #157's criterion is what
// the channel then does with it: exactly one new Interval, the same ConfigID, no
// segment number reused, availabilityStartTime unmoved, and
// open_origin_reanchors_total advanced by one.
//
// **The finding this file records is that nothing had to be built for that.**
// The four events are delivered here, through the same channel a running node
// delivers them on, and the outcome is the outcome restartUnits already
// produces with no events at all: the anchoring stage sees the timestamps leave
// the anchor in force, sets GridUnit.Boundary, and Sink.place re-anchors on it
// (sink.go's `if placed.Boundary`). A republished publisher's clock genuinely
// differs, which is exactly the evidence that path exists to read — so
// SourceRepublished is a *report* of something the media itself already proves,
// not a trigger for it.
//
// That is why there is no `case api.SourceRepublished` anywhere in this package,
// and why loss.go in particular must not grow one:
// TestARepublishOrASwitchLeavesTheLossVerdictAlone (#155) forbids it by name,
// on the ground that nothing in the event path can open an Interval at all —
// Sink.reanchor is reached only from place, on a media unit. Had this
// measurement come out the other way, the fix would have been to prime a flag in
// Sink.sourceSaid and consume it in place; it did not, so the flag does not
// exist and this comment is the reason.
//
// The events are not decoration. SourceLost reaches the loss detector and sets
// its latch, which is the one way the sequence could have changed the answer —
// a channel that went to filler across the handover, or ended its fill on the
// strength of the reconnect rather than on media, would show up here as a
// second Interval, a filler span, or a state change that the eventless run does
// not have.
//
// #156's SRT restore lane is the same fact at live level and was measured
// independently: a killed feeder and a new ffmpeg reconnecting with restarted
// timestamps closes the interval 14 ms after the re-accept with
// reason="anchor-broken", re-anchors once, and continues — one Interval, through
// this same place → reanchor path, with no event consumer involved. Its row is
// in docs/internal/archive/m3-contribution-verification.md under #156 (archive
// `c78d3ec`/`76192fa`).
//
// # What the event still buys, and why it is not an IntervalReason
//
// One thing is left on the table once the re-anchor needs no priming: the
// closing row says reason="anchor-broken", the same as an encoder restart, so
// the durable log does not distinguish a republish from a restart. The decision
// is that it should not, and it is written here rather than left to be
// relitigated:
//
//  1. api.IntervalReason is **frozen**, and its own doc says what its values
//     are: "one of ADR-0004's three boundary causes", distinguished because "a
//     manifest renderer treats them differently". They are renderer
//     behaviours, not causes. A renderer does nothing different for a
//     republish than for a restart — both are a discontinuity within one grid.
//  2. IntervalAnchorBroken already covers more than one cause under one reason —
//     its doc enumerates "an encoder restart, a PCR break" (a PTS wrap was a
//     third until #1061 made it a continuation). A republish is another
//     instance of that cause, not a new reason. (That
//     enumeration would read better with a republish in it; pkg/api is frozen
//     and out of this task's scope, so it is left for #164's docs sweep.)
//  3. A new reason would have to be *told* to the sink, because the media alone
//     cannot say which cause broke the anchor — which is exactly the priming
//     flag this measurement showed is unnecessary. It would trade a
//     proven-unnecessary mechanism for a distinction nothing consumes.
//
// The residual, stated rather than implied: a follower replaying only the
// timeline cannot tell a republish from a restart. Nothing in its job depends on
// it — both mean "the map from the encoder's timeline onto the grid moved,
// re-derive the lock" — and the operator-facing answer is already on the node's
// log, where SourceRepublished names the app and the input (and never the key).
// If a requirement ever needs the cause in the durable log, the right shape is a
// source-event row of its own, not a fourth IntervalReason: that keeps the
// renderer's vocabulary and the operational narrative on separate axes.

// republishEventsAt is the four events a `replace` republish produces, with the
// handover landing at the same instant the second publisher's first unit does.
func republishEventsAt(base time.Time, restartAt int) []api.SourceEvent {
	at := base.Add(time.Duration(int64(restartAt)*reconfVideoStep) * time.Second / 90000)
	// The detail is what the branch puts there: the app and the input, and never
	// the stream key (OPS-5). It is carried through unread, which is the point.
	const detail = "ertmp://ladder input hi"
	return []api.SourceEvent{
		{Kind: api.SourceConnected, At: base, Detail: detail},
		{Kind: api.SourceLost, At: at, Detail: detail},
		{Kind: api.SourceRepublished, At: at, Detail: detail},
		{Kind: api.SourceReconnected, At: at, Detail: detail},
	}
}

// runRepublish drains the restart fixture with the republish event sequence
// interleaved at the handover.
//
// One goroutine drives both channels so the interleaving is deterministic: the
// three handover events are sent between the last unit of the first publisher
// and the first unit of the second, which is the order a running node produces
// and the order that would matter if the events did anything.
func runRepublish(t *testing.T) (trunkRun, *countingReanchors) {
	t.Helper()

	const restartAt = 100
	return runRepublishOf(t, restartAt, restartUnits(sinkEpoch, restartAt, nil))
}

// runRepublishOf is runRepublish over any stream whose second publisher's clock
// starts again from zero at frame restartAt.
func runRepublishOf(t *testing.T, restartAt int, units []api.MediaUnit) (trunkRun, *countingReanchors) {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	report := &countingReanchors{
		Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a"),
	}
	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = report
	sink := NewSink(options)

	sourceEvents := republishEventsAt(sinkEpoch, restartAt)
	handoverPTS := int64(restartAt) * reconfVideoStep

	in := make(chan api.MediaUnit)
	said := make(chan api.SourceEvent)
	go func() {
		defer close(in)
		defer close(said)

		said <- sourceEvents[0]
		handed := false
		for _, unit := range units {
			// The handover is announced when the first unit of the second
			// publisher is about to go in: its video PTS has returned to zero
			// while the ones before it had climbed past the restart point.
			if !handed && unit.TrackID == "v720" && unit.PTS == 0 &&
				unit.ArrivalTS.After(sinkEpoch.Add(time.Duration(handoverPTS)*time.Second/90000-time.Millisecond)) {
				for _, event := range sourceEvents[1:] {
					said <- event
				}
				handed = true
			}
			in <- unit
		}
		if !handed {
			t.Error("the fixture never reset its timestamps, so no handover was announced")
		}
	}()

	if err := sink.Drain(t.Context(), in, said); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}, report
}

// TestAReplaceRepublishReAnchorsWithNoConsumerForTheEvent is #157's channel-side
// criterion, all five halves of it, measured with the events delivered.
func TestAReplaceRepublishReAnchorsWithNoConsumerForTheEvent(t *testing.T) {
	t.Parallel()
	run, report := runRepublish(t)
	assertAReplaceRepublishReAnchors(t, run, report)
}

// assertAReplaceRepublishReAnchors is #157's five halves, read off one drained
// republish.
func assertAReplaceRepublishReAnchors(t *testing.T, run trunkRun, report *countingReanchors) {
	t.Helper()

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

	// **One new Interval**, and exactly one: the Configuration's first plus the
	// republished one. A second would mean the handover was counted twice — once
	// from the media and once from an event — which is the failure a consumer
	// added here without this measurement would have introduced.
	if len(opened) != 2 {
		t.Fatalf("the republish opened %d Intervals, want 2 — the first and the re-anchored one: %v",
			len(opened), opened)
	}
	first, second := api.IntervalID(1), api.IntervalID(2)
	if got := closed[first].Reason; got != api.IntervalAnchorBroken {
		t.Errorf("Interval %d closed with reason %q, want %q: a republish is a broken anchor",
			first, got, api.IntervalAnchorBroken)
	}
	if opened[first].Anchor == opened[second].Anchor {
		t.Error("the republished Interval opened on the anchor that had just broken")
	}

	// **The same ConfigID.** The second publisher restated the parameter sets
	// byte for byte, which is what an operator swapping encoders on one preset
	// does, so nothing was configured differently and minting a ConfigID would
	// move the storage namespace and orphan every segment written so far
	// (ADR-0004).
	if got := run.ConfigID(); got != 1 {
		t.Errorf("the sink ended under Configuration %d, want 1 — the republish changed no format", got)
	}
	if configurations != 1 {
		t.Errorf("the log holds %d ConfigurationOpened rows, want 1", configurations)
	}

	// **availabilityStartTime unmoved.** The grid is arithmetic over an
	// immutable origin, so a handover that moved it would renumber every segment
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
	// so a republish placed back where the reset timestamps pointed would have
	// every segment after it refused for the life of the channel.
	for _, track := range []api.TrackID{"v720", "a-main"} {
		produced := storedSegmentsUnderConfig(t, run.segments, 1, track)
		if len(produced) < 2 {
			t.Fatalf("%s completed %d segments across the republish, want at least 2", track, len(produced))
		}
		for i := 1; i < len(produced); i++ {
			if produced[i] <= produced[i-1] {
				t.Errorf("%s wrote segment %d after %d; a republish reuses no number",
					track, produced[i], produced[i-1])
			}
		}
	}

	// **The counter advanced by one**, on the Interval the re-anchor opened.
	if report.reanchors != 1 {
		t.Errorf("the reporter saw %d re-anchors across the republish, want exactly 1", report.reanchors)
	}
	if report.intervals != uint64(second) {
		t.Errorf("the re-anchor reported Interval %d, want %d", report.intervals, second)
	}

	// And the channel never stopped: the one StateChange to STOPPED is the end
	// of the run. A handover that published one would make a dashboard and a
	// view service replaying the log both report an outage that never happened —
	// which is the risk the SourceLost in the sequence carries.
	stopped := 0
	for _, event := range logged {
		if change, ok := event.(api.StateChange); ok && change.State == monitor.ChannelStopped {
			stopped++
		}
	}
	if stopped != 1 {
		t.Errorf("the log holds %d StateChange rows to %s across a republish, want exactly 1",
			stopped, monitor.ChannelStopped)
	}
}

// TestTheRepublishEventChangesNothingTheMediaDoesNotSay is the measurement
// stated as a comparison rather than as a claim: the same fixture, once with the
// four events and once with none, has to reach the same Intervals, the same
// ConfigID and the same re-anchor count.
//
// It is the test that would have to change if a consumer were ever added, which
// is what makes it the right place to record why there is not one. A future task
// that primes a re-anchor from SourceRepublished will find this failing, and the
// failure is the question it has to answer: what did the event add that the
// clock did not?
func TestTheRepublishEventChangesNothingTheMediaDoesNotSay(t *testing.T) {
	t.Parallel()
	withEvents, told := runRepublish(t)

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	silent := &countingReanchors{
		Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a"),
	}
	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = silent
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range restartUnits(sinkEpoch, 100, nil) {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain without events: %v", err)
	}
	quiet := trunkRun{sink: sink, segments: segments, events: events}

	if told.reanchors != silent.reanchors {
		t.Errorf("the republished run re-anchored %d times and the silent one %d; the event is "+
			"supposed to report the handover, not cause it", told.reanchors, silent.reanchors)
	}
	if told.intervals != silent.intervals {
		t.Errorf("the republished run re-anchored into Interval %d and the silent one into %d",
			told.intervals, silent.intervals)
	}
	if withEvents.ConfigID() != quiet.ConfigID() {
		t.Errorf("the republished run ended under Configuration %d and the silent one under %d",
			withEvents.ConfigID(), quiet.ConfigID())
	}
	if got, want := countIntervals(withEvents.timelineEvents(t)), countIntervals(quiet.timelineEvents(t)); got != want {
		t.Errorf("the republished run opened %d Intervals and the silent one %d", got, want)
	}
}

func countIntervals(logged []api.TimelineEvent) int {
	intervals := 0
	for _, event := range logged {
		if _, ok := event.(api.IntervalOpened); ok {
			intervals++
		}
	}
	return intervals
}
