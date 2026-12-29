//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Enhanced RTMP end to end (ING-5, MEDIA-2): three publishes to the node's own
// RTMP door, two that this packager carries and one it refuses by name.
//
// What these lanes measure that no unit test can is the whole path an encoder
// takes: a real ffmpeg publish over a real socket, through gortmplib's
// handshake, past both codec gates, into api.MediaUnits at 1000 ticks a second,
// onto the grid, and out as playlists a player fetches. The unit tests drive
// gortmplib's own client, which is the one in-process RTMP publisher this
// repository has and is therefore also the one publisher whose quirks it cannot
// discover — ffmpeg sends no fourCcList at all, for one, which is why the track
// gate exists and why the refusal lane below is the one that proves it.
//
// **All three run at 25 fps, and that is the transport's arithmetic rather than
// a preference.** At 1000 ticks a second a 25 fps publisher steps exactly 40
// ticks a frame and 1000/40 locks 25/1 on the exact path. A 30000/1001
// publisher's steps alternate 33 and 34 ms, and this comment said the wrong
// thing about them until dev-164 measured it: two consecutive steps *do* agree —
// the real quantised sequence `round(k·1001/30)` steps 33, 34, 33, 33, 34 — so
// the old rule was not unsatisfiable, it was satisfied by the wrong rate and
// locked 1000/33 ≈ 30.303 fps at the second step. The fit that reaches the right
// one is dev-160's, and the assertion over this door is
// ratelock_live_test.go's. A lane that published 29.97 here would be measuring
// the fit rather than the door, which is why the assertion is its own lane.

// TestAnEnhancedRTMPPublishServesAChannelOnBothDeclaredTracks is the AVC+AAC
// publish, end to end.
func TestAnEnhancedRTMPPublishServesAChannelOnBothDeclaredTracks(t *testing.T) {
	t.Parallel()
	assertRTMPPublishServesTheChannel(t, newHarness(t, "rtmp"))
}

// TestAnEnhancedRTMPHEVCPublishServesAChannelOnBothDeclaredTracks is the same
// door with HEVC in the payload, which on this transport means the Enhanced
// RTMP FourCC path rather than the legacy FLV one — a different set of library
// messages (VideoExSequenceStart, VideoExCodedFrames) reaching the same
// producer, and the reason it is a lane of its own rather than a subtest.
func TestAnEnhancedRTMPHEVCPublishServesAChannelOnBothDeclaredTracks(t *testing.T) {
	t.Parallel()
	assertRTMPPublishServesTheChannel(t, newHarnessWith(t, "rtmp", feedChoice{videoEncoder: encoderX265}))
}

// assertRTMPPublishServesTheChannel is the shared body of the two carrying
// lanes: the channel goes live on both declared tracks, a real media position is
// fetchable, production continues with no refusal and no restart, and the stream
// key appears in no line of the node's log.
func assertRTMPPublishServesTheChannel(t *testing.T, h *Harness) {
	t.Helper()

	// The node is the side that binds, so the harness started it with no feed
	// at all and this is where the publisher joins. startRTMPFeed waits for the
	// node's own line naming the address its door took, which is proof the
	// socket exists rather than the two seconds a person would allow.
	h.startRTMPFeed()
	waitForLive(t, h, "v1080", "a-main")

	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
	restartsBefore, _, _, _ := h.metric(restartKey)
	producedBefore, _, _, _ := h.metric(producedKey)

	h.WaitFor(25*time.Second, "continued production over eRTMP with no refusal and no restart",
		func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			// A refusal on this door would mean the routing pair did not match
			// or a gate fired, which is a different lane's failure arriving
			// here as a silence: the channel would simply never go live.
			if strings.Contains(string(body), "open_origin_ingest_refusals_total") {
				return false, "the door refused something:\n" + string(body), nil
			}
			ready := values[producedKey] > producedBefore && values[restartKey] == restartsBefore
			return ready, fmt.Sprintf("produced=%.0f->%.0f restarts=%.0f->%.0f",
				producedBefore, values[producedKey], restartsBefore, values[restartKey]), err
		})

	var positions []Position
	h.WaitFor(20*time.Second, "an eRTMP-backed video position", func() (bool, string, error) {
		var body string
		var err error
		positions, body, err = mediaPositions(h, "v1080")
		return err == nil && len(positions) > 0, body, err
	})
	position := positions[len(positions)-1]
	report, err := ProbeAvailability(t.Context(), h.public, []Position{position})
	requireCompleteAvailability(t, "eRTMP v1080", []Position{position}, report, err)
	if report.Positions[0].Status != 200 {
		t.Fatalf("an eRTMP-backed position %d returned HTTP %d, want 200: %#v",
			position.Number, report.Positions[0].Status, report)
	}

	// **OPS-5, measured against the value the door was configured with.** The
	// harness wrote a stream key into the file the rendered document points at
	// and ffmpeg presented the same one as the last element of its publish URL,
	// so a channel that is live at all means the comparison succeeded — and the
	// key must appear in no line of the node's log.
	if log := processText(h.node); strings.Contains(log, rtmpLaneStreamKey) {
		t.Fatalf("the node's log carries the configured stream key (OPS-5):\n%s", log)
	}

	// **The frame-rate lock is deliberately not asserted here**, and the
	// absence is the honest version of the alternative. This build exports no
	// frame-rate series, so the only door-level reading available would be a
	// log line, and a lane that grepped for one would be asserting a log
	// format rather than a grid. What the lock actually rests on is arithmetic
	// and it is asserted where the arithmetic is: RateFromStep(1000, 40) is
	// exactly 25/1, in internal/ingest's own timescale test. The door-level
	// assertion — including the 29.97 fps case this lane cannot reach — is
	// dev-164's, over dev-160's tolerant fit.
	//
	// What this lane does prove about the timescale is stronger than a number:
	// a producer that rescaled milliseconds on the way in, or a stage that took
	// 90 kHz as the source timescale, would place every unit 90 times too far
	// apart on the grid and no position would ever be complete. The
	// availability probe above is what would fail.
}

