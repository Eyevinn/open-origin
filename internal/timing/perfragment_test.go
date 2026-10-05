package timing

import (
	"math/rand/v2"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// stampedPerFragment stamps every unit of each run of frag units with one
// arrival, the instant its last unit arrived plus a jitter drawn up to jitter
// — a receiver that delivers whole fragments, as internal/ingest's
// CMAF-Ingest door does.
func stampedPerFragment(units []api.MediaUnit, frag int, jitter time.Duration, seed uint64) []api.MediaUnit {
	rng := rand.New(rand.NewPCG(seed, 7))
	for i := 0; i < len(units); i += frag {
		end := min(i+frag, len(units))
		at := units[end-1].ArrivalTS.Add(time.Duration(rng.Int64N(int64(jitter) + 1)))
		for k := i; k < end; k++ {
			units[k].ArrivalTS = at
		}
	}
	return units
}

// TestPerFragmentStampingIsNotAClock is #700. A receiver that stamps a whole
// fragment with one arrival makes every reading of the arrival-minus-time drift
// ramp by up to a fragment across it: a sawtooth, which no clock is. The
// offset bound measured from the anchoring IDR's own reading — the bottom of
// that sawtooth — against a mean, so on a channel whose fragment is a whole
// segment it read half a segment of offset at 0 ppm, and the jitter margin
// capped at half a segment let that through: about 24 re-anchors an hour, each
// a discontinuity in both manifests. With fragments of half a segment and of a
// whole one, over 24 hours of media at 0 ppm, nothing re-anchors.
func TestPerFragmentStampingIsNotAClock(t *testing.T) {
	const day = 25 * 86400
	for _, frag := range []int{25, 50} {
		t.Run(time.Duration(frag*40*int(time.Millisecond)).String(), func(t *testing.T) {
			t.Parallel()
			units := stampedPerFragment(skewedVideoUnits(day, 0), frag, 50*time.Millisecond, uint64(frag))
			options := videoOnly()
			options.PaceToArrival = true
			placed := runStage(t, units, options)
			if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
				t.Errorf("a 0 ppm clock stamped per %d-frame fragment re-anchored %d times in 24 h, want none",
					frag, len(boundaries))
			}
		})
	}
}

// TestPerFragmentStampingStillBoundsARealClock is #700's other half: with the
// same stamping, a ±900 ppm clock still re-anchors once its offset passes the
// bound, and no unit arrives past its position's deadline.
func TestPerFragmentStampingStillBoundsARealClock(t *testing.T) {
	for _, frag := range []int{25, 50} {
		for _, ppm := range []float64{-900, +900} {
			units := stampedPerFragment(skewedVideoUnits(offsetBoundFrames, ppm), frag, 50*time.Millisecond, uint64(frag))
			options := videoOnly()
			options.PaceToArrival = true
			report := &recordingReporter{}
			options.Report = report
			placed := runStage(t, units, options)
			if len(boundaryUnits(placed)) == 0 {
				t.Errorf("%d-frame fragments, %+.0f ppm: 5 s of offset and the channel never re-anchored", frag, ppm)
			}
			if missed := missedDeadlines(t, placed); len(missed) != 0 {
				t.Errorf("%d-frame fragments, %+.0f ppm: %d units arrived past their position's deadline, the first %s",
					frag, ppm, len(missed), missed[0])
			}
			if len(report.implausible) != 0 {
				t.Errorf("%d-frame fragments, %+.0f ppm: %d units refused as implausible", frag, ppm, len(report.implausible))
			}
		}
	}
}

// TestAnIDRClosingADeliveryBatchIsAKnownEdgeOfTheBound pins #705, an edge of
// the bound the runbook lists rather than a defect this build fixes. When a
// receiver stamps a whole batch with one arrival and the IDR is the batch's
// last unit, its reading sits at the top of the ramp that stamping makes, and
// the slow side, measured from it, reads a clock at 0 ppm as half a segment
// behind: with 2 s batches on a 2 s grid it re-anchors every few minutes. No
// door produces that shape (the CMAF-Ingest door's batches open on their IDR,
// TestPerFragmentStampingIsNotAClock), so the decided slow-side rule stands.
// If this stops re-anchoring, the edge is gone and the runbook's list should
// say so; if a door starts producing the shape, this is the behaviour it gets.
func TestAnIDRClosingADeliveryBatchIsAKnownEdgeOfTheBound(t *testing.T) {
	const hour, batch = 25 * 3600, 50
	units := skewedVideoUnits(hour, 0)
	// Batches end on the IDR: units k*50-49 to k*50 share the arrival of k*50.
	for end := 0; end < len(units); end += batch {
		at := units[end].ArrivalTS
		for k := max(end-batch+1, 0); k <= end; k++ {
			units[k].ArrivalTS = at
		}
	}
	options := videoOnly()
	options.PaceToArrival = true
	if boundaries := boundaryUnits(runStage(t, units, options)); len(boundaries) == 0 {
		t.Error("an IDR closing a 2 s delivery batch no longer re-anchors a 0 ppm clock; the edge the runbook " +
			"lists under the bound (#705) is gone, so say so there")
	}
}
