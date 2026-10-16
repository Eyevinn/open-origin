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
)

// This file's one scenario feeds a transport stream whose encoder splices its
// timeline 100 ms forward, once signalled and once not (#1062).

// signalAfter is how far into the file, by its own PTS, hack/tsfeed's
// --signal-at makes the splice: late enough for the channel to be live and its
// re-anchor baseline taken first, early enough that the 20 s window still holds
// the positions either side of it when it is read. signalStep is the step, 100
// ms, inside the drift tolerance at d = 2 s, which a step flagged only by loss
// is concealed at.
const (
	signalAfter   = 20 * time.Second
	signalStep    = 9000
	signalSeconds = 45
	// signalRate is the encoded frame rate, which sizes a position of video.
	signalRate = 25
)

// signalDocument is one UDP input with one video and one audio track, the wrap
// scenario's channel under a name of its own.
const signalDocument = `listeners: {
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
	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "20s"
	startPolicy:     "strict"
}
`

// TestASignalledSpliceReanchors is criterion 5 of #1062: a TS feed whose
// encoder signals a 100 ms splice with the discontinuity_indicator re-anchors
// once, fluxpackr_reanchors_total +1 and one EXT-X-DISCONTINUITY in each
// playlist. Before #1062 it was concealed: the indicator was ORed with the
// loss signals the stage must not re-anchor a small step on.
//
// The same splice with nothing on the wire saying so re-anchored nothing under
// #1062's criterion 5 as first written, and every video position after it was
// lost at the packager: concealed, the step put each IDR 100 ms past its
// position's boundary. Since #1073 and #1077 (the user's decisions) it
// re-anchors at the first IDR of the first position that opened off a sync
// frame. That position is the cost: its first frames reached the packager on
// the old anchor, so the packager drops it, and every position after it is
// whole. So the flag shows in the packager's count, nothing signalled against
// one position unsignalled, and the unsignalled arm stays LIVE throughout
// (#1114).
//
// The indicator rides on the video PID alone; the audio steps by the same 100
// ms unflagged and is placed on the old anchor until the video's re-anchor
// moves the channel's one anchor.
func TestASignalledSpliceReanchors(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "signal.ts")
	encode := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=640x360:rate=%d", signalRate),
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(signalSeconds), "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
		"-b:v", "800k", "-maxrate", "800k", "-bufsize", "1600k",
		"-g", "50", "-keyint_min", "50", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "96k",
		"-f", "mpegts", "-muxrate", "1500000", "-y", file}
	if out, err := exec.Command("ffmpeg", encode...).CombinedOutput(); err != nil {
		t.Fatalf("generating the splice encode: %v\n%s", err, out)
	}

	for _, arm := range []struct {
		channel   string
		signalled bool
		want      int
	}{
		{"signalled", true, 1},
		{"unsignalled", false, 1},
	} {
		t.Run(arm.channel, func(t *testing.T) {
			t.Parallel()
			h := newHarnessFromBody(t, "signal-"+arm.channel, []byte(fmt.Sprintf(signalDocument, arm.channel)),
				feedChoice{coldStart: true})
			if arm.signalled {
				h.expectsReanchorDiscards(boundedByEvents, "the signalled splice is re-anchored on, and the partial "+
					"GOP between it and the next IDR, with the audio no Interval can place, is discarded")
			} else {
				h.expectsReanchorDiscards(boundedByEvents, "the unsignalled step re-anchors at the first IDR it "+
					"moved off its position's boundary (#1073, #1077), and the audio no Interval can place is discarded")
				// Two frames over a position of video (52 v1080 units; 155-157
				// concealed): the IDR's position's head on the old anchor, then
				// the position on the new one. A per-re-anchor bound of one
				// position would not hold it, so the lane bounds it below.
				h.expectsDiscards("packager", "the position the misplaced IDR re-anchors in opened off a sync "+
					"frame on the old anchor, so the packager drops it whole, once (#1073, #1077); the lane "+
					"bounds it at a position and a half of video")
			}
			args := []string{filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
				"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
				"--signal-at", fmt.Sprintf("%g:%d", signalAfter.Seconds(), signalStep),
				"--plan", fmt.Sprintf("clean:%d", signalSeconds)}
			if !arm.signalled {
				args = append(args, "--unsignalled")
			}
			h.feed = startProcess(t, "tsfeed "+arm.channel, "python3", args...)
			// Timed from tsfeed's first datagram, as the wrap lane is: before it
			// sends, Python starts and rewrites the whole file.
			h.WaitFor(15*time.Second, "tsfeed sending", func() (bool, string, error) {
				log := processText(h.feed)
				return strings.Contains(log, "-> clean"), log, nil
			})
			started := time.Now()

			waitForLiveChannel(t, h, arm.channel, "v1080", "a-main")
			before := readReanchors(t, h, arm.channel)
			if live := time.Since(started); live >= signalAfter {
				t.Fatalf("the channel went live %s into the feed, after the splice at %s: nothing here is across it",
					live.Round(time.Millisecond), signalAfter)
			}

			// A GOP for the IDR a mid-GOP splice waits for, then three segments,
			// so the positions after it are closed and in the window beside the
			// ones before it. Across the unsignalled splice the channel stays
			// LIVE (ADR-0008's 2026-10-16 note): every poll reads its state.
			readAt := started.Add(signalAfter + 4*ladderSegmentDuration)
			liveSeries := `fluxpackr_channel_state{channel="` + arm.channel + `",state="LIVE"}`
			var notLive []string
			h.WaitFor(time.Until(readAt)+5*time.Second, "the feed past the splice", func() (bool, string, error) {
				if !arm.signalled {
					live, present, body, err := h.metric(liveSeries)
					if err != nil {
						return false, body, err
					}
					if !present || live != 1 {
						notLive = append(notLive, fmt.Sprintf("%.0f at %s", live, time.Since(started).Round(time.Millisecond)))
					}
				}
				return !time.Now().Before(readAt), fmt.Sprintf("%s of %s", time.Since(started).Round(time.Second),
					readAt.Sub(started)), nil
			})
			if len(notLive) > 0 {
				t.Errorf("%s read %v across the unsignalled splice, want 1 throughout", liveSeries, notLive)
			}

			if after := readReanchors(t, h, arm.channel); after-before != float64(arm.want) {
				t.Errorf("the %s splice moved fluxpackr_reanchors_total by %.0f, want %d",
					arm.channel, after-before, arm.want)
			}
			if arm.signalled {
				// What the flag buys (#1062): the signalled splice re-anchors where
				// it is, so no position opens off its boundary on the old anchor
				// and the packager drops nothing. Unflagged, the same step costs
				// the misplaced IDR's position, bounded below.
				for _, track := range []string{"v1080", "a-main"} {
					series := `fluxpackr_dropped_units_total{channel="` + arm.channel + `",edge="packager",track="` + track + `"}`
					if dropped := readCounter(t, h, series); dropped != 0 {
						t.Errorf("%s = %.0f across the signalled splice, want 0", series, dropped)
					}
				}
			} else {
				// The packager declaration is any amount, so this is its bound
				// (review B5 and N6 on #1079): the misplaced IDR's position, its
				// head on the old anchor and then the position on the new one,
				// about 52 units, one position and two frames. The bound is a
				// position and a half, so that one more lost position (about
				// 100) fails it by half a position. Concealed, as before #1073,
				// every position after the step lost its head: 155-157 by this
				// read.
				series := `fluxpackr_dropped_units_total{channel="` + arm.channel + `",edge="packager",track="v1080"}`
				bound := 1.5 * signalRate * ladderSegmentDuration.Seconds()
				if dropped := readCounter(t, h, series); dropped > bound {
					t.Errorf("%s = %.0f, more than a position and a half of video (%.0f) across the unsignalled splice",
						series, dropped, bound)
				}
			}
			for _, track := range []string{"v1080", "a-main"} {
				target := h.publicBase + "/channels/" + arm.channel + "/hls/" + track + ".m3u8"
				body, status, err := h.get(h.public, target)
				if err != nil || status != 200 {
					t.Fatalf("%s playlist: status=%d err=%v\n%s", track, status, err, body)
				}
				playlist := string(body)
				if n := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); n != arm.want {
					t.Errorf("%s carries %d EXT-X-DISCONTINUITY across the %s splice, want %d\n%s",
						track, n, arm.channel, arm.want, playlist)
				}
				if arm.signalled {
					continue
				}
				// What a viewer sees of the same bound: the misplaced IDR's one
				// position is the only one missing. Concealed, as before #1073,
				// every position after the step was.
				base, _ := url.Parse(target)
				positions, err := ParseMediaPlaylist(base, body)
				if err != nil {
					t.Fatalf("%s playlist: %v\n%s", track, err, playlist)
				}
				var gaps []int64
				for _, position := range positions {
					if position.Gap {
						gaps = append(gaps, position.Number)
					}
				}
				if len(gaps) > 1 {
					t.Errorf("%s lists positions %v as EXT-X-GAP across the unsignalled splice, want at most "+
						"the one its misplaced IDR re-anchored in\n%s", track, gaps, playlist)
				}
			}
			t.Logf("read %s into the feed; the splice was at %s", time.Since(started).Round(time.Millisecond),
				signalAfter)
		})
	}
}
