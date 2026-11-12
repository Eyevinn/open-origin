package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// driftSeries is recordingReporter with every A/V drift reading kept in order,
// not only the last: "the gauge follows the drift" is a claim about a series.
type driftSeries struct {
	*recordingReporter
	readings []time.Duration
}

func (r *driftSeries) AVDrift(drift time.Duration) {
	r.recordingReporter.AVDrift(drift)
	r.readings = append(r.readings, drift)
}

// TestTheAVDriftGaugeFollowsAnAudioClockThatDriftsAfterTheAnchor is A17's
// trigger (#984 gap 8): fluxpackr_av_drift_seconds is the distance between the
// reference video's and the reference audio's latest timestamp-to-arrival skew,
// so an audio clock that runs away from its arrivals after the anchor is in
// force must move it, reading by reading.
//
// stage_test.go's two drift tests hold the offset still, so a stage that kept
// the audio skew it saw on the track's first placement under an anchor passed
// both (probe C2 survived). Here the audio PTS gains 10 ms on its arrival with
// every frame while video stays on its own clock, so each audio placement must
// read 10 ms further apart than the one before.
func TestTheAVDriftGaugeFollowsAnAudioClockThatDriftsAfterTheAnchor(t *testing.T) {
	t.Parallel()
	const (
		firstAudio = 3
		lastAudio  = 15
		perFrame   = 900 // 10 ms on the 90 kHz source clock; arrival stays nominal.
	)
	units := []api.MediaUnit{
		videoUnit(0, true),
		videoUnit(1, false),
		videoUnit(2, false),
		videoUnit(3, false),
	}
	for frame := firstAudio; frame <= lastAudio; frame++ {
		audio := audioUnit(frame)
		audio.PTS += int64(frame-firstAudio) * perFrame
		audio.DTS = audio.PTS
		units = append(units, audio)
	}
	report := &driftSeries{recordingReporter: &recordingReporter{}}
	options := twoTracks()
	options.Report = report

	if placed := runStage(t, units, options); len(placed) != len(units) {
		t.Fatalf("the stage placed %d of %d units; a 10 ms-per-frame audio drift is far inside "+
			"the plausibility clamp and must not be refused", len(placed), len(units))
	}

	frames := lastAudio - firstAudio + 1
	if len(report.readings) != frames {
		t.Fatalf("the stage reported A/V drift %d times for %d audio placements after the anchor: %v",
			len(report.readings), frames, report.readings)
	}
	// An audio frame arrives every 21.3 ms, so its arrival lands between two
	// ticks of the track's 48 kHz timescale and the skew is read to the tick
	// it rounds to: one tick of the track is the tolerance, and it is derived
	// from the track rather than chosen.
	tick := time.Second / time.Duration(AudioTimescale)
	for i, got := range report.readings {
		want := time.Duration(i) * 10 * time.Millisecond
		if got < want-tick || got > want+tick {
			t.Errorf("A/V drift at audio frame %d = %s, want %s within one audio tick: the gauge "+
				"must follow the audio clock's distance from video at every placement, not the "+
				"one it had when the anchor was taken (readings %v)",
				firstAudio+i, got, want, report.readings)
		}
	}
}
