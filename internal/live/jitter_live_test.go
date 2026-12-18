//go:build live

package live

import (
	"fmt"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Concern: a jittered feed loses no position (#1257 criterion 8), on a real
// tsfeed sender with --jitter.

// jitterDocument is one UDP input on a 5.005 s segment: 150 frames at 29.97
// fps, three GOPs of 50, the one d a 29.97 fps GOP of 50 divides below ten
// seconds, so the grid and the GOP check both take the feed.
const jitterDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
channels: jitter: {
	inputs: hi: {
		address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 1200000},
			{name: "a-main", kind: "audio", bandwidth: 128000, language: "en"},
		]
	}
	segmentDuration: "5.005s"
	chunkDuration:   "500ms"
	window:          "60.06s"
	startPolicy:     "strict"
	periodPolicy:    "interval"
}
`

// jitterReanchors is why a jittered feed's re-anchors are declared with any
// amount (#1674): the count is the draws', not an event's.
const jitterReanchors = "a millisecond of jitter that lasts into the frame after a keyframe is read as a jump and " +
	"opens an Interval (decision 11 of epic #1254; decision 15's band measures, it does not gate)"

// TestAJitteredFeedLosesNoPosition is criterion 8 of #1257: tsfeed's --jitter 1
// moves every PES's timestamps by up to a millisecond either way, so about
// every other boundary IDR lands before its boundary. Placed by the floor of
// its timestamp such an IDR opened the position before, and its own was
// dropped whole on the packager edge (#1103). Under the cut rule each IDR takes
// the position whose boundary it is nearest (epic #1254 decision 10): over five
// minutes the packager drops nothing and every position is listed, no gap
// among them. Jitter that lasts into the frame after an IDR is read as a jump
// and opens an Interval (decision 11; decision 15's noise band measures, it
// does not gate), so the Intervals are counted and logged, not bounded.
func TestAJitteredFeedLosesNoPosition(t *testing.T) {
	t.Parallel()
	const (
		feedFor = 5 * time.Minute
		segment = 5005 * time.Millisecond
	)
	file := filepath.Join(t.TempDir(), "jitter.ts")
	encode := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30000/1001",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(int((feedFor + 2*segment) / time.Second)), "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-b:v", "800k", "-maxrate", "800k", "-bufsize", "1600k",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "96k",
		// tsfeed paces at 1.5 Mbit/s (MUXRATE_BPS), so the mux must be that
		// rate or the file goes out faster than it plays.
		"-f", "mpegts", "-muxrate", "1500000", "-y", file}
	if out, err := exec.Command("ffmpeg", encode...).CombinedOutput(); err != nil {
		t.Fatalf("generating the 29.97 fps encode: %v\n%s", err, out)
	}

	h := newHarnessFromBody(t, "jitter", []byte(jitterDocument), feedChoice{coldStart: true})
	h.expectsReanchors("jitter", 0, "judged jump", anyAmount, jitterReanchors+": 18 in the survey of #1674")
	// Decision 36 on #1257: decision 33's carry can leave an audio frame
	// straddling a judged jump's new boundary, which fits neither Interval and
	// is discarded at the re-anchor. The sweep's bound is a position a
	// re-anchor; the lane holds it to one a-main unit a jump, and no video.
	h.expectsReanchorDiscards(boundedByEvents, "a judged jump's new boundary can split an audio frame the "+
		"replaced anchor carries, and it fits neither Interval (decision 33): at most one a-main unit a jump, "+
		"asserted below (decision 36)")
	h.feed = startProcess(t, "tsfeed jitter", "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
		"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
		"--plan", fmt.Sprintf("clean:%d", int((feedFor+segment)/time.Second)), "--jitter", "1")
	h.WaitFor(15*time.Second, "tsfeed sending", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "-> clean"), log, nil
	})
	started := time.Now()
	waitForLiveChannel(t, h, "jitter", "v1080", "a-main")
	before := readReanchors(t, h, "jitter")

	// Every 40 s, inside the 60 s window, so every position published is
	// listed at least once.
	listed := map[int64]bool{}
	for read := time.Now(); ; read = read.Add(40 * time.Second) {
		time.Sleep(time.Until(read))
		var positions []Position
		h.WaitFor(3*segment, "the v1080 playlist listing a position", func() (bool, string, error) {
			text, listed, _, err := listing(h, "jitter", "v1080")
			positions = listed
			return err == nil && len(listed) > 0, text, nil
		})
		for _, position := range positions {
			if position.Gap {
				t.Errorf("position %d is listed as a gap", position.Number)
			}
			listed[position.Number] = true
		}
		if time.Since(started) >= feedFor {
			break
		}
	}
	numbers := slices.Sorted(maps.Keys(listed))
	if len(numbers) == 0 {
		t.Fatal("no v1080 position was listed")
	}
	for i := 1; i < len(numbers); i++ {
		if numbers[i] != numbers[i-1]+1 {
			t.Errorf("positions %d to %d are missing from the playlist", numbers[i-1]+1, numbers[i]-1)
		}
	}

	body, err := h.metrics()
	if err != nil {
		t.Fatalf("reading the metrics: %v\n%s", err, body)
	}
	metrics := ParseMetrics(body)
	drops := metrics[`open_origin_dropped_units_total{channel="jitter",edge="packager",track="v1080"}`]
	if drops != 0 {
		t.Errorf("the packager dropped %.0f v1080 units, want 0", drops)
	}
	reanchors := reanchorsOf(metrics, "jitter")
	if n := metrics[`open_origin_dropped_units_total{channel="jitter",edge="timing-reanchor",track="a-main"}`]; n > reanchors {
		t.Errorf("%.0f a-main units discarded on timing-reanchor over %.0f re-anchors, want at most one a jump (decision 36)",
			n, reanchors)
	}
	if n := metrics[`open_origin_dropped_units_total{channel="jitter",edge="timing-reanchor",track="v1080"}`]; n != 0 {
		t.Errorf("%.0f v1080 units discarded on timing-reanchor, want 0 (decision 36)", n)
	}
	t.Logf("--jitter 1 over %s: %d positions listed, %.0f packager drops, %.0f Intervals opened",
		feedFor, len(numbers), drops, readReanchors(t, h, "jitter")-before)
}
