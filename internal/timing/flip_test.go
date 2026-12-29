package timing

import (
	"testing"
)

// TestAPTSFlippedBackwardsIsImplausibleAndNotAReanchorsDiscard is dev-657. One
// unit's PTS has bit 32 flipped and its DTS is intact, so its step is one
// frame and anomalous lets it through to place. Flipped forward it lands
// thirteen hours ahead of its arrival and the plausibility clamp refuses it,
// counted on open_origin_pts_implausible_total. Flipped backward it lands as far
// behind — and below the Interval's own start, which place tested first: on a
// fresh channel the unit was dropped on no series at all, and on a channel
// that had once re-anchored it was counted as a re-anchor's discard with no
// re-anchor to explain it.
//
// Either way and on either channel, paced or not, the flip moves
// implausible by one and the re-anchor edge not at all, against the same feed
// without it.
func TestAPTSFlippedBackwardsIsImplausibleAndNotAReanchorsDiscard(t *testing.T) {
	t.Parallel()
	const frames, restartAt, flipAt = 2000, 1000, 1500
	for _, restarted := range []bool{false, true} {
		for _, dir := range []int64{+1, -1} {
			for _, paced := range []bool{false, true} {
				feed := func(flip bool) *recordingReporter {
					units := skewedVideoUnits(frames, 0)
					if restarted {
						// An encoder restart: the timeline begins again on a
						// GOP-start IDR while arrivals run on, which re-anchors.
						base := units[restartAt].DTS
						for i := restartAt; i < frames; i++ {
							units[i].PTS -= base
							units[i].DTS -= base
						}
					}
					if flip {
						units[flipAt].PTS += dir * (1 << 32)
					}
					report := &recordingReporter{}
					options := videoOnly()
					options.PaceToArrival = paced
					options.Classification = issue233Policy()
					options.Report = report
					placed := runStage(t, units, options)
					if got := len(boundaryUnits(placed)); restarted != (got > 0) {
						t.Fatalf("restarted %t: the fixture opened %d Intervals", restarted, got)
					}
					return report
				}
				control, flipped := feed(false), feed(true)
				if got := len(flipped.implausible) - len(control.implausible); got != 1 {
					t.Errorf("re-anchored %t, flip %+d, paced %t: implausible moved by %d, want 1",
						restarted, dir, paced, got)
				}
				if got := flipped.dropped[ReanchorEdge] - control.dropped[ReanchorEdge]; got != 0 {
					t.Errorf("re-anchored %t, flip %+d, paced %t: %s moved by %d for a corrupt timestamp, want 0",
						restarted, dir, paced, ReanchorEdge, got)
				}
			}
		}
	}
}
