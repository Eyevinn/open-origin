package channel

import (
	"sort"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// An encoder restart is the other half of Phase 4's channel-level criterion, and
// it is the half that has to be true for the *same* Configuration: a restart that
// changed nothing about the format is not a new Configuration, so the ConfigID,
// the storage namespace, the grid and availabilityStartTime all stay and only the
// Interval and its anchor move (ADR-0004, TIME-1).
//
// These run through the real Sink over a hand-built stream, for the same reason
// reconfigure_test.go does: the committed capture carries one continuous timeline
// by construction, and a PTS reset needs a second one nobody recorded.

// restartUnits builds an eight-second stream on the fixture's declared track set
// and restarts the encoder halfway through it: at frame restartAt both tracks'
// timestamps return to zero while their arrival stamps carry on, which is what
// `ffmpeg` coming back on the same command actually puts on the wire.
//
// The parameter sets are restated on the restart's first IDR, byte for byte, and
// that is the point rather than an incidental detail: a restart with unchanged
// settings restates what it already said. So this fixture is exactly the case
// where a naive reading of the classifier — "a run carrying parameter sets is a
// reconfiguration" — mints a Configuration that nothing changed.
func restartUnits(base time.Time, restartAt int, resumed *api.ParamSets) []api.MediaUnit {
	const frames = 200

	videoSets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	if resumed == nil {
		resumed = videoSets
	}
	audioSets := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}

	var units []api.MediaUnit
	for frame := range frames {
		elapsed := int64(frame) * reconfVideoStep
		pts := elapsed
		if frame >= restartAt {
			pts = int64(frame-restartAt) * reconfVideoStep
		}

		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(elapsed) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		switch frame {
		case 0:
			unit.ParamSets = videoSets
		case restartAt:
			unit.ParamSets = resumed
		}
		units = append(units, unit)
	}

	// Audio at 48 kHz, restarting with the video: one mux, one restart.
	audioAt := func(frame int) int64 { return int64(frame) * reconfAudioStep }
	restartPTS := int64(restartAt) * reconfVideoStep
	for frame := 0; audioAt(frame) < int64(frames)*reconfVideoStep; frame++ {
		elapsed := audioAt(frame)
		pts := elapsed
		if elapsed >= restartPTS {
			pts = elapsed - restartPTS
		}

		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(elapsed) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = audioSets
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool { return units[i].ArrivalTS.Before(units[j].ArrivalTS) })
	return units
}

// runRestart drains restartUnits through a real Sink.
func runRestart(t *testing.T) trunkRun {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	sink := NewSink(sinkOptions(segments, events, sinkEpoch))

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range restartUnits(sinkEpoch, 100, nil) {
			in <- unit
		}
	}()

	if err := sink.Drain(t.Context(), in); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// TestAPTSJumpClosesTheIntervalAndOpensTheNext is the outline's unticked box:
// IntervalClosed{AnchorBroken} plus IntervalOpened, on the same Configuration.
func TestAPTSJumpClosesTheIntervalAndOpensTheNext(t *testing.T) {
	run := runRestart(t)
	events := run.timelineEvents(t)

	// Keyed by which Interval each row is about rather than by position. The rows
	// are read back ordered by instant, and a re-anchor's instant is the grid
	// boundary the new anchor snapped to — a fact about the stream — while the
	// closing row at the end of a run is stamped from the clock. On a scripted
	// clock that never advanced those two orderings differ, and asserting on
	// position would be asserting on the fixture's clock rather than on the log.
	closed := map[api.IntervalID]api.IntervalClosed{}
	opened := map[api.IntervalID]api.IntervalOpened{}
	for _, event := range events {
		switch typed := event.(type) {
		case api.IntervalClosed:
			closed[typed.IntervalID] = typed
		case api.IntervalOpened:
			opened[typed.IntervalID] = typed
		}
	}

	// Two Intervals: the Configuration's first, and the re-anchored one.
	if len(opened) != 2 || len(closed) != 2 {
		t.Fatalf("the log holds %d IntervalOpened and %d IntervalClosed rows, want 2 of each",
			len(opened), len(closed))
	}
	first, second := api.IntervalID(1), api.IntervalID(2)
	if _, ok := opened[second]; !ok {
		t.Fatalf("no Interval %d was opened; the log holds %v", second, opened)
	}

	if got := closed[first].Reason; got != api.IntervalAnchorBroken {
		t.Errorf("Interval %d closed with reason %q, want %q", first, got, api.IntervalAnchorBroken)
	}
	if got := closed[second].Reason; got != api.IntervalChannelStopped {
		t.Errorf("Interval %d closed with reason %q, want %q — the end of the run",
			second, got, api.IntervalChannelStopped)
	}

	// The anchor moved and the two rows say where to. A follower replaying this log
	// derives its own timing lock from exactly these numbers (HA-4), so a boundary
	// that closed and opened on the same anchor would be a boundary it could not
	// see.
	if opened[first].Anchor == opened[second].Anchor {
		t.Error("the re-anchored Interval opened on the anchor that had just broken")
	}
	if !closed[first].Closed.Equal(opened[second].Opened) {
		t.Errorf("Interval %d closed at %s and %d opened at %s; a re-anchor is contiguous",
			first, closed[first].Closed, second, opened[second].Opened)
	}

	// The boundary is where the content changed, not where the verdict was
	// reached. The two differ by however long the evidence took to corroborate,
	// and a row stamped at the verdict would attribute the new Interval's first
	// segments to the old one.
	if got, want := opened[second].Opened, opened[second].Anchor.At; !got.Equal(want) {
		t.Errorf("Interval %d opened at %s, want its own anchor's grid boundary %s", second, got, want)
	}
}

