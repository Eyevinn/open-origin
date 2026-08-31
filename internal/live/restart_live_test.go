//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// This file's one scenario stops and restarts the shared feed process — the
// same PTS-reset shape internal/channel and internal/timing's reanchor_test.go
// exercise with a hand-built stream — but through the real product over real
// sockets.

// ladderSegmentDuration must match hack/live/ladder.cue.tmpl's d. The outage
// SLI is useful to operators only if it changes before one more segment can be
// expected, so this duration is the test's deadline rather than loose margin.
const ladderSegmentDuration = 2 * time.Second

// TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity requires the
// re-anchor counter to move exactly once (not zero, not more than once), the
// HLS projection to carry exactly one EXT-X-DISCONTINUITY across the boundary,
// the DASH projection to remain addressable, and the post-restart positions to
// be fully available — closing the loop the hand-built unit tests cannot: that
// the classification those tests pin actually reaches a live playlist a client
// can fetch.
func TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	key := `fluxpackr_reanchors_total{channel="ladder"}`
	before, ok, raw, err := h.metric(key)
	if err != nil || !ok {
		t.Fatalf("reanchor baseline: present=%t err=%v\n%s", ok, err, raw)
	}
	missedDeadlineKey := `fluxpackr_segments_missed_deadline_total{channel="ladder",track="v1080"}`
	missedDeadlineBefore, missedDeadlinePresentBefore, raw, err := h.metric(missedDeadlineKey)
	if err != nil {
		t.Fatalf("v1080 missed-deadline baseline: %v\n%s", err, raw)
	}
	h.stopFeed()
	outageStarted := time.Now()
	var outageEvidence string
	h.WaitFor(ladderSegmentDuration, "missing or degraded outage evidence within one segment duration", func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		outageEvidence = text
		missing := strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="v1080"} 1`) ||
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="v720"} 1`) ||
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="v540"} 1`) ||
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="a-main"} 1`)
		degraded := strings.Contains(text, `fluxpackr_channel_state{channel="ladder",state="DEGRADED"} 1`)
		return missing || degraded, text, err
	})
	outageSLILatency := time.Since(outageStarted)
	var missingDeadlineEvidence string
	var missedDeadlineAfter float64
	// The deadline backstop allows the segment containing the last sample to end,
	// then adds one segment of default grace and one for the anchor snap residual.
	// The sink checks deadlines twice per segment, so allow one polling interval
	// while keeping the whole bound relative to the outage, not this second wait.
	//
	// The arithmetic measures from outageStarted, immediately after stopFeed --
	// not from the last unit the sink actually accepted. Units still sitting in
	// legrelay.py or a socket buffer when the feed dies can advance N by one after
	// that instant, moving the deadline a further segment out.
	//
	// Measured over 11 consecutive runs on an arm64 laptop: the counter moves
	// 4.68-5.84 s after outageStarted, against the 7 s bound, so the headroom is
	// 1.16-2.32 s. Those observations fall in two clusters about 1 s apart, which
	// is deadlineCheckInterval (segment/2) quantising the arrival rather than any
	// variance in the product. Read the margin as under one segment: the bound is
	// not loose, and a buffering slip of the one segment described above would
	// overrun it in every run observed. That is the reason to leave the constants
	// alone -- they match the product exactly, and widening them would hide the
	// slip rather than the flake. If this wait ever fails while the metric does
	// eventually arrive, measure legrelay.py's buffering first.
	deadlineObservationWindow := 3*ladderSegmentDuration + ladderSegmentDuration/2 - outageSLILatency
	h.WaitFor(deadlineObservationWindow, "a missing-segment deadline after the earlier SLI verdict", func() (bool, string, error) {
		value, present, body, err := h.metric(missedDeadlineKey)
		missedDeadlineAfter = value
		missingDeadlineEvidence = fmt.Sprintf("want>%.0f got=%.0f present=%t\n%s", missedDeadlineBefore, value, present, body)
		return present && value > missedDeadlineBefore, missingDeadlineEvidence, err
	})
	h.restartFeed()
	h.WaitFor(30*time.Second, "exactly one re-anchor after encoder restart", func() (bool, string, error) {
		value, present, body, err := h.metric(key)
		return present && value == before+1, fmt.Sprintf("want=%.0f got=%.0f present=%t\n%s", before+1, value, present, body), err
	})
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	h.WaitFor(20*time.Second, "HLS projection with exactly one discontinuity after re-anchor", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/v1080.m3u8")
		observation := fmt.Sprintf("status=%d discontinuities=%d\n%s", status, strings.Count(string(body), "#EXT-X-DISCONTINUITY\n"), body)
		return err == nil && status == 200 && strings.Count(string(body), "#EXT-X-DISCONTINUITY\n") == 1, observation, err
	})
	h.WaitFor(20*time.Second, "DASH projection remains addressable after re-anchor", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
		return err == nil && status == 200 && strings.Contains(string(body), "<Period"), fmt.Sprintf("status=%d\n%s", status, body), err
	})
	positions, body, err := mediaPositions(h, "v1080")
	if err != nil {
		t.Fatalf("playlist: %v\n%s", err, body)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, "post-restart v1080", positions, report, err)
	h.persistReport("encoder-restart", map[string]any{
		"outageEvidence":           outageEvidence,
		"outageSLILatency":         outageSLILatency,
		"missingDeadlineEvidence":  missingDeadlineEvidence,
		"missedDeadlineBefore":     missedDeadlineBefore,
		"missedDeadlineWasPresent": missedDeadlinePresentBefore,
		"missedDeadlineAfter":      missedDeadlineAfter,
		"segmentDuration":          ladderSegmentDuration,
		"reanchorBefore":           before,
		"reanchorAfter":            before + 1,
		"availability":             report,
	})
	h.Close()
}
