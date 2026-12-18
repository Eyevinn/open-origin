//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// This live concern is the RTP counterpart to the UDP ladder smoke test. The
// tsfeed sender wraps real MPEG-TS payloads in RTP PT=33, swaps adjacent packet
// pairs inside the ingest reorder window, and leaves deterministic sequence
// holes. A pass requires the feeder's own impairment evidence, ingest loss
// accounting, continued segment production, and an actually fetchable media
// position with no channel restart.

func TestRTPFeedReordersAndAccountsForLoss(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "rtp")
	h.expectsTruncationDiscards(anyAmount, "the feed drops a packet every 503 on purpose, and a lost packet is a hole inside a "+
		"position: 12 units in the run that first counted it")
	waitForLive(t, h, "v1080", "a-main")
	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
	droppedKey := `open_origin_dropped_units_total{channel="ladder",edge="ingest-demux",track=""}`
	reorderedKey := `open_origin_ingest_reordered_packets_total{channel="ladder",input="rtp"}`
	jitterKey := `open_origin_ingest_jitter_seconds{channel="ladder",input="rtp"}`
	restartsBefore, _, _, _ := h.metric(restartKey)
	producedBefore, _, _, _ := h.metric(producedKey)

	h.WaitFor(20*time.Second, "RTP loss/reorder evidence with continued production", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		feedLog := processText(h.feed)
		jitter, hasJitter := values[jitterKey]
		// Reordering itself perturbs RTP timestamp order relative to arrival, so a
		// working RFC 3550 estimator must move above zero. The upper bound rejects
		// a units mistake while remaining far above this lane's packet cadence.
		ready := values[droppedKey] > 0 && values[reorderedKey] > 0 && hasJitter &&
			jitter > 0 && jitter < time.Second.Seconds() &&
			values[producedKey] > producedBefore &&
			values[restartKey] == restartsBefore &&
			strings.Contains(feedLog, "RTP reordered a packet pair") &&
			strings.Contains(feedLog, "RTP omitted a packet and advanced its sequence")
		return ready, fmt.Sprintf("produced=%.0f->%.0f dropped=%.0f reordered=%.0f jitter=%g present=%t restarts=%.0f->%.0f\nfeed:\n%s\nmetrics:\n%s",
			producedBefore, values[producedKey], values[droppedKey], values[reorderedKey], jitter, hasJitter,
			restartsBefore, values[restartKey], feedLog, body), err
	})

	var positions []Position
	h.WaitFor(15*time.Second, "an RTP-backed video position", func() (bool, string, error) {
		var body string
		var err error
		positions, body, err = mediaPositions(h, "v1080")
		return err == nil && len(positions) > 0, body, err
	})
	position := positions[len(positions)-1]
	report, err := ProbeAvailability(t.Context(), h.public, []Position{position})
	requireCompleteAvailability(t, "RTP v1080", []Position{position}, report, err)
	if report.Positions[0].Status != 200 {
		t.Fatalf("RTP-backed position %d returned HTTP %d, want 200: %#v", position.Number, report.Positions[0].Status, report)
	}
	restartsAfter, present, metrics, err := h.metric(restartKey)
	if err != nil || !present || restartsAfter != restartsBefore {
		t.Fatalf("RTP channel restart counter after availability probe = %.0f, present=%t, want unchanged from %.0f: %v\n%s",
			restartsAfter, present, restartsBefore, err, metrics)
	}
	h.Close()
}