// TestARestartThatChangedNothingKeepsItsConfiguration: ADR-0004's rule, and the
// case the fixture is built to catch. A restart restates its parameter sets, so
// the run that carries it reaches internal/timing as a reconfigure-shaped
// boundary — but the epoch is byte-for-byte what this Configuration already
// describes, so nothing was configured differently and minting a ConfigID would
// move the storage namespace and orphan every segment written so far.
func TestARestartThatChangedNothingKeepsItsConfiguration(t *testing.T) {
	run := runRestart(t)

	if got := run.ConfigID(); got != 1 {
		t.Fatalf("the sink ended writing under Configuration %d, want 1 — nothing about the format changed", got)
	}

	configurations := 0
	for _, event := range run.timelineEvents(t) {
		if _, ok := event.(api.ConfigurationOpened); ok {
			configurations++
		}
	}
	if configurations != 1 {
		t.Errorf("the log holds %d ConfigurationOpened rows, want 1", configurations)
	}
}

// TestTheGridDoesNotMoveAcrossAReanchor is TIME-1 stated as a test: the anchor
// moves, availabilityStartTime does not. It is the invariant the whole design
// rests on — the grid is arithmetic over an immutable origin, so a re-anchor that
// moved that origin would renumber every segment already written and every
// segment number already in a client's playlist.
func TestTheGridDoesNotMoveAcrossAReanchor(t *testing.T) {
	run := runRestart(t)

	var grids []api.GridConfig
	for _, event := range run.timelineEvents(t) {
		if opened, ok := event.(api.ConfigurationOpened); ok {
			grids = append(grids, opened.Grid)
		}
	}
	if len(grids) == 0 {
		t.Fatal("the log announces no grid")
	}

	// One Configuration, so one grid — and the availabilityStartTime in it is the
	// only one any manifest can render.
	for i, grid := range grids[1:] {
		if grid != grids[0] {
			t.Errorf("grid %d differs from the first:\n got %+v\nwant %+v", i+1, grid, grids[0])
		}
	}

	lock, err := api.TimingLockAt(run.timelineEvents(t), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	if lock.Grid.AvailabilityStart != grids[0].AvailabilityStart {
		t.Errorf("the projected availabilityStartTime is %s, want the announced %s",
			lock.Grid.AvailabilityStart, grids[0].AvailabilityStart)
	}
}

// TestBothTracksKeepProducingAcrossAReanchor: a restart must not cost a track its
// production on either side of the boundary, and the segments after it must be
// *ahead* of the ones before — a re-anchor that placed the resumed stream back
// where the reset PTS pointed would have every segment refused by the store's
// monotonic cursor for the life of the Configuration, which is the failure
// 356ff1c's clamp was hiding.
func TestBothTracksKeepProducingAcrossAReanchor(t *testing.T) {
	run := runRestart(t)

	for _, track := range []api.TrackID{"v720", "a-main"} {
		produced := storedSegmentsUnderConfig(t, run.segments, 1, track)
		if len(produced) < 2 {
			t.Fatalf("%s completed %d segments across a restart, want at least 2", track, len(produced))
		}
		for i := 1; i < len(produced); i++ {
			if produced[i] <= produced[i-1] {
				t.Errorf("%s wrote segment %d after %d; positions must advance", track, produced[i], produced[i-1])
			}
		}
	}
}

// TestAReanchorIsNotTheChannelStopping: the channel never stopped, so nothing on
// this boundary may say it did. The one StateChange to STOPPED is the real end of
// the run — a re-anchor that published one would make an operator's dashboard and
// a view service replaying the log both report an outage that never happened.
func TestAReanchorIsNotTheChannelStopping(t *testing.T) {
	run := runRestart(t)

	stopped := 0
	for _, event := range run.timelineEvents(t) {
		if change, ok := event.(api.StateChange); ok && change.State == monitor.ChannelStopped {
			stopped++
		}
	}
	if stopped != 1 {
		t.Errorf("the log holds %d StateChange rows to %s, want exactly 1 — the end of the run",
			stopped, monitor.ChannelStopped)
	}
}

// TestTheReanchorCounterMoves closes the trap monitor.Reanchored was in: declared,
// implemented, and called from nothing, which is exactly the shape
// monitor.ChannelDegraded had before Phase 3 and reads on a dashboard as a healthy
// zero. It is the counter the manual verification checks, so a channel-level
// re-anchor that did not move it would be unverifiable from outside.
func TestTheReanchorCounterMoves(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	report := &countingReanchors{
		Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a"),
	}
	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = report
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range restartUnits(sinkEpoch, 100, nil) {
			in <- unit
		}
	}()

	if err := sink.Drain(t.Context(), in); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if report.reanchors != 1 {
		t.Errorf("the reporter saw %d re-anchors, want exactly 1", report.reanchors)
	}
	if report.intervals != 2 {
		t.Errorf("the re-anchor reported Interval %d, want 2", report.intervals)
	}
}

