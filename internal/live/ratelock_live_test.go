//go:build live

package live

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The 29.97 fps lock over Enhanced RTMP (ING-5, TIME-3, FR-2) — one of the
// epic's two cross-task assertions, and the one that could not live in either
// task it belongs to.
//
// #157 landed the door, at 25 fps for a reason its own header states: at 1000
// ticks a second a 25 fps publisher steps exactly 40 ticks a frame and 1000/40
// locks 25/1, so every other lane over this door is measuring the door rather
// than the timescale. #160 landed the tolerant fit that reaches a feed whose
// timestamps cannot state their own rate. Neither could assert the pair, which
// is this test.
//
// **What the PRD said, and what the tree said instead.** The PRD's problem
// statement has such a stream "cannot lock a frame rate under today's rule",
// and that is not what the old rule did — it is worse. A real
// millisecond-quantised 29.97 fps sequence is `round(k·1001/30)`, whose steps
// run 33, 34, 33, 33, 34, 33, 34, 33, 33, 34: **two consecutive steps do
// agree**, on 33, at the second step of the run. `maxRateSteps` was eight and
// the rule was "two agreeing steps, whatever rate they name", so the channel
// locked `RateFromStep(1000, 33)` = 1000/33 ≈ 30.303 fps — on the second step,
// before any patience bound was reached — and went on air on a grid one frame
// duration out, silently and for the life of the anchor. A stream that could
// not lock at all would have been the better failure: it is visible.
//
// **What closes it.** The exact-step path now requires the rate the step names
// to *be* a broadcast rate (`isBroadcastRate`), so 1000/33 no longer satisfies
// it; the run then waits `maxRateSteps` — sixty, derived from the arithmetic
// that separates 30 fps from 30000/1001 at one part in a thousand — and is
// fitted to the nearest rate a broadcast feed carries. Sixty steps is about two
// seconds of this feed.
//
// **What this lane asserts, and what it deliberately does not.** It asserts the
// rate the stage *locked*, read off what the origin publishes: DASH's
// `frameRate` attribute, which is the exact ratio, and HLS's `FRAME-RATE`, which
// is the same number as a decimal. Not "it locked at all" — that is what the
// 1000/33 defect satisfied. The two published readings are the assertion because
// they are what a player is told; nothing here reaches into the stage.
//
// **The 2 s the reader buffers is not in the way, and it is worth saying why.**
// `Reader.Initialize` buffers two seconds before the first unit reaches the
// branch (#157), so the arrival stamps of the first burst are not paced and the
// anchor snaps about two seconds late. The rate is measured on **decode**
// timestamps — observeRate's own choice, and the reason it is stated there — so
// the burst cannot reach it: the DTS steps in the burst are the encoder's
// millisecond steps exactly as they will be for the rest of the run. What the
// buffering does cost is the wait below, which is why it is generous.

// The published rate this lane is about, in the two spellings the two protocols
// use — and it is the *exactness* that is the assertion. 30.303 and 29.970 are
// three parts in a thousand apart, which is a gap a lane comparing rounded
// decimals at two places would pass straight over.
const (
	ratelockRate   = "30000/1001"
	ratelockFFmpeg = "30000/1001"
	ratelockGOP    = 60 // frames: 2.002 s at 30000/1001, the template's d

	// The HLS attribute is a decimal, because the format has no syntax for a
	// ratio, so it is compared as a number within a tolerance rather than as a
	// string: how many digits the renderer prints is the library's business and
	// not this claim's. The tolerance is a thousandth of a frame, which is two
	// orders of magnitude tighter than the gap to the defect — 30.303 against
	// 29.970 — so it separates the two without asserting a spelling.
	ratelockHLSRate      = 30000.0 / 1001.0
	ratelockHLSTolerance = 0.001

	ratelockDefectAt = "1000/33 ≈ 30.303 fps, which is what the old eight-step rule locked"
)

