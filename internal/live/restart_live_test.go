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
// can fetch. Since GEN-4 the outage it restarts across is one the channel filled,
// so all four are claims about a live→filler→live transit.
func TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	key := `fluxpackr_reanchors_total{channel="ladder"}`
	before, ok, raw, err := h.metric(key)
	if err != nil || !ok {
		t.Fatalf("reanchor baseline: present=%t err=%v\n%s", ok, err, raw)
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
	// The step that stood here waited for fluxpackr_segments_missed_deadline_total
	// to move on v1080, inside a bound derived from the packager's deadline
	// backstop and measured over eleven consecutive runs. That verdict no longer
	// arrives, and not because the bound was wrong: GEN-4's fill runs before
	// CheckDeadlines on the same tick, so on a channel whose tracks the generator
	// can stand in for -- which is this ladder, at the schema's own filler
	// defaults -- every lost position is written before the backstop can give up
	// on it. The counter is now the set the fill cannot cover (MON-11, #22), and
	// this scenario is not in it.
	//
	// The eleven runs bounded the *backstop's* arrival and nothing else. The
	// fill's loss timeout is a separate number that merely coincides with the
	// backstop's grace at 2*d, so those measurements do not transfer to it and
	// are deleted rather than repointed: a filled-position assertion inside that
	// bound would read as the old claim while measuring a different one.
	//
	// What this scenario needs in their place is not a latency. It is that the
	// restart below crosses a *covered* outage -- the ladder publishes slate over
	// the gap it used to leave as a hole -- because that is what makes the one
	// discontinuity, the addressable MPD and the complete post-restart
	// availability asserted further down claims about a live->filler->live
	// transit. How fast the switchover itself is belongs to filler_live_test.go
	// and is measured there; the bound waitForFillerState carries is slack.
	fillerAt, fillerOpened := waitForFillerState(t, h)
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
		"outageEvidence":   outageEvidence,
		"outageSLILatency": outageSLILatency,
		"fillerSLILatency": fillerAt.Sub(outageStarted),
		"fillerOpenedAt":   fillerOpened.At,
		"segmentDuration":  ladderSegmentDuration,
		"reanchorBefore":   before,
		"reanchorAfter":    before + 1,
		"availability":     report,
	})
	h.Close()
}
