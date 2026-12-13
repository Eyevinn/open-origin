package timing

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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
	want := placements(runStageOnClock(t, steady, options(), true))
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
			placed := runStageOnClock(t, units, options(), true)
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

// steppedRestart is a feed whose video timeline steps 10 s forward on an IDR
// off its GOP lattice, frame 75, which opens a parameter-set epoch too; the
// feed then falls silent 3 s and catches up in one burst, video first, while
// its audio carries on. The stepped IDR's snap lands behind the video already
// placed, so it waits for the next position's first unit, the lattice IDR at
// frame 100 (steppedOffLattice, #2149). send says which video frames are sent,
// and may change one. Each unit's payload carries its frame.
func steppedRestart(send func(frame int, unit *api.MediaUnit) bool) []api.MediaUnit {
	const stepped = 75
	instant := func(frame int, step int64) time.Time {
		return stageEpoch.Add(ticksDuration(int64(frame)*step, MPEG2TSTimescale))
	}
	silent, resumed := instant(stepped, videoStep).Add(100*time.Millisecond), instant(stepped, videoStep).Add(3100*time.Millisecond)
	arrival := func(at time.Time) time.Time {
		if at.After(silent) && at.Before(resumed) {
			return resumed
		}
		return at
	}
	var units []api.MediaUnit
	for frame := 0; instant(frame, videoStep).Before(resumed.Add(9 * time.Second)); frame++ {
		unit := videoUnit(frame, frame%50 == 0 || frame == stepped)
		unit.ArrivalTS = arrival(unit.ArrivalTS)
		if frame >= stepped {
			unit.PTS, unit.DTS = unit.PTS+10*MPEG2TSTimescale, unit.DTS+10*MPEG2TSTimescale
		}
		if frame == stepped {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
		}
		unit.Payload = binary.BigEndian.AppendUint64(nil, uint64(frame))
		if send == nil || send(frame, &unit) {
			units = append(units, unit)
		}
	}
	for frame := 0; instant(frame, audioStep).Before(resumed.Add(9 * time.Second)); frame++ {
		unit := audioUnit(frame)
		unit.ArrivalTS = arrival(unit.ArrivalTS)
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// TestAStepWaitGivenUpBreaksOnItsSteppedIDR is SM11.F5 and F6 of the machines
// audit (#2667): each way a stepped IDR's wait ends with no next position's
// first unit to end it. A session that skipped the loss, a run that reaches
// the evidence buffer's bound (12 units, under the 25 from the stepped IDR to
// the lattice IDR), a unit that does not continue the run (frame 85 repeats
// 84's decode time), and an input that closes inside the wait (frame 89 the
// last video, nothing after it) each give it up: endWait breaks the run on the
// stepped IDR, as before steppedOffLattice, and every unit is placed or
// counted, none abandoned, and only the repeat refused. The steady feed's
// wait ends on the lattice IDR.
func TestAStepWaitGivenUpBreaksOnItsSteppedIDR(t *testing.T) {
	t.Parallel()
	steady := steppedRestart(nil)
	var closing []api.MediaUnit
	for _, unit := range steppedRestart(func(frame int, _ *api.MediaUnit) bool { return frame < 90 }) {
		if unit.TrackID == "v720" || !unit.ArrivalTS.After(steady[0].ArrivalTS.Add(6*time.Second)) {
			closing = append(closing, unit)
		}
	}
	for _, arm := range []struct {
		name  string
		feed  []api.MediaUnit
		bound int
		want  uint64
		// refused: the units refused as implausible, the repeat.
		refused int
	}{
		{"the next position's first unit arrives", steady, 0, 100, 0},
		{"the session skipped the loss", steppedRestart(func(frame int, _ *api.MediaUnit) bool {
			return frame < 78 || frame >= 108
		}), 0, 75, 0},
		{"the run reaches its bound", steady, 12, 75, 0},
		{"a unit does not continue the run", steppedRestart(func(frame int, unit *api.MediaUnit) bool {
			if frame == 85 {
				unit.PTS, unit.DTS = unit.PTS-videoStep, unit.DTS-videoStep
			}
			return true
		}), 0, 75, 1},
		{"the input closes", closing, 0, 75, 0},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			options := twoTracks()
			options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8}
			options.PaceToArrival, options.Clock, options.MaxSuspect = true, NewScriptedClock(stageEpoch), arm.bound
			report := &recordingReporter{}
			options.Report = report
			placed := runStageOnClock(t, arm.feed, options, true)
			breaks := []uint64{}
			for _, unit := range placed {
				if unit.Boundary && unit.Unit.TrackID == "v720" {
					breaks = append(breaks, binary.BigEndian.Uint64(unit.Unit.Payload))
				}
			}
			if len(breaks) == 0 || breaks[0] != arm.want {
				t.Errorf("the video breaks on frames %v, want first on frame %d", breaks, arm.want)
			}
			counted := len(placed) + len(report.implausible)
			for _, n := range report.dropped {
				counted += n
			}
			if counted != len(arm.feed) || report.dropped[StageEdge] != 0 || len(report.implausible) != arm.refused {
				t.Errorf("%d placed and %d counted of %d sent, %d of them abandoned on %q and %d refused, want %d",
					len(placed), counted-len(placed), len(arm.feed), report.dropped[StageEdge], StageEdge,
					len(report.implausible), arm.refused)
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
