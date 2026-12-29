package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The step re-anchor and the drift margin (ADR-0008's step tolerance): what a
// drifting clock is told apart from. Nothing here corrects a drifting clock;
// ADR-0008's 2026-10-12 addendum removed that.

// skewedVideoUnits is one video track whose source clock runs fast (positive
// ppm) or slow (negative) against the node's clock: the DTS steps are exactly
// one frame duration, and the arrival stamps are the wall-clock instants a
// feeder pacing at that skew would deliver them at.
//
// This is the shape test/tsfeed.py --ppm produces and the only shape that
// reproduces a clock skew at all: drift is measured against arrival (stage.go's
// drift), so a fast source clock is the same timestamps delivered sooner in
// wall time and never a rewritten PTS (the build's choice, dev-1254).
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

// TestAStepPastTheDriftToleranceStillReanchors is TIME-8 beside TIME-5: a
// clock that is merely fast or slow is let lead or lag, and a step past
// DriftTolerance is not that. `anomalous` keeps both halves of its rule and
// its magnitudes, the run is held as evidence, classify returns re-anchor, and
// exactly one Interval opens, because a step of seconds is not a clock that is
// slightly fast.
//
// The verdict itself is byte-for-byte the one
// testdata/TestTheClassifyDecisionTableIsAGolden records for a corroborated
// run: this test asserts the stage still reaches it.
func TestAStepPastTheDriftToleranceStillReanchors(t *testing.T) {
	t.Parallel()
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
	options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: tolerance, Debounce: 3}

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

// TestTheDriftMarginIsOneSidedBecauseItsArgumentIs is dev-198.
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
// encode's own audio for the position below it was refused (dev-186, measured as a
// 3-in-20 failure of TestAResolutionChangeKeepsBothProtocolsContinuous).
//
// The judgement is taken on a track with nothing placed, which is dev-186's own
// shape rather than one invented for it: breakAnchor clears lastPlaced, so the
// first unit after a re-anchor is judged on the anchor alone (dev-184) and the
// margin is the whole of the rule.
//
// Both directions are asserted, because this is a narrowing and the cost of
// overdoing it is already priced: a margin of d/2 behind reads a perfectly
// healthy Interval as anomalous whenever the snap rounded down by more than half
// a segment, which is half the time.
func TestTheDriftMarginIsOneSidedBecauseItsArgumentIs(t *testing.T) {
	t.Parallel()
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
		{"ahead, by what dev-186 measured", 2558 * time.Millisecond, true},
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

// unanchoredTrack is a stage with a grid, an anchor and nothing placed: the
// state breakAnchor leaves a non-anchoring track in, where `anomalous` has no
// step to read and its margin decides alone (dev-184).
func unanchoredTrack(t *testing.T, tolerance time.Duration) (*stage, TrackGrid) {
	t.Helper()

	options := videoOnly()
	options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: tolerance, Debounce: 3}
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
