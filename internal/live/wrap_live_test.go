//go:build live

package live

import (
	"fmt"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// This file's one scenario feeds a transport stream whose PTS crosses the
// 33-bit wrap a few seconds after the channel goes live (#1061, TIME-8).

// wrapPTSStart is where hack/tsfeed's --pts-start puts the feed's first PTS, in
// seconds on the 90 kHz clock. 2^33 ticks is 95443.7 s, so the feed wraps
// wrapAfter into the run: late enough for the channel to be live and its
// re-anchor baseline taken first, early enough that the 20 s window still holds
// the positions either side of the wrap when it is read. wrapBreak is the
// broken arm's step at the wrap, half the 33-bit clock: as far from both of a
// wrap's continuations as a step can be, so no unwrap reads it as one.
const (
	wrapPTSStart = 95420
	wrapAfter    = (1<<33 - wrapPTSStart*90000) * time.Second / 90000
	wrapSeconds  = 75
	wrapBreak    = 1 << 32
)

// timelineSegmentDuration and timelineWindow are the segmentDuration and the
// window the wrap and splice lanes' channel documents declare, and what the two
// lanes size their waits and counts from (#1228): a full window lists
// timelineWindow/timelineSegmentDuration positions, a position is listed within
// one segment of the instant it ends at, and each wait's margin past that is
// one segment more.
const (
	timelineSegmentDuration = 2 * time.Second
	timelineWindow          = 20 * time.Second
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
channels: %s: {
	inputs: hi: {
		address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 1200000},
			{name: "a-main", kind: "audio", bandwidth: 128000, language: "en"},
		]
	}
	segmentDuration: "%s"
	chunkDuration:   "500ms"
	window:          "%s"
	startPolicy:     "strict"
	periodPolicy:    "interval"
}
`

// listing is one read of a track's media playlist: its text, the positions it
// lists, and the instant the newest of them ends at, the first one's
// EXT-X-PROGRAM-DATE-TIME plus every EXTINF, which on a wall-clock grid is exact
// (internal/hls). The wrap and splice lanes wait on it for the node to have
// packaged a span of the feed, rather than for the clock to have passed it.
func listing(h *Harness, channel, track string) (string, []Position, time.Time, error) {
	target := h.publicBase + "/channels/" + channel + "/hls/" + track + ".m3u8"
	body, status, err := h.get(h.public, target)
	if err != nil || status != 200 {
		return string(body), nil, time.Time{}, fmt.Errorf("%s playlist: status=%d err=%v", track, status, err)
	}
	base, _ := url.Parse(target)
	positions, err := ParseMediaPlaylist(base, body)
	if err != nil {
		return string(body), nil, time.Time{}, err
	}
	var through time.Time
	for line := range strings.SplitSeq(string(body), "\n") {
		if value, dated := strings.CutPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"); dated {
			if through, err = time.Parse(time.RFC3339Nano, strings.TrimSpace(value)); err != nil {
				return string(body), positions, time.Time{}, err
			}
			break
		}
	}
	for _, position := range positions {
		through = through.Add(position.Duration)
	}
	return string(body), positions, through, nil
}

// TestAPTSWrapKeepsOneInterval is criterion 4 of #1061: a TS feed that crosses
// 2^33 is one Interval. Across the wrap the re-anchor counter does not move, the
// HLS playlists carry no EXT-X-DISCONTINUITY and no EXT-X-GAP, and the MPD holds
// one Period. Before #1061 the wrap re-anchored: one counted re-anchor, one
// discontinuity and one new Period every 26.5 hours.
//
// The broken arm runs the same feed through the same observer with a real
// timeline break where the wrap is (#1228), and expects what an encoder restart
// does: one re-anchor, one discontinuity in each playlist and, under "interval",
// a second Period. An observer that sees nothing fails it.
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

	for _, arm := range []struct {
		channel string
		broken  bool
		want    int
	}{
		{"wrap", false, 0},
		{"broken", true, 1},
	} {
		t.Run(arm.channel, func(t *testing.T) {
			t.Parallel()
			document := fmt.Sprintf(wrapDocument, arm.channel, timelineSegmentDuration, timelineWindow)
			h := newHarnessFromBody(t, "wrap-"+arm.channel, []byte(document), feedChoice{coldStart: true})
			args := []string{filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
				"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
				"--pts-start", strconv.Itoa(wrapPTSStart), "--plan", fmt.Sprintf("clean:%d", wrapSeconds)}
			if arm.broken {
				h.expectsReanchorDiscards(boundedByEvents, "the break at the wrap is re-anchored, and the units "+
					"no Interval can place, ahead of the next IDR or below its boundary, are discarded")
				h.expectsTruncationDiscards(boundedByEvents, "the new run's media for the position the closed "+
					"Interval still holds at the break (#765): 10 units of a-main in the run that first counted it")
				// Unsignalled, as an encoder restart is: from the first video PES
				// start past the wrap, every timestamp steps by wrapBreak.
				args = append(args, "--signal-at", fmt.Sprintf("%g:%d", wrapAfter.Seconds(), wrapBreak), "--unsignalled")
			}
			h.feed = startProcess(t, "tsfeed "+arm.channel, "python3", args...)
			spawned := time.Now()
			// The wrap is timed from tsfeed's first datagram, which it announces
			// with its plan's first phase, and not from the spawn: before it
			// sends, Python starts and rebases the whole file, and that would
			// come off the margin after the wrap (#1069's review).
			h.WaitFor(15*time.Second, "tsfeed sending", func() (bool, string, error) {
				log := processText(h.feed)
				return strings.Contains(log, "-> clean"), log, nil
			})
			started := time.Now()
			t.Logf("tsfeed sent its first datagram %s after it was spawned", started.Sub(spawned).Round(time.Millisecond))

			// The channel's re-anchors, summed over cause and under
			// cause="timeline", the cause an encoder restart is counted under
			// (restart_live_test.go): the broken arm expects what it does.
			reanchored := func() (float64, float64) {
				total, _, body, err := h.reanchors(arm.channel)
				if err != nil {
					t.Fatalf("reading fluxpackr_reanchors_total for %s: %v", arm.channel, err)
				}
				return total, reanchorsFor(ParseMetrics([]byte(body)), arm.channel, timing.CauseTimeline)
			}
			waitForLiveChannel(t, h, arm.channel, "v1080", "a-main")
			live := time.Now()
			before, timelineBefore := reanchored()
			if since := live.Sub(started); since >= wrapAfter {
				t.Fatalf("the channel went live %s into the feed, after the wrap at %s: nothing here is across it",
					since.Round(time.Millisecond), wrapAfter.Round(time.Millisecond))
			}

			// Each playlist listing three segments past the wrap, so the
			// positions after it are closed and in the window beside the ones
			// before it, and listing the whole window, which it can only once
			// the channel has been live for one. The position readAt falls in
			// is listed once it ends, within a segment of readAt.
			readAt := started.Add(wrapAfter + 3*timelineSegmentDuration)
			if full := live.Add(timelineWindow); full.After(readAt) {
				readAt = full
			}
			windowSegments := int(timelineWindow / timelineSegmentDuration)
			margin := timelineSegmentDuration
			playlists := map[string]string{}
			h.WaitFor(time.Until(readAt)+timelineSegmentDuration+margin, "each playlist listing the window, three "+
				"segments past the wrap", func() (bool, string, error) {
				for _, track := range []string{"v1080", "a-main"} {
					playlist, positions, through, err := listing(h, arm.channel, track)
					if err != nil {
						return false, playlist, err
					}
					if len(positions) < windowSegments || through.Before(readAt) {
						return false, fmt.Sprintf("%s lists %d positions through %s, want %d through %s\n%s", track,
							len(positions), through.Format(time.RFC3339Nano), windowSegments,
							readAt.Format(time.RFC3339Nano), playlist), nil
					}
					playlists[track] = playlist
				}
				return true, "", nil
			})

			after, timelineAfter := reanchored()
			if after-before != float64(arm.want) || timelineAfter-timelineBefore != float64(arm.want) {
				t.Errorf("the %s feed moved fluxpackr_reanchors_total by %.0f, %.0f of it cause=%q, want %d of cause=%q",
					arm.channel, after-before, timelineAfter-timelineBefore, timing.CauseTimeline, arm.want, timing.CauseTimeline)
			}
			for track, playlist := range playlists {
				if n := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); n != arm.want {
					t.Errorf("%s carries %d EXT-X-DISCONTINUITY across the %s feed's wrap, want %d\n%s",
						track, n, arm.channel, arm.want, playlist)
				}
				// The broken arm claims nothing about gaps: whether the break
				// costs a position is its phase against the grid.
				if n := strings.Count(playlist, "#EXT-X-GAP"); !arm.broken && n != 0 {
					t.Errorf("%s carries %d EXT-X-GAP across the wrap, want 0\n%s", track, n, playlist)
				}
			}
			mpd, status, err := h.get(h.public, h.publicBase+"/channels/"+arm.channel+"/dash/manifest.mpd")
			if err != nil || status != 200 {
				t.Fatalf("MPD: status=%d err=%v\n%s", status, err, mpd)
			}
			if n := strings.Count(string(mpd), "<Period"); n != 1+arm.want {
				t.Errorf("the MPD holds %d Periods across the %s feed's wrap, want %d\n%s", n, arm.channel, 1+arm.want, mpd)
			}
			t.Logf("read %s into the feed; the wrap was at %s", time.Since(started).Round(time.Millisecond),
				wrapAfter.Round(time.Millisecond))
		})
	}
}
