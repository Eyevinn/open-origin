package channel

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheObservationBoundIsDerivedFromTheStartGraceAndTheTracksRates pins
// maxObservationUnits at four settings of its source (#2677 row 5): the declared
// tracks' unit rates summed, one 50 fps video and one audio track at 48 kHz over
// 256 samples, 237.5 a second, over the start grace and one segment more,
// (5 + 1)·d, and on a channel with an hls-pull input over its window W too (the user,
// 2026-12-12). A pushed channel's bound does not read its window: 237.5 × 12 =
// 2850 at d = 2 s and 237.5 × 36 = 8550 at d = 6 s, each with a window set. A
// pulled one's is 237.5 × (12 + 60) = 17100 at d = 2 s, W = 60 s, and
// 237.5 × (36 + 120) = 37050 at d = 6 s, W = 120 s. All four are written out
// rather than read from the derivation, which a moved rule would agree with.
// The tracks are declared as stages.go declares them, with no timescale, so the
// audio track's rate is the one an undescribed track takes. Every unit arrives
// at one instant and none states parameter sets, so neither the grace nor a
// description decides: only the count can.
func TestTheObservationBoundIsDerivedFromTheStartGraceAndTheTracksRates(t *testing.T) {
	t.Parallel()
	for _, step := range []struct {
		d, window time.Duration
		pulled    bool
		bound     int
	}{
		{2 * time.Second, 60 * time.Second, false, 2850},
		{6 * time.Second, 60 * time.Second, false, 8550},
		{2 * time.Second, 60 * time.Second, true, 17100},
		{6 * time.Second, 120 * time.Second, true, 37050},
	} {
		grid, err := timing.NewGrid(api.GridConfig{
			SegmentDuration:   int64(step.d.Seconds()) * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 50, Den: 1},
			AvailabilityStart: timing.Epoch(),
		}, 500*time.Millisecond)
		if err != nil {
			t.Fatalf("building the grid at d = %s: %v", step.d, err)
		}

		events := timeline.New()
		t.Cleanup(func() { _ = events.Close() })
		options := sinkOptions(store.NewMemory(store.Options{}), events, sinkEpoch)
		options.SegmentDuration, options.Window, options.AnyPulled = step.d, step.window, step.pulled
		options.Tracks = []trackSpec{
			{id: "v720", kind: kindOf("video")},
			{id: "a-main", kind: kindOf("audio")},
		}
		sink := NewSink(options)

		unit := func(i int) timing.GridUnit {
			track := api.TrackID("v720")
			if i%2 == 1 {
				track = "a-main"
			}
			return timing.GridUnit{Grid: grid, Unit: api.MediaUnit{TrackID: track, ArrivalTS: sinkEpoch}}
		}
		for i := range step.bound {
			if err := sink.observe(t.Context(), unit(i)); err != nil {
				t.Fatalf("at d = %s, W = %s, pulled %t, unit %d of the derived bound %d was refused: %v",
					step.d, step.window, step.pulled, i+1, step.bound, err)
			}
		}
		err = sink.observe(t.Context(), unit(step.bound))
		want := fmt.Sprintf("held %d units without every declared track", step.bound)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("at d = %s, W = %s, pulled %t, the unit past the derived bound returned %v, want an "+
				"error saying %q", step.d, step.window, step.pulled, err, want)
		}
	}
}

