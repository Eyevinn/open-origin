package timing

import (
	"fmt"
	"math"
	"math/rand/v2"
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
		// hold the first slope back two more minutes of feed; a few per cent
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

// driftWarmUp is SlopeWarmUp, under the name this file's fixtures use it by: how
// many of a track's units pass before the first slope is published, and so
// before clockPastCorrection can say anything at all. A fixture shorter than it
// asserts nothing about the band, which is how three of these tests once passed
// for the wrong reason.
const driftWarmUp = SlopeWarmUp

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

// TestADriftingClockInsideTheBandCostsNoContent is TIME-5 as #560 decided it: a
// source clock that is merely fast or slow is let lead or lag, and until its
// accumulated offset passes one segment (#609, see the tests below) the stage
// removes and adds nothing for it. Every unit it was handed is emitted, as it
// was handed, and no Interval opens.
//
// Before #560 the stage withheld one unit per frame of accumulated drift on a
// fast clock and asked the packager to pad one on a slow one. A withheld unit is
// a two-frame decode step, which internal/packager's lostFrames reads as a hole
// and truncates the rest of that position at — a SegmentConcealed row and a
// visible jump every ~13 minutes at 50 ppm, bought for nothing, because a drop
// moves no timestamp and so no reading either. So the fixture is long enough to
// have owed that, and short enough to stay inside the bound: 60 000 steps past
// the warm-up at 50 ppm, three frames of drift, and 30 000 at 900, twenty-seven
// frames and 1.7 s in all against a 2 s segment.
//
// The slope is asserted too, because what the band keeps is the reading: A16
// alarms on the gauges, and they must still say how fast the clock runs.
func TestADriftingClockInsideTheBandCostsNoContent(t *testing.T) {
	steps := map[float64]int{+50: driftWarmUp + 60000, -50: driftWarmUp + 60000,
		+900: driftWarmUp + 30000, -900: driftWarmUp + 30000}

	for _, ppm := range []float64{+50, -50, +900, -900} {
		report := &recordingReporter{}
		options := videoOnly()
		// Paced, which is the only stage the correction ever applied on: an
		// unpaced one reads the delivery's speed and not a clock.
		options.PaceToArrival = true
		options.Report = report

		units := skewedVideoUnits(steps[ppm], ppm)
		placed := runStage(t, units, options)

		// Every unit up to the pacer's tail: a fast clock's last units lead the
		// clock, and the delay line a stream's end discards is the only place a
		// unit may be missing from, which is the end and not the middle.
		limit := pacedTail(placed, "v720", VideoTimescale, 40*time.Millisecond)
		if tail := len(units) - len(placed); tail < 0 || tail > limit {
			t.Errorf("a %+.0f ppm clock emitted %d of %d units, %d short where the pacer holds at most %d;"+
				" a clock inside the band costs no content",
				ppm, len(placed), len(units), tail, limit)
		}
		for i := range min(len(placed), len(units)) {
			got, want := placed[i].Unit, units[i]
			if got.PTS != want.PTS || got.DTS != want.DTS || !got.ArrivalTS.Equal(want.ArrivalTS) {
				t.Errorf("a %+.0f ppm clock's unit %d came out as PTS %d DTS %d, want PTS %d DTS %d:"+
					" every unit is emitted, in order and unchanged", ppm, i, got.PTS, got.DTS, want.PTS, want.DTS)
				break
			}
		}
		if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
			t.Errorf("a %+.0f ppm clock opened %d Intervals; inside the band the grid never moves: %v",
				ppm, len(boundaries), describe(boundaries))
		}
		if len(report.implausible) != 0 {
			t.Errorf("a %+.0f ppm clock had %d units refused as implausible", ppm, len(report.implausible))
		}
		if got, measured := report.skewPPM["v720"]; !measured || math.Abs(got-ppm) > 3 {
			t.Errorf("a %+.0f ppm clock reported a slope of %+.2f (measured=%t), want it within 3 ppm:"+
				" the gauges A16 alarms on stay", ppm, got, measured)
		}
	}
}

