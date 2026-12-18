package timing

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is #727: a timestamp corrupted by less than the 60 s
// plausibility clamp. On a feed with two timestamps per unit (B-frames, a PES
// carrying a DTS) a flipped PTS over an intact DTS read as a continuation; on
// a feed with one (DTS = PTS) the flip moved both, was held on its own step
// and released by the next unit onto the anchor it had failed. Either way the
// unit was placed positions off, uncounted, and a forward one held its track
// in the pacer behind it. Both shapes are now counted on
// open_origin_pts_implausible_total and the unit dropped.

// flipFeed is 120 s of 25 fps video with a 2 s GOP from a 33-bit-sized base,
// so a flip of any bit up to 32 either way stays a valid timestamp. twoTimes
// keeps PTS four frames ahead of DTS, as a B-frame feed's PES carries both;
// otherwise PTS equals DTS. The flipped unit carries a one-byte payload so it
// can be told apart after its own timestamps no longer can.
func flipFeed(twoTimes bool, flip func(*api.MediaUnit)) []api.MediaUnit {
	const base = int64(1) << 32
	units := skewedVideoUnits(3000, 0)
	for i := range units {
		if !twoTimes {
			units[i].PTS = units[i].DTS
		}
		units[i].PTS += base
		units[i].DTS += base
	}
	if flip != nil {
		units[flipAt].Payload = []byte{1}
		flip(&units[flipAt])
	}
	return units
}

const flipAt = 1500

// flipOutcome is what a flip run produced: each emitted unit's stage clock
// when it came out, keyed by DTS (the flipped unit's apart), and the counters.
type flipOutcome struct {
	released    map[int64]time.Time
	flipped     bool
	implausible int
	emitted     int
}

func runFlip(t *testing.T, units []api.MediaUnit, paced bool) flipOutcome {
	t.Helper()
	options := videoOnly()
	options.PaceToArrival = paced
	return runFlipWith(t, units, options)
}

func runFlipWith(t *testing.T, units []api.MediaUnit, options StageOptions) flipOutcome {
	t.Helper()
	options.Classification = issue233Policy()
	report := &recordingReporter{}
	options.Report = report
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit, len(units))
	o := flipOutcome{released: map[int64]time.Time{}}
	collect := func() {
		for len(out) > 0 {
			placed := <-out
			o.emitted++
			if len(placed.Unit.Payload) == 1 {
				o.flipped = true
				continue
			}
			o.released[placed.Unit.DTS] = s.arrived
		}
	}
	for _, unit := range units {
		if !s.forward(t.Context(), unit, out) {
			t.Fatal("the stage stopped")
		}
		collect()
	}
	s.flush(t.Context(), out)
	collect()
	o.implausible = len(report.implausible)
	return o
}

// TestATimestampCorruptedUnderTheClampIsCountedAndDropped is #727's matrix:
// every PTS bit from 14 to 32, forward and backward, on both stream shapes,
// paced and unpaced. A flip outside (−d, d) of its own DTS (two timestamps) or
// past DriftTolerance (one timestamp) is counted implausible once and dropped,
// and no other unit is released later than in the control. A flip inside the
// bound is placed as before.
func TestATimestampCorruptedUnderTheClampIsCountedAndDropped(t *testing.T) {
	t.Parallel()
	const (
		reorder   = 4 * videoStep
		segment   = 2 * MPEG2TSTimescale
		tolerance = MPEG2TSTimescale // issue233Policy's DriftTolerance
	)
	for _, twoTimes := range []bool{true, false} {
		for _, paced := range []bool{true, false} {
			control := runFlip(t, flipFeed(twoTimes, nil), paced)
			if control.implausible != 0 {
				t.Fatalf("twoTimes=%t paced=%t: the control counted %d implausible", twoTimes, paced, control.implausible)
			}
			for bit := 14; bit <= 32; bit++ {
				for _, dir := range []int64{+1, -1} {
					if bit == 32 && dir > 0 {
						// Past 2^33 from the fixture's 2^32 base: no 33-bit
						// timestamp carries it.
						continue
					}
					shift := dir * (int64(1) << bit)
					name := fmt.Sprintf("twoTimes=%t/paced=%t/bit=%d/dir=%+d", twoTimes, paced, bit, dir)
					t.Run(name, func(t *testing.T) {
						got := runFlip(t, flipFeed(twoTimes, func(u *api.MediaUnit) {
							u.PTS += shift
							if !twoTimes {
								u.DTS = u.PTS
							}
						}), paced)
						corrupt := magnitude(shift) > tolerance
						if twoTimes {
							corrupt = magnitude(reorder+shift) >= segment
						}
						if !corrupt {
							if !got.flipped || got.implausible != 0 {
								t.Errorf("a flip of %v inside the bound: emitted %t, counted %d implausible; "+
									"want it placed as before and nothing counted",
									ticksDuration(shift, MPEG2TSTimescale), got.flipped, got.implausible)
							}
							return
						}
						if got.flipped || got.implausible != 1 {
							t.Errorf("a flip of %v: emitted %t, counted %d implausible; want it dropped and counted once",
								ticksDuration(shift, MPEG2TSTimescale), got.flipped, got.implausible)
						}
						if got.emitted != control.emitted-1 {
							t.Errorf("%d units emitted, want the control's %d less the flipped one",
								got.emitted, control.emitted)
						}
						for dts, at := range got.released {
							if want, seen := control.released[dts]; seen && at.After(want) {
								t.Errorf("the unit at DTS %d was released %v later than in the control: "+
									"something held it behind the flip", dts, at.Sub(want))
								break
							}
						}
					})
				}
			}
		}
	}
}

