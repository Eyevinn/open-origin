//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity(t *testing.T) {
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	key := `fluxpackr_reanchors_total{channel="ladder"}`
	before, ok, raw, err := h.metric(key)
	if err != nil || !ok {
		t.Fatalf("reanchor baseline: present=%t err=%v\n%s", ok, err, raw)
	}
	h.stopFeed()
	var outageEvidence string
	h.WaitFor(15*time.Second, "missing or degraded outage evidence before encoder restart", func() (bool, string, error) {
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
	h.persistReport("encoder-restart", map[string]any{"outageEvidence": outageEvidence, "reanchorBefore": before, "reanchorAfter": before + 1, "availability": report})
	h.Close()
}
