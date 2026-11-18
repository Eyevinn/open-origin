package timing

// referencealone_test.go is a concern file: a ladder's reference restarting
// alone, with its audio, while its siblings keep counting (#2113).

import (
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestAReferenceRestartingAloneLeavesItsSiblingsRefusedAtEveryArrivalPhase is
// #2113: ReferenceVideo (v1080) and the audio restart four seconds into the run
// while v720 and v540 keep counting, so the reference's re-anchor leaves the
// siblings two positions ahead of it on the new map. Only the reference moves
// the map (ADR-0012, #1262), and a sibling that does not follow is missing
// data, refused on A26 with one WARN naming it (#2042; at the input's end too,
// #2090). That held only where the arrivals sat on a grid boundary, as
// internal/channel's fixture's do; at any other phase the snap's residue put
// the siblings inside #1459's grace, the band saw their keyframes open their
// positions, and they were placed two positions ahead, uncounted and unnamed.
//
// The phases put the residue at 0, -0.2, -0.6, -1.0 and -1.6 s of d = 2 s; the
// two lengths end the input past the evidence buffer's bound and short of it.
func TestAReferenceRestartingAloneLeavesItsSiblingsRefusedAtEveryArrivalPhase(t *testing.T) {
	t.Parallel()
	const restartAt = 100 // four seconds in, two segments, on a GOP boundary

	for _, frames := range []int{175, 400} {
		for _, shift := range []time.Duration{-600 * time.Millisecond, -400 * time.Millisecond, 0,
			400 * time.Millisecond, time.Second} {
			t.Run(fmt.Sprintf("%d frames, arrivals %v", frames, shift), func(t *testing.T) {
				t.Parallel()
				report := &recordingReporter{}
				options := ladderTracks()
				options.Report = report
				var logged strings.Builder
				options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

				units := restartLadder(restartAt, frames, legHi, legAud)
				for i := range units {
					units[i].ArrivalTS = units[i].ArrivalTS.Add(shift)
				}
				placed := runStage(t, units, options)

				onNewMap := map[api.TrackID]int{}
				for _, unit := range placed {
					if unit.OnInterval {
						onNewMap[unit.Unit.TrackID]++
					}
				}
				refused := map[api.TrackID]int{}
				for _, unit := range report.unanchorable {
					refused[unit.track]++
				}

				for _, track := range []api.TrackID{legHi, legAud} {
					if onNewMap[track] == 0 {
						t.Errorf("%s placed nothing on the map the reference's restart set", track)
					}
					if refused[track] != 0 {
						t.Errorf("A26 refused %d of %s's units, want none: it restarted with the reference", refused[track], track)
					}
				}
				for _, leg := range []api.TrackID{legMid, legLo} {
					if onNewMap[leg] != 0 {
						t.Errorf("%s placed %d units on the map the reference's restart set, want none: a sibling "+
							"the reference leaves off the map is missing data (ADR-0012, #1262)", leg, onNewMap[leg])
					}
					if refused[leg] == 0 {
						t.Errorf("A26 refused none of %s's units: the drop is not visible on fluxpackr_units_unanchorable_total", leg)
					}
					if got := strings.Count(logged.String(), "track="+string(leg)+" reference="+string(legHi)); got != 1 {
						t.Errorf("the log names %s left out of the band %d times, want once:\n%s", leg, got, logged.String())
					}
				}
			})
		}
	}
}

// TestALadderRestartingTogetherKeepsEverySiblingWhateverItsLegsArrivalsDo is
// #2113's converse: the whole ladder restarts on one instant, so every sibling's
// timestamps follow the reference's onto the new map, and only the legs' arrivals
// move apart after the break: some legs' come later by more than DriftTolerance,
// or the reference's and the audio's stall and arrive in one burst. Arrival is
// not a timestamp, so none of it may leave a sibling off the map.
func TestALadderRestartingTogetherKeepsEverySiblingWhateverItsLegsArrivalsDo(t *testing.T) {
	t.Parallel()
	const restartAt, frames = 100, 400
	restartTime := stageEpoch.Add(4 * time.Second)

	type shape struct {
		name  string
		legs  []api.TrackID
		late  time.Duration
		burst bool
	}
	var shapes []shape
	for _, late := range []time.Duration{1200 * time.Millisecond, 1600 * time.Millisecond} {
		shapes = append(shapes,
			shape{fmt.Sprintf("siblings %v late", late), []api.TrackID{legLo, legMid}, late, false},
			shape{fmt.Sprintf("reference and audio %v late", late), []api.TrackID{legHi, legAud}, late, false},
			shape{fmt.Sprintf("reference and audio stall %v", late), []api.TrackID{legHi, legAud}, late, true})
	}

	for _, s := range shapes {
		for _, shift := range []time.Duration{-600 * time.Millisecond, 0} {
			t.Run(fmt.Sprintf("%s, arrivals %v", s.name, shift), func(t *testing.T) {
				t.Parallel()
				report := &recordingReporter{}
				options := ladderTracks()
				options.Report = report
				var logged strings.Builder
				options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

				units := restartLadder(restartAt, frames, legLo, legMid, legHi, legAud)
				for i := range units {
					arrival := units[i].ArrivalTS
					if slices.Contains(s.legs, units[i].TrackID) && !arrival.Before(restartTime) {
						switch {
						case !s.burst:
							arrival = arrival.Add(s.late)
						case arrival.Before(restartTime.Add(s.late)):
							arrival = restartTime.Add(s.late)
						}
					}
					units[i].ArrivalTS = arrival.Add(shift)
				}
				sort.SliceStable(units, func(a, b int) bool { return units[a].ArrivalTS.Before(units[b].ArrivalTS) })
				placed := runStage(t, units, options)

				onNewMap := map[api.TrackID]int{}
				for _, unit := range placed {
					if unit.OnInterval {
						onNewMap[unit.Unit.TrackID]++
					}
				}
				for _, track := range []api.TrackID{legLo, legMid, legHi, legAud} {
					if onNewMap[track] == 0 {
						t.Errorf("%s placed nothing on the map the ladder's restart set: it restarted with the reference", track)
					}
				}
				if len(report.unanchorable) != 0 {
					t.Errorf("A26 refused %d units, want none: every leg restarted with the reference", len(report.unanchorable))
				}
				if strings.Contains(logged.String(), "level=WARN") {
					t.Errorf("a WARN for a ladder that restarted together:\n%s", logged.String())
				}
			})
		}
	}
}

// TestAReferenceOutageReturningLateKeepsTheSiblingsThatShareItsClock is the
// other side of #2113 (#2121 review): the reference and the audio lose frames
// four seconds in, their encoder counting on through the loss, and come back
// late, so the reference re-anchors and the map moves by the lateness. The
// siblings lost the same frames or none, never restarted, and share the
// reference's clock, so they follow it onto the new map. Only a reference whose
// timeline began again behind where it left strands its siblings
// (offItsReference).
func TestAReferenceOutageReturningLateKeepsTheSiblingsThatShareItsClock(t *testing.T) {
	t.Parallel()
	const outFrom, frames = 100, 450 // four seconds in, on a GOP boundary
	referenceAndAudio := []api.TrackID{legHi, legAud}

	for _, s := range []struct {
		name  string
		lost  []api.TrackID
		count int
		late  time.Duration
		shift time.Duration
	}{
		{"reference and audio lose 2 s, back 1.6 s late", referenceAndAudio, 50, 1600 * time.Millisecond, 0},
		{"reference and audio lose 4 s, back 2 s late", referenceAndAudio, 100, 2 * time.Second, 0},
		{"every leg loses 4 s, reference and audio back 3 s late", []api.TrackID{legLo, legMid, legHi, legAud}, 100,
			3 * time.Second, time.Second},
	} {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			report := &recordingReporter{}
			options := ladderTracks()
			options.Report = report
			var logged strings.Builder
			options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

			lostFrom, lostTo := int64(outFrom)*videoStep, int64(outFrom+s.count)*videoStep
			resume := stageEpoch.Add(time.Duration(lostTo) * time.Second / time.Duration(MPEG2TSTimescale))
			var units []api.MediaUnit
			for _, unit := range restartLadder(frames, frames) { // never restarts
				if slices.Contains(s.lost, unit.TrackID) && unit.PTS >= lostFrom && unit.PTS < lostTo {
					continue
				}
				if slices.Contains(referenceAndAudio, unit.TrackID) && !unit.ArrivalTS.Before(resume) {
					unit.ArrivalTS = unit.ArrivalTS.Add(s.late)
				}
				unit.ArrivalTS = unit.ArrivalTS.Add(s.shift)
				units = append(units, unit)
			}
			sort.SliceStable(units, func(a, b int) bool { return units[a].ArrivalTS.Before(units[b].ArrivalTS) })
			placed := runStage(t, units, options)

			onNewMap := map[api.TrackID]int{}
			for _, unit := range placed {
				if unit.OnInterval {
					onNewMap[unit.Unit.TrackID]++
				}
			}
			for _, track := range []api.TrackID{legLo, legMid, legHi, legAud} {
				if onNewMap[track] == 0 {
					t.Errorf("%s placed nothing on the map the reference's late return set", track)
				}
			}
			if len(report.unanchorable) != 0 {
				t.Errorf("A26 refused %d units, want none: the siblings share the reference's clock", len(report.unanchorable))
			}
			if strings.Contains(logged.String(), "level=WARN") {
				t.Errorf("a WARN for siblings that share the reference's clock:\n%s", logged.String())
			}
		})
	}
}

