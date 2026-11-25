package channel

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
//
// internal/timing's reanchor_test.go (same basename) proves the same event one
// layer down: that the evidence buffer classifies a restart as a channel-level
// re-anchor only when every rendition restarts together, and as one leg's own
// problem otherwise. This file proves the Sink carries that classification through
// to stored segments and their Configuration.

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

	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// TestAPTSJumpClosesTheIntervalAndOpensTheNext is the outline's unticked box:
// IntervalClosed{AnchorBroken} plus IntervalOpened, on the same Configuration.
func TestAPTSJumpClosesTheIntervalAndOpensTheNext(t *testing.T) {
	t.Parallel()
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

	// Each row records the drift its anchor was set with, which a restart
	// judges the feed against (OUT-8, #2260): without it the restart after
	// a re-anchor derives its anchor afresh and moves the map.
	for id, row := range opened {
		if row.Drift == nil {
			t.Errorf("Interval %d's row records no drift", id)
		}
	}
}

// TestARestartThatChangedNothingKeepsItsConfiguration: ADR-0004's rule, and the
// case the fixture is built to catch. A restart restates its parameter sets, so
// the run that carries it reaches internal/timing as a reconfigure-shaped
// boundary — but the epoch is byte-for-byte what this Configuration already
// describes, so nothing was configured differently and minting a ConfigID would
// move the storage namespace and orphan every segment written so far.
func TestARestartThatChangedNothingKeepsItsConfiguration(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if report.reanchors != 1 {
		t.Errorf("the reporter saw %d re-anchors, want exactly 1", report.reanchors)
	}
	if report.intervals != 2 {
		t.Errorf("the re-anchor reported Interval %d, want 2", report.intervals)
	}
	// An encoder restart is a timeline break, not a rebind (#759).
	if len(report.causes) != 1 || report.causes[0] != timing.CauseTimeline {
		t.Errorf("the encoder restart was counted under %v, want [%s]", report.causes, timing.CauseTimeline)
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
	t.Parallel()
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

	if err := sink.Drain(t.Context(), in, nil); err != nil {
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
	causes    []timing.ReanchorCause
}

func (c *countingReanchors) Reanchored(intervalID uint64, cause timing.ReanchorCause) {
	c.causes = append(c.causes, cause)
	c.reanchors++
	c.intervals = intervalID
}

// TestACauselessReanchorIsSaidAsAnErrorAndCountedAsTimeline is D4.5 on #955:
// the anchoring stage stamps a cause on every boundary it opens (#759), so one
// with none is that promise broken. The sink counts it under timeline and says
// it once, as an ERROR naming the channel and the track whose unit opened it;
// a boundary with a cause is counted under it and says nothing.
func TestACauselessReanchorIsSaidAsAnErrorAndCountedAsTimeline(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		stamped, want timing.ReanchorCause
		errors        int
	}{
		{"", timing.CauseTimeline, 1},
		{timing.CauseRebind, timing.CauseRebind, 0},
	} {
		var logged bytes.Buffer
		sink := &Sink{options: SinkOptions{Channel: "ch",
			Logger: slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))}}
		placed := timing.GridUnit{Unit: api.MediaUnit{TrackID: "v720"}, Boundary: true, Cause: row.stamped}

		if got := sink.reanchorCause(placed, 2); got != row.want {
			t.Errorf("a boundary stamped %q is counted under %q, want %q", row.stamped, got, row.want)
		}
		lines := strings.Count(logged.String(), "level=ERROR")
		named := strings.Contains(logged.String(), "channel=ch") && strings.Contains(logged.String(), "track=v720")
		if lines != row.errors || row.errors > 0 && !named {
			t.Errorf("a boundary stamped %q logged %d ERROR lines, want %d naming channel ch and track v720:\n%s",
				row.stamped, lines, row.errors, logged.String())
		}
	}
}

// --- the runt segment at a re-anchor ---------------------------------------

