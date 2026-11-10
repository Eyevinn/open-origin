package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testsupport/timingshapes"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Concern: #1700's second shape, which law 4 found at 100,000 shapes: on a
// millisecond clock, misplaced read the lattice by the track's stamped frame
// step where the cut rule reads the grid's frame.

// earlyStep1700 is #1700's second shape: an early step of 1.2 frames from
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
// feed ran (#1700). The loss is the step's, within law 4, whatever the feed's
// length.
func TestAnAnchorOnAJitteredIDRLosesNoMoreOnALongerFeed(t *testing.T) {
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