// TestAReferenceJumpingForwardAloneLeavesItsSiblingsRefused is #2124: the
// reference (v1080) and the audio jump forward onto a new timeline four seconds
// in, their arrivals unbroken, while v720 and v540 keep counting. The map moves
// by the jump, and the siblings, which did not follow, are missing data, refused
// on A26 with one WARN naming each (user decision on #2124). At 2 s, one whole
// position, their keyframes stayed aligned and the band placed them one position
// behind the reference, uncounted; from 1.2 s to 3.5 s some or all of their
// units were placed, or held off the map uncounted. A late return after an outage moves the map forward too,
// but its siblings stay placed
// (TestAReferenceOutageReturningLateKeepsTheSiblingsThatShareItsClock).
func TestAReferenceJumpingForwardAloneLeavesItsSiblingsRefused(t *testing.T) {
	t.Parallel()
	const frames = 400
	jumpAt := stageEpoch.Add(4 * time.Second) // two segments, on a GOP boundary
	jumped := []api.TrackID{legHi, legAud}

	for _, jump := range []time.Duration{1200 * time.Millisecond, 2 * time.Second, 2500 * time.Millisecond,
		3500 * time.Millisecond, 4 * time.Second} {
		for _, shift := range []time.Duration{-600 * time.Millisecond, -400 * time.Millisecond, 0,
			400 * time.Millisecond, time.Second} {
			t.Run(fmt.Sprintf("jump %v, arrivals %v", jump, shift), func(t *testing.T) {
				t.Parallel()
				report := &recordingReporter{}
				options := ladderTracks()
				options.Report = report
				var logged strings.Builder
				options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

				units := skewedLadder(frames, nil)
				ticks := TicksIn(jump, MPEG2TSTimescale)
				for i := range units {
					if slices.Contains(jumped, units[i].TrackID) && !units[i].ArrivalTS.Before(jumpAt) {
						units[i].PTS += ticks
						units[i].DTS += ticks
					}
					units[i].ArrivalTS = units[i].ArrivalTS.Add(shift)
				}
				placed := runStage(t, units, options)

				onNewMap, all := map[api.TrackID]int{}, map[api.TrackID]int{}
				for _, unit := range placed {
					all[unit.Unit.TrackID]++
					if unit.OnInterval {
						onNewMap[unit.Unit.TrackID]++
					}
				}
				refused := map[api.TrackID]int{}
				for _, unit := range report.unanchorable {
					refused[unit.track]++
				}

				for _, track := range jumped {
					if onNewMap[track] == 0 {
						t.Errorf("%s placed nothing on the map the reference's jump set", track)
					}
					if refused[track] != 0 {
						t.Errorf("A26 refused %d of %s's units, want none: it jumped with the reference", refused[track], track)
					}
				}
				for _, leg := range []api.TrackID{legMid, legLo} {
					if onNewMap[leg] != 0 {
						t.Errorf("%s placed %d units on the map the reference's jump set, want none: a sibling "+
							"the reference leaves off the map is missing data (ADR-0012, #1262)", leg, onNewMap[leg])
					}
					if all[leg]+refused[leg] != frames {
						t.Errorf("%s placed %d units and A26 refused %d, want all %d: the rest went uncounted "+
							"on fluxpackr_units_unanchorable_total", leg, all[leg], refused[leg], frames)
					}
					if got := strings.Count(logged.String(), "track="+string(leg)+" reference="+string(legHi)); got != 1 {
						t.Errorf("the log names %s left out of the band %d times, want once:\n%s", leg, got, logged.String())
					}
				}
			})
		}
	}
}