var (
	// dashFrameRate lifts the frameRate attribute off the video
	// Representation. The attribute is on the Representation and not the
	// AdaptationSet in this renderer, so the pattern is deliberately not
	// anchored to either.
	dashFrameRate = regexp.MustCompile(`frameRate="([^"]+)"`)
)

// TestAMillisecondTimestampedPublishLocksTheBroadcastRateItIsNearest is the
// assertion.
//
// **The grid this lane runs on is its own, and that is the whole of #207.** #189
// made timing.NewGrid refuse a grid whose segment is not a whole number of
// frames, on the argument #179 measured: such a d admits no IDR cadence at all,
// so the programme could never have been packaged on it either. This lane
// publishes 30000/1001, and on hack/live/rtmp.cue.tmpl's 2 s grid that is
// exactly the refused pair — the rate still locked, the regrid that follows it
// was refused, and the channel opened no Configuration to publish a frameRate
// from. So the lane moved to hack/live/rtmp-ratelock.cue.tmpl, which is that
// document with `segmentDuration: "2.002s"`: 480480 ticks, exactly 60 frames at
// this rate. The shared one could not simply move — every other lane over this
// door publishes 25 fps, for which 2.002 s is 50.05 frames and the mirror-image
// misfit. Skipping the lane instead would have hidden a subject that is still
// live and still correct.
//
// **And the grid being whole is why nothing is declared quiet below.** On the
// 2 s grid this lane declared two WARN lines — #179's per-Configuration "this
// channel's grid can hold no filler" and the generator's per-track half of it.
// Both are statements about a grid with no frame positions to fill, so on a grid
// that has sixty of them neither is said, and the teardown sweep's own
// zero-declaration audit is what keeps that honest: an allowance that matches
// nothing is reported, so a reader can see the lines are gone rather than
// tolerated. This lane therefore declares nothing beyond the two every harness
// does, and a WARN line here is a finding.
func TestAMillisecondTimestampedPublishLocksTheBroadcastRateItIsNearest(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "rtmp-ratelock")
	h.expectsTruncationDiscards(anyAmount, "the publish's millisecond timestamps step unevenly until the rate locks, and a step read as "+
		"a hole cuts a position short: 2 to 3 units in the run that first counted it")

	// The node is the side that binds on this door, so the harness started it
	// with no feed and this is where the publisher joins — at 30000/1001 rather
	// than the 25 fps every other lane over this door publishes.
	//
	// Its GOP is d, as -g 50 is d at 25 fps on rtmp.cue.tmpl (TIME-9): 60 frames
	// at 30000/1001 is the template's 2.002 s. The shared feed's -g 50 is 1.668 s
	// at this rate, which does not divide 2.002 s, so the channel failed at its
	// GOP lock (#1674).
	h.WaitFor(15*time.Second, "the node's rtmp door to name the address it bound", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP)), log, nil
	})
	h.feed = startProcess(t, "ffmpeg rtmp-publish", "ffmpeg",
		withGOP(h.rtmpFeedArgs(h.videoEncoder(), h.rtmpURL(), ratelockFFmpeg), ratelockGOP)...)
	h.WaitFor(30*time.Second, "rtmp feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	waitForLive(t, h, "v1080", "a-main")

	// The reads wait for the GOP lock (#1674). The stage locks the cadence on the
	// third IDR, two agreeing IDR-to-IDR steps (observeGOP), and the sink fails
	// the channel there on one that does not divide d (GOPDividesSegment): a read
	// at LIVE comes before that, and the run of 2026-11-05 read its last manifest
	// 1.3 s before the refusal and passed. With the GOP equal to d the second
	// segment closes on the third IDR, so a third segment is the lock behind us.
	var produced float64
	var lifecycle string
	h.WaitFor(40*time.Second, "a third v1080 segment, past the GOP lock", func() (bool, string, error) {
		streams, body, err := readGOPStreams(h)
		if err != nil {
			return false, body, err
		}
		lifecycle = streams["ladder"].Lifecycle
		produced, _, _, err = h.metric(`open_origin_segments_produced_total{channel="ladder",track="v1080"}`)
		return produced >= 3 || lifecycle == "failed", fmt.Sprintf("v1080 produced %v, lifecycle %q", produced, lifecycle), err
	})
	if lifecycle != "running" {
		t.Fatalf("the channel's lifecycle is %q at its GOP lock (%v v1080 segments), want running: its GOP "+
			"does not divide d (TIME-9)", lifecycle, produced)
	}

	// LIVE means the grid exists, and the grid does not exist before the rate
	// is locked: below maxRateSteps observeRate returns without regridding, so
	// there is no provisional Configuration to read here by mistake. The wait
	// is on a *published* manifest rather than on the state, because what is
	// asserted is what a player is told.
	var mpd, master string
	h.WaitFor(40*time.Second, "a DASH manifest carrying a video frame rate", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
		if err != nil || status != 200 {
			return false, fmt.Sprintf("status=%d err=%v", status, err), nil
		}
		mpd = string(body)
		return dashFrameRate.MatchString(mpd), "no frameRate attribute yet", nil
	})

	rates := dashFrameRate.FindAllStringSubmatch(mpd, -1)
	if len(rates) == 0 {
		t.Fatalf("the manifest carries no frameRate attribute:\n%s", mpd)
	}
	for _, match := range rates {
		if match[1] != ratelockRate {
			t.Errorf("DASH frameRate = %q, want %q.\n"+
				"A 30000/1001 publisher over a millisecond timescale steps 33 and 34 ms, and the rate "+
				"has to be fitted over a window rather than read off two steps. %q is the reading to "+
				"suspect first: %s.\n%s",
				match[1], ratelockRate, "1000/33", ratelockDefectAt, mpd)
		}
	}

	// The same number in the other protocol's spelling, because they are
	// rendered from one api.Rational by two renderers and a defect in either is
	// a defect a player sees.
	h.WaitFor(20*time.Second, "an HLS multivariant playlist carrying FRAME-RATE", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
		if err != nil || status != 200 {
			return false, fmt.Sprintf("status=%d err=%v", status, err), nil
		}
		master = string(body)
		return hlsFrameRate.MatchString(master), "no FRAME-RATE attribute yet", nil
	})
	for _, match := range hlsFrameRate.FindAllStringSubmatch(master, -1) {
		declared, err := strconv.ParseFloat(strings.TrimSpace(match[1]), 64)
		if err != nil {
			t.Errorf("HLS FRAME-RATE = %q, which is not a number: %v\n%s", match[1], err, master)
			continue
		}
		if math.Abs(declared-ratelockHLSRate) > ratelockHLSTolerance {
			t.Errorf("HLS FRAME-RATE = %q, want %.3f (the same rate as a decimal; %q would be %s)\n%s",
				match[1], ratelockHLSRate, "30.303", ratelockDefectAt, master)
		}
	}

	// The lock is not the whole claim. A grid one frame duration out is exactly
	// the defect that goes unnoticed, so the channel also has to be *producing*
	// on the grid it locked: a rate the segmenter cannot meet shows up as
	// refusals and as a restart, and a rate that disagrees with the feed shows
	// up as concealment.
	for _, quiet := range []string{
		`open_origin_segments_refused_total{channel="ladder"}`,
		`open_origin_pts_implausible_total{channel="ladder",track="v1080"}`,
		`open_origin_channel_restarts_total{channel="ladder"}`,
	} {
		if value, _, _, _ := h.metric(quiet); value != 0 {
			t.Errorf("%s = %v after locking %s; the rate is published and the channel is not keeping it",
				quiet, value, ratelockRate)
		}
	}

	t.Logf("a 30000/1001 eRTMP publish locked %s in DASH and %.3f in HLS, over a 1000-tick timescale "+
		"whose steps are 33 and 34 ms", ratelockRate, ratelockHLSRate)

	if strings.Contains(processText(h.node), "contradicts the declared frame rate") {
		t.Errorf("the node logged a declared-rate contradiction, and this channel declares no rate:\n%s",
			processText(h.node))
	}
}
