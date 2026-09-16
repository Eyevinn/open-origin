package timing

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Drift is a slope (TIME-5). Every test here holds the stage to that reading
// rather than to the instantaneous distance fluxpackr_ingest_clock_skew_seconds
// already carries, and each names the prior defect it pins where there is one.

// TestTheClockSkewReadingIsARateAndNotADistance: a source clock running fast by
// a known amount is reported in parts per million, signed, positive for the fast
// direction — not as the distance the existing gauge holds.
//
// It pins the two invariants observeRate's own list names, because a window fit
// is more sensitive to both and not less (history: 45a6efd, 84c04b0, ae361c9):
// the step is measured on *decode* timestamps, and it is measured per track off
// that track's own last placed unit rather than across a ladder's interleaving.
// The fixture's PTS runs four frames ahead of its DTS for the first of those, so
// a PTS-measured window would read this feed's rate off a presentation clock
// that steps in multiples and negatives of a frame.
func TestTheClockSkewReadingIsARateAndNotADistance(t *testing.T) {
	for _, requested := range []float64{50, -50} {
		units := skewedVideoUnits(driftWarmUp+2, requested)
		report := &recordingReporter{}
		options := videoOnly()
		options.Report = report

		runStage(t, units, options)

		got, measured := report.skewPPM["v720"]
		if !measured {
			t.Fatalf("no clock-skew rate was reported for a %+.0f ppm feed", requested)
		}
		// Within 3 ppm rather than 1: the filter the slope is differenced
		// through is opened one time constant in, where it holds most but not
		// all of its steady-state lag, so the first window reads a couple of
		// per cent low. Waiting three time constants would close that and would
		// leave the correction dormant for two minutes of feed; a few per cent
		// of a reading whose floor is ±4 ppm and whose job is a trend is not
		// worth that.
		if math.Abs(got-requested) > 3 {
			t.Errorf("clock skew = %+.2f ppm, want %+.0f ppm within 3", got, requested)
		}
	}
}

// TestTheSkewWindowIsBoundedAndPerTrack is ING-12 on the one piece of state
// this task adds: the estimator holds a fixed count of steps per track, so it
// allocates once per track and never grows however long the feed runs.
//
// It reaches into the stage rather than going through Stage, because what has
// to be asserted is the bound itself and not an observable consequence of it: a
// window that grew without limit would produce the same readings for hours
// before it produced a problem, which is exactly the failure mode ING-12 is
// about.
func TestTheSkewWindowIsBoundedAndPerTrack(t *testing.T) {
	s, err := newStage(videoOnly())
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	// A grid and an anchor, because the estimator reads a drift and not only a
	// step: what it is being held to here is the window's bound.
	grid, tracks, err := s.regrid(api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("regrid: %v", err)
	}
	s.grid, s.tracks = grid, tracks
	s.anchor = Anchor{PTS: 0, Timescale: MPEG2TSTimescale, At: stageEpoch}
	trackGrid := tracks["v720"]

	// Three windows' worth, on two tracks, with the placed baseline advanced by
	// hand so every unit is a step rather than a window restart.
	s.lastPlaced = map[api.TrackID]int64{}
	for _, unit := range skewedVideoUnits(3*maxSkewSteps, 50) {
		for _, track := range []api.TrackID{"v720", "second"} {
			unit.TrackID = track
			s.observeSkew(unit, trackGrid)
			s.lastPlaced[track] = unit.DTS
			if got := s.skews[track].steps; got > maxSkewSteps {
				t.Fatalf("%s's window holds %d steps, want at most %d", track, got, maxSkewSteps)
			}
		}
	}
	if got := len(s.skews); got != 2 {
		t.Errorf("the estimator holds %d entries for two tracks", got)
	}
}

// driftWarmUp is DriftCorrectionWarmUp, under the name this file's fixtures use
// it by: how many of a track's units pass before a correction can be taken.
//
// Every fixture below is that long plus however much drift it means to owe, and
// every expected count is computed over the part *past* it — because the drift
// accumulated before the first slope arrives is deliberately never paid for
// (see DriftCorrectionWarmUp). Stated once, because a fixture one unit short of
// it owes nothing and asserts nothing, which is how three of these tests first
// passed for the wrong reason.
const driftWarmUp = DriftCorrectionWarmUp

