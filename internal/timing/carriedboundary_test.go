package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASecondJumpWithinOneAudioLagLeavesTheCarriedAudioOnItsOwnAnchor is
// dev-2048: the reference steps at frame 90 and back at frame 120, two judged
// jumps one d apart, its audio 1.2 s behind, more than one d. At the second
// jump the audio was still in flight on the channel's first anchor, and the
// one that jump replaced, which had never placed it, took over the carry:
// the audio's first unit on that anchor moved onto it with no Boundary
// (law 2), and the audio arriving between the jumps, which that anchor maps
// below its own boundary, was dropped. The audio stays on the anchor that
// carried it until the anchor in force places it, Boundary and all, with no
// invariant broken on the way.
func TestASecondJumpWithinOneAudioLagLeavesTheCarriedAudioOnItsOwnAnchor(t *testing.T) {
	for _, step := range []int64{1400, -1400} {
		for _, clock := range []int64{0, 90} {
			for _, reorder := range []int{0, 2} {
				for _, stepAudio := range []bool{false, true} {
					j := map[int]int64{}
					for n := 120; n < 300; n++ {
						j[n] = -step
					}
					feed := timingshapes.Feed{Family: "step", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 30000, Den: 1001},
						Declared: true, GOP: 30, Segment: 1001 * time.Millisecond, Frames: 300,
						Legs:   []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true, Jitter: j}},
						StepAt: 90, Step: step, Phase: 339 * time.Millisecond, Clock: clock, Reorder: reorder,
						Audio: true, StepAudio: stepAudio, AudioLead: -1200 * time.Millisecond}
					shape := []any{"step", step, "clock", clock, "reorder", reorder, "stepAudio", stepAudio}
					r := runOracle(t, feed, func(o *StageOptions) { o.TimingInvariants = true })
					if r.fault != nil {
						t.Fatalf("%v: %s", shape, r.fault)
					}
					if why := boundaryOnEveryMove(r); why != "" {
						t.Errorf("%v: law 2: %s; %s", shape, why, verdict(r))
					}
					for id, n := range r.report.invariants {
						if n > 0 {
							t.Errorf("%v: invariant %s broken %d times", shape, id, n)
						}
					}
				}
			}
		}
	}
}
