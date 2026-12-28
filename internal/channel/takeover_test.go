package channel

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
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
// node cuts it on. So no audio position is cut alike on the two nodes, and the
// same-cut gate (handoff/takeover.go), which passes only once every forwarded
// track has a position cut alike, refuses the takeover before the seal. Half a segment past the margin, so the arrival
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

// TestATakerPullingTheOriginItselfCutsAsTheRunningNodeDoesOnArrivalTime is the
// premise #2402's design rests on (the user, 2026-11-27): a taker of an
// hls-pull channel is forwarded nothing and pulls the origin itself, so on an
// arrival-time channel its positions are byte-identical to the running node's
// only if the map it keeps from the log places the same media alike though its
// own fetches arrive later. Both pull an origin of 2 s segments, each segment
// arriving whole once it is listed (inDeliveriesOf); the taker joins at the
// segment the origin lists newest when it starts and fetches each one later
// than the running node did: by half the target duration, the most a reload
// trails another's on a playlist with no PDT (hlspull.go's pacing), and 0.7 s
// of a slow fetch. Every position both cut, but the taker's first (which it
// does not tell, handoff.Taking.Cut) and each one's last, is the same bytes. A
// taker trailing by 2.3 s here (measured on #2402; 2.1 s still cuts alike) cuts
// its audio differently, so the same-cut gate refuses it and nothing is lost.
func TestATakerPullingTheOriginItselfCutsAsTheRunningNodeDoesOnArrivalTime(t *testing.T) {
	t.Parallel()
	const fetchedLater = sinkSegment/2 + 700*time.Millisecond
	feed := inDeliveriesOf(repeated(readFixture(t), 4), 1)
	at := sinkEpoch.Add(5*sinkSegment + sinkSegment/2)
	listed := at.Sub(sinkEpoch) / sinkSegment * sinkSegment // the newest segment's delivery
	var before, pulled []fixtureUnit
	for _, unit := range feed {
		if sinkEpoch.Add(unit.arrivalOffset).Before(at) {
			before = append(before, unit)
		}
		if unit.arrivalOffset >= listed {
			unit.arrivalOffset = max(unit.arrivalOffset, at.Sub(sinkEpoch)) + fetchedLater
			pulled = append(pulled, unit)
		}
	}

	whole := startTrunkOn(t, sinkEpoch, store.NewMemory(store.Options{}), newEvents(t))
	whole.feed(feed)
	whole.starve(3 * sinkSegment)
	if err := whole.stop(); err != nil {
		t.Fatalf("the running node: %v", err)
	}
	events := newEvents(t)
	run := startTrunkOn(t, sinkEpoch, store.NewMemory(store.Options{}), events)
	run.feed(before)
	if err := run.stop(); err != nil {
		t.Fatalf("the running node up to the takeover: %v", err)
	}
	taker := startTrunkOn(t, at, store.NewMemory(store.Options{}), events, func(o *SinkOptions) {
		o.PredecessorRuns = func() bool { return true }
	})
	taker.feed(pulled)
	taker.starve(3 * sinkSegment)
	if err := taker.stop(); err != nil {
		t.Fatalf("the taker: %v", err)
	}

	for _, track := range declaredFixtureTracks() {
		ours := api.TrackRef{Channel: "ch-a", ConfigID: whole.sink.ConfigID(), Track: track.id}
		theirs := api.TrackRef{Channel: "ch-a", ConfigID: taker.sink.ConfigID(), Track: track.id}
		running, taken := whole.segments.SegmentNumbers(ours), taker.segments.SegmentNumbers(theirs)
		if len(running) < 2 || len(taken) < 2 {
			t.Fatalf("%s: the running node cut %v and the taker %v", track.id, running, taken)
		}
		var compared, differ []int64
		for _, seg := range taken[1 : len(taken)-1] {
			if seg >= running[len(running)-1] || !slices.Contains(running, seg) {
				continue
			}
			compared = append(compared, seg)
			if !bytes.Equal(readSegmentRef(t, whole.segments, ours, seg), readSegmentRef(t, taker.segments, theirs, seg)) {
				differ = append(differ, seg)
			}
		}
		if len(compared) < 3 {
			t.Fatalf("%s: only positions %v were cut by both (running %v, taker %v), too few to judge",
				track.id, compared, running, taken)
		}
		if len(differ) > 0 {
			t.Errorf("%s: the taker cut positions %v of %v differently from the running node it pulled beside",
				track.id, differ, compared)
		}
	}
}