// skewedVideoUnits is one video track whose source clock runs fast (positive
// ppm) or slow (negative) against the node's clock: the DTS steps are exactly
// one frame duration, and the arrival stamps are the wall-clock instants a
// feeder pacing at that skew would deliver them at.
//
// This is the shape hack/tsfeed.py --ppm produces and the only shape that
// reproduces a clock skew at all: drift is measured against arrival
// (stage.go's drift), so a fast source clock is the same timestamps delivered
// sooner in wall time and never a rewritten PTS (TIME-8).
//
// PTS runs reorderDelay frames ahead of DTS so that nothing here can be
// measured on a presentation clock by accident.
func skewedVideoUnits(frames int, ppm float64) []api.MediaUnit {
	const (
		reorderDelay = 4
		gop          = 50
	)
	wallPerFrame := float64(videoStep) * float64(time.Second) /
		float64(MPEG2TSTimescale) / (1 + ppm/1e6)

	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		dts := int64(frame) * videoStep
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          dts + reorderDelay*videoStep,
			DTS:          dts,
			ArrivalTS:    stageEpoch.Add(time.Duration(float64(frame) * wallPerFrame)),
			RandomAccess: frame%gop == 0,
		})
	}
	return units
}

// TestAFastSourceClockDropsAFrameAndASlowOnePadsOne is TIME-5's correction:
// accumulated drift past one frame is paid for in content, per track, and the
// direction is the sign of the slope — drop when the source clock is fast, pad
// when it is slow.
//
// The expected count is derived from the feed's own ppm and rate rather than
// written down: one frame of drift accumulates every 1e6/ppm frames, so a run
// of n steps at p ppm owes floor(n·p/1e6) corrections. That is the same
// arithmetic the ±50 ppm lanes compute against their *realised* ppm, and it is
// why the stage cannot satisfy this by counting something else.
//
// It also pins the negative half: no unit is refused as implausible, because a
// drifting clock is not a corrupt timestamp and the clamp must not read it as
// one.
func TestAFastSourceClockDropsAFrameAndASlowOnePadsOne(t *testing.T) {
	// Half of maxCorrectablePPM, comfortably inside the band rather than on it:
	// one frame of drift every two thousand frames, so a run of 8400 steps owes
	// four corrections. A lane runs this at 50 ppm over an hour; a unit test
	// cannot afford the hour and the mechanism is the same one.
	//
	// Not the bound itself, and that is worth the sentence: a feed *at*
	// maxCorrectablePPM reads either side of it as the window restarts, so half
	// its crossings fall outside the band. Which is the bound behaving — it is
	// a limit and not a target.
	const ppm = maxCorrectablePPM / 2

	// Not a multiple of the fixture's fifty-frame GOP: a drop is never taken on
	// a random-access point (see observeDrift), so a run whose last crossing
	// landed exactly on an IDR and then ended would have taken one fewer. At
	// the tens of ppm a real clock drifts by, a crossing is minutes from the
	// next IDR and the one-frame deferral is invisible.
	const steps = driftWarmUp + 8400

	for _, tc := range []struct {
		ppm       float64
		direction DriftDirection
	}{
		{+ppm, DriftDropped},
		{-ppm, DriftPadded},
	} {
		report := &recordingReporter{}
		options := videoOnly()
		// The correction is applied only on a stage that paces to arrival: a
		// capture replayed at socket speed is meant to be ahead of the clock,
		// so a slope measured against its arrivals is the replay's speed and
		// not a clock skew. This is also what keeps the committed capture's
		// goldens byte-identical (m3-contribution AD-7).
		options.PaceToArrival = true
		options.Report = report

		runStage(t, skewedVideoUnits(steps+1, tc.ppm), options)

		// ±1, which is the criterion's own tolerance and has a reason: the
		// correction reads its drift through a low-pass filter whose lag is one
		// time constant (driftSmoothing units), so the count trails the true
		// drift by driftSmoothing·ppm frames — half a frame here, and two
		// thousandths of one at the 50 ppm a lane runs.
		want := int(float64(steps-driftWarmUp) * math.Abs(tc.ppm) / 1e6)
		if got := report.corrections["v720"][tc.direction]; got < want-1 || got > want+1 {
			t.Errorf("a %+.0f ppm feed took %d %s corrections over %d steps, want %d ± 1",
				tc.ppm, got, tc.direction, steps, want)
		}
		other := DriftPadded
		if tc.direction == DriftPadded {
			other = DriftDropped
		}
		if got := report.corrections["v720"][other]; got != 0 {
			t.Errorf("a %+.0f ppm feed also took %d %s corrections", tc.ppm, got, other)
		}
		if len(report.implausible) != 0 {
			t.Errorf("a %+.0f ppm feed had %d units refused as implausible;"+
				" a drifting clock is not a corrupt timestamp", tc.ppm, len(report.implausible))
		}
	}
}

