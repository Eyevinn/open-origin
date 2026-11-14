package timing

import "testing"

// TestASixtyFourBitJumpOnAChannelWithNoTSInputIsNotUnwrapped holds the 33-bit
// unwrap's domain by framing (DS2, #1954, the user's decision of 2026-11-12 on
// #1712): on a channel none of whose inputs is a TS framing, a CMAF-Ingest or
// hls-pull one on arrival-time, a 90 kHz stage that is not inherited adds no
// wrap. A jump there is the break it is and re-anchors, and every unit leaves
// the stage at its own DTS. Every jump starts or lands past 2^33, which no 33-bit
// framing carries.
//
// Under the timescale's domain alone the jumps here went two ways. An encoder
// whose tfdt was epoch-based restarting at 0, about 18,500 wraps, stalled the
// stage: the counter moves one wrap per unit, so nothing after the jump was
// placed, with no boundary, until it caught up. A step of exactly 2^33 was read
// as a rollover and left the stage 2^33 from its own DTS. The TS leg's wrap is
// TestAThirtyThreeBitWrapContinuesTheInterval (DEMUX-4).
func TestASixtyFourBitJumpOnAChannelWithNoTSInputIsNotUnwrapped(t *testing.T) {
	t.Parallel()
	const (
		frames  = 600
		jumpAt  = 113 // mid-GOP, where a wrap would land
		wrapped = 3 * ptsWrap
		epoch   = 1_763_000_000 * MPEG2TSTimescale // a Unix-time tfdt, 2026
	)
	for _, c := range []struct {
		name        string
		start, jump int64
	}{
		{"an epoch tfdt restarting at 0", epoch, -epoch},
		{"a tfdt near 0 jumping onto the epoch", 0, epoch},
		{"back by 2^33", wrapped, -ptsWrap},
		{"forward by 2^33", wrapped, ptsWrap},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			options := videoOnly()
			options.Classification = ladderPolicy() // SourceTimescale defaults to 90 kHz
			options.NoTSFraming = true

			units := jumpStream(frames, jumpAt, c.jump)
			for i := range units {
				units[i].PTS += c.start
				units[i].DTS += c.start
			}
			own := map[int64]bool{}
			for _, unit := range units {
				own[unit.DTS] = true
			}
			last := units[frames-1].DTS

			placed := runStage(t, units, options)

			if boundaries := boundaryUnits(placed); len(boundaries) != 1 {
				t.Fatalf("a 64-bit jump of %d ticks opened %d boundaries, want 1 (a re-anchor, not a rollover): %v",
					c.jump, len(boundaries), describe(boundaries))
			}
			for _, unit := range placed {
				if !own[unit.Unit.DTS] {
					t.Fatalf("a unit left the stage at dts %d, which no unit arrived with: a wrap was added", unit.Unit.DTS)
				}
			}
			if got := placed[len(placed)-1].Unit.DTS; got != last {
				t.Errorf("the last unit left the stage at dts %d, want its own %d with no wrap added (%d of %d placed)",
					got, last, len(placed), frames)
			}
		})
	}
}
