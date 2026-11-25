package channel

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The same-cut gate (#2260, OUT-8): two packagers given one anchor and one input
// cut the same positions, byte for byte. It is what a takeover leans on (the
// restart-without-loss epic's 006): a second process adopting the anchor the
// first one published must not re-cut the positions it serves.
//
// Each packager restarts over a log a first run left on the fixture, and is fed
// the same feed after the restart: the same timestamps, its arrivals 100ms apart
// between the two, as two processes on one feed see it. The first IDR's arrival
// falls in the cell before the old map's on one of them, so an anchor derived
// again moves that one's map a whole segment and every position it cuts holds
// other media. Adopted, both keep the map the log left, and the bytes agree.
func TestTwoPackagersGivenOneAnchorAndOneInputCutTheSamePositions(t *testing.T) {
	t.Parallel()
	units := readFixture(t)
	restartAt := sinkEpoch.Add(lastArrival + 2*sinkSegment)

	cut := func(arrival time.Duration) *starvedRun {
		segments, events := store.NewMemory(store.Options{}), newEvents(t)
		first := startTrunkOn(t, sinkEpoch, segments, events)
		first.feed(units)
		first.starve(lastArrival + sinkSegment)
		if err := first.stop(); err != nil {
			t.Fatalf("first run: %v", err)
		}
		run := startTrunkOn(t, restartAt, segments, events)
		run.feed(skewed(0, arrival)(units, restartAt.Sub(sinkEpoch)))
		run.starve(3 * sinkSegment)
		if err := run.stop(); err != nil {
			t.Fatalf("resumed run: %v", err)
		}
		return run
	}
	one, other := cut(0), cut(-100*time.Millisecond)

	restart := int64(restartAt.Sub(sinkEpoch.Truncate(sinkSegment)) / sinkSegment)
	for _, track := range []api.TrackID{"v720", "a-main"} {
		held := storedPositions(one.written(), track)
		if got := storedPositions(other.written(), track); !slices.Equal(got, held) {
			t.Errorf("%s: one packager cut positions %v and the other %v", track, held, got)
			continue
		}
		compared := 0
		for _, seg := range held {
			if seg < restart {
				continue
			}
			if !bytes.Equal(readSegment(t, one, track, seg), readSegment(t, other, track, seg)) {
				t.Errorf("%s position %d: the two packagers cut different bytes", track, seg)
			}
			compared++
		}
		if compared < 2 {
			t.Errorf("%s: %d positions cut after the restart to compare (%v), want at least 2", track, compared, held)
		}
	}
}