// TestADecodeTimestampCorruptedOnABFrameFeedIsCountedOnce is the probe case
// #727 names and did not measure: a DTS flipped under an intact PTS, on a
// feed with two timestamps. Past a segment either way, PTS − DTS leaves
// (−d, d) and offsetImplausible drops it; backward by less than a segment it
// is held as a replay and releaseConcealed drops it as a lone outlier. Either
// way it is counted once. Forward by less than a segment it is inside the
// symmetric bound and placed, the accepted edge (user, 2026-10-07).
func TestADecodeTimestampCorruptedOnABFrameFeedIsCountedOnce(t *testing.T) {
	t.Parallel()
	for _, paced := range []bool{true, false} {
		for _, shift := range []int64{1 << 17, 1 << 20, -(1 << 17), -(1 << 20)} {
			t.Run(fmt.Sprintf("paced=%t/shift=%v", paced, ticksDuration(shift, MPEG2TSTimescale)), func(t *testing.T) {
				got := runFlip(t, flipFeed(true, func(u *api.MediaUnit) { u.DTS += shift }), paced)
				if shift == 1<<17 {
					if !got.flipped || got.implausible != 0 {
						t.Errorf("a DTS %v ahead, inside the bound: emitted %t, counted %d; want it placed, uncounted",
							ticksDuration(shift, MPEG2TSTimescale), got.flipped, got.implausible)
					}
					return
				}
				if got.flipped || got.implausible != 1 {
					t.Errorf("a DTS flipped by %v: emitted %t, counted %d implausible; want it dropped and counted once",
						ticksDuration(shift, MPEG2TSTimescale), got.flipped, got.implausible)
				}
			})
		}
	}
}

// TestAnOutlierInARunThatDidNotCorroborateIsCounted: a lone one-timestamp
// outlier opens a run, and the units after it are held too, late arrivals on
// their own timeline flagged by the demux, so the run reaches the debounce,
// does not corroborate, and is concealed as a whole. That release placed the
// outlier positions off, uncounted, as before #727; every concealing release
// now refuses its outliers.
func TestAnOutlierInARunThatDidNotCorroborateIsCounted(t *testing.T) {
	t.Parallel()
	units := flipFeed(false, func(u *api.MediaUnit) { u.PTS += 5 * MPEG2TSTimescale; u.DTS = u.PTS })
	for i := flipAt + 1; i <= flipAt+7; i++ {
		units[i].ArrivalTS = units[i].ArrivalTS.Add(5 * time.Second)
		units[i].Discontinuity = true
	}
	got := runFlip(t, units, false)
	if got.flipped || got.implausible != 1 {
		t.Errorf("the outlier in a concealed run: emitted %t, counted %d implausible; want it dropped and counted once",
			got.flipped, got.implausible)
	}
	for i := flipAt + 1; i <= flipAt+7; i++ {
		if _, out := got.released[units[i].DTS]; !out {
			t.Errorf("the late unit at DTS %d, its own timeline intact, was not placed", units[i].DTS)
		}
	}
}

// TestAStretchReDeliveredFromBehindIsNotCounted: a relay or an SRT reconnect
// sends again, 1.5 s back, five units it had sent, and the feed carries on.
// Those are honest duplicates on the timeline already placed, refused one
// layer down by the packager's settled-position guard, and no corrupt
// timestamp: nothing is counted implausible.
func TestAStretchReDeliveredFromBehindIsNotCounted(t *testing.T) {
	t.Parallel()
	units := flipFeed(false, nil)
	var again []api.MediaUnit
	for i := flipAt - 37; i < flipAt-32; i++ {
		u := units[i]
		u.ArrivalTS = units[flipAt].ArrivalTS
		again = append(again, u)
	}
	units = append(units[:flipAt:flipAt], append(again, units[flipAt:]...)...)
	if got := runFlip(t, units, false); got.implausible != 0 {
		t.Errorf("a stretch re-delivered from 1.5 s back counted %d implausible, want none", got.implausible)
	}
}

// TestAnOutliersParameterSetsGoForward: a refused outlier's parameter sets go
// to the next unit emitted after it in decode order (drop, carry), never to a
// held unit before it. Dropping the outliers out of the run before releasing
// it handed them to an earlier unit.
func TestAnOutliersParameterSetsGoForward(t *testing.T) {
	t.Parallel()
	sets := &api.ParamSets{Codec: "avc1", Records: [][]byte{{0x67, 0x64}, {0x68, 0xee}}}
	units := flipFeed(false, func(u *api.MediaUnit) {
		u.PTS += 5 * MPEG2TSTimescale
		u.DTS = u.PTS
		u.ParamSets = sets
		u.RandomAccess = false
	})
	// The unit before the outlier is held too: flagged and late, its own
	// timeline intact.
	units[flipAt-1].ArrivalTS = units[flipAt-1].ArrivalTS.Add(5 * time.Second)
	units[flipAt-1].Discontinuity = true

	// Inband carriage, so the epoch alone does not decide the run (classify's
	// Reconfigured) and the outlier is released with the unit before it.
	options := videoOnly()
	options.Classification = issue233Policy()
	options.Classification.InbandParamSets = true
	placed := runStage(t, units, options)
	for _, p := range placed {
		if p.Unit.ParamSets != sets {
			continue
		}
		if p.Unit.DTS < units[flipAt].DTS-5*MPEG2TSTimescale {
			t.Errorf("the outlier's parameter sets rode on the unit at DTS %d, before it in decode order", p.Unit.DTS)
		}
		return
	}
	t.Error("the outlier's parameter sets reached no emitted unit")
}