// TestAnUnpacedStageCorrectsNothing is the byte-identity criterion as a test:
// the estimator reads on every stage, and the correction that changes content
// applies only where the feed arrives at its own rate. Every golden in this
// tree is produced by an unpaced stage.
func TestAnUnpacedStageCorrectsNothing(t *testing.T) {
	report := &recordingReporter{}
	options := videoOnly()
	options.Report = report

	runStage(t, skewedVideoUnits(driftWarmUp+8401, maxCorrectablePPM/2), options)

	if got := len(report.corrections); got != 0 {
		t.Errorf("an unpaced stage corrected %d tracks", got)
	}
	if _, measured := report.skewPPM["v720"]; !measured {
		t.Error("an unpaced stage reported no clock-skew rate; the reading is not the correction")
	}
}

// TestABurstAheadOfTheClockIsNotCorrectedAsDrift: a capture replayed at socket
// speed is media running far ahead of its own arrival, which is the same sign
// a fast clock has and none of the same meaning — it is what PaceToArrival
// exists for, and TestABurstDeliveredFeedIsNotADiscontinuity pins that it is
// not a discontinuity either. The slope is what tells them apart
// (maxCorrectablePPM), so a paced stage fed a burst corrects nothing.
func TestABurstAheadOfTheClockIsNotCorrectedAsDrift(t *testing.T) {
	// Every unit arriving at the same instant: the extreme of a replay, and the
	// shape pace_test.go's fixtures already use.
	units := skewedVideoUnits(4201, 0)
	for i := range units {
		units[i].ArrivalTS = stageEpoch
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.MaxLead = time.Second
	options.Report = report

	runStage(t, units, options)

	if got := len(report.corrections); got != 0 {
		t.Errorf("a burst-delivered feed was corrected on %d tracks as if its clock were fast", got)
	}
}

// TestAStepPastTheDriftToleranceStillReanchors is TIME-8 held in place while
// TIME-5 is added beside it. The estimator is consulted only *inside* the band
// DriftTolerance already admits: past it, `anomalous` keeps both halves of its
// rule and its magnitudes, the run is held as evidence, classify returns
// re-anchor, and exactly one Interval opens — with no drift correction taken
// for it, because a step of seconds is not a clock that is slightly fast.
//
// The verdict itself is byte-for-byte the one
// testdata/TestTheClassifyDecisionTableIsAGolden records for a corroborated
// run: this test asserts the stage still reaches it.
func TestAStepPastTheDriftToleranceStillReanchors(t *testing.T) {
	const (
		settled   = 60
		resumed   = 40
		tolerance = 2 * time.Second
		// Ten seconds of source time skipped: past the tolerance on the step
		// half of anomalous, and past d + tolerance on the drift half, which is
		// the shape an encoder restart has.
		jump = 10 * int64(MPEG2TSTimescale)
	)

	units := skewedVideoUnits(settled, 0)
	for frame := range resumed {
		dts := int64(settled+frame)*videoStep + jump
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     dts,
			DTS:     dts,
			// Arrival keeps running at the feed's own rate: what moved is the
			// source's timeline, not when its datagrams showed up.
			ArrivalTS: stageEpoch.Add(time.Duration(int64(settled+frame)*videoStep) *
				time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: frame == 0,
		})
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.Report = report
	options.Classification = api.ClassificationPolicy{DriftTolerance: tolerance, Debounce: 3}

	boundaries := 0
	for _, placed := range runStage(t, units, options) {
		if placed.Boundary {
			boundaries++
		}
		if placed.Pad {
			t.Error("a step past the drift tolerance was padded rather than re-anchored")
		}
	}
	if boundaries != 1 {
		t.Errorf("a feed that stepped %s past a %s tolerance opened %d Intervals, want exactly one",
			time.Duration(jump)*time.Second/time.Duration(MPEG2TSTimescale), tolerance, boundaries)
	}
	if got := len(report.corrections); got != 0 {
		t.Errorf("a re-anchoring feed took drift corrections on %d tracks;"+
			" the estimator is consulted only inside the band the tolerance admits", got)
	}
}

// TestAReorderedFeedWithNoSkewIsNotCorrected is the DTS-not-PTS invariant on
// the correction, and it is the third time this file's own history has had to
// close it (45a6efd, 84c04b0, ae361c9, and observeRate's scope).
//
// The drift a correction is measured from has to be evenly spaced, and PTS is
// not: on any stream with B-frames the presentation clock runs ahead of the
// decode clock by a varying number of frames, so a PTS-derived drift swings by
// the reorder depth — four frame durations at libx264's defaults — frame after
// frame. Measured against a quantum of one frame, that is four corrections'
// worth of swing on a feed whose clock is exactly right, in both directions,
// forever.
//
// The fixture is the package's own reordered one, whose PTS-to-DTS offset
// varies while its arrivals follow DTS at exactly the source clock. Its skew is
// zero, so the correct number of corrections is zero.
func TestAReorderedFeedWithNoSkewIsNotCorrected(t *testing.T) {
	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.Report = report

	runStage(t, reorderedVideoUnits(600, 50), options)

	if got := len(report.corrections); got != 0 {
		t.Errorf("a reordered feed with no clock skew was corrected on %d tracks;"+
			" the drift a correction reads is measured on presentation timestamps", got)
	}
}

// TestAnArrivalSpikeIsNotAFrameOfDrift is driftSmoothing, and it is the defect
// the first one-hour lane found rather than a hypothetical.
//
// A unit's ArrivalTS is the instant the *last datagram* of that access unit was
// read off the socket, and an access unit is not a fixed number of datagrams:
// an IDR is three times an inter picture, so its arrival is stamped tens of
// milliseconds later than its nominal instant. Against a quantum of one frame
// that is structured, per-GOP noise of nearly two frames — and the lane
// measured what a per-unit residual does with it: one drop and one pad within
// the same minute on a feed whose clock was uniformly fast.
//
// So the fixture is a feed with no clock skew at all whose every IDR's arrival
// is stamped two frame durations late. The correct number of corrections is
// zero, in both directions.
func TestAnArrivalSpikeIsNotAFrameOfDrift(t *testing.T) {
	units := skewedVideoUnits(4000, 0)
	for i := range units {
		if units[i].RandomAccess {
			// The frame is larger, so its last datagram lands later. Two frame
			// durations, which is the order the lane measured.
			units[i].ArrivalTS = units[i].ArrivalTS.Add(2 * videoStep *
				time.Second / time.Duration(MPEG2TSTimescale))
		}
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.Report = report

	runStage(t, units, options)

	if got := report.corrections["v720"]; len(got) != 0 {
		t.Errorf("a feed with no skew and a two-frame arrival spike on every IDR was corrected %v;"+
			" the residual is read through driftSmoothing for exactly this", got)
	}
}

// TestOnlyAVideoTracksSlopeIsReported is the other half of what the lane
// measured. A non-video track's arrival stamps in a multiplexed transport are
// the mux's interleaving — the lane's audio arrives in bursts of eight frames,
// and its window read between 11 000 and 38 000 ppm on a feed whose clock was
// 50 ppm fast. A series an operator is asked to read as tens of ppm must not
// carry that, so the gauge is a video track's.
//
// The correction is still every track's: it is gated on the anchoring track's
// slope, which is the one clock the whole input shares.
func TestOnlyAVideoTracksSlopeIsReported(t *testing.T) {
	// Long enough for a slope to exist at all: the filter takes driftSmoothing
	// units to warm and the window maxSkewSteps more to close.
	var units []api.MediaUnit
	for frame := range driftSmoothing + maxSkewSteps + 2 {
		units = append(units, videoUnit(frame, frame%50 == 0))
		if frame%2 == 0 {
			units = append(units, audioUnit(frame))
		}
	}

	report := &recordingReporter{}
	options := twoTracks()
	options.Report = report

	runStage(t, units, options)

	if _, reported := report.skewPPM["v720"]; !reported {
		t.Error("no slope was reported for the video track")
	}
	if ppm, reported := report.skewPPM["a-main"]; reported {
		t.Errorf("a slope of %+.0f ppm was reported for the audio track;"+
			" a multiplexed track's arrival stamps are the mux's interleaving", ppm)
	}
}

// TestAFastClockCorrectsEveryTrackInTheSameDirection: a clock is one clock, so
// a fast one owes drops on every track and pads on none. Audio was pad-only
// before — every AAC frame is a sync sample, and the drop guard read that as
// "never droppable" — which the lane measured as seven pads on a fast feed, the
// wrong direction every time.
func TestAFastClockCorrectsEveryTrackInTheSameDirection(t *testing.T) {
	const ppm = maxCorrectablePPM / 2

	// Each track paced at its own cadence and skewed by the same ppm: what is
	// shared is the *clock*, which is what a source clock being one clock
	// means, and not the instants — a mux interleaves them.
	wall := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(float64(ticks) * float64(time.Second) /
			float64(MPEG2TSTimescale) / (1 + ppm/1e6)))
	}

	var units []api.MediaUnit
	for frame := range driftWarmUp + 8400 {
		video := videoUnit(frame, frame%50 == 0)
		video.ArrivalTS = wall(video.DTS)
		units = append(units, video)
	}
	for frame := range (driftWarmUp + 8400) * videoStep / audioStep {
		audio := audioUnit(frame)
		audio.ArrivalTS = wall(audio.DTS)
		units = append(units, audio)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int {
		return a.ArrivalTS.Compare(b.ArrivalTS)
	})

	report := &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Report = report

	runStage(t, units, options)

	// One correction per frame of accumulated drift, per track, at that track's
	// own frame duration: 8400 video frames is 336 s of media, which at this
	// ppm is 168 ms of drift — four video frames of 40 ms and eight audio
	// frames of 21.33 ms.
	media := float64(8400*videoStep) / float64(MPEG2TSTimescale)
	for _, tc := range []struct {
		track api.TrackID
		step  int64
	}{{"v720", videoStep}, {"a-main", audioStep}} {
		owed := int(media * ppm / 1e6 * float64(MPEG2TSTimescale) / float64(tc.step))
		if got := report.corrections[tc.track][DriftDropped]; got < owed-1 || got > owed+1 {
			t.Errorf("%s took %d drop corrections on a fast clock, want %d ± 1",
				tc.track, got, owed)
		}
		if got := report.corrections[tc.track][DriftPadded]; got != 0 {
			t.Errorf("%s took %d pad corrections on a *fast* clock", tc.track, got)
		}
	}
}

