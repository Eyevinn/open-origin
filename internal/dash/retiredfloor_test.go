package dash

import (
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A retired Configuration's own retention floor in the MPDs (dev-723): where it
// is spent on a Period's S runs, and where the depth starts once the oldest
// Period's namespace holds nothing. A floor is spent only from the oldest
// Period up to the first one it leaves anything in, so no Period leaves the
// middle of a dynamic MPD.
//
// internal/hls/retiredfloor_test.go (same basename) proves the same rule on
// the media playlist, and internal/output/retiredfloor_test.go proves it end
// to end through the origin over a spilled store.

// threeConfigurations is reconfigured with a third Configuration taking over
// thirty seconds after the second, on the same grid, and in force at the view
// instant: cfg-1 from the epoch instant, cfg-2 from +30 s, cfg-3 from +60 s.
func threeConfigurations(at time.Time) api.ManifestInput {
	in := reconfigured(at)
	second := in.Events[3].(api.ConfigurationOpened)
	third := second
	third.ConfigID, third.Opened = 3, reconfigureEpoch.Add(60*time.Second)
	in.Events = append(in.Events,
		api.IntervalClosed{ConfigID: 2, IntervalID: 1, Reason: api.IntervalReconfigured, Closed: third.Opened},
		third,
		api.IntervalOpened{ConfigID: 3, IntervalID: 1, Anchor: api.TimingAnchor{At: third.Opened}, Opened: third.Opened},
	)
	return in
}

var periodID = regexp.MustCompile(`<Period id="(cfg-\d+)"`)

// TestARetiredPeriodsFloorIsSpentOnlyWhereNoPeriodIsLeftOutOfTheMiddle (dev-723):
// a Configuration's own retention floor raises the bottom of its own run, and a
// floor above a Period's whole run empties its S runs, which takes the Period
// out of timeline.mpd (dev-316's gate). For the oldest Period that is the document
// rolling forward; for one between two others it is a Period removed from the
// middle of a dynamic MPD, which DASH does not allow and manifest.mpd would not
// do. So a retired Period's own floor is spent only from the oldest Period up to
// the first one it leaves anything in, as the HLS playlist spends it.
func TestARetiredPeriodsFloorIsSpentOnlyWhereNoPeriodIsLeftOutOfTheMiddle(t *testing.T) {
	at := reconfigureEpoch.Add(80 * time.Second)
	grid := reconfigured(at).Grid
	second := timing.SegmentAt(grid, reconfigureEpoch.Add(30*time.Second))
	third := timing.SegmentAt(grid, reconfigureEpoch.Add(60*time.Second))

	for _, c := range []struct {
		name   string
		floors map[api.ConfigID]map[api.TrackID]int64
		want   []string
	}{
		// cfg-2's namespace let go of everything it held; cfg-1, older, still
		// holds its run. cfg-2 stays (its positions are the decided cost).
		{"a middle Period's floor", map[api.ConfigID]map[api.TrackID]int64{2: {"v720": third}},
			[]string{"cfg-1", "cfg-2", "cfg-3"}},
		// The oldest Period let go of everything: the document rolls forward to
		// the next, whose own floor is then spent too.
		{"the oldest Period's floor", map[api.ConfigID]map[api.TrackID]int64{1: {"v720": second}, 2: {"v720": second + 5}},
			[]string{"cfg-2", "cfg-3"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := threeConfigurations(at)
			in.RetainedFromByConfig = c.floors
			var listed []string
			for _, match := range periodID.FindAllStringSubmatch(mustRenderTimeline(t, in), -1) {
				listed = append(listed, match[1])
			}
			if !slices.Equal(listed, c.want) {
				t.Fatalf("timeline.mpd lists Periods %v, want %v", listed, c.want)
			}
			if c.name == "the oldest Period's floor" {
				positions := periodPositions(t, mustRenderTimeline(t, in), "cfg-2", "v720")
				want := timing.InstantOfSegment(grid, second+5)
				if len(positions) == 0 {
					t.Fatal("cfg-2 lists nothing")
				}
				if !positions[0].start.Equal(want) {
					t.Fatalf("cfg-2's run starts at %s, want its own floor at %s", positions[0].start, want)
				}
			}
		})
	}
}

// TestTheDepthStartsAtTheOldestPeriodItsNamespaceStillHolds (dev-723): the depth
// is trimmed on the oldest Period's own floor, and a Period whose own floor has
// passed its bound holds nothing, so the depth is the next Period's, measured
// from that Period's own floor.
func TestTheDepthStartsAtTheOldestPeriodItsNamespaceStillHolds(t *testing.T) {
	at := reconfigureEpoch.Add(80 * time.Second)
	in := threeConfigurations(at)
	second := timing.SegmentAt(in.Grid, reconfigureEpoch.Add(30*time.Second))
	in.RetainedFromByConfig = map[api.ConfigID]map[api.TrackID]int64{
		1: {"v720": second, "a-main": second},
		2: {"v720": second + 5, "a-main": second + 5},
	}
	want := at.Sub(timing.InstantOfSegment(in.Grid, second+5))
	for document, body := range map[string]string{"manifest.mpd": mustRender(t, in), "timeline.mpd": mustRenderTimeline(t, in)} {
		if got := advertisedDepth(t, body); got != want {
			t.Errorf("%s advertises a depth of %s, want %s: cfg-1 holds nothing and cfg-2's own floor is %d",
				document, got, want, second+5)
		}
	}
}