// TestAResumedPulledChannelWithSeparateAudioStartsOnItsCatchUp is review r1 B1
// of PR #2778 (#2677 row 5). A channel pulling one video rendition and one
// separate audio rendition is sealed on a segdir, stays down for `down`
// segments, and resumes. Its catch-up (#2520) is fetched back to back, its units
// stamped at their fetches' ends, and its audio joins after its video, so
// against a fast origin the sink holds the catch-up's video, min(down, W/d)
// segments of it, before any grace fires. How fast is the origin's: this one
// serves the resumed run's audio media only once it has served that much video,
// the fast origin at its limit, so every row holds the whole catch-up whatever
// the machine's load. Each row is past the push formula's bound, (5 + 1)·d of
// declared rates (2850 at 50 fps, 2550 at 25 fps, both refused with the window
// term removed); the 84- and 90-segment rows are past 4096 too. The last row is
// review r2's: on the arrival-time anchor the hls-pull input has a pushed
// standby beside it, which every-input-pulled would leave to the push bound.
// The channel must start and write the catch-up, not refuse it (the user,
// 2026-12-12: the bound of a channel with an hls-pull input covers its window).
func TestAResumedPulledChannelWithSeparateAudioStartsOnItsCatchUp(t *testing.T) {
	t.Parallel()
	for _, row := range catchUpRows {
		name := fmt.Sprintf("%s, W %s, %d fps, down %d·d", row.anchor, row.window, row.fps, row.downSegs)
		if row.standby {
			name += ", pushed standby"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resumedCatchUp(t, row)
		})
	}
}

// catchUpRow is one resumed channel of the test above.
type catchUpRow struct {
	anchor   string
	window   time.Duration
	fps      int
	downSegs int64
	standby  bool // a cmaf-ingest standby beside the hls-pull input
}

var catchUpRows = []catchUpRow{
	{"hls-program-date-time", 60 * time.Second, 50, 29, false},
	{"hls-program-date-time", 60 * time.Second, 50, 30, false},
	{"hls-program-date-time", 60 * time.Second, 50, 31, false},
	{"hls-program-date-time", 200 * time.Second, 25, 53, false},
	{"hls-program-date-time", 200 * time.Second, 25, 60, false},
	{"hls-program-date-time", 200 * time.Second, 25, 80, false},
	{"hls-program-date-time", 200 * time.Second, 25, 84, false},
	{"hls-program-date-time", 200 * time.Second, 25, 90, false},
	{"arrival-time", 60 * time.Second, 50, 30, true},
}

// resumedCatchUp is one row of the test above, at d = 2 s, the origin listing
// W/d + 3 segments, the most an hls-pull reader admits.
func resumedCatchUp(t *testing.T, row catchUpRow) {
	window, fps, downSegs := row.window, row.fps, row.downSegs
	const d = 2 * time.Second
	var by, served atomic.Int64
	var gated atomic.Bool
	clock := aheadClock{by: &by}
	catchUp := min(downSegs, int64(window/d))
	ended := make(chan struct{}) // the row has returned: let a held request go
	defer close(ended)
	audioAfterVideo := func() {
		for deadline := time.Now().Add(testsupport.WaitCap(t)); gated.Load() && served.Load() < catchUp; {
			select {
			case <-ended:
				return
			case <-time.After(time.Millisecond):
			}
			if time.Now().After(deadline) {
				return
			}
		}
	}
	origin := separateAudioOrigin(t, int64(window/d)+3, d, fps, clock.Now, &served, audioAfterVideo)
	standby := ""
	if row.standby {
		standby = `
	inputs: backup: {
		role: "standby"
		address: {transport: "cmaf-ingest", path: "/live/ch-a"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 128000, channels: 2}]
	}`
	}
	ch := loadedChannel(t, fmt.Sprintf(`listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: "ch-a": {
	frameRate:       "%d"
	anchorSource:    %q
	segmentDuration: "2s"
	window:          "%s"
	inputs: origin: {
		address: {transport: "hls-pull", url: "%s/master.m3u8"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "v720"},
			{name: "a-main", kind: "audio", bandwidth: 128000, channels: 2, rendition: "audio"}]
	}%s
}`, fps, row.anchor, window, origin.URL, standby))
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

	by.Store(int64(time.Duration(downSegs) * d)) // the origin runs on
	served.Store(0)
	gated.Store(true)
	segments, _ = spillingStore(t, dir)
	events = durableEvents(t, dir)
	second := pulledPositions(t, segments)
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
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(20 * time.Millisecond) {
		select {
		case err := <-drained:
			t.Fatalf("the resumed channel's sink returned %v before it wrote a position past %d, the first "+
				"run's last: a catch-up of up to %d segments was not admitted", err, last, downSegs)
		default:
		}
		for _, position := range second() {
			if position > last {
				cancel()
				<-drained
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the resumed channel wrote %v by the test's deadline, nothing past the first run's last %d",
				second(), last)
		}
	}
}

