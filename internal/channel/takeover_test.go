package channel

import (
	"bytes"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: a taker's channel beside a running predecessor (ADR-0017,
// #2264): opening with no gap, the drift test it skips and the half-frame rule it
// keeps (#2333), and the refusal of audio past the margin on the kept map.

// TestATakerOpensBesideARunningPredecessorWithNoGap is #2264's opening: the
// taker starts on the volume and timeline the running node is still writing,
// so the newest Interval is open and its newest listed position is in no pack,
// as after a SIGKILL. The predecessor runs on and seals it, so nothing it left
// is a kill or unsettled: the taker marks no position missing.
func TestATakerOpensBesideARunningPredecessorWithNoGap(t *testing.T) {
	t.Parallel()
	dir, running := t.TempDir(), t.TempDir()
	units := readFixture(t)

	segments, spill := spillingStore(t, dir)
	first := startTrunkOn(t, sinkEpoch, segments, durableEvents(t, dir))
	const cut = 5 * time.Second // inside the third 2 s cell
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}
	first.feed(before)
	spill.Settle()
	listed := first.events.PackagedThrough("ch-a", first.sink.ConfigID())
	if err := os.CopyFS(running, os.DirFS(dir)); err != nil {
		t.Fatalf("copying the volume as the running node has it: %v", err)
	}
	_ = first.stop()

	taker, _ := spillingStore(t, running)
	newest := int64(-1)
	for _, track := range declaredFixtureTracks() {
		if at, ok := listed[track.id]; ok && (newest < 0 || at < newest) {
			newest = at
		}
	}
	if newest < 0 {
		t.Fatal("the running node listed nothing")
	}
	grid := first.written().grid(t).Config()
	at := timing.InstantOfSegment(grid, newest).Add(100 * time.Millisecond)
	second := startTrunkOn(t, at, taker, durableEvents(t, running),
		func(o *SinkOptions) { o.PredecessorRuns = func() bool { return true } })
	second.feed(afterOutage(units, at.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the taker: %v", err)
	}
	for _, track := range declaredFixtureTracks() {
		if spans := missingSpans(t, second.written(), track.id); len(spans) > 0 {
			t.Errorf("%s: the taker marked %v missing beside a predecessor that still runs and seals them",
				track.id, spans)
		}
		if !slices.Contains(storedPositions(second.written(), track.id), listed[track.id]+1) {
			t.Errorf("%s: the taker did not package position %d", track.id, listed[track.id]+1)
		}
	}
}

// TestATakerWhosePredecessorStoppedJudgesARestartedFeedOnItsDrift is the
// ertmp-takeover red on #2340: the encoder's connection dies with the running
// node and ffmpeg restarts its timestamps from the top, so the taker's first IDR
// carries the anchor's own PTS 20 s late. The drift test is skipped only while
// the predecessor still runs when that IDR is adopted (user, 2026-11-24 on
// #2333), not whenever it ran when the channel started.
func TestATakerWhosePredecessorStoppedJudgesARestartedFeedOnItsDrift(t *testing.T) {
	t.Parallel()
	units := readFixture(t)
	opened := func(stops bool) (first, second api.IntervalOpened, timescale int64) {
		t.Helper()
		segments, events := store.NewMemory(store.Options{}), newEvents(t)
		run := startTrunkOn(t, sinkEpoch, segments, events)
		run.feed(units)
		if err := run.stop(); err != nil {
			t.Fatalf("the running node: %v", err)
		}
		var runs atomic.Bool
		runs.Store(true)
		at := sinkEpoch.Add(20 * time.Second)
		run = startTrunkOn(t, at, segments, events, func(o *SinkOptions) { o.PredecessorRuns = runs.Load })
		restarted := restartedAfter(units, at.Sub(sinkEpoch))
		// The stage has its options once it takes a unit, and adopts no IDR on one.
		run.in <- restarted[0].mediaUnit(sinkEpoch)
		if stops {
			runs.Store(false)
		}
		run.feed(restarted[1:])
		run.starve(3 * sinkSegment)
		if err := run.stop(); err != nil {
			t.Fatalf("the second start: %v", err)
		}
		var intervals []api.IntervalOpened
		for _, event := range channelEvents(t, events) {
			switch e := event.(type) {
			case api.ConfigurationOpened:
				timescale = e.Grid.Timescale
			case api.IntervalOpened:
				intervals = append(intervals, e)
			}
		}
		if len(intervals) != 2 {
			t.Fatalf("stops %v: the log opened Intervals %+v, want the running node's and one for the second start", stops, intervals)
		}
		return intervals[0], intervals[1], timescale
	}
	if left, kept, timescale := opened(false); !timing.SameMap(left.Anchor, kept.Anchor, timescale) {
		t.Fatal("a taker beside a running predecessor derived afresh on the restarted feed, so the stopped one proves nothing")
	}
	if left, taken, timescale := opened(true); timing.SameMap(left.Anchor, taken.Anchor, timescale) {
		t.Errorf("a taker whose predecessor stopped before its first IDR kept the map %+v on a feed restarted 20 s late", left.Anchor)
	}
}

// TestATakerKeepsTheRunningNodesMapThoughItsFeedCaughtUpFromALateStart is
// #2333's red: the map opened on an encoder 2.3 s behind its own timestamps
// (ffmpeg at 0.06x under load), which had caught up by the hand-off. The
// taker reads that node's feed gapless, so it keeps the map on the half-frame
// rule alone (user, 2026-11-24), and its first IDR, 2 s ahead of its arrival on
// that map, is not broken off it; a cold start onto the same feed still derives
// afresh, as a live gap that long would (#2260).
func TestATakerKeepsTheRunningNodesMapThoughItsFeedCaughtUpFromALateStart(t *testing.T) {
	t.Parallel()
	units := readFixture(t)
	opened := func(taker bool) (first, second api.IntervalOpened, timescale int64) {
		t.Helper()
		segments, events := store.NewMemory(store.Options{}), newEvents(t)
		run := startTrunkOn(t, sinkEpoch, segments, events)
		run.feed(restartedAfter(units, 2300*time.Millisecond))
		if err := run.stop(); err != nil {
			t.Fatalf("the running node: %v", err)
		}
		at := sinkEpoch.Add(20 * time.Second)
		run = startTrunkOn(t, at, segments, events, func(o *SinkOptions) {
			o.PredecessorRuns = func() bool { return taker }
		})
		run.feed(afterOutage(units, at.Sub(sinkEpoch)))
		run.starve(3 * sinkSegment)
		if err := run.stop(); err != nil {
			t.Fatalf("the second start: %v", err)
		}
		var intervals []api.IntervalOpened
		for _, event := range channelEvents(t, events) {
			switch e := event.(type) {
			case api.ConfigurationOpened:
				timescale = e.Grid.Timescale
			case api.IntervalOpened:
				intervals = append(intervals, e)
			}
		}
		if len(intervals) != 2 {
			t.Fatalf("taker %v: the log opened Intervals %+v, want the running node's and one for the second start", taker, intervals)
		}
		return intervals[0], intervals[1], timescale
	}
	if left, cold, timescale := opened(false); timing.SameMap(left.Anchor, cold.Anchor, timescale) {
		t.Fatal("a cold start onto the caught-up feed keeps the map too, so the taker proves nothing")
	}
	if left, taken, timescale := opened(true); !timing.SameMap(left.Anchor, taken.Anchor, timescale) {
		t.Errorf("the taker opened on %+v, want the running node's map %+v", taken.Anchor, left.Anchor)
	}
}

// TestATakerWhoseAudioSitsPastTheMarginOnTheKeptMapIsRefused is #2341: the
// map opened on an encoder further behind its own timestamps than the margin
// audio with nothing placed is judged on ahead of its map (d + DriftTolerance,
// evidence.go:440 and :451), and the encoder caught up before the hand-off.
// The taker keeps the map and its video on it (#2333), but its audio's first
// unit is not spared (user, 2026-11-24 on #2341): judged on its drift, it is
// held and given a map of its own (reanchorTrack), off the one the running
// node cuts it on. So no audio position is cut alike on the two nodes, and the same-cut gate (ingest/handover.go), which
// passes only once every forwarded track has a position cut alike, refuses the
// takeover before the seal. Half a segment past the margin, so the arrival
// skew between the tracks cannot decide it; the control is half a segment
// short of it, where the audio is placed on the kept map.
func TestATakerWhoseAudioSitsPastTheMarginOnTheKeptMapIsRefused(t *testing.T) {
	t.Parallel()
	declared := sinkOptions(nil, nil, sinkEpoch)
	margin := declared.SegmentDuration + declared.Classification.DriftTolerance
	units := readFixture(t)
	var span time.Duration
	for _, unit := range units {
		span = max(span, unit.arrivalOffset)
	}
	// alike is which tracks the taker cut a position of as the running node
	// did, on a feed that started late by late and caught up in one burst a
	// pass later. The running node runs it whole; the taker starts on the log
	// the same node left at the third pass, beside it, and cuts into a store of
	// its own as a taker holds its writes: what it cut is what it would tell
	// the running node.
	alike := func(late time.Duration) map[api.TrackID]bool {
		t.Helper()
		feed := repeated(units, 4)
		for i := range feed {
			if i < len(units) {
				feed[i].arrivalOffset += late
			} else {
				feed[i].arrivalOffset = max(feed[i].arrivalOffset, span+late)
			}
		}
		at := sinkEpoch.Add(2 * span)
		var before, after []fixtureUnit
		for _, unit := range feed {
			if sinkEpoch.Add(unit.arrivalOffset).Before(at) {
				before = append(before, unit)
			} else {
				after = append(after, unit)
			}
		}

		whole := startTrunkOn(t, sinkEpoch, store.NewMemory(store.Options{}), newEvents(t))
		whole.feed(feed)
		whole.starve(3 * sinkSegment)
		if err := whole.stop(); err != nil {
			t.Fatalf("late %v: the running node: %v", late, err)
		}

		events := newEvents(t)
		run := startTrunkOn(t, sinkEpoch, store.NewMemory(store.Options{}), events)
		run.feed(before)
		if err := run.stop(); err != nil {
			t.Fatalf("late %v: the running node up to the takeover: %v", late, err)
		}
		taker := startTrunkOn(t, at, store.NewMemory(store.Options{}), events, func(o *SinkOptions) {
			o.PredecessorRuns = func() bool { return true }
		})
		for _, unit := range after {
			taker.in <- unit.mediaUnit(sinkEpoch)
		}
		taker.starve(3 * sinkSegment)
		if err := taker.stop(); err != nil {
			t.Fatalf("late %v: the taker: %v", late, err)
		}

		cut := map[api.TrackID]bool{}
		for _, track := range declaredFixtureTracks() {
			ours := api.TrackRef{Channel: "ch-a", ConfigID: whole.sink.ConfigID(), Track: track.id}
			theirs := api.TrackRef{Channel: "ch-a", ConfigID: taker.sink.ConfigID(), Track: track.id}
			running := whole.segments.SegmentNumbers(ours)
			for _, seg := range taker.segments.SegmentNumbers(theirs) {
				if !slices.Contains(running, seg) {
					continue
				}
				if bytes.Equal(readSegmentRef(t, whole.segments, ours, seg), readSegmentRef(t, taker.segments, theirs, seg)) {
					cut[track.id] = true
				}
			}
		}
		return cut
	}
	if cut := alike(margin - sinkSegment/2); !cut["v720"] || !cut["a-main"] {
		t.Fatalf("a taker with its audio inside the margin cut alike only %v, so the one past it proves nothing", cut)
	}
	cut := alike(margin + sinkSegment/2)
	if !cut["v720"] {
		t.Fatalf("a taker that kept the map cut no video position as the running node did (%v)", cut)
	}
	if cut["a-main"] {
		t.Errorf("a taker whose audio sits %v ahead of the kept map cut an audio position as the running node did, "+
			"so the same-cut gate would pass it", margin+sinkSegment/2)
	}
}
