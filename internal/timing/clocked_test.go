package timing

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Helpers for the paced stage's late-return and deadline tests; this file holds
// no test of its own. lateShape is a source that goes silent and comes back late
// on its own timeline, runStageClocked stamps each placed unit with the stage's
// clock when it came out, and lateDeliveries lists the units that reached the
// output past their position's deadline (PKG-5). The reanchor, restart outlier
// and discard tests use them.

// lateReturnPolicy is the threshold set internal/channel derives for d = 2 s.
func lateReturnPolicy() api.ClassificationPolicy {
	return api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8}
}

func lateReturnOptions(audio bool) StageOptions {
	options := videoOnly()
	if audio {
		options = twoTracks()
	}
	options.PaceToArrival = true
	options.Classification = lateReturnPolicy()
	return options
}

// lateShape is a source that goes silent and returns late on its own
// continuing timeline: video at fps with a 2 s GOP and PTS = DTS, from snap
// after stageEpoch, every unit from the media instant returnAt on arriving
// outage later, paced.
type lateShape struct {
	fps            int64
	seconds        int64
	snap, returnAt time.Duration
	outage         time.Duration
}

func (c lateShape) units() []api.MediaUnit {
	step := MPEG2TSTimescale / c.fps
	var units []api.MediaUnit
	for frame := range int(c.seconds * c.fps) {
		ts := int64(frame) * step
		arrival := time.Duration(ts) * time.Second / time.Duration(MPEG2TSTimescale)
		if arrival >= c.returnAt {
			arrival += c.outage
		}
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts,
			RandomAccess: frame%int(2*c.fps) == 0, ArrivalTS: stageEpoch.Add(c.snap + arrival)})
	}
	return units
}

// clockedUnit is one placed unit and the stage's clock when it came out: the
// newest arrival handed to the stage by then, which is when the packager
// could first have it.
type clockedUnit struct {
	GridUnit
	clock time.Time
}

// runStageClocked drives the stage one unit at a time and stamps each output
// with the stage's clock when it came out: the newest arrival handed to it by
// then, which is when the packager could first have it.
func runStageClocked(t *testing.T, units []api.MediaUnit, options StageOptions) []clockedUnit {
	t.Helper()
	return runStageOnClock(t, units, options, false)
}

// runStageOnClock is runStageClocked, and with ticks also the wall clock's
// ticks between arrivals, every lostAfter, as the run loop delivers them
// (releaseLost): a tick's output is stamped with the tick's instant.
func runStageOnClock(t *testing.T, units []api.MediaUnit, options StageOptions, ticks bool) []clockedUnit {
	t.Helper()
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit, 4*len(units))
	var placed []clockedUnit
	collect := func(clock time.Time) {
		for len(out) > 0 {
			placed = append(placed, clockedUnit{GridUnit: <-out, clock: clock})
		}
	}
	tick := stageEpoch
	advance := func(to time.Time) {
		for ; ticks && !tick.Add(s.lostAfter()).After(to); tick = tick.Add(s.lostAfter()) {
			if !s.releaseLost(t.Context(), tick.Add(s.lostAfter()), out) {
				t.Fatal("the stage stopped")
			}
			collect(tick.Add(s.lostAfter()))
		}
	}
	for _, unit := range units {
		advance(unit.ArrivalTS)
		if !s.forward(t.Context(), unit, out) {
			t.Fatal("the stage stopped")
		}
		collect(s.arrived)
	}
	if !ticks {
		s.flush(t.Context(), out)
		collect(s.arrived)
		return placed
	}
	advance(units[len(units)-1].ArrivalTS.Add(s.lostAfter()))
	s.flush(t.Context(), out)
	collect(tick)
	return placed
}

// lateDeliveries lists every unit that reached the output after its
// position's deadline: the position's end plus the deadline grace, where
// the packager's backstop completes it short (PKG-5).
func lateDeliveries(t *testing.T, placed []clockedUnit, tracks map[api.TrackID]Track) []string {
	t.Helper()
	var late []string
	for i, unit := range placed {
		trackGrid, err := unit.Grid.Track(tracks[unit.Unit.TrackID].Timescale)
		if err != nil {
			t.Fatalf("the grid cannot express %s's timescale: %v", unit.Unit.TrackID, err)
		}
		end := unit.Grid.InstantOf(trackGrid.PresentationStart(unit.Segment+1), trackGrid.Timescale)
		deadline := end.Add(time.Duration(DeadlineGraceSegments) *
			ticksDuration(trackGrid.SegmentDuration, trackGrid.Timescale))
		if over := unit.clock.Sub(deadline); over > 0 {
			late = append(late, fmt.Sprintf("%s unit %d, %v past position %d's deadline",
				unit.Unit.TrackID, i, over, unit.Segment))
		}
	}
	return late
}
