package channel

import "testing"

// TestARepublishMidGOPReAnchorsAsOneOnAGOPBoundaryDoes is #157's criterion over
// the handover `republish: "replace"` actually produces. The door closes the
// incumbent the instant the second publisher arrives, which is wherever the
// incumbent's encoder happens to be in its GOP — and restartUnits, the fixture
// TestAReplaceRepublishReAnchorsWithNoConsumerForTheEvent drains, hands over at
// frame 100, which is both a GOP boundary and a grid boundary. So the incumbent
// here is cut 25 frames into a 50-frame GOP and half way through a grid position,
// and the second publisher opens on its own IDR with its clock back at zero.
//
// The claim is that nothing about the cut changes the answer: one new Interval
// under the same ConfigID, availabilityStartTime unmoved, no segment number
// reused, one re-anchor. The incumbent's unfinished GOP is its last media, and
// the second publisher's first IDR is where the re-anchor snaps from.
//
// Fixture claim: republish-mid-gop.
func TestARepublishMidGOPReAnchorsAsOneOnAGOPBoundaryDoes(t *testing.T) {
	t.Parallel()
	// 5 s at 25 fps: frame 25 of the GOP that opened at frame 100, and one
	// second into the grid position that opened at 4 s.
	const handover = 125

	// An outage of nothing and no audio lead is a handover: the second
	// publisher's first unit is the one that arrives next.
	run, report := runRepublishOf(t, handover, restartAfterOutage(sinkEpoch, handover, 0, 0))
	assertAReplaceRepublishReAnchors(t, run, report)
}