// pacedTail is how many units at the end of a track a paced stage may still be
// holding when its input closes: the ones whose grid instant the clock had not
// reached by the last arrival. That is how far the track's last placed unit led
// its own arrival, in the track's frames, and one for the frame it was part of.
func pacedTail(placed []GridUnit, track api.TrackID, timescale int64, frame time.Duration) int {
	for i := len(placed) - 1; i >= 0; i-- {
		last := placed[i]
		if last.Unit.TrackID != track {
			continue
		}
		gridTime := last.Anchor.GridTime(last.Grid, last.Unit.PTS, timescale)
		lead := last.Grid.InstantOf(gridTime, timescale).Sub(last.Unit.ArrivalTS)
		return max(int(lead/frame), 0) + 1
	}
	return 0
}

// TestADriftingClockCostsNoTrackAnyContent is the same rule on every track: a
// clock is one clock, so an audio track rides it the way the video does, and
// before #560 it was corrected at its own frame duration — twice the video's
// count, each one an AAC frame withheld from the middle of a position.
func TestADriftingClockCostsNoTrackAnyContent(t *testing.T) {
	const (
		ppm    = 900
		frames = driftWarmUp + 8400
	)

	// Each track paced at its own cadence and skewed by the same ppm: what is
	// shared is the *clock*, which is what a source clock being one clock
	// means, and not the instants — a mux interleaves them.
	wall := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(float64(ticks) * float64(time.Second) /
			float64(MPEG2TSTimescale) / (1 + ppm/1e6)))
	}

	var units []api.MediaUnit
	for frame := range frames {
		video := videoUnit(frame, frame%50 == 0)
		video.ArrivalTS = wall(video.DTS)
		units = append(units, video)
	}
	for frame := range frames * videoStep / audioStep {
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

	placed := runStage(t, units, options)

	// Per track, and by DTS: the pacer releases tracks in its own order, so
	// what is asserted is that each track's own run comes out whole.
	sent, emitted := map[api.TrackID][]int64{}, map[api.TrackID][]int64{}
	for _, unit := range units {
		sent[unit.TrackID] = append(sent[unit.TrackID], unit.DTS)
	}
	for _, unit := range placed {
		emitted[unit.Unit.TrackID] = append(emitted[unit.Unit.TrackID], unit.Unit.DTS)
	}
	// A prefix of what was sent, short by no more than the pacer holds at the
	// end (see pacedTail): a unit withheld for drift is one missing from the
	// middle, which a prefix cannot be.
	for _, tc := range []struct {
		track     api.TrackID
		timescale int64
		frame     time.Duration
	}{
		{"v720", VideoTimescale, 40 * time.Millisecond},
		{"a-main", AudioTimescale, 21333 * time.Microsecond},
	} {
		got, want := emitted[tc.track], sent[tc.track]
		limit := pacedTail(placed, tc.track, tc.timescale, tc.frame)
		if len(got) > len(want) || !slices.Equal(got, want[:len(got)]) || len(want)-len(got) > limit {
			t.Errorf("%s emitted %d of %d units on a %+d ppm clock, not every unit up to the pacer's"+
				" tail of %d; no track pays for drift in content", tc.track, len(got), len(want), ppm, limit)
		}
	}
}

// TestAStepPastTheDriftToleranceStillReanchors is TIME-8 held in place while
// TIME-5 is added beside it. The estimator is consulted only *inside* the band
// DriftTolerance already admits: past it, `anomalous` keeps both halves of its
// rule and its magnitudes, the run is held as evidence, classify returns
// re-anchor, and exactly one Interval opens, because a step of seconds is not
// a clock that is slightly fast.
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
	}
	if boundaries != 1 {
		t.Errorf("a feed that stepped %s past a %s tolerance opened %d Intervals, want exactly one",
			time.Duration(jump)*time.Second/time.Duration(MPEG2TSTimescale), tolerance, boundaries)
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
// step and the accumulated-drift half decides alone: a re-anchor, a
// discontinuity the runbook already describes (A16), and a channel still on air.
// Since #609 the offset bound re-anchors a paced channel first, at every
// segment of accumulated offset — every few minutes at +1 % — so a paced stage
// opens at least one Interval here and an unpaced one still none.
//
// Two cases, and the second is the guard rather than an afterthought. A capture
// replayed at socket speed runs ahead of its own arrival exactly as a fast clock
// does (TestABurstDeliveredFeedIsNotADiscontinuity), and the only thing that
// separates them is that a replay is *not* paced — which is the same gate
// clockPastCorrection opens with, and why an unpaced stage fed the identical units must
// open nothing at all.
//
// The fixture is SlopeWarmUp long for the reason every fixture in this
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

		// At most one per segment of offset: 200 s of media each at +1 %.
		most := 0
		if paced {
			most = int(float64(len(units)) * float64(videoStep) / float64(MPEG2TSTimescale) / 200)
		}
		if opened := len(boundaries) > 0; opened != paced || len(boundaries) > most {
			t.Errorf("a +1 %% clock on a paced=%t stage opened %d Intervals, want %s: %v",
				paced, len(boundaries), map[bool]string{true: fmt.Sprintf("1 to %d", most), false: "none"}[paced],
				describe(boundaries))
		}
		if got := len(report.implausible); got != 0 {
			t.Errorf("the stage refused %d units of a drifting feed; the re-anchor is what"+
				" keeps the drift away from the 60 s clamp", got)
		}
	}
}

