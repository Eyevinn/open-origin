package channel

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: a plain restart of an hls-pull channel over a segdir, whose
// origin still lists what the node missed while it was down (#2520; the user,
// 2026-11-27 and 2026-12-03: a pulled channel loses nothing, even on a plain
// restart). Both runs are the stages a node builds, over one spill directory
// and its timeline database, pulling one origin on the wall clock.

// repullSegment is the origin's EXTINF and the channel's d: one GOP of
// reconfGOP frames, so every segment opens on an IDR.
const repullSegment = 2 * time.Second

// repullOrigin is a live origin of segments of d on the clock now: segment n's
// PDT is n·d from the Unix epoch, its tfdt the same instant, and it is listed
// once it is complete. It lists the newest `window` segments, more than a
// restart's downtime here, and serves each segment at once.
func repullOrigin(t *testing.T, window int64, d time.Duration, now func() time.Time) *httptest.Server {
	gop := int(d / (40 * time.Millisecond)) // 25 fps
	extinf := fmt.Sprintf("%.3f", d.Seconds())
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch path := r.URL.Path; path {
		case "/master.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720\n"+
				"v720/media.m3u8\n")
		case "/v720/media.m3u8":
			oldest, newest := repullListed(now(), window, d)
			playlist := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n"+
				"#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"init.mp4\"\n", int(d.Seconds()), oldest)
			for n := oldest; n <= newest; n++ {
				pdt := time.Unix(0, 0).Add(time.Duration(n) * d).UTC()
				playlist += fmt.Sprintf("#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%s,\n%d.m4s\n",
					pdt.Format("2006-01-02T15:04:05.000Z"), extinf, n)
			}
			_, _ = io.WriteString(w, playlist)
		case "/v720/init.mp4":
			_, _ = w.Write(cmafHeader(t, reconf720SPS))
		default:
			var n int
			if _, err := fmt.Sscanf(strings.TrimPrefix(path, "/v720/"), "%d.m4s", &n); err != nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(cmafFragment(t, uint32(n), n*gop, gop, reconfVideoStep))
		}
	}))
	t.Cleanup(origin.Close)
	return origin
}

// repullListed is the media sequences the origin lists at now: the newest
// complete segment and the window below it.
func repullListed(now time.Time, window int64, d time.Duration) (oldest, newest int64) {
	newest = now.UnixNano()/int64(d) - 1
	return newest - window + 1, newest
}

// pulledPositions is the positions v720 holds under Configurations 1 to 3.
func pulledPositions(t *testing.T, segments *store.Memory) func() []int64 {
	return func() []int64 {
		var all []int64
		for id := api.ConfigID(1); id <= 3; id++ {
			all = append(all, storedSegmentsUnderConfig(t, segments, id, "v720")...)
		}
		return all
	}
}

// aheadClock is the wall clock moved ahead by by: a downtime without the wait.
type aheadClock struct {
	timing.SystemClock
	by *atomic.Int64
}

func (c aheadClock) Now() time.Time                  { return time.Now().Add(time.Duration(c.by.Load())) }
func (c aheadClock) Since(t time.Time) time.Duration { return c.Now().Sub(t) }

// NewTicker's ticks read as Now does: a deadline is judged at the tick's own
// instant, and one read a downtime early rules nothing.
func (c aheadClock) NewTicker(d time.Duration) timing.Ticker {
	t := aheadTicker{Ticker: c.SystemClock.NewTicker(d), ticks: make(chan time.Time, 1), stopped: make(chan struct{})}
	go func() {
		for {
			select {
			case <-t.stopped:
				return
			case <-t.Ticker.Ticks():
			}
			select {
			case t.ticks <- c.Now():
			default:
			}
		}
	}()
	return t
}

// aheadTicker is a ticker whose values are aheadClock's.
type aheadTicker struct {
	timing.Ticker
	ticks   chan time.Time
	stopped chan struct{}
}

func (t aheadTicker) Ticks() <-chan time.Time { return t.ticks }
func (t aheadTicker) Stop()                   { t.Ticker.Stop(); close(t.stopped) }

// runPulled runs channel ch-a's stages over segments and events until the
// track has written `more` positions past those it held, then cancels them and
// waits for the sink to return, as a stop does.
func runPulled(t *testing.T, ch config.ChannelConfig, segments *store.Memory, events *timeline.InProcess,
	configID func() []int64, more int, clock timing.Scheduler) {
	t.Helper()
	held := len(configID())
	source, sink := Stages(Options{Store: segments, Timeline: events})(
		hub.StageOptions{ID: "ch-a", Config: ch, Clock: clock})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	media, said, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}
	drained := make(chan error, 1)
	go func() { drained <- sink(ctx, media, said) }()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); len(configID()) < held+more; {
		if time.Now().After(deadline) {
			t.Fatalf("the run wrote %v by the test's deadline, want %d positions more than %d",
				configID(), more, held)
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-drained:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the sink never returned after its cancellation")
	}
}

