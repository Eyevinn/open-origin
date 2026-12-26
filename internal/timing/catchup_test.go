package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A resumed arrival-time channel catches up before it goes live (#2520,
// D-2520-10): it fetches what its origin listed while the node was down, so
// that media arrives a downtime late. The map the log left is kept (adopt skips
// its drift test) and the catch-up's units land on it (the classifier judges
// them by PTS continuity alone), while a real PTS step is still a break.

// TestACatchUpKeepsTheMapItsLogLeftThoughItsMediaArrivesADowntimeLate is step 4
// of #2520's build: d = 2 s, and every unit of the resumed run arrives late,
// the media of a downtime fetched back to back. A cold restart onto the same
// feed re-anchors; a catch-up places every unit on the kept map, at the
// positions the feed's PTS gives it there. Past the plausibility clamp's 60 s
// as well (D-2520-15): while it catches up, a unit's arrival says nothing of
// its timestamp, so the clamp does not judge it.
func TestACatchUpKeepsTheMapItsLogLeftThoughItsMediaArrivesADowntimeLate(t *testing.T) {
	t.Parallel()
	first := runStage(t, resumedFeed(0, 0, 0), adoptOptions(Adoptable{}))
	if len(first) == 0 || first[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(first))
	}
	left := Adoptable{Grid: first[0].Grid.Config(), Anchor: first[0].Anchor.Published(first[0].Grid),
		Drift: first[0].Drift}
	catching := left
	onKeptMap := func(placed []GridUnit) bool {
		for _, unit := range placed {
			if !SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
				return false
			}
		}
		return len(placed) > 0
	}
	onTime := runStage(t, resumedFeed(250, 0, 0), adoptOptions(left))
	if !onKeptMap(onTime) {
		t.Fatalf("the feed on time placed %d units, on the kept map: %v", len(onTime), onKeptMap(onTime))
	}
	// 10·d, and past the clamp: 35·d and 54·d.
	for _, late := range []time.Duration{20 * time.Second, 70 * time.Second, 108 * time.Second} {
		feed := resumedFeed(250, 0, late)
		if onKeptMap(runStage(t, feed, adoptOptions(left))) {
			t.Fatalf("%s late: a cold restart keeps the map too, so the catch-up proves nothing", late)
		}
		// Asked of each unit's own arrival: the catch-up is over by the time the
		// stage reads the last of its media.
		from, to := feed[0].ArrivalTS, feed[len(feed)-1].ArrivalTS
		catching.CatchUp = func(arrival time.Time) bool { return !arrival.Before(from) && !arrival.After(to) }
		placed := runStage(t, feed, adoptOptions(catching))
		if len(placed) != len(feed) || len(onTime) != len(feed) || !onKeptMap(placed) {
			t.Fatalf("%s late: a catch-up placed %d of %d units, on the kept map: %v", late, len(placed),
				len(feed), onKeptMap(placed))
		}
		for i := range placed {
			if placed[i].Segment != onTime[i].Segment {
				t.Fatalf("%s late: unit %d (PTS %d) placed at position %d, want %d, where it lands "+
					"arriving on time", late, i, feed[i].PTS, placed[i].Segment, onTime[i].Segment)
			}
		}
	}
}

// TestACorruptTimestampMidCatchUpIsStillRefused is what D-2520-15 leaves the
// plausibility clamp's work to: during a catch-up whose media arrives 70 s
// late, past the clamp it no longer applies, a unit with bit 32 flipped is
// still refused and counted implausible once, the rest placed on the kept map
// with no Interval. On its PTS alone the offset check refuses it (PTS − DTS
// past d); on both timestamps the continuity check does (a lone step past the
// tolerance).
func TestACorruptTimestampMidCatchUpIsStillRefused(t *testing.T) {
	t.Parallel()
	first := runStage(t, resumedFeed(0, 0, 0), adoptOptions(Adoptable{}))
	if len(first) == 0 || first[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(first))
	}
	left := Adoptable{Grid: first[0].Grid.Config(), Anchor: first[0].Anchor.Published(first[0].Grid),
		Drift: first[0].Drift, CatchUp: func(time.Time) bool { return true }}
	const flipAt = 75
	for _, row := range []struct {
		name string
		dts  bool
	}{{"its PTS alone", false}, {"both timestamps", true}} {
		for _, dir := range []int64{+1, -1} {
			feed := resumedFeed(250, 0, 70*time.Second)
			feed[flipAt].PTS += dir * (1 << 32)
			if row.dts {
				feed[flipAt].DTS += dir * (1 << 32)
			}
			report := &recordingReporter{}
			options := adoptOptions(left)
			options.Report = report
			placed := runStage(t, feed, options)
			kept := 0
			for _, unit := range placed {
				if unit.Unit.PTS == feed[flipAt].PTS {
					t.Errorf("%s flipped %+d: placed at position %d", row.name, dir, unit.Segment)
				}
				if SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale) {
					kept++
				}
			}
			if len(report.implausible) != 1 || kept != len(feed)-1 || len(boundaryUnits(placed)) != 0 {
				t.Errorf("%s flipped %+d mid-catch-up: implausible %d, %d of %d units on the kept map, "+
					"%d Intervals; want 1, %d, 0", row.name, dir, len(report.implausible), kept, len(feed),
					len(boundaryUnits(placed)), len(feed)-1)
			}
		}
	}
}