// TestAClockJustPastTheBandReanchorsWhenItsOffsetReachesOneSegment is the edge
// of the band rather than ten times past it. #169 re-anchored such a clock when
// its drift crossed anomalous's margin of a segment plus the drift tolerance,
// about fifty minutes in at 1001 ppm; since #609 every clock, inside the band
// or past it, is re-anchored once its accumulated offset passes one segment,
// which comes first — about thirty-five minutes in. So the assertions are where
// the re-anchor lands rather than only that it happens: the offset the last
// unit before it had accumulated since the first is one segment, within the
// smoothing lag and a GOP of drift.
func TestAClockJustPastTheBandReanchorsWhenItsOffsetReachesOneSegment(t *testing.T) {
	const (
		ppm       = maxCorrectablePPM + 1
		tolerance = time.Second
		// An hour and two minutes of media: one segment of offset accumulates
		// in about 34 minutes at this rate, and a second one does not.
		frames = 25 * 3720
	)

	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.Report = report
	options.Classification = api.ClassificationPolicy{DriftTolerance: tolerance, Debounce: 8}

	placed := runStage(t, skewedVideoUnits(frames, ppm), options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("a %d ppm clock opened %d Intervals over %d frames, want exactly one: %v",
			ppm, len(boundaries), frames, describe(boundaries))
	}
	// The gauge still reads the clock, to the estimator's ±4 ppm floor
	// (maxSkewSteps). Not strictly past maxCorrectablePPM any more: every
	// re-anchor drops the estimator, and at 1001 ppm the bound re-anchors about
	// every 2000 s, so a run never gets past the second window after an anchor —
	// the first is biased (about −24 ppm here) and the second reads 999.99. The
	// third, which read past 1000 before #609, is never reached.
	best := math.Inf(-1)
	for _, got := range report.skewPPMSeries {
		best = math.Max(best, got)
	}
	if math.Abs(best-ppm) > 4 {
		t.Errorf("the slope's best window read %+.2f ppm for a %d ppm clock (series %v), want it within"+
			" the estimator's 4 ppm floor", best, ppm, report.skewPPMSeries)
	}
	var first, last time.Duration
	for i, unit := range placed {
		if unit.Boundary {
			break
		}
		gridTime := unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, VideoTimescale)
		ahead := unit.Grid.InstantOf(gridTime, VideoTimescale).Sub(unit.Unit.ArrivalTS)
		if i == 0 {
			first = ahead
		}
		last = ahead
	}
	segment, frame := 2*time.Second, 40*time.Millisecond
	if accumulated := last - first; accumulated < segment-2*frame || accumulated > segment+2*frame {
		t.Errorf("the last unit before the re-anchor had accumulated %v of offset since the first,"+
			" want one %v segment within two frames either way", accumulated, segment)
	}
	if len(report.implausible) != 0 {
		t.Errorf("the stage refused %d units of a drifting feed", len(report.implausible))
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
// holding every first slope back two more minutes of feed, against a bias of
// two per cent of a bound it would take a clock fifty times this far out to
// reach.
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

// offsetBoundFrames is long enough for a ±900 ppm clock to accumulate 5 s of
// offset: past the packager's 2·d deadline grace (4 s at d = 2 s) on a slow
// clock and past the 3 s MaxLead the fast test lowers to, whatever the snap
// ADR-0002 hands the first anchor. Without the bound both cliffs are inside the
// fixture; with it neither may be reached (#609).
const offsetBoundFrames = 25 * 5600

// TestASlowClockReanchorsBeforeAPositionMissesItsDeadline is #609's slow half.
// A slow clock places its units further behind their arrival every hour, and
// once the snap residual plus the accumulated lag passes the packager's 2·d
// grace, positions are completed at their deadline and their late tails
// refused — about 11 h at −50 ppm with d = 2 s. The bound re-anchors once the
// accumulated offset passes one d, which leaves the snap the other half of the
// grace, so no unit is placed past its position's deadline, before the
// re-anchor or after it. Across a segment's worth of snaps (see snapOffsets),
// and every re-anchor reaches the output as a boundary.
//
// And with every IDR's arrival stamped 30 ms late, the way an IDR's extra
// datagrams stamp it on a real mux (driftSmoothing): the offset is seeded from
// the anchoring IDR, so unless the bound keeps that lateness as margin (it is
// part of the arrival jitter skew.margin measures), the slow clock re-anchors
// 30 ms late, and at +1.355 s that is past a deadline.
func TestASlowClockReanchorsBeforeAPositionMissesItsDeadline(t *testing.T) {
	type arrivals struct {
		shift, idrLate time.Duration
	}
	var cases []arrivals
	for _, shift := range snapOffsets {
		cases = append(cases, arrivals{shift: shift})
	}
	cases = append(cases, arrivals{shift: 1355 * time.Millisecond, idrLate: 30 * time.Millisecond})
	for _, c := range cases {
		shift := c.shift
		report := &recordingReporter{}
		options := videoOnly()
		options.PaceToArrival = true
		options.Report = report

		units := arrivingLater(skewedVideoUnits(offsetBoundFrames, -900), shift)
		for i := range units {
			if units[i].RandomAccess {
				units[i].ArrivalTS = units[i].ArrivalTS.Add(c.idrLate)
			}
		}
		placed := runStage(t, units, options)

		if boundaries := boundaryUnits(placed); len(boundaries) == 0 {
			t.Errorf("arrivals +%v: a −900 ppm clock accumulated 5 s of lag and the channel never re-anchored",
				shift)
		}
		if silent := unannouncedAnchors(placed); len(silent) != 0 {
			t.Errorf("arrivals +%v: %d anchor changes reached the output with no boundary, the first %s",
				shift, len(silent), silent[0])
		}
		if missed := missedDeadlines(t, placed); len(missed) != 0 {
			t.Errorf("arrivals +%v: %d units arrived past their position's deadline, the first %s",
				shift, len(missed), missed[0])
		}
		if len(report.implausible) != 0 || len(report.unanchorable) != 0 {
			t.Errorf("arrivals +%v: a slow clock had %d units refused as implausible and %d as unanchorable",
				shift, len(report.implausible), len(report.unanchorable))
		}
		if len(placed) != offsetBoundFrames {
			t.Errorf("arrivals +%v: a slow clock emitted %d of %d units; nothing it sends leads the clock,"+
				" so nothing is lost", shift, len(placed), offsetBoundFrames)
		}
	}
}

// TestAFastClockReanchorsBeforeItsLeadIsRefused is #609's fast half. A fast
// clock's media waits longer in the pacer every hour, and once its lead passes
// MaxLead every unit is refused as implausible and nothing re-anchors — about
// 9 h at +900 ppm with the 30 s default, lowered here to 3 s so the cliff is
// inside the fixture. The bound re-anchors at one d of accumulated offset, long
// before the lead reaches it.
//
// Across a segment's worth of snaps, because one draw is the defect the first
// live run of the +1 % lane found: where the old anchor's lead (d less its
// snap) is smaller than the new anchor's snap, the abandoned anchor explains
// the re-anchoring IDR better than the new one, and stranded dropped it — and
// its boundary with it, so the channel moved its map with no Interval (the
// stage logged five re-anchors and the sink opened four).
func TestAFastClockReanchorsBeforeItsLeadIsRefused(t *testing.T) {
	for _, shift := range snapOffsets {
		report := &recordingReporter{}
		options := videoOnly()
		options.PaceToArrival = true
		options.Report = report
		options.MaxLead = 3 * time.Second

		placed := runStage(t, arrivingLater(skewedVideoUnits(offsetBoundFrames, +900), shift), options)

		if boundaries := boundaryUnits(placed); len(boundaries) == 0 {
			t.Errorf("arrivals +%v: a +900 ppm clock accumulated 5 s of lead and the channel never re-anchored",
				shift)
		}
		if silent := unannouncedAnchors(placed); len(silent) != 0 {
			t.Errorf("arrivals +%v: %d anchor changes reached the output with no boundary, the first %s",
				shift, len(silent), silent[0])
		}
		if len(report.implausible) != 0 || len(report.unanchorable) != 0 {
			t.Errorf("arrivals +%v: a fast clock had %d units refused as implausible and %d as unanchorable",
				shift, len(report.implausible), len(report.unanchorable))
		}
		if missed := missedDeadlines(t, placed); len(missed) != 0 {
			t.Errorf("arrivals +%v: %d units arrived past their position's deadline, the first %s",
				shift, len(missed), missed[0])
		}
	}
}

// snapOffsets shift a fixture's arrivals across one 2 s segment, so the snap
// ADR-0002 hands the first anchor, and with it every later one, is drawn from
// the whole of [0, d) rather than from wherever stageEpoch happens to fall.
//
// 1.37 s is in the window a 10 ms sweep found at −900 ppm when the offset was
// read from the filter's first settle rather than from the anchor, without
// its lag: there the re-anchor came about 75 ms of drift late, and a snap
// within that of a whole segment put the slow clock's positions past their
// 2·d deadline (#609's review).
var snapOffsets = []time.Duration{0, 400 * time.Millisecond, 800 * time.Millisecond,
	1200 * time.Millisecond, 1370 * time.Millisecond, 1600 * time.Millisecond, 1900 * time.Millisecond}

// arrivingLater is units with every arrival stamp moved by shift.
func arrivingLater(units []api.MediaUnit, shift time.Duration) []api.MediaUnit {
	for i := range units {
		units[i].ArrivalTS = units[i].ArrivalTS.Add(shift)
	}
	return units
}

// unannouncedAnchors lists every placed unit whose anchor differs from the one
// before it with no boundary to say so: a map the sink was never told about,
// so no Interval opened for it.
func unannouncedAnchors(placed []GridUnit) []string {
	var silent []string
	for i := 1; i < len(placed); i++ {
		was, is := placed[i-1].Anchor, placed[i].Anchor
		if (was.PTS != is.PTS || !was.At.Equal(is.At)) && !placed[i].Boundary {
			silent = append(silent, fmt.Sprintf("unit %d, PTS %d", i, placed[i].Unit.PTS))
		}
	}
	return silent
}

// missedDeadlines lists every placed unit the packager would have found past a
// deadline (internal/packager's checkDeadline): one arriving after its own
// position's deadline, or one opening a later position after the deadline of
// the position it closes. A boundary closes the position before it by itself,
// so the unit carrying one is judged on its own position only.
func missedDeadlines(t *testing.T, placed []GridUnit) []string {
	t.Helper()
	deadline := func(unit GridUnit, segment int64) time.Time {
		trackGrid, err := unit.Grid.Track(VideoTimescale)
		if err != nil {
			t.Fatalf("the grid cannot express the video timescale: %v", err)
		}
		end := unit.Grid.InstantOf(trackGrid.PresentationStart(segment+1), VideoTimescale)
		return end.Add(time.Duration(DeadlineGraceSegments) * time.Duration(trackGrid.SegmentDuration) *
			time.Second / time.Duration(VideoTimescale))
	}
	var missed []string
	open := int64(-1)
	for i, unit := range placed {
		arrival := unit.Unit.ArrivalTS
		if late := arrival.Sub(deadline(unit, unit.Segment)); late > 0 {
			missed = append(missed, fmt.Sprintf("unit %d, %v past position %d's deadline", i, late, unit.Segment))
		} else if open >= 0 && unit.Segment != open && !unit.Boundary {
			if late := arrival.Sub(deadline(unit, open)); late > 0 {
				missed = append(missed, fmt.Sprintf("unit %d closed position %d %v past its deadline", i, open, late))
			}
		}
		open = unit.Segment
	}
	return missed
}

// TestAStallDeliveredAsABurstIsNotAClock is #609's review: the offset bound
// reads a smoothed drift, and a stall the receiver then catches up in a burst
// moves that reading by seconds although no clock moved. Before the rejection
// in observeSkew a 15 s stall re-anchored at 0 ppm, there and back, where main
// re-anchors nothing. A stall of 10, 15 or 30 s, at 0 ppm and on a slow clock
// that is nowhere near the bound, opens no Interval. The stall comes right
// after the slope is first measured, where a transient used to be doubled into
// the filter's lag, and again later.
func TestAStallDeliveredAsABurstIsNotAClock(t *testing.T) {
	const frames = 25 * 900
	for _, ppm := range []float64{0, -900} {
		for _, stall := range []time.Duration{10 * time.Second, 15 * time.Second, 30 * time.Second} {
			for _, from := range []int{2100, 9000} {
				units := skewedVideoUnits(frames, ppm)
				stalled := int(stall / (40 * time.Millisecond))
				caughtUp := units[from+stalled].ArrivalTS
				for i := from; i < from+stalled; i++ {
					// The whole stall arrives at once when it ends, in order.
					units[i].ArrivalTS = caughtUp.Add(time.Duration(i-from) * time.Microsecond)
				}

				options := videoOnly()
				options.PaceToArrival = true
				placed := runStage(t, units, options)
				if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
					t.Errorf("%+.0f ppm, a %v stall at frame %d delivered as a burst opened %d Intervals, want none",
						ppm, stall, from, len(boundaries))
				}
			}
		}
	}
}