// TestAnInterleavedTracksCorrectionIsNotOffsetByItsBurst is the defect the
// three-minute lane found in the commit that added the smoothing: the audio
// track took nine corrections where the arithmetic owed four.
//
// The cause is the pair of readings the residual is a difference of. A mux
// delivers audio in bursts — eight frames at one instant, then nothing for
// eight frames' worth of media — so a unit's raw drift is a sawtooth whose
// amplitude is the burst, half a dozen frames wide. The smoothed drift
// converges to that sawtooth's *mean*; the baseline it was measured from was a
// single raw *sample* of it, taken wherever in the burst the first placed unit
// happened to land. The difference between a mean and one sample of a sawtooth
// is a constant offset of up to half its amplitude, and against a quantum of
// one frame that offset is corrections — in the lane's case four or five of
// them, immediately, on a clock that had drifted by none.
//
// So the baseline is taken from the filter once it holds a mean rather than
// from the first sample. The fixture is the lane's own shape: audio in bursts
// of eight, video paced, both on one clock.
func TestAnInterleavedTracksCorrectionIsNotOffsetByItsBurst(t *testing.T) {
	const (
		ppm   = maxCorrectablePPM / 2
		burst = 8
		video = driftWarmUp + 22000
	)

	wall := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(float64(ticks) * float64(time.Second) /
			float64(MPEG2TSTimescale) / (1 + ppm/1e6)))
	}

	var units []api.MediaUnit
	for frame := range video {
		unit := videoUnit(frame, frame%50 == 0)
		unit.ArrivalTS = wall(unit.DTS)
		units = append(units, unit)
	}
	audioFrames := video * videoStep / audioStep
	for frame := range audioFrames {
		unit := audioUnit(frame)
		// Every frame of a burst carries the arrival of the frame that closed
		// it, which is what a mux delivering eight frames in one go looks like
		// from the socket.
		unit.ArrivalTS = wall(int64(frame/burst*burst+burst-1) * audioStep)
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int {
		return a.ArrivalTS.Compare(b.ArrivalTS)
	})

	report := &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Report = report

	runStage(t, units, options)

	media := float64((video-driftWarmUp)*videoStep) / float64(MPEG2TSTimescale)
	owed := int(media * ppm / 1e6 * float64(MPEG2TSTimescale) / float64(audioStep))
	if got := report.corrections["a-main"][DriftDropped]; got < owed-1 || got > owed+1 {
		t.Errorf("a burst-interleaved audio track took %d drop corrections, want %d ± 1"+
			" — the baseline is a sample of the burst's sawtooth and not its mean", got, owed)
	}
	if got := report.corrections["a-main"][DriftPadded]; got != 0 {
		t.Errorf("a burst-interleaved audio track took %d pad corrections on a fast clock", got)
	}
}