// The restart the runt segment needs: four seconds of clean feed, six seconds of
// nothing, then the encoder back with audio one AAC frame ahead of video. Six
// seconds rather than one d, so that the position immediately below the new
// anchor is unambiguously inside the outage and not merely the cell the feed
// stopped in.
const (
	restartFrame = 100 // 4 s at 25 fps, and a grid boundary
	outageFrames = 150 // 6 s, three whole grid positions
)

// restartAfterOutage is restartUnits with the two facts a live encoder restart
// has and that fixture deliberately leaves out: the feed is *gone* while the
// encoder is down, and it comes back with audio a frame ahead of video.
//
// Both are load-bearing, and neither is decoration. The outage is what leaves the
// grid cells below the new anchor genuinely empty, so one frame written into one
// of them is a whole segment rather than a position the store refuses. The lead
// is TIME-4's interleaving: a mux emits the frame whose presentation time comes
// next, so the first AAC frame of a restart routinely precedes the IDR ADR-0002
// snaps the anchor from — which puts that one frame, and nothing else, below the
// Interval it belongs to.
//
// The lead is expressed as the resumed video starting one AAC frame *after* its
// own zero rather than as a negative audio timestamp. That is what a muxer
// actually puts on the wire, and a negative PTS would be a second thing for a
// reader of this fixture to hold in their head for no gain.
func restartAfterOutage(base time.Time, restartAt, outage int, lead int64) []api.MediaUnit {
	const frames = 450

	videoSets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	audioSets := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}

	resumeAt := restartAt + outage
	resumePTS := int64(resumeAt) * reconfVideoStep

	var units []api.MediaUnit
	for frame := range frames {
		if frame >= restartAt && frame < resumeAt {
			// The encoder is down. Nothing is on the wire, and the wall clock
			// carries on regardless — which is the whole of what an outage is.
			continue
		}

		elapsed := int64(frame) * reconfVideoStep
		pts := elapsed
		randomAccess := frame%reconfGOP == 0
		if frame >= resumeAt {
			// The resumed encoder counts from zero again, and its first picture is
			// an IDR whatever the cadence would have put there: a decoder joining
			// the new stream has nowhere else to start.
			pts = elapsed - resumePTS + lead
			randomAccess = frame == resumeAt || (frame-resumeAt)%reconfGOP == 0
		}

		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(elapsed) * time.Second / 90000),
			RandomAccess: randomAccess,
		}
		if frame == 0 || frame == resumeAt {
			unit.ParamSets = videoSets
		}
		units = append(units, unit)
	}

	for frame := 0; int64(frame)*reconfAudioStep < int64(frames)*reconfVideoStep; frame++ {
		elapsed := int64(frame) * reconfAudioStep
		if elapsed >= int64(restartAt)*reconfVideoStep && elapsed < resumePTS {
			continue
		}

		pts := elapsed
		if elapsed >= resumePTS {
			pts = elapsed - resumePTS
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

// drainUnits runs a hand-built stream through a real Sink, a real store and a
// real timeline.
func drainUnits(t *testing.T, units []api.MediaUnit) trunkRun {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	sink := NewSink(sinkOptions(segments, events, sinkEpoch))

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()

	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// TestALeadingAudioFrameWritesNoSegmentBelowTheReanchor is the runt segment,
// reproduced.
//
// At an encoder restart the anchor is snapped from a video IDR's arrival
// (ADR-0002), so audio that leads that IDR by one AAC frame maps below the grid
// boundary the new Interval opened at. The packager used to open that cell and
// write the single frame into it as a whole segment — measured live as
// `bytes=420 moofs=1 trun0_samples=1`, `tfdt` exactly 1024 ticks below the new
// Interval's first position — and the media playlist then advertised 21 ms of
// media as `#EXTINF:2.000`, unmarked, on the *old* side of
// `#EXT-X-DISCONTINUITY`. hls.js fetched it once and never asked for that
// rendition again: a permanent stall with no fatal error and no non-200, four
// runs out of four.
//
// The assertion is positional rather than a size bound, because a short segment
// is not by itself a defect — a track whose encoder dies mid-cell completes one
// short on purpose, and it is marked. What cannot be true is a segment inside the
// outage: those cells belong to the Interval that has closed, nothing produced
// them, and both renderers mark them absent. The live probe found exactly this
// asymmetry — the video and audio tracks' missing runs disagreeing by one
// position, always the position below the discontinuity — so the two tracks are
// checked against the same window.
//
// Fixture claim: audio-leads-video-at-reanchor.
func TestALeadingAudioFrameWritesNoSegmentBelowTheReanchor(t *testing.T) {
	t.Parallel()
	run := drainUnits(t, restartAfterOutage(sinkEpoch, restartFrame, outageFrames, reconfAudioStep))

	opened := reanchoredInterval(t, run)
	grid := run.grid(t)

	// The cells the outage covers: from the one the feed stopped in through to the
	// one the new Interval opened at. The fixture stops the feed on a grid boundary
	// so the first of them is genuinely empty rather than half-written, and that is
	// asserted rather than assumed — an outage that started mid-cell would leave a
	// legitimately short segment here and quietly weaken every check below.
	stopped := sinkEpoch.Add(time.Duration(restartFrame) * reconfVideoStep * time.Second / 90000)
	if !gridBoundary(grid, stopped) {
		t.Fatalf("the fixture stops the feed at %s, which is not a grid boundary — "+
			"the cell it stops in would hold a legitimately short segment", stopped)
	}
	from, to := segmentAt(t, grid, stopped), segmentAt(t, grid, opened.Anchor.At)
	if to-from < 2 {
		t.Fatalf("the outage covers positions [%d, %d), which is too few to leave the position "+
			"below the re-anchor empty", from, to)
	}

	for _, track := range []api.TrackID{"a-main", "v720"} {
		for _, seg := range storedSegmentsUnderConfig(t, run.segments, 1, track) {
			if seg < from || seg >= to {
				continue
			}
			t.Errorf("%s wrote segment %d, inside the outage [%d, %d) and below the position "+
				"Interval %d anchored at: %s",
				track, seg, from, to, opened.IntervalID, segmentShape(t, run, track, seg))
		}
	}
}

// reanchoredInterval is the second Interval the run opened — the one the restart
// established.
func reanchoredInterval(t *testing.T, run trunkRun) api.IntervalOpened {
	t.Helper()

	for _, event := range run.timelineEvents(t) {
		if opened, ok := event.(api.IntervalOpened); ok && opened.IntervalID == firstInterval+1 {
			return opened
		}
	}
	t.Fatal("the run opened no second Interval, so the fixture's restart never re-anchored")
	return api.IntervalOpened{}
}

// segmentAt is the grid position of an instant, in the grid's own timescale.
func segmentAt(t *testing.T, grid timing.Grid, at time.Time) int64 {
	t.Helper()

	trackGrid, err := grid.Track(grid.Config().Timescale)
	if err != nil {
		t.Fatalf("the grid in its own timescale: %v", err)
	}
	return trackGrid.Segment(grid.TicksSince(at, grid.Config().Timescale))
}

// gridBoundary reports whether an instant is the exact start of a grid position.
func gridBoundary(grid timing.Grid, at time.Time) bool {
	ticks := grid.TicksSince(at, grid.Config().Timescale)
	return ticks%grid.Config().SegmentDuration == 0
}

// segmentShape reads a stored segment the way the live probe read it: byte count,
// fragment count, samples in the first fragment and the declared decode time.
// Those four numbers are what turned "hls.js stalls" into a 420-byte one-sample
// segment, and a counter would have said the position was produced.
func segmentShape(t *testing.T, run trunkRun, track api.TrackID, seg int64) string {
	t.Helper()

	ref := api.TrackRef{Channel: "ch-a", ConfigID: run.sink.ConfigID(), Track: track}
	reader, size, err := run.segments.Read(ref, seg)
	if err != nil {
		t.Fatalf("reading %s segment %d: %v", track, seg, err)
	}
	body := make([]byte, size)
	if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading %s segment %d: %v", track, seg, err)
	}

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("re-parsing %s segment %d: %v", track, seg, err)
	}
	if len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) == 0 {
		t.Fatalf("%s segment %d parsed as %d segments", track, seg, len(parsed.Segments))
	}
	fragments := parsed.Segments[0].Fragments
	return fmt.Sprintf("bytes=%d moofs=%d trun0_samples=%d tfdt=%d",
		size, len(fragments), len(fragments[0].Moof.Traf.Trun.Samples),
		fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime())
}

