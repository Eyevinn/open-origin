package timing

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: a sibling leg skewed early at an anchor (#1938): its IDR, presented
// up to half a frame before the reference's, opens the position the anchor
// opens, at stream start and at a re-anchor, as the cut rule opens one
// mid-anchor (user, 2026-11-12: "the stage owns it", at the same tolerance).

// TestASiblingIDRSkewedEarlyOpensThePositionAnAnchorOpens: the two shapes
// #1938 was found on (ORACLE_SEED=7), each with its sibling's skew under half
// a frame, lose no sibling position: neither the stream start's nor the
// re-anchor's opens on the leg's second frame.
func TestASiblingIDRSkewedEarlyOpensThePositionAnAnchorOpens(t *testing.T) {
	shape := func(rate api.Rational, gop int, d time.Duration, skew int64, stepAt int, step int64) timingshapes.Feed {
		return timingshapes.Feed{
			Family: "named", Source: timingshapes.MPEGTS, Rate: rate, Declared: true, GOP: gop, Segment: d,
			Frames: 12 * gop, Audio: true, Phase: 600 * time.Millisecond, StepAt: stepAt, Step: step,
			Legs: []timingshapes.Leg{{ID: timingshapes.V1080, Stepped: true},
				{ID: timingshapes.V540, Skew: skew, Stepped: true}},
		}
	}
	shapes := []timingshapes.Feed{
		shape(api.Rational{Num: 50, Den: 1}, 50, 2*time.Second, -445, -1, 0),
		shape(api.Rational{Num: 50, Den: 1}, 50, 2*time.Second, -445, 237, -32400),
		shape(api.Rational{Num: 24000, Den: 1001}, 24, 1001*time.Millisecond, -676, -1, 0),
		shape(api.Rational{Num: 24000, Den: 1001}, 24, 1001*time.Millisecond, -676, 137, -37537),
	}
	for _, f := range shapes {
		f.Name = fmt.Sprintf("%d/%d v540 skew %d step %d from f%d", f.Rate.Num, f.Rate.Den, f.Legs[1].Skew, f.Step, f.StepAt)
		t.Run(f.Name, func(t *testing.T) {
			r := runOracle(t, f)
			if r.fault != nil {
				t.Fatalf("faulted: %v", r.fault)
			}
			for _, leg := range f.Legs {
				if lost := lostPositions(r.placed, leg.ID); lost > 0 {
					t.Errorf("%s lost %d positions", leg.ID, lost)
				}
			}
		})
	}
}
