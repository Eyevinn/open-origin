package timingshapes

import (
	"iter"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The bound of the cut rule's exhaustive check (decision 23; the study's
// formal/SKILL.md, "The bound"): 25 fps on a 90 kHz clock, an IDR every 50
// frames, d = 2 s, eight GOPs, arrival nominal plus 50 ms. GOPs 0 to 2 are
// warm-up, 3 to 5 are where shapes act, 6 and 7 the tail that shows what a shape
// left behind.
const (
	boundFrame  = int64(3600)
	boundHalf   = boundFrame / 2
	boundGOP    = 50
	boundFrames = boundGOP * 8

	// BoundedCount is how many shapes Bounded yields: 7^6 jitter, 3,528 step
	// and 1,176 hole shapes.
	BoundedCount = 117649 + 3528 + 1176
)

// BoundLevels are the offsets a jittered frame takes in the bound: both edges
// of the contract's half frame, a quarter frame, one tick, and none.
var BoundLevels = []int64{-boundHalf, -boundHalf / 2, -1, 0, 1, boundHalf / 2, boundHalf}

// BoundJudged are the IDRs the bound's shapes act on (GOPs 3, 4 and 5).
var BoundJudged = []int{3 * boundGOP, 4 * boundGOP, 5 * boundGOP}

// boundFeed is the bound's feed with nothing done to it. Its arrivals are the
// harness's: stageEpoch (Epoch + 600 ms) plus 50 ms.
func boundFeed(family string) Feed {
	return Feed{
		Family: family, Source: MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
		GOP: boundGOP, Segment: 2 * time.Second, Frames: boundFrames,
		Legs: []Leg{{ID: V720}}, StepAt: -1, Phase: 650 * time.Millisecond,
	}
}

// StepIDR is the IDR a persisting shift first reaches: the jump's own IDR.
func (f Feed) StepIDR() int { return (f.StepAt + f.GOP - 1) / f.GOP * f.GOP }

// Bounded yields every shape of the bound, in the harness's order.
func Bounded() iter.Seq[Feed] {
	return func(yield func(Feed) bool) {
		// Jitter: every level on every judged IDR and on the frame after it.
		var slots []int
		for _, idr := range BoundJudged {
			slots = append(slots, idr, idr+1)
		}
		levels := make([]int, len(slots))
		for {
			jitter := map[int]int64{}
			for i, slot := range slots {
				if level := BoundLevels[levels[len(slots)-1-i]]; level != 0 {
					jitter[slot] = level
				}
			}
			feed := boundFeed("jitter")
			feed.Legs[0].Jitter = jitter
			if !yield(feed) {
				return
			}
			i := 0
			for ; i < len(levels); i++ {
				if levels[i]++; levels[i] < len(BoundLevels) {
					break
				}
				levels[i] = 0
			}
			if i == len(levels) {
				break
			}
		}

		// Steps: a persisting shift starting on a judged IDR or mid-GOP before
		// it, every small level and three beyond half a frame, with every level
		// of jitter on the IDR after the jump's and its next frame.
		steps := []int64{-3 * boundFrame / 2, -boundFrame, -boundHalf - 1, boundHalf + 1, boundFrame, 3 * boundFrame / 2}
		for _, level := range BoundLevels {
			if level != 0 {
				steps = append(steps, level)
			}
		}
		for _, idr := range BoundJudged {
			for _, at := range []int{idr, idr - boundGOP/2} {
				for _, step := range steps {
					for _, a := range BoundLevels {
						for _, b := range BoundLevels {
							feed := boundFeed("step")
							feed.StepAt, feed.Step = at, step
							feed.Legs[0].Stepped = true
							next := feed.StepIDR() + boundGOP
							jitter := map[int]int64{}
							if a != 0 {
								jitter[next] = a
							}
							if b != 0 {
								jitter[next+1] = b
							}
							feed.Legs[0].Jitter = jitter
							if !yield(feed) {
								return
							}
						}
					}
				}
			}
		}

		// Holes: every run of missing frames inside GOP 3 that keeps both IDRs.
		for first := BoundJudged[0] + 1; first < BoundJudged[0]+boundGOP; first++ {
			for count := 1; first+count < BoundJudged[0]+boundGOP; count++ {
				feed := boundFeed("hole")
				feed.Hole = [2]int{first, count}
				if !yield(feed) {
					return
				}
			}
		}
	}
}