// TestATakerServesTheVolumesBytesForAPositionTheRunningNodeCommitted is #2489:
// a taker of a pulled channel opens inside a position, so its cut of that first
// position, which the running node also cut and committed before its seal,
// conceals its audio. The same-cut gate never compares that position
// (handoff.Taking.Cut). Once the taker releases as serve --takeover does, it
// serves for every position at or below the running node's newest committed
// one the running node's bytes and EXTINF, and neither its records nor the
// timeline file keep a concealment row for bytes it no longer serves; a
// position past the seal is its own, served and described as it cut it. Both
// processes share one segdir and one timeline file and cut what the real
// channel cuts; no row or byte is set by hand.
//
// On the arrival-time arm the concealed position is in the taker's ring, which
// gives it up. On the PDT arm (#2491's review, blocking 2) the taker conceals
// a position below the first it may write (generation.go's held), so it never
// holds it, and the volume's bytes are served while its row was kept. That
// arm's grid counts from the Unix epoch, so its arrivals and clocks are put
// there, as a PDT that is the wall clock puts them.
func TestATakerServesTheVolumesBytesForAPositionTheRunningNodeCommitted(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name   string
		adjust func(*SinkOptions)
		base   time.Time // the arrivals' and the clocks' origin
	}{
		{"arrival", func(*SinkOptions) {}, sinkEpoch},
		{"pdt", func(o *SinkOptions) {
			o.InheritedTimeline, o.FrameRate = true, api.Rational{Num: 25, Den: 1}
			o.AnchorSource = config.AnchorHLSProgramDateTime
			o.SegmentGranular = true
			o.PDT = &ingest.PDTFacts{}
		}, time.Unix(0, 0)},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			takerServesTheVolumesBytes(t, arm.adjust, arm.base)
		})
	}
}

