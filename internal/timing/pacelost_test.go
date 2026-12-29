package timing

import (
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// When the paced stage reads a session as lost and what it does then. A lost
// eRTMP session's queued media is released by the wall clock rather than held
// for the next session's arrivals (dev-889, rows 1 and 2), and lostAfter is
// max(d/20, two frame intervals), so a slow feed is not read as lost between
// every two of its units (D4.1 on dev-955).

// TestAPacedStageReleasesALostSessionsQueueByTheWallClock is dev-889's rows 1 and 2
// at the stage: an eRTMP session whose arrivals stop leaves the media it was
// ahead by in the pacer, and that media goes out as the wall clock reaches it,
// not when the next session's arrivals do.
//
// The feed is the eRTMP door's: the first two seconds of media are the analysis
// replay, stamped at bind, and everything after arrives at its own rate, so the
// whole session runs 1.4 s ahead of its arrivals (the anchor snaps down 0.6 s).
// Then the arrivals stop, as they do when the encoder is lost, and nothing else
// arrives: the scripted clock is the only thing that moves.
//
// Before the fix the last 1.4 s stayed queued until the input closed and was
// discarded there; live, it waited for the return's arrivals and the sink
// discarded it under the fill (a shortfall of 1.88 s, seen live).
func TestAPacedStageReleasesALostSessionsQueueByTheWallClock(t *testing.T) {
	t.Parallel()
	const (
		frames = 150 // six seconds at 25 fps
		replay = 50  // the two seconds the door held before it bound
	)

	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		unit := videoUnit(frame, frame%ladderGOP == 0)
		unit.ArrivalTS = stageEpoch.Add(time.Duration(max(frame-replay, 0)) * 40 * time.Millisecond)
		units = append(units, unit)
	}
	lastArrival := units[frames-1].ArrivalTS

	clock := NewScriptedClock(lastArrival)
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true
	options.Clock = clock

	in := make(chan api.MediaUnit)
	out, err := Stage(t.Context(), in, options)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}

	type released struct {
		unit GridUnit
		at   time.Time // the clock when it came out
	}
	var (
		mu  sync.Mutex
		got []released
	)
	// stamped is taken by the collector only between two units, so a send on it
	// returns once every unit already received carries its stamp (dev-1191).
	collected, stamped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(collected)
		for {
			select {
			case unit, open := <-out:
				if !open {
					return
				}
				mu.Lock()
				got = append(got, released{unit, clock.Now()})
				mu.Unlock()
			case <-stamped:
			}
		}
	}()
	for _, unit := range units {
		in <- unit
	}

	// Nothing arrives from here on; only the wall clock moves, one cadence a
	// step, settled each time so every unit a tick released has been received
	// at that tick's instant, and stamped there before the clock moves again:
	// the collector reads the clock after its receive, and a step taken in
	// between stamps the unit one cadence late (dev-1191).
	shape, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	cadence := shape.lostAfter()
	for end := lastArrival.Add(3 * time.Second); clock.Now().Before(end); {
		clock.Advance(cadence)
		if !clock.SettleTicks(5 * time.Second) {
			t.Fatal("the stage did not take its tick")
		}
		stamped <- struct{}{}
	}
	close(in)
	<-collected

	if len(got) != frames {
		t.Fatalf("the stage released %d of %d units; a lost session's queue must go out on the wall clock, "+
			"not wait for an arrival that does not come", len(got), frames)
	}
	for _, r := range got {
		due := gridInstant(t, r.unit)
		if r.at.Before(due) {
			t.Errorf("pts %d went out at %s, before its own instant %s: the pacer published ahead of the clock",
				r.unit.Unit.PTS, r.at.Format("15:04:05.000"), due.Format("15:04:05.000"))
		}
		// Only units due after the arrivals stopped: the ones due before went
		// out on the last arrival, and the collector may stamp them a step late.
		if late := r.at.Sub(due); due.After(lastArrival) && late > cadence {
			t.Errorf("pts %d went out %s after its own instant, want at most one cadence (%s)",
				r.unit.Unit.PTS, late, cadence)
		}
	}
}

// TestALostSessionIsNotReadBeforeTwoFrameIntervals is D4.1 on dev-955: lostAfter
// is max(d/20, two frame intervals). d/20 alone is 50 ms at d = 1 s, under one
// 15 fps frame (66.7 ms), so a feed arriving at its own rate read as lost
// between every two of its units. With no frame rate known, as on a stage whose
// grid is not built and whose channel declared none, it stays d/20.
func TestALostSessionIsNotReadBeforeTwoFrameIntervals(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name string
		d    time.Duration
		rate api.Rational
		want time.Duration
	}{
		{"d=1s at 15 fps", time.Second, api.Rational{Num: 15, Den: 1}, 2 * (time.Second / 15)},
		{"d=2s at 25 fps", 2 * time.Second, api.Rational{Num: 25, Den: 1}, 100 * time.Millisecond},
		{"d=1s, no rate known", time.Second, api.Rational{}, 50 * time.Millisecond},
	} {
		t.Run(row.name, func(t *testing.T) {
			options := videoOnly()
			options.SegmentDuration = int64(row.d/time.Millisecond) * VideoTimescale / 1000
			options.FrameRate = row.rate
			s, err := newStage(options)
			if err != nil {
				t.Fatalf("newStage: %v", err)
			}
			if got := s.lostAfter(); got != row.want {
				t.Errorf("lostAfter is %s, want %s", got, row.want)
			}
		})
	}
}
