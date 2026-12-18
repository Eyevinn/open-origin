//go:build live

package live

import (
	"fmt"
	"math"
	"net/url"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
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

// The jitter arm's frame arithmetic, from the encode's own -r 25 and -g 50.
// wrapFrame is the frame the wrap falls in, counted from the feed's first PTS.
// jitterSteadyPTSStart is where the steady arm starts its PTS: far enough from
// 0 that a first PES drawn a millisecond early does not wrap backwards, and
// near enough that its run never reaches 2^33.
const (
	wrapFrameDuration    = 40 * time.Millisecond
	wrapGOP              = 50
	wrapFrame            = int64(wrapAfter / wrapFrameDuration)
	jitterSteadyPTSStart = 10
)

// jitteredRun is what one jittered arm of the wrap lane saw by its read: the
// frames Intervals opened on near the wrap (openedNearWrap), its v1080 units
// refused as implausible and dropped on the packager edge.
type jitteredRun struct {
	opened        []int64
	implausible   float64
	packagerDrops float64
}

// openedNearWrap is the frame, counted from the feed's first PTS, that each
// Interval the node opened within one GOP of the wrap is anchored on, in order.
// interval.opened's anchor is in the Configuration's timescale and may be
// unwrapped past 2^33; the frame is read modulo 2^33 from --pts-start.
func openedNearWrap(t *testing.T, h *Harness, ptsStart int) []int64 {
	t.Helper()
	const wrap = int64(1) << 33
	var frames []int64
	for _, record := range recordsOfType(timelineRecords(t, h), "interval.opened") {
		anchor, _ := record.Payload["anchor"].(map[string]any)
		pts, ok := anchor["pts"].(float64)
		if !ok {
			t.Fatalf("interval.opened carries no anchor PTS: %v", record.Payload)
		}
		ticks := int64(math.Round(pts*90000/float64(timing.VideoTimescale))) - int64(ptsStart)*90000
		ticks = ((ticks%wrap)+wrap+wrap/2)%wrap - wrap/2
		frame := int64(math.Round(float64(ticks) / (90000 * wrapFrameDuration.Seconds())))
		if frame >= wrapFrame-wrapGOP && frame <= wrapFrame+wrapGOP {
			frames = append(frames, frame)
		}
	}
	return frames
}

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
//
// The jitter arm is criterion 3 of #1255: the same wrap with tsfeed's --jitter 1
// on every PES. Jitter alone may open Intervals, wherever an IDR's offset
// persists (decision 11 of #1254), so that arm counts nothing. It claims that
// the wrap opens none: on the IDRs within one GOP of it, it opens exactly the
// Intervals the steady arm opens, which sends the same file with the same draws
// and starts its PTS where nothing wraps; it has exactly as many units refused
// as implausible, and its packager drops differ from the steady arm's by less
// than a position's units. The two arms' timestamps differ by one constant, so
// the wrap is the only thing between them.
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

	// What each jittered arm saw, compared once both are done. Before #1257 a
	// misread wrap shows under jitter in what it costs rather than in an
	// Interval, since no IDR after it opens one there: with the unwrap
	// disabled, 194 to 202 v1080 units refused as implausible over two runs;
	// misread by one frame, 103 more v1080 units dropped on the packager edge
	// than the steady arm's; stalled silently past the wrap, 92 fewer (#1385's
	// review). Since #1257 jitter loses no position on either arm. A wrap
	// misread by a frame is a one-frame late step, re-anchored within a GOP
	// (decision 32), mostly at the cost of a position: measured at unit level
	// over 40 draws, it opens an Interval the steady arm does not in 18 mid-GOP
	// (23 on the IDR), and loses a position in 34 (19), so one half or the other
	// catches it in 34 (28). A wrap costs no position, so the
	// packager drops may differ by less than one position's video units, a
	// segment's frames on this grid; measured, healthy arms differed by 0 to 2.
	var jittered struct {
		sync.Mutex
		runs map[string]jitteredRun
	}
	jittered.runs = map[string]jitteredRun{}
	t.Cleanup(func() {
		jitter, wrapped := jittered.runs["jitter"]
		steady, held := jittered.runs["steady"]
		if !wrapped || !held {
			return // the arm that did not finish has said why
		}
		if !slices.Equal(jitter.opened, steady.opened) {
			t.Errorf("with --jitter 1 the wrap opened Intervals on frames %v within one GOP of it (frame %d), "+
				"where the steady arm, the same draws on no wrap, opened them on %v", jitter.opened, wrapFrame, steady.opened)
		}
		if jitter.implausible != steady.implausible {
			t.Errorf("with --jitter 1 the wrap's feed had %.0f v1080 units refused as implausible, the steady arm %.0f",
				jitter.implausible, steady.implausible)
		}
		position := float64(timelineSegmentDuration / wrapFrameDuration)
		if math.Abs(jitter.packagerDrops-steady.packagerDrops) >= position {
			t.Errorf("with --jitter 1 the wrap's feed lost %.0f v1080 units on the packager edge and the steady arm %.0f: "+
				"a position's worth (%.0f units) or more, where a wrap must cost none", jitter.packagerDrops,
				steady.packagerDrops, position)
		}
		if !t.Failed() {
			t.Logf("with --jitter 1, against the steady arm: Intervals within one GOP of the wrap (frame %d) on %v and %v, "+
				"implausible %.0f and %.0f, packager drops %.0f and %.0f",
				wrapFrame, jitter.opened, steady.opened, jitter.implausible, steady.implausible,
				jitter.packagerDrops, steady.packagerDrops)
		}
	})

	for _, arm := range []struct {
		channel  string
		broken   bool
		jitter   bool
		ptsStart int
		want     int
	}{
		{"wrap", false, false, wrapPTSStart, 0},
		{"broken", true, false, wrapPTSStart, 1},
		{"jitter", false, true, wrapPTSStart, 0},
		{"steady", false, true, jitterSteadyPTSStart, 0},
	} {
		t.Run(arm.channel, func(t *testing.T) {
			t.Parallel()
			document := fmt.Sprintf(wrapDocument, arm.channel, timelineSegmentDuration, timelineWindow)
			h := newHarnessFromBody(t, "wrap-"+arm.channel, []byte(document), feedChoice{coldStart: true})
			args := []string{filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
				"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
				"--pts-start", strconv.Itoa(arm.ptsStart), "--plan", fmt.Sprintf("clean:%d", wrapSeconds)}
			if arm.jitter {
				args = append(args, "--jitter", "1")
				h.expectsReanchors(arm.channel, 0, "judged jump", anyAmount, jitterReanchors+": 9 on each "+
					"jittered arm in the survey of #1674, compared between the arms below")
			}
			if arm.broken {
				h.expectsReanchors(arm.channel, 1, "break at the wrap", requiredAtEvents, "the lane asserts it below, "+
					"and the survey of #1674 showed it")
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
					t.Fatalf("reading open_origin_reanchors_total for %s: %v", arm.channel, err)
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
			if arm.jitter {
				// On the clock and not on the window: before #1257, per-PES
				// jitter loses positions on its own, wrap or no wrap (both
				// jittered arms, in step), so a jittered playlist need never
				// list a full one. By readAt every IDR within a GOP of the wrap has been
				// judged, and a segment past it the Interval it opened, if any,
				// is on the timeline.
				time.Sleep(time.Until(readAt) + timelineSegmentDuration)
				seen := jitteredRun{opened: openedNearWrap(t, h, arm.ptsStart)}
				body, err := h.metrics()
				if err != nil {
					t.Fatalf("reading the metrics: %v\n%s", err, body)
				}
				values := ParseMetrics(body)
				seen.implausible = values[`open_origin_pts_implausible_total{channel="`+arm.channel+`",track="v1080"}`]
				seen.packagerDrops = values[`open_origin_dropped_units_total{channel="`+arm.channel+`",edge="packager",track="v1080"}`]
				jittered.Lock()
				jittered.runs[arm.channel] = seen
				jittered.Unlock()
				return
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
				t.Errorf("the %s feed moved open_origin_reanchors_total by %.0f, %.0f of it cause=%q, want %d of cause=%q",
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