// TestARestartedPulledChannelMarksNothingMissingThatTheOriginStillLists is
// #2520. A node with a segdir pulls an origin, stops and seals, stays down for
// three segments, and starts again over the same volume and timeline database,
// so the same Configuration resumes. The origin lists a 40 s window, so every
// segment the node missed is still listed when it comes back: no
// segments.missing row may cover a position the origin lists below where the
// second run begins. At a535e7fb the restarted session joins at the newest
// listed segment (internal/ingest's hlspull.go, the join) and nothing seeds it
// from the volume, so the downtime is a closed missing span on both anchors.
func TestARestartedPulledChannelMarksNothingMissingThatTheOriginStillLists(t *testing.T) {
	t.Parallel()
	for _, anchor := range []string{config.AnchorHLSProgramDateTime, config.AnchorArrivalTime} {
		t.Run(anchor, func(t *testing.T) {
			t.Parallel()
			const window = 20 // segments the origin lists: 40 s
			origin := repullOrigin(t, window, repullSegment, time.Now)
			ch := loadedChannel(t, fmt.Sprintf(`channels: "ch-a": {
	frameRate:       "25"
	anchorSource:    %q
	segmentDuration: "2s"
	window:          "60s"
	inputs: origin: {
		address: {transport: "hls-pull", url: "%s/master.m3u8"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "v720"}]
	}
}`, anchor, origin.URL))
			dir := t.TempDir()

			segments, spill := spillingStore(t, dir)
			events := durableEvents(t, dir)
			first := pulledPositions(t, segments)
			runPulled(t, ch, segments, events, first, 3, timing.SystemClock{})
			sealed(t, spill)
			before := first()
			if err := events.Close(); err != nil {
				t.Fatalf("closing the first run's timeline: %v", err)
			}

			// Down for three segments; the origin runs on.
			time.Sleep(3 * repullSegment)

			segments, events = resumedStore(t, dir), durableEvents(t, dir)
			back := time.Now()
			oldest, joined := repullListed(back, window, repullSegment)
			second := pulledPositions(t, segments)
			runPulled(t, ch, segments, events, second, 2, timing.SystemClock{})
			var after []int64
			for _, position := range second() {
				if position > before[len(before)-1] {
					after = append(after, position)
				}
			}
			if len(after) == 0 || oldest > before[len(before)-1] {
				t.Fatalf("the first run wrote %v, the second %v, and the origin listed %d..%d when it came "+
					"back: the case needs the downtime inside the origin's window", before, after, oldest, joined)
			}

			rows, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
			if err != nil {
				t.Fatalf("QueryChannel: %v", err)
			}
			for _, row := range rows {
				if opened, ok := row.(api.IntervalOpened); ok {
					t.Logf("Interval %d of Configuration %d anchors PTS %d at %s", opened.IntervalID, opened.ConfigID, opened.Anchor.PTS,
						opened.Anchor.At.UTC().Format("15:04:05.000"))
				}
			}
			t.Logf("the first run wrote %v, the second %v", before, after)
			seen := map[[2]int64]bool{} // a closed span is two identical rows
			for _, row := range rows {
				missing, ok := row.(api.SegmentsMissing)
				span := [2]int64{missing.From, missing.To}
				if !ok || missing.Track != "v720" || missing.To <= oldest || missing.From >= after[0] || seen[span] {
					continue
				}
				seen[span] = true
				t.Errorf("segments.missing [%d, %d) on v720 (Configuration %d) lies between the first run's "+
					"newest position %d and the second run's first %d, the restart's downtime; when the node "+
					"came back the origin listed media sequences %d..%d, segment n's PDT n·d, so the media "+
					"there was still listed and nothing had to be lost",
					missing.From, missing.To, missing.ConfigID, before[len(before)-1], after[0], oldest, joined)
			}
		})
	}
}

// TestALongDowntimeOnTheArrivalTimeAnchorLeavesNoSpanAndKeepsItsMap is #2520's
// D-2520-10 at a downtime past every tolerance: d = 6 s, the channel a 120 s
// window (W = 20·d). The resumed channel catches up from the volume's newest
// position: it writes every position of the downtime, no segments.missing row
// covers one, and every Interval anchors on the map the first run opened,
// though its media arrives the downtime late.
//
// Down 6·d; 10·d, W/2, whose media arrives past the plausibility clamp's 60 s
// (D-2520-15), and whose first segment is listed W − 2·d behind the origin's
// edge in this rig, which runs about 8·d ahead of the volume on top of the
// downtime; and 18·d, near W, where the window bound (D-2520-6) starts the
// catch-up W behind the edge: what lies below that start is one closed span,
// and every position from it on is written, on the same map.
func TestALongDowntimeOnTheArrivalTimeAnchorLeavesNoSpanAndKeepsItsMap(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		down    int64
		bounded bool // the window bound may leave a span below the catch-up's start
	}{{6, false}, {10, false}, {18, true}} {
		t.Run(fmt.Sprintf("down %d·d", row.down), func(t *testing.T) {
			t.Parallel()
			longDowntime(t, row.down, row.bounded)
		})
	}
}