// --- a restart that re-anchors behind what was already published -------------

// The restart this needs is the one the live lane hit: a feed delivered faster
// than real time, killed while its media is still ahead of the wall clock, and
// resumed at real-time pace.
//
// The numbers are chosen so the restart re-anchors for real, which the stage
// makes a stricter demand than it first looks. anomalous() holds a unit only when
// its step broke *and* the anchor in force can no longer place it within one d
// plus DriftTolerance of its arrival — three seconds here. A burst gains on the
// clock and a PTS reset gives that gain back, so the two partly cancel: at four
// seconds of media per second of arrival, the resumed IDR's drift from its own
// arrival is a quarter of the media the burst delivered. Sixteen seconds of media
// in four therefore leaves a four-second drift, past the threshold, while a
// shorter burst leaves the restart looking like ordinary jitter and the stage
// places the resumed feed straight onto the old anchor without opening anything.
//
// That shorter case is a real second path to the same collision and it is not
// what this test is about: the live evidence has IntervalID 2 on the log.
const (
	burstFactor  = 4   // 4 s of media per second of arrival
	burstRestart = 400 // 16 s at 25 fps, and a grid boundary
	burstFrames  = 550 // 6 s of resumed feed after the restart
)

// burstThenRestart is restartUnits with the one fact that fixture cannot express:
// arrival running slower than media.
//
// Every other restart fixture in this file stamps ArrivalTS from the same
// continuous timeline it derives PTS from, so media and wall clock advance
// together by construction and a resumed encoder always re-anchors *ahead* of
// what its predecessor wrote. That is one of the two cases. The other is what
// `ffmpeg` actually does on the first seconds of a feed — `speed=2.37x` in
// retired-00-ffmpeg.log, before -re pacing settles — and what any receiver
// catching up after a stall does: media arrives in a burst, the anchor maps it
// forward at its own rate (TestABurstDeliveredFeedIsNotADiscontinuity: nothing
// about a burst is a break), and the grid runs ahead of arrival by however much
// the burst gained.
//
// Kill the encoder there and ADR-0002 snaps the new anchor from the resumed IDR's
// *arrival*, which is behind the positions the burst already published. The two
// Intervals then both claim those positions, and the store is the thing that
// finds out: segment numbers are strictly monotonic per configuration and track.
//
// The resumed feed arrives at real-time pace rather than bursting again, because
// a second burst would close the gap and the fixture would stop asking the
// question. Live, that is a restarted ffmpeg still ahead of the clock but by less
// than the feed it replaced.
func burstThenRestart(base time.Time, restartAt int, burst int64) []api.MediaUnit {
	videoSets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	audioSets := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}

	restartPTS := int64(restartAt) * reconfVideoStep

	// arrivalOf is the whole of the fixture's claim: media ticks below the
	// restart are delivered burst times faster than they play, and media ticks
	// above it are delivered as they play, starting from wherever the burst had
	// got to.
	burstEnd := time.Duration(restartPTS) * time.Second / (90000 * time.Duration(burst))
	arrivalOf := func(elapsed int64) time.Time {
		if elapsed < restartPTS {
			return base.Add(time.Duration(elapsed) * time.Second / (90000 * time.Duration(burst)))
		}
		return base.Add(burstEnd + time.Duration(elapsed-restartPTS)*time.Second/90000)
	}

	var units []api.MediaUnit
	for frame := range burstFrames {
		elapsed := int64(frame) * reconfVideoStep
		pts := elapsed
		randomAccess := frame%reconfGOP == 0
		if frame >= restartAt {
			// The resumed encoder counts from zero again, and its first picture is
			// an IDR whatever the cadence would have put there.
			pts = elapsed - restartPTS
			randomAccess = frame == restartAt || (frame-restartAt)%reconfGOP == 0
		}

		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrivalOf(elapsed),
			RandomAccess: randomAccess,
		}
		if frame == 0 || frame == restartAt {
			unit.ParamSets = videoSets
		}
		units = append(units, unit)
	}

	// Audio at 48 kHz, restarting with the video: one mux, one restart, one burst.
	for frame := 0; int64(frame)*reconfAudioStep < int64(burstFrames)*reconfVideoStep; frame++ {
		elapsed := int64(frame) * reconfAudioStep
		pts := elapsed
		if elapsed >= restartPTS {
			pts = elapsed - restartPTS
		}

		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrivalOf(elapsed),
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

// refusal is one SegmentRefused call, kept whole because which track lost which
// position is the difference between "one straddling segment was rewritten" and
// "a span of audio is gone".
type refusal struct {
	track api.TrackID
	seg   int64
	cause error
}

// refusalRecorder is recordingStates with the one method those tests stub out.
//
// The mutex is not decoration: the packager reports a refusal on its own
// goroutine while Drain is still running, and every assertion here reads the
// slice after Drain returns.
type refusalRecorder struct {
	*recordingStates

	mu      sync.Mutex
	refused []refusal
}

func newRefusalRecorder() *refusalRecorder {
	return &refusalRecorder{recordingStates: &recordingStates{}}
}

func (r *refusalRecorder) SegmentRefused(track api.TrackID, seg int64, cause error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused = append(r.refused, refusal{track: track, seg: seg, cause: cause})
}

func (r *refusalRecorder) refusals() []refusal {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]refusal(nil), r.refused...)
}

