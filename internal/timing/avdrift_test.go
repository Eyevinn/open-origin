package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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
// trigger (#984 gap 8): open_origin_av_drift_seconds is the distance between the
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

// TestAnInheritedTimelineReportsNoAVDriftAndKeepsItsSkews is #1672: on an
// inherited timeline (hls-pull PDT, CMAF-Ingest tfdt) a unit's arrival is the
// instant its whole object came in (a fetch or a POST), so the two reference
// skews differ by the phase between the two objects plus how far apart the two
// tracks' latest units sit within them. Neither is lip-sync, so the stage
// reports no A/V drift there, while the skews themselves stay stage state
// (reanchorTrack reads the reference video's). The arrival-time path is the
// test above, unchanged.
func TestAnInheritedTimelineReportsNoAVDriftAndKeepsItsSkews(t *testing.T) {
	const (
		d = 2 * MPEG2TSTimescale
		// The audio object of each position comes in this long after the video
		// one (the #1324 trial's pull channel read a 0.39 s median). It is not
		// what the row needs: within one object the latest video unit already
		// sits up to d from each audio unit, so a zero phase reports too.
		fetchPhase = 390 * time.Millisecond
	)
	units := inheritedFeed(3)
	for i := range units {
		// One fetch instant for every unit of a position's object, the way
		// hlspull.go stamps decodeItem's arrival: the end of the position.
		position := units[i].PTS / d
		units[i].ArrivalTS = stageEpoch.Add(time.Duration(position+1) * 2 * time.Second)
		if units[i].TrackID == "a-main" {
			units[i].ArrivalTS = units[i].ArrivalTS.Add(fetchPhase)
		}
	}
	report := &driftSeries{recordingReporter: &recordingReporter{}}
	options := inheritedOptions()
	options.Report = report

	s := feedStage(t, options, units)
	if len(report.readings) != 0 {
		t.Errorf("an inherited-timeline stage reported A/V drift %d times (%v); its arrivals are "+
			"object arrivals, so the reading is object phase and not lip-sync, and must not be reported",
			len(report.readings), report.readings)
	}
	if !s.haveReferenceVideo || !s.haveReferenceAudio {
		t.Errorf("the reference skews were not kept (video %v, audio %v): only the report is "+
			"gated, the skews are state reanchorTrack reads", s.haveReferenceVideo, s.haveReferenceAudio)
	}
	if len(report.clockSkew) != 2 {
		t.Errorf("IngestClockSkew was reported for %d tracks, want both: only A/V drift is gated",
			len(report.clockSkew))
	}
}