func takerServesTheVolumesBytes(t *testing.T, adjust func(*SinkOptions), base time.Time) {
	const fetchedLater = sinkSegment/2 + 700*time.Millisecond
	feed := inDeliveriesOf(repeated(readFixture(t), 4), 1)
	at := base.Add(5*sinkSegment + sinkSegment/2)
	listed := at.Sub(base) / sinkSegment * sinkSegment // the newest segment's delivery
	var before, after, pulled []fixtureUnit
	for _, unit := range feed {
		switch offset := unit.arrivalOffset; {
		case base.Add(offset).Before(at):
			before = append(before, unit)
		case offset < at.Sub(base)+4*sinkSegment: // the running node seals four positions on
			after = append(after, unit)
		}
		if unit.arrivalOffset >= listed {
			unit.arrivalOffset = max(unit.arrivalOffset, at.Sub(base)) + fetchedLater
			pulled = append(pulled, unit)
		}
	}

	placed := func(part []fixtureUnit) []api.MediaUnit {
		units := make([]api.MediaUnit, len(part))
		for i, unit := range part {
			units[i] = unit.mediaUnit(base)
		}
		return units
	}
	dir := t.TempDir()
	segments, sealing := spillingStore(t, dir)
	run := startTrunkOn(t, base, segments, durableEvents(t, dir), adjust)
	run.feedUnits(placed(before))
	// The taker opens the volume and the log as the running node left them,
	// and holds both from its start, as serve --takeover does.
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Minute, SegmentDuration: sinkSegment}
	}
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	events := durableEvents(t, dir)
	events.Hold()
	spill.Hold()
	taker := startTrunkOn(t, at, store.NewMemory(store.Options{WriteThrough: spill, Retention: retention}), events,
		adjust, func(o *SinkOptions) { o.PredecessorRuns = func() bool { return true } })
	taker.feedUnits(placed(pulled))
	run.feedUnits(placed(after))
	if err := taker.stop(); err != nil {
		t.Fatalf("the taker: %v", err)
	}
	if err := sealing.Seal(context.Background()); err != nil {
		t.Fatalf("the running node's seal: %v", err)
	}
	audio := api.TrackRef{Channel: "ch-a", ConfigID: taker.sink.ConfigID(), Track: "a-main"}
	committed, err := sealing.CommittedPositions(audio)
	if err != nil || len(committed) == 0 {
		t.Fatalf("the running node committed %v of %s: %v", committed, audio.Track, err)
	}
	top := committed[len(committed)-1]
	cut := taker.segments.SegmentNumbers(audio)
	if len(cut) == 0 || cut[0] > top || cut[len(cut)-1] <= top {
		t.Fatalf("the taker cut %s %v and the running node committed through %d: the test needs a taker "+
			"position on each side of it", audio.Track, cut, top)
	}

	// takeOverWrites' release, in its order.
	yielded, err := taker.segments.Yield()
	if err != nil {
		t.Fatalf("the taker's ring Yield: %v", err)
	}
	if _, err := spill.Release(); err != nil {
		t.Fatalf("the taker's spill Release: %v", err)
	}
	if err := events.Release(yielded.FromVolume); err != nil {
		t.Fatalf("the taker's log Release: %v", err)
	}

	origin := func(segments *store.Memory, events *timeline.InProcess) *output.Origin {
		o, err := output.NewOrigin(output.OriginOptions{Store: segments, Timeline: events,
			Clock:  timing.NewScriptedClock(at.Add(5 * sinkSegment)),
			Window: func(api.ChannelID) time.Duration { return time.Minute }})
		if err != nil {
			t.Fatalf("NewOrigin: %v", err)
		}
		return o
	}
	get := func(o *output.Origin, path string) []byte {
		w := httptest.NewRecorder()
		o.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/channels/ch-a/"+path, nil))
		return w.Body.Bytes()
	}
	extinf := func(o *output.Origin) map[string]string {
		lines := strings.Split(string(get(o, "hls/a-main.m3u8")), "\n")
		durations := map[string]string{}
		for i, line := range lines {
			if strings.HasPrefix(line, "#EXTINF:") && i+1 < len(lines) {
				durations[path.Base(lines[i+1])] = line
			}
		}
		return durations
	}
	ours, theirs := origin(taker.segments, events), origin(run.segments, run.events)
	ourList, theirList := extinf(ours), extinf(theirs)
	var shown []int64
	for _, seg := range committed {
		name := strconv.FormatInt(seg, 10) + ".m4s"
		if _, ok := theirList[name]; !ok {
			if _, ok := ourList[name]; !ok {
				continue
			}
		}
		shown = append(shown, seg)
		served := get(ours, strconv.FormatUint(uint64(audio.ConfigID), 10)+"/a-main/"+name)
		volume, err := spill.Get(audio, seg)
		if err != nil {
			t.Fatalf("the volume's %s %d, at or below %d: %v", audio.Track, seg, top, err)
		}
		if !bytes.Equal(served, volume) {
			t.Errorf("the taker serves %d bytes for %s %d, a position the running node committed, where the "+
				"volume holds %d: it serves its own cut", len(served), audio.Track, seg, len(volume))
		}
		if ourList[name] != theirList[name] {
			t.Errorf("the taker lists %s %d as %q, the running node as %q: the press changes a listed segment",
				audio.Track, seg, ourList[name], theirList[name])
		}
	}
	if len(shown) == 0 || shown[0] > cut[0] {
		t.Fatalf("the origins list %s %v of the committed %v, which the taker cut from %d: the test needs "+
			"them listed from the taker's first position", audio.Track, shown, committed, cut[0])
	}

	judge := func(where string, rows []api.TimelineEvent) {
		t.Helper()
		var own bool
		for _, event := range rows {
			row, ok := event.(api.SegmentConcealed)
			if !ok || row.Track != audio.Track {
				continue
			}
			if row.Position <= top {
				t.Errorf("%s holds the taker's segment.concealed row for %s %d, a position at or below %d whose "+
					"bytes it no longer serves: %+v", where, row.Track, row.Position, top, row)
				continue
			}
			own = true
		}
		if !own {
			t.Errorf("%s holds no segment.concealed row for the position past %d the taker stopped inside, "+
				"its own", where, top)
		}
	}
	judge("the taker's records", channelEvents(t, events))
	_ = events.Close()
	judge("the timeline file", channelEvents(t, durableEvents(t, dir)))
}

