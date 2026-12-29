package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A whole-segment source through the running sink (dev-1266).
// internal/packager's wholesegment_test.go (same basename) proves the
// packager completing a position on its stated end.

// TestAWholeSegmentFeedOnAnInheritedTimelineHas2dPastEachEnd is dev-1266 through
// the running sink: the stage, the packager, the deadline poll and the
// channel's own verdicts. A pull source delivers each position whole, after it
// ends; on an inherited timeline whose units state their durations (the
// CMAF-Ingest door's) every position is in time up to 2·d after its end, so
// nothing is missed and the channel never leaves LIVE. Before dev-1266 a position
// waited for the next one's first unit, a whole segment later, so a feed
// 1.75·d behind missed every position with every one of them produced
// (dev-1245's attempt 1, on SVT).
func TestAWholeSegmentFeedOnAnInheritedTimelineHas2dPastEachEnd(t *testing.T) {
	t.Parallel()
	const late = sinkSegment + 3*sinkSegment/4
	d := int64(sinkSegment / time.Second * inheritedSourceTicks)
	epoch := sinkEpoch.Unix() * inheritedSourceTicks

	// The capture on the wall clock: its tfdt 0 moved to sinkEpoch, which is
	// on the grid, and each unit stating the step to its track's next.
	units := ladderFixture(readFixture(t))
	all := make([]api.MediaUnit, len(units))
	next := map[api.TrackID]int64{}
	whole := int64(0)
	for i := len(units) - 1; i >= 0; i-- {
		unit := units[i].mediaUnit(sinkEpoch)
		unit.PTS += epoch
		unit.DTS += epoch
		unit.Duration = next[unit.TrackID] - unit.DTS
		next[unit.TrackID] = unit.DTS
		if unit.RandomAccess && unit.TrackID == "v720" {
			whole = max(whole, unit.PTS/d)
		}
		all[i] = unit
	}
	// The positions the capture covers whole — it ends inside the one its last
	// key frame opens — each delivered whole, late after its end.
	var feed []api.MediaUnit
	for _, unit := range all {
		if position := unit.PTS / d; position < whole {
			unit.ArrivalTS = time.Unix((position+1)*d/inheritedSourceTicks, 0).UTC().Add(late)
			feed = append(feed, unit)
		}
	}
	slices.SortStableFunc(feed, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	run := startLadderWith(t, func(o *SinkOptions) {
		o.InheritedTimeline = true
		o.FrameRate = api.Rational{Num: 25, Den: 1}
		o.AnchorSource = "cmaf-ingest-tfdt"
		o.SegmentGranular = true
	})
	for start := 0; start < len(feed); {
		arrival := feed[start].ArrivalTS
		for !run.clock.Now().Add(pollStep).After(arrival) {
			run.starve(pollStep)
		}
		end := start
		for end < len(feed) && feed[end].ArrivalTS.Equal(arrival) {
			end++
		}
		run.feedUnits(feed[start:end])
		start = end
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if produced := run.segments.SegmentNumbers(ladderRef("v720")); len(produced) < 2 {
		t.Fatalf("the feed produced v720 positions %v, so this asserts nothing", produced)
	}
	for track, missed := range run.states.missed {
		if len(missed) != 0 {
			t.Errorf("track %s missed %v on a whole-segment feed %v after each end, inside the 2·d "+
				"its deadline allows", track, missed, late)
		}
	}
	if _, degraded := run.states.enteredAt(monitor.ChannelDegraded); degraded {
		t.Errorf("the channel left LIVE: %v", run.states.states)
	}
}
