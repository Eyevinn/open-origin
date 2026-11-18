package timing

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Concern: a stepped IDR's wait for the next position (steppedOffLattice,
// #2149) holds the pacer on the wall clock's ticks as on the arrivals: a
// restart whose wait a pause or a stall overlaps places what it placed
// without the wait (user, #2149, 2026-11-18).

// restartWithSilence is #1888's restart, the first session's audio sent ahead
// of its video, with the replay's arrivals silent from delta past the seam for
// length: the units sent in it arrive at its end. Each unit's payload carries
// its session.
func restartWithSilence(delta, length time.Duration) ([]api.MediaUnit, time.Time) {
	const before, gap, lead, late = 500 * time.Millisecond, 100 * time.Millisecond, 1200 * time.Millisecond, time.Second
	ticks := func(d time.Duration) int64 { return int64(d) * MPEG2TSTimescale / int64(time.Second) }
	var units []api.MediaUnit
	session := func(id uint64, track api.TrackID, step int64, span, from, ahead time.Duration) {
		for pts := int64(0); pts < ticks(span); pts += step {
			units = append(units, api.MediaUnit{TrackID: track, PTS: pts, DTS: pts,
				ArrivalTS:    stageEpoch.Add(from + ticksDuration(pts, MPEG2TSTimescale) - ahead),
				RandomAccess: track == "a-main" || pts%ticks(2*time.Second) == 0,
				Payload:      binary.BigEndian.AppendUint64(nil, id)})
		}
	}
	session(1, "v720", videoStep, before, 0, 0)
	session(1, "a-main", audioStep, before+lead, 0, lead)
	session(2, "v720", videoStep, 6*time.Second, before+gap, 0)
	session(2, "a-main", audioStep, 6*time.Second, before+gap+late, 0)
	seam := stageEpoch.Add(before + gap)
	from, to := seam.Add(delta), seam.Add(delta+length)
	for i := range units {
		if units[i].ArrivalTS.After(from) && units[i].ArrivalTS.Before(to) {
			units[i].ArrivalTS = to
		}
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units, to
}

// runStageTicked is runStageClocked with the wall clock's ticks between
// arrivals, every lostAfter, as the run loop delivers them (releaseLost): a
// tick's output is stamped with the tick's instant.
func runStageTicked(t *testing.T, units []api.MediaUnit, options StageOptions) []clockedUnit {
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
		for ; !tick.Add(s.lostAfter()).After(to); tick = tick.Add(s.lostAfter()) {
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
	advance(units[len(units)-1].ArrivalTS.Add(s.lostAfter()))
	s.flush(t.Context(), out)
	collect(tick)
	return placed
}

// placements is each placed unit's track, session, PTS, position, map and
// Boundary, in output order.
func placements(placed []clockedUnit) []string {
	var out []string
	for _, u := range placed {
		out = append(out, fmt.Sprintf("%s s%d pts %d position %d on %v boundary %t", u.Unit.TrackID,
			binary.BigEndian.Uint64(u.Unit.Payload), u.Unit.PTS, u.Segment, u.Anchor, u.Boundary))
	}
	return out
}

// TestAPauseOrAStallInAStepWaitPlacesWhatTheRestartPlacedWithout is #2149's
// decision on a wait the feed falls silent in: the replay of #1888's restart
// goes quiet past lostAfter while its stepped IDR waits for the next position.
// The wall clock's ticks then release nothing: released, the first session's
// audio the pacer still held went out ahead of the break that discards it, and
// the packager kept up to 24 frames more of it and that many fewer of the
// replay's (#2153 review r2, blocking 1).
//
// A pause leaves the placement the steady replay's, as it did without the wait.
// In a stall, no unit goes out while the feed is silent, and what arrived by
// its end goes out within one position of it: the release lag the user
// accepted for a restart (#2149, 2026-11-18). A stall of 1.2 s leaves the
// placement the steady replay's, as it did without the wait. One of 2.5 s
// drops replay audio, with or without it. The sweep and #2153's probes hold
// that placement against the base.
func TestAPauseOrAStallInAStepWaitPlacesWhatTheRestartPlacedWithout(t *testing.T) {
	options := func() StageOptions {
		o := twoTracks()
		o.PaceToArrival = true
		o.Classification = issue233Policy()
		o.Clock = NewScriptedClock(stageEpoch)
		return o
	}
	steady, _ := restartWithSilence(0, 0)
	want := placements(runStageTicked(t, steady, options()))
	for _, silence := range []struct {
		name          string
		delta, length time.Duration
		steady        bool
	}{
		{"pause", 300 * time.Millisecond, 150 * time.Millisecond, true},
		{"pause", 600 * time.Millisecond, 200 * time.Millisecond, true},
		{"stall", 300 * time.Millisecond, 1200 * time.Millisecond, true},
		{"stall", 300 * time.Millisecond, 2500 * time.Millisecond, false},
	} {
		t.Run(fmt.Sprintf("%s of %v at %v", silence.name, silence.length, silence.delta), func(t *testing.T) {
			units, end := restartWithSilence(silence.delta, silence.length)
			placed := runStageTicked(t, units, options())
			if got := placements(placed); silence.steady && !slices.Equal(got, want) {
				i := 0
				for i < min(len(got), len(want)) && got[i] == want[i] {
					i++
				}
				t.Errorf("the %s places %d units where the steady replay places %d; first difference at %d: %q, want %q",
					silence.name, len(got), len(want), i, entry(got, i), entry(want, i))
			}
			from := stageEpoch.Add(500*time.Millisecond + 100*time.Millisecond + silence.delta)
			grid := placed[0].Grid.Config()
			position := ticksDuration(grid.SegmentDuration, grid.Timescale)
			for _, u := range placed {
				if u.clock.After(from) && u.clock.Before(end) {
					t.Fatalf("%s pts %d went out %v after the seam, inside the %s", u.Unit.TrackID, u.Unit.PTS,
						u.clock.Sub(from)+silence.delta, silence.name)
				}
				if !u.Unit.ArrivalTS.After(end) && u.clock.Sub(end) > position {
					t.Fatalf("%s pts %d, arrived by the %s's end, went out %v after it, more than a position (%v)",
						u.Unit.TrackID, u.Unit.PTS, silence.name, u.clock.Sub(end), position)
				}
			}
		})
	}
}

func entry(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return "nothing"
}
