package timing

import (
	"math"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// FuzzAGridPositionSurvivesTheRoundTripThroughItsInstant searches the law
// TestAGridPositionSurvivesTheRoundTripThroughAnInstant states at three hand-picked
// instants (dev-1090, law 1): the instant InstantOfSegment names for position N is
// one SegmentAt puts back in N. A DASH Period@start and an HLS
// EXT-X-PROGRAM-DATE-TIME are that instant, and a client does SegmentAt's
// arithmetic against it, so a residue between the two puts a manifest's stated
// instant in the neighbouring segment.
//
// The grid drawn is one a channel's document can reach: VideoTimescale, the only
// timescale a channel's grid has, a rate whose frame is whole in it, d a whole
// number of those frames, at least the loader's 1 s floor and whole at
// AudioTimescale as a channel with audio needs (internal/config's checkChannels
// and checkGrid), and one NewGrid accepts. A video-only channel reaches d's that
// are not whole at 48000 as well; the law holds there for the same reason, since
// NewGrid's refusal does not depend on the audio. Both conversions floor, so a position whose start N·d is not a
// multiple of three ticks (12500 ns) begins at no whole nanosecond and maps back
// to N-1. This target found such a d within ten executions while it was written
// (83 frames at 24000/1001 and 137 at 24000/952, the committed seeds; 50 frames
// at 24 fps is the same case), and NewGrid now refuses every d that is not a multiple of three ticks
// (dev-1239), so the law holds on every grid it returns. The frame rate, the
// segment's frame count, the origin and N are drawn. N is folded into the span a
// time.Duration can state, which is every instant the conversions are defined
// over.
func FuzzAGridPositionSurvivesTheRoundTripThroughItsInstant(f *testing.F) {
	for _, seed := range []struct {
		num, den, frames uint16
		seg, origin      int64
	}{
		{25, 1, 50, 893352600, 0},                    // 2 s at 25 fps, near now
		{30000, 1001, 60, 1, 0},                      // 60 frames at 29.97
		{60000, 1001, 60, -1, 1_000_000_007},         // one position before an odd origin
		{24000, 1001, 48, math.MaxInt64, -1},         // N folded from the int64 extremes
		{50, 1, 100, math.MinInt64, 123_456_789_012}, // before the origin
		{24, 1, 50, 1, 0},                            // 2.083334 s typed at 24 fps (dev-1239)
	} {
		f.Add(seed.num, seed.den, seed.frames, seed.seg, seed.origin)
	}

	f.Fuzz(func(t *testing.T, num, den, frames uint16, seg, origin int64) {
		if num == 0 || den == 0 || frames == 0 || VideoTimescale*int64(den)%int64(num) != 0 {
			return
		}
		cfg := api.GridConfig{
			SegmentDuration:   VideoTimescale * int64(den) / int64(num) * int64(frames),
			Timescale:         VideoTimescale,
			FrameRate:         api.Rational{Num: int64(num), Den: int64(den)},
			AvailabilityStart: time.Unix(0, origin).UTC(),
		}
		if cfg.SegmentDuration < VideoTimescale || SegmentHoldsWholeTicks(cfg, AudioTimescale) != nil {
			return // below the loader's floor, or no d a channel with audio can run
		}
		if _, err := NewGrid(cfg, time.Duration(ticksToNanos(cfg.SegmentDuration, VideoTimescale))); err != nil {
			return
		}
		span := (math.MaxInt64/int64(time.Second) - 1) * VideoTimescale / cfg.SegmentDuration
		seg %= span + 1

		start := InstantOfSegment(cfg, seg)
		if got := SegmentAt(cfg, start); got != seg {
			t.Fatalf("position %d of a %d-tick grid at %d/%d fps begins at %s, which maps back to %d",
				seg, cfg.SegmentDuration, num, den, start, got)
		}
	})
}