// TestARestartWithNewSettingsIsOneBoundaryAndNotTwo is where a re-anchor and a
// reconfiguration arrive together, which is what restarting an encoder with a
// different `-s` actually does: the timestamps reset *and* the parameter sets
// changed.
//
// internal/timing cannot tell the two apart — it sees a corroborated run carrying
// a parameter set, and whether that epoch is new is a question about the epoch the
// open Configuration already describes. So it reports a boundary and the sink
// decides which one it was. The decision has to be exclusive: minting a
// Configuration already opens its first Interval on the new anchor, so treating
// the same unit as a re-anchor too would record a second Interval with nothing in
// it — one boundary in the stream showing up as two in the log, which is a
// timeline no follower can reconstruct the truth from.
func TestARestartWithNewSettingsIsOneBoundaryAndNotTwo(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	sink := NewSink(sinkOptions(segments, events, sinkEpoch))

	resumed := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range restartUnits(sinkEpoch, 100, resumed) {
			in <- unit
		}
	}()

	if err := sink.Drain(t.Context(), in); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	run := trunkRun{sink: sink, segments: segments, events: events}

	if got := run.ConfigID(); got != 2 {
		t.Fatalf("the sink ended writing under Configuration %d, want 2 — the format changed", got)
	}

	// One Interval per Configuration, opened once each. A spurious second Interval
	// on the new Configuration is what the anchor comparison in Sink.reanchor
	// exists to prevent, and it is invisible in any test whose reconfiguration
	// arrives without a PTS jump.
	opened := map[api.ConfigID][]api.IntervalID{}
	for _, event := range run.timelineEvents(t) {
		if row, ok := event.(api.IntervalOpened); ok {
			opened[row.ConfigID] = append(opened[row.ConfigID], row.IntervalID)
		}
	}
	for _, configID := range []api.ConfigID{1, 2} {
		if got := opened[configID]; len(got) != 1 || got[0] != firstInterval {
			t.Errorf("Configuration %d opened Intervals %v, want exactly [%d]", configID, got, firstInterval)
		}
	}

	// And the old Configuration ended as a reconfiguration, not as an anchor break:
	// both are true of the stream, and ADR-0004's is the one that names what changed
	// about the packaging.
	for _, event := range run.timelineEvents(t) {
		if row, ok := event.(api.IntervalClosed); ok && row.ConfigID == 1 {
			if row.Reason != api.IntervalReconfigured {
				t.Errorf("Configuration 1 closed with reason %q, want %q",
					row.Reason, api.IntervalReconfigured)
			}
		}
	}
}

// countingReanchors counts the one method this file is about and delegates every
// other one to a real Health reporter, so the double stays a double rather than
// becoming a second implementation of the interface — and so a method added to
// monitor.Reporter later does not silently become a nil call here.
type countingReanchors struct {
	monitor.Reporter

	reanchors int
	intervals uint64
}

func (c *countingReanchors) Reanchored(intervalID uint64) {
	c.reanchors++
	c.intervals = intervalID
}