// separateAudioOrigin is repullOrigin with a separate AAC rendition beside the
// video, both listing `listed` segments of d on the clock now, segment n's PDT
// n·d from the Unix epoch and its media's decode time the same instant. It
// counts the video segments it serves in served and calls audioGate before it
// serves an audio segment; everything else is served at once.
func separateAudioOrigin(t *testing.T, listed int64, d time.Duration, fps int,
	now func() time.Time, served *atomic.Int64, audioGate func()) *httptest.Server {
	t.Helper()
	frames := int(d.Seconds()) * fps
	step := uint64(90000 / fps) // cmafHeader's 90 kHz
	audioInit := mp4.CreateEmptyInit()
	if err := audioInit.AddEmptyTrack(48000, "audio", "en").SetAACDescriptor(2, 48000); err != nil {
		t.Fatalf("building the audio header: %v", err)
	}
	var header bytes.Buffer
	if err := audioInit.Encode(&header); err != nil {
		t.Fatalf("encoding the audio header: %v", err)
	}
	playlist := func() string {
		oldest, newest := repullListed(now(), listed, d)
		p := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n"+
			"#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"init.mp4\"\n", int(d.Seconds()), oldest)
		for n := oldest; n <= newest; n++ {
			pdt := time.Unix(0, 0).Add(time.Duration(n) * d).UTC()
			p += fmt.Sprintf("#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.3f,\n%d.m4s\n",
				pdt.Format("2006-01-02T15:04:05.000Z"), d.Seconds(), n)
		}
		return p
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		switch path := r.URL.Path; {
		case path == "/master.m3u8":
			_, _ = io.WriteString(w, "#EXTM3U\n"+
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"a\",URI=\"audio/media.m3u8\"\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720,AUDIO=\"aud\"\nv720/media.m3u8\n")
		case path == "/v720/media.m3u8" || path == "/audio/media.m3u8":
			_, _ = io.WriteString(w, playlist())
		case path == "/v720/init.mp4":
			_, _ = w.Write(cmafHeader(t, reconf720SPS))
		case path == "/audio/init.mp4":
			_, _ = w.Write(header.Bytes())
		case scanned(path, "/audio/%d.m4s", &n):
			audioGate()
			_, _ = w.Write(aacFragment(t, n, d))
		case scanned(path, "/v720/%d.m4s", &n):
			_, _ = w.Write(cmafFragment(t, uint32(n), n*frames, frames, step))
			served.Add(1)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(origin.Close)
	return origin
}

// scanned reports whether path reads as format, filling n.
func scanned(path, format string, n *int) bool {
	_, err := fmt.Sscanf(path, format, n)
	return err == nil
}

// aacFragment is segment n of an AAC track at 48 kHz: every 1024-sample frame
// that starts inside [n·d, (n+1)·d), each an opaque payload.
func aacFragment(t *testing.T, n int, d time.Duration) []byte {
	t.Helper()
	frag, err := mp4.CreateFragment(uint32(n+1), 1)
	if err != nil {
		t.Fatalf("creating an audio fragment: %v", err)
	}
	perSegment := int64(d/time.Millisecond) * 48
	for k := (int64(n)*perSegment + 1023) / 1024; k < (int64(n+1)*perSegment+1023)/1024; k++ {
		data := []byte{0x21, 0x10, 0x05, 0x00, 0xa0, 0x19, 0x33, 0x87}
		frag.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: 0x02000000, Dur: 1024, Size: uint32(len(data))},
			DecodeTime: uint64(k) * 1024, Data: data,
		})
	}
	var out bytes.Buffer
	if err := frag.Encode(&out); err != nil {
		t.Fatalf("encoding an audio fragment: %v", err)
	}
	return out.Bytes()
}
