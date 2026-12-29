package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAStepNearAFrameOnACutClockHoldsEveryLaw is dev-2028's red draw: 24 fps cut
// to a truncated millisecond clock, stepped back 3,732 ticks at frame 61, with
// IDR 84 jittered half a frame late. Cut, that IDR sits 1,890 ticks off the
// lattice, 15 past half a frame, where uncut it sits 1,857 off, within it:
// misplaced re-anchored on the jitter, the next two IDRs sat as far off the new
// anchor, mid-position, and one more position was lost than law 4 allows a
// step short of a frame. The second feed is the other side of that window,
// from the 100,000-shape draw: at 30 fps IDR 180 sits 1,567 ticks off the
// lattice before the cut, under a quantum past half a frame (1,500). Its own
// jitter, 910, is under half a frame, so the later IDRs sit within half a frame
// of it and the run must re-anchor there, or one more position is lost.
func TestAStepNearAFrameOnACutClockHoldsEveryLaw(t *testing.T) {
	for _, f := range []timingshapes.Feed{
		{Family: "step", Source: 90000, Clock: 90, Rate: api.Rational{Num: 24, Den: 1},
			Declared: true, GOP: 12, Segment: time.Second, Frames: 120,
			Legs:   []timingshapes.Leg{{ID: "v720", Stepped: true, Jitter: map[int]int64{84: 1875, 85: 1560}}},
			StepAt: 61, Step: -3732, Phase: 984 * time.Millisecond},
		{Family: "step", Source: 90000, Clock: 90, Round: true, Rate: api.Rational{Num: 30, Den: 1},
			Declared: true, GOP: 30, Segment: time.Second, Frames: 300,
			Legs:   []timingshapes.Leg{{ID: "v720", Stepped: true, Jitter: map[int]int64{180: 910, 181: -923}}},
			StepAt: 135, Step: -2477, Phase: 189 * time.Millisecond},
	} {
		r := runOracle(t, f)
		if len(r.placed) == 0 {
			t.Fatalf("%s: nothing placed (fault %v)", f, r.fault)
		}
		for _, law := range oracleLaws {
			if law.applies(f) {
				if v := law.holds(t, r); len(v) > 0 {
					t.Errorf("%s: law %s: %v (lost %v)", f, law.name, v, r.positionsLost())
				}
			}
		}
	}
}

// TestAnIDRTheCutCannotHaveMovedReanchorsOnItself bounds dev-2028's window to
// where the cut can have carried an IDR past half a frame. At 30 fps a step of
// +1,567 ticks that starts at IDR 100 leaves the run on the lattice up to it,
// so the IDR's offset is the step's. At 25 fps on an exact 90 kHz clock, every
// stamp a whole number of milliseconds (as an mpegts origin of 63,000 or
// 126,000 leaves them), half a frame is a whole number of quanta, so no cut
// moved IDR 100, 1,890 ticks off. Either way the IDR re-anchors on itself.
func TestAnIDRTheCutCannotHaveMovedReanchorsOnItself(t *testing.T) {
	for _, f := range []timingshapes.Feed{
		{Family: "step", Source: 90000, Clock: 90, Round: true, Rate: api.Rational{Num: 30, Den: 1},
			Declared: true, GOP: 20, Segment: time.Second, Frames: 300,
			Legs:   []timingshapes.Leg{{ID: "v720", Stepped: true}},
			StepAt: 100, Step: 1567, Phase: 189 * time.Millisecond},
		{Family: "step", Source: 90000, Rate: api.Rational{Num: 25, Den: 1},
			Declared: true, GOP: 25, Segment: time.Second, Frames: 250,
			Legs:   []timingshapes.Leg{{ID: "v720", Stepped: true, Jitter: map[int]int64{100: 1890}}},
			StepAt: 61, Step: -3780, Phase: 984 * time.Millisecond},
	} {
		r := runOracle(t, f)
		var at []int
		for _, gu := range r.placed {
			if gu.Boundary && gu.Unit.TrackID == f.Reference() {
				at = append(at, r.of[keyOf(gu.Unit)].Frame)
			}
		}
		if len(at) == 0 || at[0] != 100 {
			t.Errorf("%s: the reference re-anchored at frames %v, want first on IDR 100", f, at)
		}
	}
}