// TestArrivalJitterDoesNotCarryAUnitPastItsDeadline is #609's margin. A unit's
// lateness is the snap residual plus the accumulated offset plus its own
// arrival jitter, so a bound at exactly one segment let a feed whose arrivals
// scatter by ±20 ms or ±70 ms finish a position past its 2·d deadline whenever
// the new anchor's snap sat within that jitter of a whole segment. The bound
// is one segment less the jitter the feed has shown (skew.margin). These are
// the phases a 2 ms sweep at −900 ppm found missing a deadline with no margin:
// 3 of 1000 at ±20 ms and 27 of 1000 at ±70 ms.
func TestArrivalJitterDoesNotCarryAUnitPastItsDeadline(t *testing.T) {
	cases := []struct {
		jitter time.Duration
		shifts []time.Duration
	}{
		{20 * time.Millisecond, []time.Duration{1386, 1402, 1414}},
		{70 * time.Millisecond, []time.Duration{1286, 1304, 1312, 1326, 1330, 1338, 1340, 1346, 1348, 1350, 1364, 1368}},
	}
	const frames = 25 * 2675 // one re-anchor at −900 ppm and two minutes past it
	for _, c := range cases {
		for _, ms := range c.shifts {
			shift := ms * time.Millisecond
			// Seeded by the shift's 2 ms step, as the sweep was.
			rng := rand.New(rand.NewPCG(uint64(ms/2), 7))
			units := arrivingLater(skewedVideoUnits(frames, -900), shift)
			for i := range units {
				units[i].ArrivalTS = units[i].ArrivalTS.Add(time.Duration((rng.Float64()*2 - 1) * float64(c.jitter)))
			}
			options := videoOnly()
			options.PaceToArrival = true
			placed := runStage(t, units, options)
			if len(boundaryUnits(placed)) == 0 {
				t.Errorf("±%v, arrivals +%v: the fixture never re-anchored", c.jitter, shift)
			}
			if missed := missedDeadlines(t, placed); len(missed) != 0 {
				t.Errorf("±%v, arrivals +%v: %d units arrived past their position's deadline, the first %s",
					c.jitter, shift, len(missed), missed[0])
			}
		}
	}
}