// TestAPublishOfACodecThisBuildCannotCarryIsRefusedByName is the third publish,
// and it is the one that proves the track gate rather than the connect gate.
//
// ffmpeg sends no fourCcList at all — measured for AVC, HEVC and AV1 alike
// against a real ServerConn — so the connect gate is inert for it and the codec
// is not known until the sequence headers arrive. The refusal is therefore on
// air, which is exactly the cost the two-gate design accepts and states: the log
// line says which gate caught it, because the operator's next question is
// whether their encoder declares its codecs.
//
// Both halves are asserted, because either alone is weak. A counter that moved
// without the codec in the log is a refusal an operator cannot act on; a log
// line without the counter is a refusal no dashboard can see.
func TestAPublishOfACodecThisBuildCannotCarryIsRefusedByName(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "rtmp")

	// The two warnings this lane exists to produce, declared so the teardown
	// sweep reads them as the subject rather than as noise. Declaring them is
	// not a formality: the sweep is what keeps a lane from passing while the
	// node complains about something nobody looked at, so a lane whose whole
	// point is a refusal has to say which refusal it expects.
	h.expectsWarning("this publish sends a codec this build cannot carry and is refused",
		"the lane publishes libsvtav1 on purpose; this line, with the codec and the gate in it, is "+
			"half of what the lane asserts")
	h.expectsWarning("the input went away; rebinding",
		"a refused publish leaves the branch with no session, which is the ordinary SourceLost and "+
			"rebind path — the input is waiting for a publisher this build can carry")

	// The node binds first here too, and its own line is the readiness signal.
	h.WaitFor(15*time.Second, "the node's rtmp door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP)), log, nil
		})

	// libsvtav1 and not h.videoEncoder(): the codec *is* the subject, so the
	// harness's own choice must not get in the way of it. -an, because one
	// refused track is the whole assertion and an audio track would only add a
	// second thing that could go wrong.
	before, _, _, _ := h.metric(`open_origin_ingest_refusals_total{reason="unsupported-codec",transport="ertmp"}`)
	h.feed = startProcess(h.t, "ffmpeg rtmp-publish-av1", "ffmpeg",
		append([]string{"-hide_banner", "-loglevel", "error", "-re",
			"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
			"-c:v", "libsvtav1", "-preset", "12", "-g", "50", "-pix_fmt", "yuv420p", "-an",
			"-f", "flv"}, h.rtmpURL(), "-progress", "pipe:1", "-nostats")...)

	// The codec named in the node's log, with the gate that caught it.
	h.WaitFor(40*time.Second, "the node to refuse the publish and name the codec",
		func() (bool, string, error) {
			log := processText(h.node)
			named := strings.Contains(log, "av01")
			gated := strings.Contains(log, "gate=track")
			carried := strings.Contains(log, "cannot carry")
			return named && gated && carried, log, nil
		})

	// And the counter, advanced by one under the closed transport and reason
	// labels the contribution doors' one refusal series uses (MON-12).
	h.WaitFor(20*time.Second, "the refusal counter to advance by one", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		got := values[`open_origin_ingest_refusals_total{reason="unsupported-codec",transport="ertmp"}`]
		return got >= before+1, fmt.Sprintf("refusals=%.0f->%.0f\n%s", before, got, body), err
	})

	// The channel never went live, which is the point: a codec this packager
	// cannot carry must not reach a manifest with numbers nobody parsed.
	if err := waitForLiveNonFatal(h, 5*time.Second, "v1080"); err == nil {
		t.Fatal("the channel went live on a publish this build refused")
	}
}
