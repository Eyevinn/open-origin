package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: where the stage stops for want of a rate name (dev-1873): heldToName's
// count against DefaultMaxHeld decides whether a ladder starts, by leg count,
// audio codec and rate, and HeldToNameRate judges it at the slowest rate the
// clock waits for. internal/config's ratenaming_test.go holds the loader's refusal that
// falls at the same place.

// TestHeldToNameRateIsWhereTheStageStops is dev-1873: a ladder on a millisecond
// clock at a ×1001 rate starts exactly when heldToName's count fits under
// DefaultMaxHeld. Three legs and four AAC tracks at 29.97 fps hold 556 and
// stop before any unit is placed; three AAC tracks hold 462 and start. At
// 23.976 fps, the slowest rate the clock waits maxRateSteps for, three AAC
// tracks hold 532 and stop, which is why the loader judges a channel at that
// rate (internal/config's checkRateNaming), and two hold 415 and start. An
// AC-3 frame is 1536 samples, so four AC-3 tracks hold 493 and start where
// four AAC tracks would not, and five hold 572 and stop. Every
// leg has its IDR at frame 0 and the reference is the first, so no start wait
// is in it: the bound is the naming's alone.
func TestHeldToNameRateIsWhereTheStageStops(t *testing.T) {
	for _, c := range []struct {
		rate            api.Rational
		video, aac, ac3 int
		held            int64
	}{
		{api.Rational{Num: 30000, Den: 1001}, 3, 4, 0, 556},
		{api.Rational{Num: 30000, Den: 1001}, 3, 3, 0, 462},
		{api.Rational{Num: 24000, Den: 1001}, 3, 3, 0, 532},
		{api.Rational{Num: 24000, Den: 1001}, 3, 2, 0, 415},
		{api.Rational{Num: 24000, Den: 1001}, 3, 0, 4, 493},
		{api.Rational{Num: 24000, Den: 1001}, 3, 0, 5, 572},
	} {
		t.Run(fmt.Sprintf("%dv+%daac+%dac3 at %d/%d", c.video, c.aac, c.ac3, c.rate.Num, c.rate.Den), func(t *testing.T) {
			held := heldToName(c.rate, c.video, c.aac, c.ac3)
			if held != c.held {
				t.Errorf("heldToName = %d, want %d", held, c.held)
			}
			if fits, started := held < DefaultMaxHeld, millisecondLadderStarts(t, c.rate, c.video, c.aac, c.ac3); started != fits {
				t.Errorf("the stage started = %v, but heldToName's %d against MaxHeld %d says %v",
					started, held, DefaultMaxHeld, fits)
			}
		})
	}
}

// TestHeldToNameRateJudgesAtTheSlowestRateTheClockWaitsFor: on a millisecond
// clock 25 and 50 fps step a whole 40 and 20 ms and are named in two steps,
// so the slowest rate it waits maxRateSteps for is 24000/1001; a clock on
// which every broadcast rate steps whole waits for none.
func TestHeldToNameRateJudgesAtTheSlowestRateTheClockWaitsFor(t *testing.T) {
	held, rate, ok := HeldToNameRate(FLVTimescale, 3, 4, 0)
	if want := (api.Rational{Num: 24000, Den: 1001}); !ok || rate != want || held != heldToName(want, 3, 4, 0) {
		t.Errorf("HeldToNameRate(1000 Hz) = %d, %d/%d, %v; want %d at %d/%d",
			held, rate.Num, rate.Den, ok, heldToName(want, 3, 4, 0), want.Num, want.Den)
	}
	if _, _, ok := HeldToNameRate(VideoTimescale, 3, 4, 0); ok {
		t.Errorf("HeldToNameRate(%d Hz) judged a rate, want none: every broadcast rate steps whole on it", VideoTimescale)
	}
}

// millisecondLadderStarts feeds the stage video legs, aac AAC and ac3 AC-3 tracks at
// rate on a millisecond clock, paced, every leg with an IDR at frame 0 and
// every 15 frames, and reports whether it placed a unit before it stopped.
func millisecondLadderStarts(t *testing.T, rate api.Rational, video, aac, ac3 int) bool {
	t.Helper()
	options := ladderTracks()
	options.SourceTimescale = FLVTimescale
	options.SegmentDuration = 2002 * VideoTimescale / 1000 // 60 frames at 29.97, 48 at 23.976
	options.Tracks = map[api.TrackID]Track{}
	options.ReferenceVideo = "v0"

	var units []api.MediaUnit
	ms := func(num, den int64) int64 { return (2*num + den) / (2 * den) } // to the nearest millisecond
	for leg := range video {
		id := api.TrackID(fmt.Sprintf("v%d", leg))
		options.Tracks[id] = Track{Timescale: VideoTimescale, Video: true}
		for frame := range int64(300) {
			pts := ms(frame*1000*rate.Den, rate.Num)
			units = append(units, api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, RandomAccess: frame%15 == 0})
		}
	}
	end := units[len(units)-1].PTS
	for track := range aac + ac3 {
		id, samples := api.TrackID(fmt.Sprintf("a%d", track)), int64(aacFrameSamples)
		if track >= aac {
			samples = ac3FrameSamples
		}
		options.Tracks[id] = Track{Timescale: AudioTimescale}
		for frame := int64(0); ; frame++ {
			pts := ms(frame*samples*1000, AudioTimescale)
			if pts > end {
				break
			}
			units = append(units, api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, RandomAccess: true})
		}
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return int(a.PTS - b.PTS) })
	for i := range units {
		units[i].ArrivalTS = stageEpoch.Add(time.Duration(units[i].PTS) * time.Millisecond)
	}

	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit, len(units))
	for _, unit := range units {
		if !s.forward(t.Context(), unit, out) {
			break
		}
	}
	return len(out) > 0
}
