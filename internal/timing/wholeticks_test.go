package timing

import (
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The segment duration d against the audio timescale (dev-744): a d that holds whole
// frames at a broadcast rate is not always a whole number of ticks at
// AudioTimescale. The sweep counts which d are lost at each rate and checks that
// every d a refusal offers instead is accepted when typed back; the second test
// holds both of the grid's refusals of d to ErrSegmentMisfit and to the words the
// loader prints. internal/channel's audiotimescale_test.go shows the same
// refusals as a channel's failure reason.

// TestASegmentOfWholeFramesIsNotAlwaysWholeAtTheAudioTimescale is dev-744's sweep:
// every d in [1 s, 12 s] that an operator can write and that holds whole frames,
// at every broadcast rate, judged at AudioTimescale. Only the two 1001-rates whose
// frame is not a multiple of five ticks lose any — 88 of 110 at 30000/1001 and 176
// of 220 at 60000/1001 — and every d the refusal offers instead passes both checks
// it will meet when typed back.
func TestASegmentOfWholeFramesIsNotAlwaysWholeAtTheAudioTimescale(t *testing.T) {
	t.Parallel()
	offered := regexp.MustCompile(`use (\S+)$`)
	for _, each := range []struct {
		rate               api.Rational
		accepted, unusable int
	}{
		{api.Rational{Num: 24000, Den: 1001}, -1, 0},
		{api.Rational{Num: 24, Den: 1}, -1, 0},
		{api.Rational{Num: 25, Den: 1}, -1, 0},
		{api.Rational{Num: 30000, Den: 1001}, 110, 88},
		{api.Rational{Num: 30, Den: 1}, -1, 0},
		{api.Rational{Num: 50, Den: 1}, -1, 0},
		{api.Rational{Num: 60000, Den: 1001}, 220, 176},
		{api.Rational{Num: 60, Den: 1}, -1, 0},
	} {
		grid := api.GridConfig{Timescale: VideoTimescale, FrameRate: each.rate}
		frame, err := (Grid{cfg: grid}).frameDuration()
		if err != nil {
			t.Fatal(err)
		}
		accepted, unusable := 0, 0
		for ticks := frame; ticks <= 12*VideoTimescale; ticks += frame {
			d := time.Duration(ticksToNanos(ticks, VideoTimescale))
			if ticks < VideoTimescale || TicksIn(d, VideoTimescale) != ticks ||
				d != time.Duration(ticks)*time.Second/time.Duration(VideoTimescale) {
				continue // below the floor, or not a duration an operator can write
			}
			accepted++
			grid.SegmentDuration = ticks
			refusal := SegmentHoldsWholeTicks(grid, AudioTimescale)
			if refusal == nil {
				continue
			}
			unusable++
			match := offered.FindStringSubmatch(refusal.Error())
			if match == nil {
				t.Fatalf("%d/%d at %s: the refusal names no d to use: %v", each.rate.Num, each.rate.Den, d, refusal)
			}
			offer, err := time.ParseDuration(match[1])
			if err != nil {
				t.Fatal(err)
			}
			retyped := grid
			retyped.SegmentDuration = TicksIn(offer, VideoTimescale)
			if err := errors.Join(SegmentHoldsWholeFrames(retyped),
				SegmentHoldsWholeTicks(retyped, AudioTimescale)); err != nil || offer == d {
				t.Errorf("%d/%d at %s: the offered %s is refused when typed back or is d itself: %v",
					each.rate.Num, each.rate.Den, d, offer, err)
			}
		}
		if unusable != each.unusable || (each.accepted >= 0 && accepted != each.accepted) {
			t.Errorf("%d/%d: %d of %d whole-frame d refused at %d, want %d of %d",
				each.rate.Num, each.rate.Den, unusable, accepted, AudioTimescale, each.unusable, each.accepted)
		}
	}
}

// TestAGridRefusedForItsSegmentDurationSaysSo is the mark the channel's failure
// reason reads (dev-744): both of the grid's refusals of d — whole frames at NewGrid,
// whole ticks at a track's timescale — match ErrSegmentMisfit, and the words are
// the ones the loader prints.
func TestAGridRefusedForItsSegmentDurationSaysSo(t *testing.T) {
	t.Parallel()
	rate := api.Rational{Num: 30000, Den: 1001}

	_, err := NewGrid(api.GridConfig{SegmentDuration: 2 * VideoTimescale, Timescale: VideoTimescale, FrameRate: rate},
		time.Second)
	if !errors.Is(err, ErrSegmentMisfit) {
		t.Errorf("NewGrid at 2s, 30000/1001: %v, want ErrSegmentMisfit", err)
	}

	grid, err := NewGrid(api.GridConfig{SegmentDuration: 504504, Timescale: VideoTimescale, FrameRate: rate},
		time.Second)
	if err != nil {
		t.Fatalf("NewGrid at 2.1021s, 30000/1001 (63 whole frames): %v", err)
	}
	_, err = grid.Track(AudioTimescale)
	if !errors.Is(err, ErrSegmentMisfit) {
		t.Errorf("Track(48000) at 2.1021s: %v, want ErrSegmentMisfit", err)
	}
	if want := SegmentHoldsWholeTicks(grid.Config(), AudioTimescale); err == nil || want == nil ||
		err.Error() != "timing: "+want.Error() {
		t.Errorf("Track(48000) says %v, the loader says %v: one sentence, not two", err, want)
	}
}
