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
// timeline 100 ms forward, signalled on a PES start, signalled on a PCR packet
// that opens none, and not signalled (#1062, #1124).

// signalAfter is how far into the file, by its own PTS, test/tsfeed's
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
// scenario's channel under a name of its own, on its grid.
const signalDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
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
}
`

// TestASignalledSpliceReanchors is criterion 5 of #1062: a TS feed whose
// encoder signals a 100 ms splice with the discontinuity_indicator re-anchors
// once, open_origin_reanchors_total +1 and one EXT-X-DISCONTINUITY in each
// playlist. Before #1062 it was concealed: the indicator was ORed with the
// loss signals the stage must not re-anchor a small step on.
//
// The same splice with nothing on the wire saying so re-anchored nothing under
// #1062's criterion 5 as first written, and every video position after it was
// lost at the packager: concealed, the step put each IDR 100 ms past its
// position's boundary. Since #1073 and #1077 (the user's decisions) it
// re-anchored at the first IDR of the first position that opened off a sync
// frame, at the cost of that position. Since the cut rule (#1257, epic #1254
// decision 20) the step's own IDR, which opens its position more than half a
// frame late, is judged and re-anchors on itself, so no position is lost and
// the packager drops no video, signalled or not. The unsignalled arm stays LIVE
// throughout (#1114).
//
// The indicator rides on the video PID, which is the PCR PID an ffmpeg mux
// writes, and since #1124 the node latches it from that PID onto every declared
// track's next PES start, so the audio's 100 ms step is signalled too. The
// latched arm puts the indicator on the PCR PID's last packet before the
// splice's video PES start that opens no PES, an adaptation-only PCR packet
// in this encode, and steps from there, so the latch lands on the same IDR
// the signalled arm flags and the arm expects what that one does. Before
// #1124 the flag reached no unit, and the packager dropped video for the
// misplaced IDR as the unsignalled step then did (54 units by one read). The
// latch's audio half moves nothing this lane can tell apart, since audio
// cannot break the anchor: it is held at unit level, by
// internal/demux's TestThePCRPIDsIndicatorMarksTheNextUnitOfEveryDeclaredTrack.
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
		// latched puts the indicator on a PCR packet that opens no PES.
		latched bool
		want    int
	}{
		{"signalled", true, false, 1},
		{"latched", true, true, 1},
		{"unsignalled", false, false, 1},
	} {
		t.Run(arm.channel, func(t *testing.T) {
			t.Parallel()
			document := fmt.Sprintf(signalDocument, arm.channel, timelineSegmentDuration, timelineWindow)
			h := newHarnessFromBody(t, "signal-"+arm.channel, []byte(document), feedChoice{coldStart: true})
			h.expectsReanchors(arm.channel, arm.want, "splice", requiredAtEvents, "the lane's subject, which it asserts "+
				"below and every arm of the survey of #1674 showed")
			if arm.latched {
				h.expectsReanchorDiscards(boundedByEvents, "the splice signalled on a PCR packet that opens no PES "+
					"is latched onto every track's next PES start and re-anchored on (#1124), and the audio no "+
					"Interval can place is discarded")
			} else if arm.signalled {
				h.expectsReanchorDiscards(boundedByEvents, "the signalled splice is re-anchored on, and the partial "+
					"GOP between it and the next IDR, with the audio no Interval can place, is discarded")
			} else {
				h.expectsReanchorDiscards(boundedByEvents, "the unsignalled step re-anchors on its own IDR, more "+
					"than half a frame late (#1257 decision 20), and the stepped audio the new anchor maps below "+
					"its boundary is discarded where the replaced anchor would carry it inside the new Interval "+
					"(decision 33)")
				// Audio only: the stepped audio the replaced anchor still maps
				// below the new boundary is carried a step late (decision 33),
				// after a hole in the closed position's audio, and the packager
				// truncates that position at the hole (3 a-main units by one
				// read). The lane holds video at 0 below.
				h.expectsDiscards("packager", "the stepped audio carried by the replaced anchor lands a step "+
					"late in the closed position, after a hole, and the packager drops it there (decision 33)")
			}
			args := []string{filepath.Join("..", "..", "test", "tsfeed", "tsfeed.py"),
				"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
				"--signal-at", fmt.Sprintf("%g:%d", signalAfter.Seconds(), signalStep),
				"--plan", fmt.Sprintf("clean:%d", signalSeconds)}
			if !arm.signalled {
				args = append(args, "--unsignalled")
			}
			if arm.latched {
				args = append(args, "--off-pes-start")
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

			// Each playlist listing a GOP for the IDR a mid-GOP splice waits for,
			// then three segments, so the positions after it are closed and in
			// the window beside the ones before it. The position readAt falls in
			// is listed once it ends, within a segment of readAt, and the margin
			// past that is one segment (#1228). Across the unsignalled splice
			// the channel stays LIVE (ADR-0008's 2026-10-16 note): every poll
			// reads its state.
			readAt := started.Add(signalAfter + 4*timelineSegmentDuration)
			margin := timelineSegmentDuration
			liveSeries := `open_origin_channel_state{channel="` + arm.channel + `",state="LIVE"}`
			var notLive []string
			h.WaitFor(time.Until(readAt)+timelineSegmentDuration+margin, "each playlist listing three segments past "+
				"the splice's GOP", func() (bool, string, error) {
				if !arm.signalled {
					live, present, body, err := h.metric(liveSeries)
					if err != nil {
						return false, body, err
					}
					if !present || live != 1 {
						notLive = append(notLive, fmt.Sprintf("%.0f at %s", live, time.Since(started).Round(time.Millisecond)))
					}
				}
				for _, track := range []string{"v1080", "a-main"} {
					playlist, _, through, err := listing(h, arm.channel, track)
					if err != nil {
						return false, playlist, err
					}
					if through.Before(readAt) {
						return false, fmt.Sprintf("%s lists through %s, want %s\n%s", track,
							through.Format(time.RFC3339Nano), readAt.Format(time.RFC3339Nano), playlist), nil
					}
				}
				return true, "", nil
			})
			if len(notLive) > 0 {
				t.Errorf("%s read %v across the unsignalled splice, want 1 throughout", liveSeries, notLive)
			}

			if after := readReanchors(t, h, arm.channel); after-before != float64(arm.want) {
				t.Errorf("the %s splice moved open_origin_reanchors_total by %.0f, want %d",
					arm.channel, after-before, arm.want)
			}
			// Every arm reads the packager's drops through this one name. The
			// edge is exported from 0 for every declared track, so an absent
			// series is a misnamed one, and it fails every arm (#1228).
			packagerDropped := func(track string) (string, float64) {
				series := `open_origin_dropped_units_total{channel="` + arm.channel + `",edge="packager",track="` + track + `"}`
				value, present, body, err := h.metric(series)
				if err != nil {
					t.Fatalf("reading %s: %v", series, err)
				}
				if !present {
					t.Errorf("%s is absent, and the edge is exported from 0 for every declared track\n%s", series, body)
				}
				return series, value
			}
			// The signalled splice re-anchors where it is (#1062), and so, since
			// the cut rule, does the unsignalled step, on its own IDR (#1257
			// decision 20): no position opens off its boundary on the old anchor
			// and the packager drops no video. Before the cut rule the
			// unsignalled step cost the misplaced IDR's position, about 52 v1080
			// units. The unsignalled arm's audio is declared above.
			tracks := []string{"v1080"}
			if arm.signalled {
				tracks = append(tracks, "a-main")
			}
			for _, track := range tracks {
				if series, dropped := packagerDropped(track); dropped != 0 {
					t.Errorf("%s = %.0f across the %s splice, want 0", series, dropped, arm.channel)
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
				// What a viewer sees of the same cost: no position missing. Before
				// the cut rule the misplaced IDR's one position was, and concealed,
				// as before #1073, every position after the step was.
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
				if len(gaps) > 0 {
					t.Errorf("%s lists positions %v as EXT-X-GAP across the unsignalled splice, want none: the "+
						"step re-anchors on its own IDR\n%s", track, gaps, playlist)
				}
			}
			t.Logf("read %s into the feed; the splice was at %s", time.Since(started).Round(time.Millisecond),
				signalAfter)
		})
	}
}