// TestARealStepMidCatchUpIsStillABreak is the other half of D-2520-10: the
// catch-up judges its units by PTS continuity alone, so a timeline that steps
// 10 s forward 70 s into a catch-up whose media arrives 10·d late still opens
// an Interval, with cause timeline, and what follows it leaves the kept map;
// what came before it stays there.
func TestARealStepMidCatchUpIsStillABreak(t *testing.T) {
	t.Parallel()
	options := func(left Adoptable) StageOptions {
		o := lateReturnOptions(false)
		o.SourceTimescale = MPEG2TSTimescale
		o.Adopt = left
		return o
	}
	feed := skewedVideoUnits(25*300, 0)
	first := runStage(t, feed[:25*60], options(Adoptable{}))
	if len(first) == 0 || first[0].Drift == nil {
		t.Fatalf("the first run placed %d units and recorded no drift", len(first))
	}
	left := Adoptable{Grid: first[0].Grid.Config(), Anchor: first[0].Anchor.Published(first[0].Grid),
		Drift: first[0].Drift, CatchUp: func(time.Time) bool { return true }}
	const step = 150 * time.Second
	resumed := append(feed[:0:0], feed[25*80:]...)
	for i := range resumed {
		resumed[i].ArrivalTS = resumed[i].ArrivalTS.Add(10 * 2 * time.Second)
	}
	resumed = jumped(resumed, step, 10*time.Second)

	placed := runStage(t, resumed, options(left))
	wantCauses(t, placed, CauseTimeline)
	stepAt := int64(step) * MPEG2TSTimescale / int64(time.Second)
	var before, after int
	for _, unit := range placed {
		kept := SameMap(left.Anchor, unit.Anchor.Published(unit.Grid), left.Grid.Timescale)
		switch {
		case unit.Unit.DTS < stepAt && kept:
			before++
		case unit.Unit.DTS >= stepAt && kept:
			t.Fatalf("a unit past the step (DTS %v) stays on the kept map",
				ticksDuration(unit.Unit.DTS, MPEG2TSTimescale))
		case unit.Unit.DTS >= stepAt:
			after++
		}
	}
	if before == 0 || after == 0 {
		t.Errorf("before the step %d units on the kept map, past it %d re-anchored; want both", before, after)
	}
}

// TestOnlyACatchUpOnTheKeptMapIsJudgedByPTSContinuityAlone pins the guard on
// the exemption: no catch-up, a catch-up that is over, and a map that is not
// the one the log left are each judged as before.
func TestOnlyACatchUpOnTheKeptMapIsJudgedByPTSContinuityAlone(t *testing.T) {
	t.Parallel()
	catching := true
	s := &stage{options: StageOptions{Adopt: Adoptable{CatchUp: func(time.Time) bool { return catching }}}}
	s.anchorDrift.kept = true
	if s.catchingUp(api.MediaUnit{}) {
		t.Error("a stage whose adopt read no catch-up judges by PTS continuity alone")
	}
	s.catchUp = true
	if !s.catchingUp(api.MediaUnit{}) {
		t.Fatal("a catch-up on the kept map is judged on its arrivals")
	}
	if catching = false; s.catchingUp(api.MediaUnit{}) {
		t.Error("a catch-up that is over still judges by PTS continuity alone")
	}
	catching, s.anchorDrift.kept = true, false
	if s.catchingUp(api.MediaUnit{}) {
		t.Error("a catch-up off the kept map judges by PTS continuity alone")
	}
}

// TestAReanchorEndsACatchUpsJudgmentByPTSContinuityAlone is SM12.M8 of the
// machines audit (#2667, probe SMtP1): a re-anchor mid-catch-up records the
// new anchor's drift and clears kept (recordDrift), so the new map's units are
// judged on their arrivals as any are. catchingUp reads no anchor of its own:
// with kept left set, it judged them by PTS alone on a map the log never left.
func TestAReanchorEndsACatchUpsJudgmentByPTSContinuityAlone(t *testing.T) {
	t.Parallel()
	s := &stage{grid: mustGrid(t, 25, 1), catchUp: true,
		options: StageOptions{Adopt: Adoptable{CatchUp: func(time.Time) bool { return true }}}}
	s.anchorDrift.kept = true
	if !s.catchingUp(api.MediaUnit{}) {
		t.Fatal("a catch-up on the kept map is judged on its arrivals")
	}
	idr := videoUnit(250, true)
	anchor, err := SnapToGrid(s.grid, idr, MPEG2TSTimescale)
	if err != nil {
		t.Fatal(err)
	}
	s.recordDrift(s.grid, anchor, idr)
	if s.catchingUp(api.MediaUnit{}) {
		t.Error("a catch-up that re-anchored judges the new map's units by PTS continuity alone")
	}
}