// TestTheFiltersLagIsReadNoFasterThanTheBand is the clamp on skew.perUnit
// (#609's review). The lag the offset bound adds back is driftSmoothing times
// the drift per unit, read across the open window; a transient just after the
// window opens is a large share of a short window and read that way doubles
// its effect on the offset. No clock inside the band moves the drift faster
// than maxCorrectablePPM, so neither may the lag.
func TestTheFiltersLagIsReadNoFasterThanTheBand(t *testing.T) {
	s, err := newStage(videoOnly())
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	grid, tracks, err := s.regrid(api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("regrid: %v", err)
	}
	s.grid, s.tracks = grid, tracks
	s.anchor = Anchor{PTS: 0, Timescale: MPEG2TSTimescale, At: stageEpoch}
	trackGrid := tracks["v720"]

	// A clock with no skew at all, and a hundred units 1.9 s late — under a
	// segment, so accepted — just after the window opens, so it is most of what
	// the window holds when the slope is first read.
	units := skewedVideoUnits(2*driftSmoothing+200, 0)
	opens := driftSmoothing + 50
	for i := opens; i < opens+100; i++ {
		units[i].ArrivalTS = units[i].ArrivalTS.Add(1900 * time.Millisecond)
	}
	limit := float64(videoStep) * maxCorrectablePPM / 1e6
	s.lastPlaced = map[api.TrackID]int64{}
	for _, unit := range units {
		s.observeSkew(unit, trackGrid)
		s.lastPlaced[unit.TrackID] = unit.DTS
		if sk := s.skews["v720"]; sk.rated && math.Abs(sk.perUnit) > limit {
			t.Fatalf("at DTS %d the lag read %.2f ticks a unit, past the band's %.2f",
				unit.DTS, sk.perUnit, limit)
		}
	}
	if !s.skews["v720"].rated {
		t.Fatal("the slope was never read, so this test asserts nothing about its clamp")
	}
}

