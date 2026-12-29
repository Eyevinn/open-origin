package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the monitor's half of the PTS-residual signal (dev-1259). Its basename is
// shared with internal/timing/residual_test.go, which proves the stage's
// arithmetic; this file proves only that the monitor exports the resulting
// series, from zero.

// TestTheInputsShapeIsExportedFromZero is dev-1259's export: the residual
// histogram, noise gauge and shadow counter exist at zero for a video track
// from the stage's first report (FrameNoise at 0), and the identity counter for
// every declared track and both identities from Open, before anything moves
// (MON-11's first-increment trap). A residual of exactly 0 is late; one early
// by exactly 1 ms lands in le="0.001" (le is inclusive).
func TestTheInputsShapeIsExportedFromZero(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Open("ch-a", []api.TrackID{"v720", "a-main"}, nil, false)
	reporter.FrameNoise("v720", 0)

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_pts_residual_seconds_count{channel="ch-a",side="early",track="v720"} 0`,
		`open_origin_ingest_pts_residual_seconds_count{channel="ch-a",side="late",track="v720"} 0`,
		`open_origin_ingest_frame_noise_seconds{channel="ch-a",track="v720"} 0`,
		`open_origin_ingest_jumps_within_noise_total{channel="ch-a",track="v720"} 0`,
		`open_origin_output_identity_violations_total{channel="ch-a",identity="tfdt-chain",track="v720"} 0`,
		`open_origin_output_identity_violations_total{channel="ch-a",identity="extinf-sum",track="a-main"} 0`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
	if strings.Contains(exported, `open_origin_ingest_pts_residual_seconds_count{channel="ch-a",side="early",track="a-main"}`) {
		t.Error("an audio track exports a residual; no source defines its lattice")
	}

	reporter.PTSResidual("v720", 0)
	reporter.PTSResidual("v720", 0)
	reporter.PTSResidual("v720", -time.Millisecond)
	reporter.PTSResidual("v720", 30*time.Millisecond)
	reporter.FrameNoise("v720", 816*time.Microsecond)
	reporter.JumpWithinNoise("v720")
	reporter.OutputIdentityViolated("a-main", "extinf-sum")

	exported = scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_pts_residual_seconds_bucket{channel="ch-a",side="late",track="v720",le="0.0005"} 2`,
		`open_origin_ingest_pts_residual_seconds_bucket{channel="ch-a",side="late",track="v720",le="0.02"} 2`,
		`open_origin_ingest_pts_residual_seconds_bucket{channel="ch-a",side="late",track="v720",le="0.04"} 3`,
		`open_origin_ingest_pts_residual_seconds_count{channel="ch-a",side="late",track="v720"} 3`,
		`open_origin_ingest_pts_residual_seconds_bucket{channel="ch-a",side="early",track="v720",le="0.0005"} 0`,
		`open_origin_ingest_pts_residual_seconds_bucket{channel="ch-a",side="early",track="v720",le="0.001"} 1`,
		`open_origin_ingest_frame_noise_seconds{channel="ch-a",track="v720"} 0.000816`,
		`open_origin_ingest_jumps_within_noise_total{channel="ch-a",track="v720"} 1`,
		`open_origin_output_identity_violations_total{channel="ch-a",identity="extinf-sum",track="a-main"} 1`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
}
