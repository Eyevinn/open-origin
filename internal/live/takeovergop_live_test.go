//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestATakeoverOfAFeedWhoseGOPIsShorterThanDSealsAtTheSameCut is dev-2476's lane:
// with GOP 1 s at d = 2 s every other IDR is mid-position, and a taker whose
// first IDR was one derived its anchor afresh, cut differently from the running
// node and was refused. The taker now keeps the running node's map from the
// next IDR that opens a position on it, so every press seals and the playlist
// draws no boundary across it.
//
// Which IDR a taker joins on is the feed's phase at the press, so one press
// meets a mid-position IDR about half the time: four presses miss it in one run
// of sixteen.
func TestATakeoverOfAFeedWhoseGOPIsShorterThanDSealsAtTheSameCut(t *testing.T) {
	t.Parallel()
	const presses = 4
	h := newHarnessWith(t, "spill", feedChoice{gop: 25})
	waitForLive(t, h, "v1080", "a-main")

	for press := 1; press <= presses; press++ {
		running := h.node
		h.takeOverNode() // fatal on a refused takeover (dev-2333)
		if line := "sealed for the process taking this node over"; !strings.Contains(processText(running), line) {
			t.Fatalf("press %d: the running node handed over without logging %q\n%s", press, line, processText(running))
		}
		if kept := "kept the anchor the channel's log left"; !strings.Contains(processText(h.node), kept) {
			t.Fatalf("press %d: the taker never logged %q, so it derived its anchor afresh rather than keep the "+
				"running node's map (dev-2476)\n%s", press, kept, processText(h.node))
		}
		waitForLive(t, h, "v1080", "a-main")
	}

	before, playlist, err := mediaPositions(h, "v1080")
	if err != nil || len(before) == 0 {
		t.Fatalf("no media playlist after the presses: %v\n%s", err, playlist)
	}
	first := before[len(before)-1].Number
	var positions []Position
	var report AvailabilityReport
	h.WaitFor(3*ladderSegmentDuration+10*time.Second, "three positions past the last press that serve",
		func() (bool, string, error) {
			listed, body, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
			positions, report, playlist = listed, probe, body
			return probeErr == nil && listed[len(listed)-1].Number >= first+3 && probe.Plain404 == 0 &&
					len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
		})
	requireCompleteAvailability(t, "spill v1080 across the presses", positions, report, nil)
	if gapped := gapNumbers(positions); len(gapped) != 0 {
		t.Errorf("positions %v are gaps across %d takeovers of a steady feed; each taker read on from the "+
			"running node's seal, so none is lost (dev-2264)\n%s", gapped, presses, playlist)
	}
	if marks := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); marks != 0 {
		t.Errorf("the playlist lists %d EXT-X-DISCONTINUITY across %d takeovers; each taker kept the running "+
			"node's map, so none draws a boundary (dev-2476)\n%s", marks, presses, playlist)
	}
}
