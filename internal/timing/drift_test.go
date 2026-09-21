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

// TestAClockPastTheCorrectableBandReanchorsOnAccumulatedDriftAlone is #169: a
// source clock too far out to correct for is not left to drift forever.
//
// Past maxCorrectablePPM nothing pays for the drift — one correction buys one
// frame and the drift outruns the frames available — and the step half of
// `anomalous` cannot fire either, because a steady skew keeps every step at
// exactly one frame duration whatever its magnitude. Measured on an eight-minute
// +1 % lane, that was 4.76 s of skew with nothing corrected, nothing held and
// nothing refused, growing until place's 60 s clamp started refusing segments
// roughly ninety minutes in. So past the band the *slope* stands in for the
// step and the accumulated-drift half decides alone: one re-anchor, a
// discontinuity the runbook already describes (A16), and a channel still on air.
//
// Two cases, and the second is the guard rather than an afterthought. A capture
// replayed at socket speed runs ahead of its own arrival exactly as a fast clock
// does (TestABurstDeliveredFeedIsNotADiscontinuity), and the only thing that
// separates them is that a replay is *not* paced — which is the same gate
// observeDrift opens with, and why an unpaced stage fed the identical units must
// open nothing at all.
//
// The fixture is DriftCorrectionWarmUp long for the reason every fixture in this
// file is: a slope is published when a window closes and never partway through,
// so before that the stage has no reading to judge this on and must not act.
func TestAClockPastTheCorrectableBandReanchorsOnAccumulatedDriftAlone(t *testing.T) {
	// Ten times the band — the +1 % lane's own clock — and long enough for the
	// first window to close: 696 s of media at 25 fps, by which point the feed
	// is 6.9 s ahead of its arrival, past the segment-plus-tolerance margin the
	// drift half is measured against. The tail is a GOP and a pacing queue's
	// worth, so the boundary is emitted rather than left in the delay line the
	// end of a stream discards.
	units := skewedVideoUnits(driftWarmUp+400, 10*maxCorrectablePPM)

	for _, paced := range []bool{true, false} {
		report := &recordingReporter{}
		options := videoOnly()
		options.PaceToArrival = paced
		options.Report = report
		// The policy internal/channel derives for a two-second segment:
		// DriftTolerance is half a segment, so the drift half's margin is 3 s.
		options.Classification = api.ClassificationPolicy{
			DriftTolerance: time.Second, Debounce: 8,
		}

		boundaries := boundaryUnits(runStage(t, units, options))

		want := 0
		if paced {
			want = 1
		}
		if len(boundaries) != want {
			t.Errorf("a +1 %% clock on a paced=%t stage opened %d Intervals, want %d: %v",
				paced, len(boundaries), want, describe(boundaries))
		}
		if got := len(report.corrections); got != 0 {
			t.Errorf("a clock ten times past maxCorrectablePPM took corrections on %d tracks;"+
				" past the band the drift outruns the frames available to pay with", got)
		}
		if got := len(report.implausible); got != 0 {
			t.Errorf("the stage refused %d units of a drifting feed; the re-anchor is what"+
				" keeps the drift away from the 60 s clamp", got)
		}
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

// idrArrivalExcess is how much later than its nominal instant an IDR's arrival
// is stamped on the ±ppm lanes' own feed, and it is measured rather than
// assumed (#182).
//
// `ffprobe -show_entries packet=pos,size,dts_time` over the lane's generated
// transport stream gives the byte offset each access unit starts at, and the
// mux is CBR at hack/tsfeed's own 1.5 Mbit/s — verified to 2 ppm on the same
// file, where size×8/1.5e6 came to 1620.0246 s against a container duration of
// 1620.0213 s. So the instant a unit's last datagram clears the mux is its
// starting offset divided by 187 500 B/s, and against a flat mux the deviation
// is the run of access-unit sizes. Measured over three separate two-minute
// windows of the file: a mean access unit of **7 500 bytes** against a mean IDR
// of **14 654**, and an excursion of **58 to 61 ms peak to peak** with a
// standard deviation of **11.4 ms** in every one of them.
//
// The 7 154-byte excess an IDR carries is what this constant states, in time:
// 38 ms, the structured, per-GOP part of that excursion rather than the random
// remainder.
const idrArrivalExcess = 38 * time.Millisecond

// TestTwoSamplesOfTheSecondsGaugeAreNotASlope is #182, pinned where the lanes
// could not see it.
//
// `fluxpackr_ingest_clock_skew_seconds` is an instantaneous *distance*: one
// unit's PTS-derived grid time against the instant that unit arrived,
// unsmoothed, off whichever unit was placed last (see place). A scrape reads
// the last value, so two scrapes differ by the feed's own arrival excursion
// even when its clock has not moved at all — idrArrivalExcess, and on the
// lane's real feed 58 to 61 ms peak to peak.
//
// That difference divided by the run's elapsed time is what the ±ppm lanes
// reported as "drift observed by the node" for three milestones, and it is a
// rate the feed does not have: 38 ms over an hour is 11 ppm and over the 1500 s
// lanes 25 ppm, against a signal the lanes run at 50 — which is how one ratio
// against the feeder's reading could be 0.32 on one run and 1.85 on another
// without anything about the clock changing.
//
// The slope beside it is the reading that is a rate, and the same fixture is
// what shows the difference: it differences the *smoothed* drift across a
// window of maxSkewSteps, which is what takes the excursion out, and by its
// second window it reads zero.
//
// By its *second*, and that is the third thing this pins rather than a caveat
// on the second. The filter is seeded from one raw reading and the window opens
// one time constant later, where e⁻¹ of that seed's own excursion is still in
// it — so the window's opening endpoint carries a third of one arrival stamp
// that its closing endpoint does not, and the first slope published after any
// timeline break is biased by it. Measured on this fixture: **+20.87 ppm on a
// feed with no skew at all**, against +0.03 for the window after it. That is
// 2.1 % of `maxCorrectablePPM`, which is what it costs where it is acted on
// (`clockPastCorrection`, #169) — and it is worth a number rather than a fix,
// because closing it means opening the window three time constants in and
// leaving the correction dormant for two more minutes of feed, against a bias
// that takes thirty-seven minutes to accumulate the one frame a correction is
// worth.
func TestTwoSamplesOfTheSecondsGaugeAreNotASlope(t *testing.T) {
	const gop = 50

	// Two windows' worth, and with no clock skew whatever: every reading below
	// is the feed's arrival excursion and nothing else.
	units := skewedVideoUnits(driftSmoothing+2*maxSkewSteps+2, 0)
	for i := range units {
		if units[i].RandomAccess {
			units[i].ArrivalTS = units[i].ArrivalTS.Add(idrArrivalExcess)
		}
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.Report = report

	runStage(t, units, options)

	// Two scrapes, the way a lane takes them: one at the end, one early —
	// swept across a GOP, because which unit a scrape catches is which phase of
	// the excursion it reads and nothing an operator or a lane controls.
	series := report.skewSeries
	if len(series) < 2*gop {
		t.Fatalf("the gauge took %d values, too few to scrape twice", len(series))
	}
	last := series[len(series)-1]
	low, high := time.Duration(math.MaxInt64), time.Duration(math.MinInt64)
	for _, opening := range series[gop : 2*gop] {
		low, high = min(low, last-opening), max(high, last-opening)
	}
	spread := high - low
	if spread < idrArrivalExcess/2 {
		t.Errorf("two scrapes of the seconds gauge span %v across one GOP, want at least %v:"+
			" the gauge is an instantaneous distance carrying the feed's own arrival"+
			" excursion, and a lane differencing two of them reads that as a rate",
			spread, idrArrivalExcess/2)
	}

	// And the slope, on the same feed, says what is true: nothing is drifting.
	published := report.skewPPMSeries
	if len(published) != 2 {
		t.Fatalf("%d slopes were published over %d units, want one per %d steps past"+
			" the filter's %d", len(published), len(units), maxSkewSteps, driftSmoothing)
	}
	if math.Abs(published[1]) > 2 {
		t.Errorf("the second window read %+.2f ppm on a feed with no skew, want 0 within 2:"+
			" the excursion the gauge carries is what driftSmoothing takes out", published[1])
	}

	// The first window is the one that is not like the others, and the bound is
	// what the seed's own excursion can be worth: e⁻¹ of one arrival stamp
	// across one window, which for idrArrivalExcess at 25 fps is 21 ppm.
	window := float64(maxSkewSteps) * float64(videoStep) / float64(MPEG2TSTimescale)
	transient := idrArrivalExcess.Seconds() / math.E / window * 1e6
	switch {
	case math.Abs(published[0]) <= math.Abs(published[1]):
		t.Errorf("the first window read %+.2f ppm and the second %+.2f: the first carries"+
			" the filter's seeding transient and must be the larger of the two, or this"+
			" test is measuring something else", published[0], published[1])
	case math.Abs(published[0]) > transient:
		t.Errorf("the first window read %+.2f ppm on a feed with no skew, want no more"+
			" than %+.2f: the window opens one time constant after the filter is seeded,"+
			" so e⁻¹ of one arrival stamp's excursion is still in its opening endpoint",
			published[0], transient)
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

// TestTheDriftMarginIsOneSidedBecauseItsArgumentIs is #198.
//
// `anomalous`'s drift margin was one segment plus DriftTolerance on both sides
// of the anchor's prediction, and only one of those sides had a reason. The
// extra segment is ADR-0002's snap — an anchor rounded *down* to the grid
// boundary containing its unit's arrival — so the offset it hands every unit of
// the Interval is negative, and it can only ever explain a unit sitting *behind*
// its own arrival. Nothing in the tree names a mechanism for the other
// direction, and a probe over the whole live suite measured maximum positive
// drift **0** against maximum negative **−36.6 s**.
//
// What the forward half admitted instead was real loss. At a resolution change
// the retired encode's audio, mapped through an anchor it was never numbered on,
// landed 2.558 s ahead of its own arrival — inside the 3.000 s margin — so it
// was placed and opened a position the wall clock had not reached, and the new
// encode's own audio for the position below it was refused (#186, measured as a
// 3-in-20 failure of TestAResolutionChangeKeepsBothProtocolsContinuous).
//
// The judgement is taken on a track with nothing placed, which is #186's own
// shape rather than one invented for it: breakAnchor clears lastPlaced, so the
// first unit after a re-anchor is judged on the anchor alone (#184) and the
// margin is the whole of the rule.
//
// Both directions are asserted, because this is a narrowing and the cost of
// overdoing it is already priced: a margin of d/2 behind reads a perfectly
// healthy Interval as anomalous whenever the snap rounded down by more than half
// a segment, which is half the time.
func TestTheDriftMarginIsOneSidedBecauseItsArgumentIs(t *testing.T) {
	// A 2 s grid and half a segment of tolerance, which is the policy
	// internal/channel derives: the margin is 1 s ahead and 3 s behind.
	const (
		tolerance = time.Second
		elapsed   = 30 * time.Second
	)

	for _, c := range []struct {
		name  string
		ahead time.Duration
		want  bool
	}{
		{"ahead, inside the tolerance: mux jitter", 500 * time.Millisecond, false},
		{"ahead, past the tolerance and inside a segment plus it", 1500 * time.Millisecond, true},
		{"ahead, by what #186 measured", 2558 * time.Millisecond, true},
		{"behind, inside the segment the snap accounts for", -2500 * time.Millisecond, false},
		{"behind, past a segment plus the tolerance", -3500 * time.Millisecond, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, trackGrid := unanchoredTrack(t, tolerance)
			if got := s.anomalous(unitAheadOfArrival(s, c.ahead, elapsed), trackGrid); got != c.want {
				t.Errorf("a unit %v ahead of its own arrival reads anomalous=%t, want %t"+
					" (the margin is %v ahead, one segment plus %v behind)",
					c.ahead, got, c.want, tolerance, tolerance)
			}
		})
	}
}

// TestTheForwardExcursionTheSlopeHasNamedKeepsTheWholeMargin is the exception
// the narrowing above deliberately leaves standing, and it is #169's.
//
// A clock measurably past maxCorrectablePPM *does* run ahead of its own arrival:
// nothing pays that drift back, so it accumulates until this rule's drift half
// re-anchors on it alone. That is the one forward excursion this stage can name,
// and narrowing the margin under it would not close a hole — it would shorten a
// cadence #169 chose, from roughly fifty minutes to seventeen at 1001 ppm, for a
// feed doing nothing worse than what #169 measured it doing.
//
// The bound is still a bound: past a segment plus the tolerance the same feed is
// held, which is the re-anchor #169 is about.
func TestTheForwardExcursionTheSlopeHasNamedKeepsTheWholeMargin(t *testing.T) {
	const (
		tolerance = time.Second
		elapsed   = 30 * time.Second
	)

	s, trackGrid := unanchoredTrack(t, tolerance)
	// Paced, and the anchoring track's own slope ten times past the band: the
	// two conditions clockPastCorrection reads, set here rather than grown over
	// the 696 s of feed it takes to publish one.
	s.options.PaceToArrival = true
	s.anchorTrack = "v720"
	s.skews = map[api.TrackID]*skew{"v720": {ppm: 10 * maxCorrectablePPM, havePPM: true}}

	if s.anomalous(unitAheadOfArrival(s, 1500*time.Millisecond, elapsed), trackGrid) {
		t.Error("a feed the estimator has measured past maxCorrectablePPM was held 1.5 s ahead of" +
			" its arrival; past the band the drift is the mechanism, not the evidence of a break")
	}
	if !s.anomalous(unitAheadOfArrival(s, 3500*time.Millisecond, elapsed), trackGrid) {
		t.Error("a clock past the band drifted past a segment plus the tolerance and was not held;" +
			" the re-anchor is what keeps it away from the 60 s clamp (#169)")
	}
}

// unanchoredTrack is a stage with a grid, an anchor and nothing placed: the
// state breakAnchor leaves a non-anchoring track in, where `anomalous` has no
// step to read and its margin decides alone (#184).
func unanchoredTrack(t *testing.T, tolerance time.Duration) (*stage, TrackGrid) {
	t.Helper()

	options := videoOnly()
	options.Classification = api.ClassificationPolicy{DriftTolerance: tolerance, Debounce: 3}
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	grid, tracks, err := s.regrid(api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("regrid: %v", err)
	}
	s.grid, s.tracks = grid, tracks
	s.anchor = Anchor{PTS: 0, Timescale: s.options.SourceTimescale, At: stageEpoch}
	return s, tracks["v720"]
}

// unitAheadOfArrival is one unit whose PTS puts it `ahead` of where its own
// wall-clock arrival says it belongs — negative for behind. The anchor is PTS 0
// at stageEpoch, so the offset is the whole of the reading and no run has to be
// grown to produce it.
func unitAheadOfArrival(s *stage, ahead, elapsed time.Duration) api.MediaUnit {
	pts := TicksIn(elapsed+ahead, s.options.SourceTimescale)
	return api.MediaUnit{
		TrackID:   "v720",
		PTS:       pts,
		DTS:       pts,
		ArrivalTS: stageEpoch.Add(elapsed),
	}
}

// TestASkewWindowRestartThatWasNotAReanchorIsCounted is #194.
//
// observeSkew throws its filter and its open window away on any non-comparable
// decode step, not only on a re-anchor, and the window that follows one is a
// biased first window: on this package's deterministic, clock-free fixture a
// zero-skew feed reads **+20.87 ppm** in its first published window, and a feed
// carrying a realistic 74 ms access-unit sawtooth is biased **+19 ppm** where
// every window after it is clean to ±0.3 ppm. A feed that trips the restart
// often enough never leaves that regime, and what the operator is shown then
// looks exactly like real drift. Nothing counted it, so nobody knew whether any
// real feed trips it at all — which is the question this series exists to
// answer, and why the fix here is the counter rather than the estimator.
//
// The two halves are one statement. A re-anchor is *not* counted, and that is
// arithmetic rather than a preference: breakAnchor drops s.skews with the anchor
// those readings were measured under, so the first unit after one finds no
// filter state to lose — and fluxpackr_reanchors_total already counts a
// re-anchor once for the channel. What is left here is exactly the restarts that
// were something else.
func TestASkewWindowRestartThatWasNotAReanchorIsCounted(t *testing.T) {
	report := &recordingReporter{}
	options := videoOnly()
	options.Report = report
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	grid, tracks, err := s.regrid(api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("regrid: %v", err)
	}
	s.grid, s.tracks = grid, tracks
	s.anchor = Anchor{PTS: 0, Timescale: s.options.SourceTimescale, At: stageEpoch}
	trackGrid := tracks["v720"]

	// Half the filter's warm-up, with the placed baseline advanced by hand so
	// every unit after the first is an ordinary step.
	s.lastPlaced = map[api.TrackID]int64{}
	units := skewedVideoUnits(driftSmoothing/2, 0)
	for _, unit := range units {
		s.observeSkew(unit, trackGrid)
		s.lastPlaced[unit.TrackID] = unit.DTS
	}
	if got := report.skewRestarts["v720"]; got != 0 {
		t.Fatalf("seeding a track's estimator counted %d restarts, want none:"+
			" a track's first unit has nothing to throw away, and neither has the unit after"+
			" a re-anchor, which drops the estimator whole", got)
	}

	// A backwards decode timestamp on a track that has an estimate in progress.
	// The anchor never moved, so nothing else in this process counts it.
	backwards := units[len(units)-1]
	backwards.PTS, backwards.DTS = backwards.DTS-videoStep, backwards.DTS-videoStep
	s.observeSkew(backwards, trackGrid)

	if got := report.skewRestarts["v720"]; got != 1 {
		t.Errorf("a backwards decode timestamp restarted the estimator and was counted %d times,"+
			" want 1: the window after it is a biased first window and nothing else says so", got)
	}
	if got := s.skews["v720"].filtered; got != 0 {
		t.Errorf("the filter kept %d of its acquisition across a restart, so the count would be"+
			" describing something that did not happen", got)
	}
}
