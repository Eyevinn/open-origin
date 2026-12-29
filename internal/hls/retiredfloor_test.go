package hls

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A retired Configuration's own retention floor in the media playlist (dev-723):
// it raises the bottom of the oldest run only, and hands over to the next run
// once the oldest lists nothing, so a playlist never gets a hole in the middle.
//
// internal/dash/retiredfloor_test.go (same basename) proves the same rule on
// the MPDs' Periods and depth, and internal/output/retiredfloor_test.go proves
// it end to end through the origin over a spilled store.

// TestAFloorThatEmptiesTheOldestRunHandsTheFloorToTheNext (dev-723): a
// Configuration's own retention floor raises the bottom of the oldest run a
// playlist lists, and only that run's, so no playlist gets a hole in the
// middle. A retired Configuration whose namespace has let go of everything it
// held lists nothing, and the next run is then the oldest: its own floor is
// spent on it in turn, or it would list positions its namespace let go too.
func TestAFloorThatEmptiesTheOldestRunHandsTheFloorToTheNext(t *testing.T) {
	at := hlsHandoverAt.Add(20 * time.Second)
	in := reconfiguredTrack(at)
	in.RetainedFromByConfig = map[api.ConfigID]map[api.TrackID]int64{
		1: {"v720": hlsHandover},
		2: {"v720": hlsHandover + 3},
	}
	uris := listedURIs(mustRender(t, in))
	if want := fmt.Sprintf("../2/v720/%d.m4s", hlsHandover+3); len(uris) == 0 || uris[0] != want {
		t.Fatalf("the playlist starts at %v, want %s: cfg-1 holds nothing and cfg-2's own floor is %d",
			uris, want, hlsHandover+3)
	}
}

// TestAFloorIsNotSpentOnARunBehindAnOlderOne: the other half of that rule. While
// cfg-1 still holds its run, cfg-2's own floor is not spent, because raising
// cfg-2's bottom would leave a hole between the two runs and a media sequence
// number that is no longer a grid position.
func TestAFloorIsNotSpentOnARunBehindAnOlderOne(t *testing.T) {
	at := hlsHandoverAt.Add(20 * time.Second)
	in := reconfiguredTrack(at)
	in.RetainedFromByConfig = map[api.ConfigID]map[api.TrackID]int64{2: {"v720": hlsHandover + 3}}
	uris := listedURIs(mustRender(t, in))
	for _, uri := range uris {
		if uri == fmt.Sprintf("../2/v720/%d.m4s", hlsHandover) {
			return
		}
	}
	t.Fatalf("cfg-2's first position is not listed behind cfg-1's run: %v", uris)
}