// TestAFeedThisJitteryDoesNotReanchorAtZeroPPM is the cap on the margin (#609's
// final review). The offset is measured from one reading, the anchoring IDR's,
// whose own jitter can be as large as the margin; once the margin passed half a
// segment, the bound (a segment less the margin) fell below that error and a
// clock that never moved re-anchored on its jitter alone: ±0.9·d re-anchored 8
// times in 30 minutes and ±0.7·d 4. The margin is capped at half the bound, so
// the bound never drops below the largest error a seed can carry.
func TestAFeedThisJitteryDoesNotReanchorAtZeroPPM(t *testing.T) {
	const frames = 25 * 1800
	segment := 2 * time.Second
	for _, share := range []float64{0.9, 0.7} {
		jitter := time.Duration(share * float64(segment))
		rng := rand.New(rand.NewPCG(uint64(share*10), 7))
		units := skewedVideoUnits(frames, 0)
		for i := range units {
			units[i].ArrivalTS = units[i].ArrivalTS.Add(time.Duration((rng.Float64()*2 - 1) * float64(jitter)))
		}
		options := videoOnly()
		options.PaceToArrival = true
		placed := runStage(t, units, options)
		if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
			t.Errorf("a clock at 0 ppm with arrivals scattered by ±%v opened %d Intervals in 30 minutes, want none",
				jitter, len(boundaries))
		}
	}
}

