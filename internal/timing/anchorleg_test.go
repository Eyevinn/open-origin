package timing

import (
	"math/rand/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestTheBoundFollowsTheClockThatIsPlacing is #655. A two-leg ladder rides one
// −900 ppm encoder clock from two inputs, and the leg that anchored the channel
// is lost 200 s in while the other runs on — #349's shape, a channel left
// DEGRADED on its remaining legs. The offset bound and #169's escalation read
// the anchoring track only, and that track was set once, so both were off for
// the rest of the channel's life: no re-anchor in 93 minutes, and the remaining
// leg 5.65 s behind its arrival, past the 2·d deadline grace.
//
// The bound now follows the clock that is placing: the remaining leg's own
// offset re-anchors the channel, and no unit of it arrives past its position's
// deadline. With both legs up nothing changes.
func TestTheBoundFollowsTheClockThatIsPlacing(t *testing.T) {
	const frames = 25 * 5600
	for _, lost := range []time.Duration{0, 200 * time.Second} {
		v720 := skewedVideoUnits(frames, -900)
		v1080 := skewedVideoUnits(frames, -900)
		var units []api.MediaUnit
		for i := range v720 {
			v1080[i].TrackID = "v1080"
			v1080[i].ArrivalTS = v1080[i].ArrivalTS.Add(time.Millisecond)
			if lost == 0 || v720[i].ArrivalTS.Sub(stageEpoch) < lost {
				units = append(units, v720[i])
			}
			units = append(units, v1080[i])
		}
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
		options := videoOnly()
		options.Tracks["v1080"] = Track{Timescale: VideoTimescale, Video: true}
		options.PaceToArrival = true
		placed := runStage(t, units, options)

		var remaining []GridUnit
		for _, unit := range placed {
			if unit.Unit.TrackID == "v1080" {
				remaining = append(remaining, unit)
			}
		}
		if len(boundaryUnits(placed)) == 0 {
			t.Errorf("anchoring leg lost at %v (0 = never): a −900 ppm clock ran 93 minutes and the channel "+
				"never re-anchored", lost)
		}
		if missed := missedDeadlines(t, remaining); len(missed) != 0 {
			t.Errorf("anchoring leg lost at %v (0 = never): %d units of the remaining leg arrived past their "+
				"position's deadline, the first %s", lost, len(missed), missed[0])
		}
	}
}

// TestTwoLegsStampedPerFragmentDoNotTradeTheClock is #655's review. A leg whose
// receiver stamps whole fragments is silent between them for up to a
// fragment, and with fragments a whole segment long and a little jitter, that
// silence passed the one-segment line followClock first used for a lost leg:
// two co-clocked legs, both delivering, traded the channel's clock 145 times
// in an hour. Both deliver throughout here, so the clock stays where it is.
func TestTwoLegsStampedPerFragmentDoNotTradeTheClock(t *testing.T) {
	const frames = 25 * 3600
	options := videoOnly()
	options.Tracks["v1080"] = Track{Timescale: VideoTimescale, Video: true}
	options.PaceToArrival = true
	v720 := stampedPerFragment(skewedVideoUnits(frames, 0), 50, 50*time.Millisecond, 1)
	v1080 := stampedPerFragment(skewedVideoUnits(frames, 0), 50, 50*time.Millisecond, 2)
	for i := range v1080 {
		v1080[i].TrackID = "v1080"
	}
	units := append(v720, v1080...)
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range out {
		}
	}()
	traded, clock := 0, api.TrackID("")
	for _, unit := range units {
		if !s.forward(t.Context(), unit, out) {
			t.Fatal("the stage stopped")
		}
		if s.anchorTrack != clock {
			if clock != "" {
				traded++
			}
			clock = s.anchorTrack
		}
	}
	close(out)
	<-done
	if traded != 0 {
		t.Errorf("two legs delivering throughout traded the channel's clock %d times in an hour, want none", traded)
	}
}

// TestTheRemainingLegKeepsItsDeadlinesAfterAHandOff is #706. Two legs on one
// −900 ppm clock, each stamped per 2 s fragment; the one that anchored the
// channel is lost 200 s in, and followClock hands the clock to the other.
// The anchor was snapped from the lost leg's IDR, and where that IDR sat in
// its own delivery is not where the remaining leg's sits in its: the
// remaining leg's seed, taken on its own phase, was up to a fragment below the
// snap, and the bound let it fall that much further behind — 322 deadlines
// missed in an hour with the lost leg's IDR mid-delivery. At every one of the
// fragment's fifty phases for the lost leg's IDR, the remaining leg misses none.
func TestTheRemainingLegKeepsItsDeadlinesAfterAHandOff(t *testing.T) {
	const frames, frag = 25 * 3600, 50
	for phase := range frag {
		t.Run(strconv.Itoa(phase), func(t *testing.T) {
			t.Parallel()
			handOffAtPhase(t, frames, frag, phase)
		})
	}
}

// handOffAtPhase is one phase of the sweep above.
func handOffAtPhase(t *testing.T, frames, frag, phase int) {
	// A millisecond ahead, so it is the lost leg that anchors the channel.
	lost := stampedPerFragmentAt(arrivingLater(skewedVideoUnits(frames, -900), -time.Millisecond), frag, phase,
		50*time.Millisecond, 2)
	kept := stampedPerFragmentAt(skewedVideoUnits(frames, -900), frag, 0, 50*time.Millisecond, 1)
	var units []api.MediaUnit
	for i := range kept {
		kept[i].TrackID = "v1080"
		units = append(units, kept[i])
		if lost[i].ArrivalTS.Sub(stageEpoch) < 200*time.Second {
			units = append(units, lost[i])
		}
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	options := videoOnly()
	options.Tracks["v1080"] = Track{Timescale: VideoTimescale, Video: true}
	options.PaceToArrival = true
	placed := runStage(t, units, options)

	var remaining []GridUnit
	for _, unit := range placed {
		if unit.Unit.TrackID == "v1080" {
			remaining = append(remaining, unit)
		}
	}
	if len(boundaryUnits(placed)) == 0 {
		t.Errorf("lost leg's IDR at %d of %d: the channel never re-anchored", phase, frag)
	}
	if missed := missedDeadlines(t, remaining); len(missed) != 0 {
		t.Errorf("lost leg's IDR at %d of %d: %d units of the remaining leg missed their deadline, the first %s",
			phase, frag, len(missed), missed[0])
	}
}

// stampedPerFragmentAt is stampedPerFragment with the deliveries offset so the
// stream's first unit sits phase units into one (0: it opens one).
func stampedPerFragmentAt(units []api.MediaUnit, frag, phase int, jitter time.Duration, seed uint64) []api.MediaUnit {
	rng := rand.New(rand.NewPCG(seed, 7))
	start := 0
	if phase > 0 {
		start = phase - frag
	}
	for i := start; i < len(units); i += frag {
		lo, end := max(i, 0), min(i+frag, len(units))
		at := units[end-1].ArrivalTS.Add(time.Duration(rng.Int64N(int64(jitter) + 1)))
		for k := lo; k < end; k++ {
			units[k].ArrivalTS = at
		}
	}
	return units
}
