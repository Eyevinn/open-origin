package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: dev-1700's two shapes, which law 4 found at 100,000 shapes, both on a
// millisecond clock with the reference stepped: the band's hold running out
// before the reference's unit of the same instant could move the map, and
// misplaced reading the lattice by the track's stamped frame step where the
// cut rule reads the grid's frame.

// ladderStep1700 is dev-1700's first shape: three legs stepped together by just
// under a frame, mid-GOP, the siblings skewed a quarter frame late, on a
// truncated millisecond clock at a GOP of d (timingshapes.Named carries it).
func ladderStep1700() timingshapes.Feed {
	return timingshapes.Feed{
		Family: "ladder", Source: timingshapes.MPEGTS, Clock: 90, Rate: api.Rational{Num: 24, Den: 1}, Declared: true,
		GOP: 48, Segment: 2 * time.Second, Frames: 480, Phase: 619 * time.Millisecond,
		Legs: []timingshapes.Leg{
			{ID: timingshapes.V1080, Stepped: true},
			{ID: timingshapes.V720, Skew: 1030, Stepped: true},
			{ID: timingshapes.V540, Skew: 1017, Stepped: true},
		},
		Audio: true, StepAt: 219, Step: 3723, StepAudio: true,
	}
}

// TestASiblingAtTheHoldsLastInstantLosesTheSamePositionsInEveryArrivalOrder:
// the reference's late step under a frame re-anchors on its next IDR, one GOP
// of d after the IDR that showed it, the very instant the siblings' band holds
// reach a segment. A sibling whose unit of that instant arrived before the
// reference's ran its hold out on the old map and was refused until its next
// keyframe, a position more than a sibling arriving after it lost, past law
// 4's allowance (dev-1700).
func TestASiblingAtTheHoldsLastInstantLosesTheSamePositionsInEveryArrivalOrder(t *testing.T) {
	f := ladderStep1700()
	var first []api.TrackID
	var want map[api.TrackID][]int64
	for _, order := range arrivalOrders([]api.TrackID{timingshapes.V1080, timingshapes.V720, timingshapes.V540}) {
		f.Order = order
		r := runOracle(t, f)
		intervals := len(boundaryUnits(r.placed))
		lost := r.positionsLost()
		for track, positions := range lost {
			if allowed := intervals * perInterval(r.feed, track); len(positions) > allowed {
				t.Errorf("order %v: %s lost %v, law 4 allows %d (%s)", order, track, positions, allowed, verdict(r))
			}
		}
		if want == nil {
			first, want = order, lost
			continue
		}
		for track, positions := range lost {
			if !slices.Equal(positions, want[track]) {
				t.Errorf("order %v: %s lost %v, in order %v %v", order, track, positions, first, want[track])
			}
		}
	}
}

// earlyStep1700 is dev-1700's second shape: an early step of 1.2 frames from
// inside a GOP, the IDR that confirms it jittered late by just under half a
// frame, which the rounded millisecond clock takes past half a frame against
// the IDRs after it (timingshapes.Named carries it at 120 frames).
func earlyStep1700(frames int) timingshapes.Feed {
	return timingshapes.Feed{
		Family: "step", Source: timingshapes.MPEGTS, Clock: 90, Round: true,
		Rate: api.Rational{Num: 24000, Den: 1001}, Declared: true,
		GOP: 12, Segment: 1001 * time.Millisecond, Frames: frames, Phase: 741 * time.Millisecond,
		Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true, Jitter: map[int]int64{60: 1876}}},
		Audio: true, StepAt: 42, Step: -4504, StepAudio: true,
	}
}

// TestAnAnchorOnAJitteredIDRLosesNoMoreOnALongerFeed: anchored on an IDR the
// millisecond clock stamped past half a frame late of the IDRs after it, every
// later IDR sat more than half a frame early, so the cut rule put it in the
// position before, and misplaced, reading half the stamped step (3,780 ticks),
// read it as on the lattice: each later position was lost for as long as the
// feed ran (dev-1700). The loss is the step's, within law 4, whatever the feed's
// length.
func TestAnAnchorOnAJitteredIDRLosesNoMoreOnALongerFeed(t *testing.T) {
	t.Parallel()
	short, long := runOracle(t, earlyStep1700(120)), runOracle(t, earlyStep1700(360))
	for _, r := range []oracleRun{short, long} {
		intervals := len(boundaryUnits(r.placed))
		for track, lost := range r.positionsLost() {
			if allowed := intervals * perInterval(r.feed, track); len(lost) > allowed {
				t.Errorf("%d frames: %s lost %v, law 4 allows %d (%s)", r.feed.Frames, track, lost, allowed, verdict(r))
			}
		}
	}
	if s, l := short.positionsLost()[timingshapes.V720], long.positionsLost()[timingshapes.V720]; !slices.Equal(s, l) {
		t.Errorf("lost %v over 120 frames and %v over 360", s, l)
	}
}