// TestAStallWhileTheFilterIsAcquiringIsNotAClock is #707. The stall rejection
// in observeSkew applied only once the filter held a mean, so a stall in the
// first driftSmoothing units after an anchor was folded in, and the slope and
// the level read off it carried it: a 10 s stall moved the first re-anchor of
// a +900 ppm clock 0.3 s of offset earlier. Wherever in that first window the
// stall lands, the first re-anchor comes where it comes without one, within
// the feed's own jitter and a GOP of drift (the bound fires on the first GOP
// start past it).
func TestAStallWhileTheFilterIsAcquiringIsNotAClock(t *testing.T) {
	const ppm, jitter = 900.0, 20 * time.Millisecond
	gop := time.Duration(float64(50*40*time.Millisecond) * ppm / 1e6)
	firstOffset := func(stallAt int) time.Duration {
		units := skewedVideoUnits(offsetBoundFrames, ppm)
		if stallAt >= 0 {
			n := int(10 * time.Second / (40 * time.Millisecond))
			caught := units[stallAt+n].ArrivalTS
			for i := stallAt; i < stallAt+n; i++ {
				units[i].ArrivalTS = caught.Add(time.Duration(i-stallAt) * time.Microsecond)
			}
		}
		rng := rand.New(rand.NewPCG(3, 7))
		for i := range units {
			units[i].ArrivalTS = units[i].ArrivalTS.Add(time.Duration(rng.Float64() * float64(jitter)))
		}
		options := videoOnly()
		options.PaceToArrival = true
		boundaries := boundaryUnits(runStage(t, units, options))
		if len(boundaries) == 0 {
			t.Fatalf("stall at %d: the fixture never re-anchored", stallAt)
		}
		return time.Duration(float64(ticksDuration(boundaries[0].Unit.DTS, MPEG2TSTimescale)) * ppm / 1e6)
	}
	clean := firstOffset(-1)
	for _, at := range []int{100, 500, 1000} {
		if got := firstOffset(at); (got - clean).Abs() > jitter+gop {
			t.Errorf("a 10 s stall at unit %d moved the first re-anchor from %v of offset to %v", at, clean, got)
		}
	}
}