// longDowntime is one row of the test above: the node down down·d.
func longDowntime(t *testing.T, down int64, bounded bool) {
	const d = 6 * time.Second
	downtime := time.Duration(down) * d
	var by atomic.Int64
	clock := aheadClock{by: &by}
	// 23 segments, the most an hls-pull reader admits at W (W/d + 3,
	// RefusedPlaylistTooLarge), each served at once: the whole downtime is
	// fetched in a few milliseconds, before the stage has judged the first of
	// its units. A catch-up that was over for the stage by then lost the map.
	origin := repullOrigin(t, 23, d, clock.Now)
	ch := loadedChannel(t, fmt.Sprintf(`channels: "ch-a": {
	frameRate:       "25"
	anchorSource:    "arrival-time"
	segmentDuration: "6s"
	window:          "120s"
	inputs: origin: {
		address: {transport: "hls-pull", url: "%s/master.m3u8"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "v720"}]
	}
}`, origin.URL))
	dir := t.TempDir()
	segments, spill := spillingStore(t, dir)
	events := durableEvents(t, dir)
	first := pulledPositions(t, segments)
	runPulled(t, ch, segments, events, first, 2, clock)
	sealed(t, spill)
	before := first()
	last := before[len(before)-1]
	if err := events.Close(); err != nil {
		t.Fatalf("closing the first run's timeline: %v", err)
	}

	by.Store(int64(downtime)) // the origin runs on
	segments, spill = spillingStore(t, dir)
	events = durableEvents(t, dir)
	second := pulledPositions(t, segments)
	// The run is waited on by the newest position it reached, not by a count:
	// the ring holds two partitions, fewer than a downtime of 10·d.
	reached := func() []int64 {
		newest := last
		for _, position := range second() {
			newest = max(newest, position)
		}
		return make([]int64, newest-last)
	}
	runPulled(t, ch, segments, events, reached, int(down)+1, clock)
	// What the second run wrote is on the volume, not only in the ring: at
	// d = 6 s a partition is 5·d and a ring over a volume keeps two of them
	// (internal/store's hotTailPartitions), so a catch-up that opens the
	// downtime back to back rolls its own first position out of the ring.
	sealed(t, spill)
	written := map[int64]bool{}
	for _, position := range second() {
		written[position] = true
	}
	for id := api.ConfigID(1); id <= 3; id++ {
		committed, err := segments.CommittedPositions(api.TrackRef{Channel: "ch-a", ConfigID: id, Track: "v720"})
		if err != nil {
			t.Fatalf("CommittedPositions: %v", err)
		}
		for _, position := range committed {
			written[position] = true
		}
	}
	start := last + 1 // where the catch-up started
	for bounded && start <= last+down && !written[start] {
		start++
	}
	for position := start; position <= last+down; position++ {
		if !written[position] {
			t.Errorf("position %d, in the downtime, was not written: the first run ended at %d, the catch-up "+
				"started at %d, the ring holds %v", position, last, start, second())
		}
	}

	rows, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	var opened []api.IntervalOpened
	for _, row := range rows {
		switch row := row.(type) {
		case api.IntervalOpened:
			opened = append(opened, row)
		case api.SegmentsMissing:
			// Only the window bound's span, below the catch-up's start.
			if row.Track == "v720" && row.From <= last+down && row.To > last+1 &&
				(row.From != last+1 || row.To != start || start == last+1) {
				t.Errorf("segments.missing [%d, %d) covers the downtime after %d, from which the catch-up "+
					"started at %d", row.From, row.To, last, start)
			}
		}
	}
	if len(opened) < 2 {
		t.Fatalf("the two runs opened %d Intervals, want one each at least", len(opened))
	}
	for _, o := range opened[1:] {
		if o.ConfigID != opened[0].ConfigID || !timing.SameMap(opened[0].Anchor, o.Anchor, timing.VideoTimescale) {
			t.Errorf("Interval %d of Configuration %d anchors PTS %d at %s, off the map Interval %d of "+
				"Configuration %d opened (PTS %d at %s)", o.IntervalID, o.ConfigID, o.Anchor.PTS,
				o.Anchor.At.UTC().Format("15:04:05.000"), opened[0].IntervalID, opened[0].ConfigID,
				opened[0].Anchor.PTS, opened[0].Anchor.At.UTC().Format("15:04:05.000"))
		}
	}
}