// TestARestartBehindWhatWasPublishedRefusesNoSegment is the live lane's
// reconfiguration failure, reproduced without a browser.
//
// Measured, 2026-08-26T20:39:30Z, one attempt in twenty-four:
//
//	the archive refused this track's segment; the span is dropped and the track
//	continues  track=a-main segment=893888384
//	error="store: ladder/1/a-main segment 893888384 follows 893888387: store:
//	       segment numbers are strictly monotonic per configuration and track"
//
// Both players wedged on it: hls.js raised a fatal error and dash.js froze its
// currentTime for the whole 40 s recovery window while seekable.end kept
// advancing, which is the shape of an origin that is publishing and a client that
// cannot get past a position.
//
// The assertion is that nothing was refused, rather than that some particular
// number was written. A refusal at a re-anchor is not a corrupt span and not
// hostile input — it is this writer's own two Intervals disagreeing about which
// positions belong to which, and the store is the last place that disagreement
// can be discovered rather than the right one.
//
// # What makes it pass
//
// The channel is paced (SinkOptions.Live, timing.StageOptions.PaceToArrival): a
// live ingest's placed unit waits until the wall clock — the newest arrival the
// stage has seen — has passed the grid instant it landed on. The burst still
// places every frame exactly where its PTS says, and none of it is dropped or
// held as evidence; it is only handed downstream as the clock reaches it. So the
// positions this Configuration has *published* never run past real time, and a
// restart's anchor, snapped down from the resumed IDR's arrival, cannot land
// behind them. The media the pacer is still holding when the anchor breaks
// belongs to an Interval that has closed at that same boundary, so it is dropped
// there — the mirror of the rule that drops a unit arriving below the Interval it
// belongs to.
//
// The fix ADR-0004 appears to call for was implemented first and measured wrong,
// which is why it is named here rather than left to be rediscovered: push the
// resuming Interval past the last position published, as PushPast already does
// for a Configuration handover. It turns this test green, leaves the tree green,
// and makes the live lane worse. Measured, `make live-player`, 2026-08-26T21:15Z,
// the re-anchors of one three-repeat run as `at=` against the instant the row was
// written:
//
//	int1  at=21:17:38  logged 21:17:39   1 s behind the clock
//	int2  at=21:17:58  logged 21:17:57   1 s ahead
//	int3  at=21:18:14  logged 21:18:12   2 s ahead
//	int4  at=21:18:30  logged 21:18:26   4 s ahead
//
// The push ratchets: it places the resumed feed at future positions, those become
// the high-water the *next* restart has to clear, and each ffmpeg restart's
// opening burst adds its own lead on top. By the third restart the live edge was
// four seconds into the future and dash.js froze for a whole 40 s window waiting
// for it. Evidence:
// /tmp/open-origin-live/TestPlayersSurviveEncoderRestartAndReconfiguration-reconfiguration-20260826T211918.794155000Z/
//
// Pacing removes the cause instead of absorbing the consequence, and it cannot
// ratchet for the same reason: nothing is ever published above the clock, so
// there is no high-water in the future for the next restart to inherit.
func TestARestartBehindWhatWasPublishedRefusesNoSegment(t *testing.T) {
	t.Parallel()
	report := newRefusalRecorder()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = report
	options.Live = true
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range burstThenRestart(sinkEpoch, burstRestart, burstFactor) {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	run := trunkRun{sink: sink, segments: segments, events: events}

	// The fixture is only asking the question if the restart really did re-anchor
	// behind published positions. Asserted rather than assumed: a fixture whose
	// burst stopped gaining, or whose snap happened to land clear, would pass the
	// refusal check below while testing nothing.
	opened := reanchoredInterval(t, run)
	grid := run.grid(t)
	at := segmentAt(t, grid, opened.Anchor.At)
	for _, track := range []api.TrackID{"v720", "a-main"} {
		stored := storedSegmentsUnderConfig(t, run.segments, 1, track)
		if len(stored) == 0 {
			t.Fatalf("%s stored nothing, so the fixture never ran", track)
		}
		if highest := stored[len(stored)-1]; highest < at {
			t.Fatalf("the restart re-anchored at position %d, above %s's highest published "+
				"position %d — the fixture's burst gained nothing and the collision "+
				"it exists to reproduce cannot happen", at, track, highest)
		}
	}

	for _, refused := range report.refusals() {
		t.Errorf("the archive refused %s segment %d at a re-anchor: %v",
			refused.track, refused.seg, refused.cause)
	}

	// Refusing nothing is half the claim, and on its own it is satisfied by a
	// resuming Interval that writes nothing at all — which is what dropping the
	// overlap instead of pushing past it would produce, and which would be a
	// worse channel than the one this started from. So the other half: the run is
	// one unbroken row of positions, and it reaches past where the feed was when
	// the encoder died.
	for _, track := range []api.TrackID{"v720", "a-main"} {
		stored := storedSegmentsUnderConfig(t, run.segments, 1, track)
		for i := 1; i < len(stored); i++ {
			if stored[i] != stored[i-1]+1 {
				t.Errorf("%s jumps from segment %d to %d: the resumed feed left a hole "+
					"where it should have carried on", track, stored[i-1], stored[i])
			}
		}
		if highest, at := stored[len(stored)-1], segmentAt(t, grid, opened.Anchor.At); highest <= at {
			t.Errorf("%s published nothing above position %d, where the restart re-anchored: "+
				"the resumed feed was dropped rather than placed after what it found",
				track, at)
		}
	}
}

// TestTheOldIntervalsTrailingSegmentFollowsTheGOPPolicy is #2244, the
// re-anchor half of DEMUX-10's boundary rule, beside the reconfiguration half
// TestTheOldConfigurationsTrailingSegmentFollowsTheGOPPolicy holds. The encoder
// restarts one second into position 1 = [2 s, 4 s), its first picture an IDR
// on timestamps back at zero. ADR-0002 snaps the new anchor down to that
// position's start, so the new IDR decodes before the old Interval's held frame
// and the packager truncates the position there (#271): the old frames keep
// their second and GEN-8's policy answers the other. Under pad and splice the
// position is concealed to the grid boundary; only short publishes it short,
// and the row names the policy that answered. ADR-0008's Boundary placement
// says an Interval's trailing segment is never run to the boundary with a
// concealed tail; its 2026-11-18 note records the departure for a
// reconfiguration only, and DEMUX-10 states the rule for every boundary.
func TestTheOldIntervalsTrailingSegmentFollowsTheGOPPolicy(t *testing.T) {
	t.Parallel()
	// Frame 75 is mid-GOP, one second into position 1.
	const restartAt = reconfGOP + reconfGOP/2
	for _, tc := range []struct {
		policy string
		want   time.Duration
	}{
		{"short", sinkSegment / 2},
		{"pad", sinkSegment},
		{"splice", sinkSegment},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			t.Parallel()
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })
			options := sinkOptions(segments, events, sinkEpoch)
			filled(&options)
			options.Filler.GOPPolicy = tc.policy
			sink := NewSink(options)

			// No outage: the restart's IDR arrives in the frame slot after the
			// old run's last picture.
			units := restartAfterOutage(sinkEpoch, restartAt, 0, 0)
			decodableBefore(t, units, restartAt)
			in := make(chan api.MediaUnit)
			go func() {
				defer close(in)
				for _, unit := range units {
					in <- unit
				}
			}()
			if err := sink.Drain(t.Context(), in, nil); err != nil {
				t.Fatalf("Drain: %v", err)
			}
			run := trunkRun{sink: sink, segments: segments, events: events}
			if got := run.ConfigID(); got != 1 {
				t.Fatalf("the sink ended writing under Configuration %d, want 1: a restart that changed nothing is a re-anchor", got)
			}

			grid := run.grid(t)
			cell := segmentAt(t, grid, sinkEpoch.Add(time.Duration(restartAt)*time.Second/25))
			if opened := reanchoredInterval(t, run); segmentAt(t, grid, opened.Anchor.At) != cell {
				t.Fatalf("Interval %d anchored at %s, outside position %d; the case is a re-anchor into the open position",
					opened.IntervalID, opened.Anchor.At, cell)
			}

			ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
			var spans uint64
			for _, sample := range segmentSamples(t, readSegmentRef(t, segments, ref, cell)) {
				spans += uint64(sample.Dur)
			}
			if want := uint64(timing.TicksIn(tc.want, timing.VideoTimescale)); spans != want {
				t.Errorf("under %s, Interval 1's trailing v720 position %d spans %d ticks, want %d (%s)",
					tc.policy, cell, spans, want, tc.want)
			}

			var rows []api.SegmentConcealed
			for _, event := range run.timelineEvents(t) {
				if row, ok := event.(api.SegmentConcealed); ok && row.Track == "v720" && row.Position == cell {
					rows = append(rows, row)
				}
			}
			if len(rows) != 1 || string(rows[0].Policy) != tc.policy || rows[0].Shortfall != sinkSegment/2 {
				t.Errorf("under %s, the concealment rows for v720 position %d are %+v, want one answered %s over %s",
					tc.policy, cell, rows, tc.policy, sinkSegment/2)
			}
		})
	}
}
