//go:build live

package live

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This file's one scenario feeds a transport stream whose PTS crosses the
// 33-bit wrap a few seconds after the channel goes live (#1061, TIME-8).

// wrapPTSStart is where hack/tsfeed's --pts-start puts the feed's first PTS, in
// seconds on the 90 kHz clock. 2^33 ticks is 95443.7 s, so the feed wraps
// wrapAfter into the run: late enough for the channel to be live and its
// re-anchor baseline taken first, early enough that the 20 s window still holds
// the positions either side of the wrap when it is read.
const (
	wrapPTSStart = 95420
	wrapAfter    = (1<<33 - wrapPTSStart*90000) * time.Second / 90000
	wrapSeconds  = 75
)

// wrapDocument is one UDP input with one video and one audio track, the
// adoption template's channel under a name of its own. Its periodPolicy is
// "interval", under which a re-anchor opens a Period, so the MPD's one Period
// says the wrap opened no Interval; under the default it would hold one either
// way (#1114).
const wrapDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
channels: wrap: {
	inputs: hi: {
		address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 1200000},
			{name: "a-main", kind: "audio", bandwidth: 128000, language: "en"},
		]
	}
	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "20s"
	startPolicy:     "strict"
	periodPolicy:    "interval"
}
`

// TestAPTSWrapKeepsOneInterval is criterion 4 of #1061: a TS feed that crosses
// 2^33 is one Interval. Across the wrap the re-anchor counter does not move, the
// HLS playlists carry no EXT-X-DISCONTINUITY and no EXT-X-GAP, and the MPD holds
// one Period. Before #1061 the wrap re-anchored: one counted re-anchor, one
// discontinuity and one new Period every 26.5 hours.
//
// The encode keeps libx264's B-frames, so the stream's PTS crosses the wrap
// ahead of its DTS, which is the reordered case the unit tests build by hand.
func TestAPTSWrapKeepsOneInterval(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "wrap.ts")
	encode := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(wrapSeconds), "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-b:v", "800k", "-maxrate", "800k", "-bufsize", "1600k",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "96k",
		"-f", "mpegts", "-muxrate", "1500000", "-y", file}
	if out, err := exec.Command("ffmpeg", encode...).CombinedOutput(); err != nil {
		t.Fatalf("generating the wrap encode: %v\n%s", err, out)
	}

	h := newHarnessFromBody(t, "wrap", []byte(wrapDocument), feedChoice{coldStart: true})
	h.feed = startProcess(t, "tsfeed wrap", "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
		"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
		"--pts-start", strconv.Itoa(wrapPTSStart), "--plan", fmt.Sprintf("clean:%d", wrapSeconds))
	spawned := time.Now()
	// The wrap is timed from tsfeed's first datagram, which it announces with its
	// plan's first phase, and not from the spawn: before it sends, Python starts
	// and rebases the whole file, and that would come off the margin after the
	// wrap (#1069's review).
	h.WaitFor(15*time.Second, "tsfeed sending", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "-> clean"), log, nil
	})
	started := time.Now()
	t.Logf("tsfeed sent its first datagram %s after it was spawned", started.Sub(spawned).Round(time.Millisecond))

	waitForLiveChannel(t, h, "wrap", "v1080", "a-main")
	before := readReanchors(t, h, "wrap")
	if live := time.Since(started); live >= wrapAfter {
		t.Fatalf("the channel went live %s into the feed, after the wrap at %s: nothing here is across it",
			live.Round(time.Millisecond), wrapAfter.Round(time.Millisecond))
	}

	// Three segments past the wrap, so the positions after it are closed and
	// in the window beside the ones before it.
	readAt := started.Add(wrapAfter + 3*ladderSegmentDuration)
	h.WaitFor(time.Until(readAt)+5*time.Second, "the feed three segments past the wrap", func() (bool, string, error) {
		return !time.Now().Before(readAt), fmt.Sprintf("%s of %s", time.Since(started).Round(time.Second), readAt.Sub(started)), nil
	})

	if after := readReanchors(t, h, "wrap"); after != before {
		t.Errorf("the wrap moved fluxpackr_reanchors_total by %.0f, want 0", after-before)
	}
	for _, track := range []string{"v1080", "a-main"} {
		body, status, err := h.get(h.public, h.publicBase+"/channels/wrap/hls/"+track+".m3u8")
		if err != nil || status != 200 {
			t.Fatalf("%s playlist: status=%d err=%v\n%s", track, status, err, body)
		}
		playlist := string(body)
		if n := strings.Count(playlist, "#EXT-X-DISCONTINUITY"); n != 0 {
			t.Errorf("%s carries %d EXT-X-DISCONTINUITY across the wrap, want 0\n%s", track, n, playlist)
		}
		if n := strings.Count(playlist, "#EXT-X-GAP"); n != 0 {
			t.Errorf("%s carries %d EXT-X-GAP across the wrap, want 0\n%s", track, n, playlist)
		}
		if n := strings.Count(playlist, "#EXTINF:"); n < 8 {
			t.Errorf("%s lists %d segments, want the window's either side of the wrap\n%s", track, n, playlist)
		}
	}
	mpd, status, err := h.get(h.public, h.publicBase+"/channels/wrap/dash/manifest.mpd")
	if err != nil || status != 200 {
		t.Fatalf("MPD: status=%d err=%v\n%s", status, err, mpd)
	}
	if n := strings.Count(string(mpd), "<Period"); n != 1 {
		t.Errorf("the MPD holds %d Periods across the wrap, want 1\n%s", n, mpd)
	}
	t.Logf("read %s into the feed; the wrap was at %s", time.Since(started).Round(time.Millisecond),
		wrapAfter.Round(time.Millisecond))
}