// TestATakerWithdrawsTheMissingRowOverAPositionTheRunningNodeCompletes is
// #2501, the 24 h trial's (#2401) press: the running node has completed P-1
// and not yet begun P when the taker's Configuration opens, so P is not in the
// taker's handover (trackHandovers reads it once, at the open). The taker's
// a-main first unit lands at P+1 and it rules P missing; the running node then
// cuts and completes P, and seals. After the release, in takeOverWrites' order,
// no segments.missing row covers P, which the volume holds and the taker
// serves, and its playlist marks no EXT-X-GAP there.
func TestATakerWithdrawsTheMissingRowOverAPositionTheRunningNodeCompletes(t *testing.T) {
	t.Parallel()
	const boundary = 6 * time.Second // the start of P: the fixture's own end, on the 2 s grid
	all := repeated(readFixture(t), 4)
	var before, after, taken []fixtureUnit
	for _, unit := range all {
		switch {
		case unit.arrivalOffset < boundary:
			before = append(before, unit)
		case unit.arrivalOffset < boundary+5*sinkSegment:
			after = append(after, unit)
		}
	}

	dir := t.TempDir()
	segments, sealing := spillingStore(t, dir)
	run := startTrunkOn(t, sinkEpoch, segments, durableEvents(t, dir))
	run.feed(before)
	sealing.Settle()
	grid := run.written().grid(t).Config()
	at := sinkEpoch.Add(boundary)
	p := timing.SegmentAt(grid, at)
	cellEnd := timing.InstantOfSegment(grid, p+1)

	// The taker: same volume and log file, both held from its start, as serve
	// --takeover holds them; a-main silent for the rest of P.
	var sets *api.ParamSets
	for _, unit := range after {
		if unit.track == "a-main" && sinkEpoch.Add(unit.arrivalOffset).Before(cellEnd) {
			if unit.paramSets != nil {
				sets = unit.paramSets
			}
			continue
		}
		if unit.track == "a-main" && sets != nil {
			unit.paramSets, sets = sets, nil
		}
		taken = append(taken, unit)
	}
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Minute, SegmentDuration: sinkSegment}
	}
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	events := durableEvents(t, dir)
	events.Hold()
	spill.Hold()
	taker := startTrunkOn(t, at, store.NewMemory(store.Options{WriteThrough: spill, Retention: retention}), events,
		func(o *SinkOptions) { o.PredecessorRuns = func() bool { return true } })
	taker.feed(taken) // the taker's Configuration opens before the running node begins P
	run.feed(after)   // the running node cuts and completes P, and on
	if err := taker.stop(); err != nil {
		t.Fatalf("the taker: %v", err)
	}
	if got, want := taker.sink.ConfigID(), run.sink.ConfigID(); got != want {
		t.Fatalf("the taker opened Configuration %d, the running node runs %d: the case is a takeover", got, want)
	}
	if err := sealing.Seal(context.Background()); err != nil {
		t.Fatalf("the running node's seal: %v", err)
	}
	audio := api.TrackRef{Channel: "ch-a", ConfigID: taker.sink.ConfigID(), Track: "a-main"}
	committed, err := sealing.CommittedPositions(audio)
	if err != nil || !slices.Contains(committed, p) {
		t.Fatalf("the running node committed a-main %v, not P=%d: %v", committed, p, err)
	}
	if cut := taker.segments.SegmentNumbers(audio); len(cut) == 0 || cut[0] != p+1 {
		t.Fatalf("the taker cut a-main %v; the case is a first position at P+1=%d", cut, p+1)
	}
	ruled := false
	for _, event := range channelEvents(t, events) {
		if row, ok := event.(api.SegmentsMissing); ok && row.Track == "a-main" && row.From <= p && p < row.To {
			ruled = true
		}
	}
	if !ruled {
		t.Fatalf("the held taker ruled no segments.missing row over a-main P=%d: the case is #2501's", p)
	}

	// takeOverWrites' release, in its order.
	yielded, err := taker.segments.Yield()
	if err != nil {
		t.Fatalf("Yield: %v", err)
	}
	if _, err := spill.Release(); err != nil {
		t.Fatalf("spill Release: %v", err)
	}
	if err := events.Release(yielded.FromVolume); err != nil {
		t.Fatalf("log Release: %v", err)
	}

	for _, event := range channelEvents(t, events) {
		if row, ok := event.(api.SegmentsMissing); ok && row.Track == "a-main" && row.From <= p && p < row.To {
			t.Errorf("after the release the taker's log holds a segments.missing row over a-main P=%d, which the "+
				"running node completed and the volume holds: %+v", p, row)
		}
	}
	o, err := output.NewOrigin(output.OriginOptions{Store: taker.segments, Timeline: events,
		Clock:  timing.NewScriptedClock(cellEnd.Add(4 * sinkSegment)),
		Window: func(api.ChannelID) time.Duration { return time.Minute }})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	if code := status(o, "/channels/ch-a/1/a-main/"+decimal(p)+".m4s"); code != http.StatusOK {
		t.Fatalf("GET 1/a-main/%d.m4s from the taker's origin answered %d, want the volume's bytes", p, code)
	}
	now := cellEnd.Add(4 * sinkSegment).Add(100 * time.Millisecond)
	body, code := probePlaylist(o, "a-main", decimal(now.UnixMilli()))
	if code != http.StatusOK {
		t.Fatalf("a-main.m3u8 answered %d", code)
	}
	if gap, listed := advertisedGapModes(body)[p]; listed && gap {
		t.Errorf("the taker's a-main.m3u8 marks P=%d EXT-X-GAP, which the volume holds\n%s", p, body)
	}
}
