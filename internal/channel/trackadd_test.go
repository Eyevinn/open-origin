package channel

import (
	"cmp"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestATrackAddedByAnAudioUnitOpensAtTheVideosNextRandomAccessPoint is
// ADR-0008's track-added amendment and DEMUX-10's (dev-1878): a declared audio
// track the degraded start went on air without arrives mid-position, and the
// Configuration that adopts it opens at each video track's next random-access
// point, not at the audio unit.
//
// Opened at the audio unit, as it was, the boundary cut every video track's
// position short and opened the new Configuration mid-GOP: video lost that
// position, and the takeover was announced as far in the past as the audio unit
// sat into its position. The audio before the video's random-access point has no
// Configuration to go to, so it is dropped and counted on the sink edge.
//
// The capture's GOP is d, so the next random-access point opens the next
// position. The audio arrives 1.75 s into its position, as the live lane's unit
// did (dev-1878's 1.76 s), but with the video still in the audio's own position,
// which the live lane's was not (the last row). A GOP of half a position, which PKG-6
// allows, puts a random-access point in the middle of each position; the audio
// arriving 0.29 s into its position, before that point, must still wait for the
// one that opens the next position, or the boundary cuts the position in half.
// Arriving just before that point, so that it is the video's first unit after
// the audio, it must still be known to sit inside the position the video was
// already in.
//
// The last row is the live lane's shape (dev-2044; its 105 dropped a-main units are
// 2.24 s): the audio trails the video, so by the time the audio unit that
// triggers the add arrives, the video's random-access point for the audio's next
// position is already placed. That point is not ahead of the trigger, so the
// boundary cannot take it: the add waits for the one after, two positions past
// the audio's own, and the audio of the position between is dropped as well.
func TestATrackAddedByAnAudioUnitOpensAtTheVideosNextRandomAccessPoint(t *testing.T) {
	t.Parallel()
	same := func(u []fixtureUnit) []fixtureUnit { return u }
	for _, tc := range []struct {
		name   string
		tracks []trackSpec
		units  func([]fixtureUnit) []fixtureUnit
		gop    func([]fixtureUnit) []fixtureUnit
		at     time.Duration
		// opens is how many positions after the audio unit's own the adopting
		// Configuration opens in, and trail how far the audio is delivered behind
		// the video it was captured with; at is when the audio unit arrives, so
		// it is captured at at-trail.
		opens int64
		trail time.Duration
	}{
		{"one video track", declaredFixtureTracks(), same, same, 7760 * time.Millisecond, 1, 0},
		{"a ladder", ladderTracks(), ladderFixture, same, 7760 * time.Millisecond, 1, 0},
		{"a GOP of half a position", declaredFixtureTracks(), same, halfGOP, 6300 * time.Millisecond, 1, 0},
		{"a GOP of half a position, the audio just before its mid-position random-access point",
			declaredFixtureTracks(), same, halfGOP, 6990 * time.Millisecond, 1, 0},
		{"the audio trailing the video past its next random-access point",
			declaredFixtureTracks(), same, same, 8080 * time.Millisecond, 2, 320 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fed := audioTrailing(tc.units(repeated(readFixture(t), 3)), tc.trail)
			// Counted on the capture, whose every random-access point opens a position.
			_, beforeRAP := audioArrivesAt(t, fed, tc.at)
			units, _ := audioArrivesAt(t, tc.gop(fed), tc.at)
			run := runTrackAdd(t, tc.tracks, units)

			opened := openedConfigurations(channelEvents(t, run.events))
			if len(opened) != 2 || !slices.Contains(opened[1].Tracks, "a-main") {
				t.Fatalf("the log opened Configurations carrying %v, want two, the second carrying a-main", trackSets(opened))
			}
			before, after := opened[0].ConfigID, opened[1].ConfigID
			triggerPosition := segmentAt(t, mustGrid(t), sinkEpoch) + int64((tc.at-tc.trail)/sinkSegment)

			audio := storedSegmentsUnderConfig(t, run.segments, after, "a-main")
			if len(audio) == 0 {
				t.Fatal("the adopting Configuration stored no a-main segment")
			}
			for _, track := range tc.tracks {
				if track.id == "a-main" {
					continue
				}
				old := storedSegmentsUnderConfig(t, run.segments, before, track.id)
				adopted := storedSegmentsUnderConfig(t, run.segments, after, track.id)
				if len(old) < 2 || len(adopted) == 0 {
					t.Fatalf("%s: positions %v before the add and %v after it, want both", track.id, old, adopted)
				}
				if adopted[0] != audio[0] {
					t.Errorf("%s opens the adopting Configuration at position %d and a-main at %d: the "+
						"boundary is at the audio unit, not at the video's random-access point",
						track.id, adopted[0], audio[0])
				}
				if want := triggerPosition + tc.opens; adopted[0] != want {
					t.Errorf("%s opens the adopting Configuration at position %d, want %d: %d after the "+
						"audio unit's own, %d", track.id, adopted[0], want, tc.opens, triggerPosition)
				}
				last := old[len(old)-1]
				if last != adopted[0]-1 {
					t.Errorf("%s: the old Configuration ends at position %d and the adopting one opens at "+
						"%d: video lost the positions between", track.id, last, adopted[0])
				}
				ref := api.TrackRef{Channel: "ch-a", ConfigID: before, Track: track.id}
				whole := len(samplesUnder(t, run, ref, old[len(old)-2]))
				if got := len(samplesUnder(t, run, ref, last)); got != whole {
					t.Errorf("%s: the old Configuration's last position holds %d samples and the one "+
						"before it %d: the add cut it short", track.id, got, whole)
				}
			}

			// The a-main units placed below the boundary are dropped, never silently:
			// every unit fed is either written or counted on the sink edge. Not all
			// of the ones fed before the video's random-access point are dropped,
			// because audio leads video into a position by a frame or two.
			dropped := run.states.droppedOnTracks(monitor.EdgeSink)["a-main"]
			if dropped == 0 || dropped > beforeRAP {
				t.Errorf("%d a-main units counted dropped on the sink edge, want some and at most the "+
					"%d fed before the video's random-access point", dropped, beforeRAP)
			}
			written := 0
			for _, seg := range audio {
				ref := api.TrackRef{Channel: "ch-a", ConfigID: after, Track: "a-main"}
				written += len(samplesUnder(t, run, ref, seg))
			}
			if fed := countTrack(units, "a-main"); written+dropped != fed {
				t.Errorf("a-main: %d units fed, %d written and %d counted dropped: %d went nowhere",
					fed, written, dropped, fed-written-dropped)
			}
		})
	}
}

// TestATrackAddWhoseVideoStopsStillOpens is the add wait's bound: the video stops
// before its next random-access point, and the audio track is adopted anyway,
// where the audio unit put it, rather than held for good.
func TestATrackAddWhoseVideoStopsStillOpens(t *testing.T) {
	t.Parallel()
	units, _ := audioArrivesAt(t, repeated(readFixture(t), 3), 7760*time.Millisecond)
	stopped := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if unit.track == "v720" && unit.arrivalOffset > 7900*time.Millisecond {
			continue
		}
		stopped = append(stopped, unit)
	}
	run := runTrackAdd(t, declaredFixtureTracks(), stopped)

	opened := openedConfigurations(channelEvents(t, run.events))
	if len(opened) != 2 || !slices.Contains(opened[1].Tracks, "a-main") {
		t.Fatalf("the log opened Configurations carrying %v, want two, the second carrying a-main", trackSets(opened))
	}
	if got := storedSegmentsUnderConfig(t, run.segments, opened[1].ConfigID, "a-main"); len(got) == 0 {
		t.Error("the adopting Configuration stored no a-main segment: the add waited for a video " +
			"random-access point that never came")
	}
}

// runTrackAdd drains units under the degraded start policy, so a track absent at
// the start goes on air without it and is adopted when it arrives.
func runTrackAdd(t *testing.T, tracks []trackSpec, units []fixtureUnit) *starvedRun {
	t.Helper()

	run := &starvedRun{states: &recordingStates{}, events: newTimeline(t), segments: store.NewMemory(store.Options{})}
	options := sinkOptions(run.segments, run.events, sinkEpoch)
	options.Tracks = tracks
	options.StartPolicy = "degraded"
	options.StartGrace = 4 * time.Second
	options.Report = run.states
	if err := drainFixture(t, options, units); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return run
}

// audioArrivesAt drops a-main until at and makes its first unit from there
// restate the capture's ASC, which is how an audio input that comes up late is
// first described. It also returns how many a-main units are fed from that one
// up to the first video random-access point after it, and the units of audio that
// trail that point and still precede it in presentation time.
func audioArrivesAt(t *testing.T, units []fixtureUnit, at time.Duration) ([]fixtureUnit, int) {
	t.Helper()

	var sets *api.ParamSets
	for _, unit := range units {
		if unit.track == "a-main" && unit.paramSets != nil {
			sets = unit.paramSets
			break
		}
	}
	if sets == nil {
		t.Fatal("the capture's a-main states no ASC")
	}

	out := make([]fixtureUnit, 0, len(units))
	triggered, reachedRAP, beforeRAP := false, false, 0
	var rapPTS int64
	for _, unit := range units {
		if unit.track == "a-main" {
			if unit.arrivalOffset < at {
				continue
			}
			if !triggered {
				unit.paramSets, triggered = sets, true
			}
		}
		if triggered && !reachedRAP {
			if unit.track == "a-main" {
				beforeRAP++
			} else if unit.randomAccess {
				reachedRAP, rapPTS = true, unit.pts
			}
		} else if reachedRAP && unit.track == "a-main" && unit.pts < rapPTS {
			// Audio that trails the video is delivered after the point it precedes.
			beforeRAP++
		}
		out = append(out, unit)
	}
	if !reachedRAP {
		t.Fatalf("no video random-access point after %v", at)
	}
	return out, beforeRAP
}

// audioTrailing delivers every a-main unit lag after the arrival it was captured
// at, so the audio trails the video it was captured with, as ffmpeg's TS
// interleave delivers it (by about 0.32 s on the live lane).
func audioTrailing(units []fixtureUnit, lag time.Duration) []fixtureUnit {
	out := slices.Clone(units)
	for i := range out {
		if out[i].track == "a-main" {
			out[i].arrivalOffset += lag
		}
	}
	slices.SortStableFunc(out, func(a, b fixtureUnit) int { return cmp.Compare(a.arrivalOffset, b.arrivalOffset) })
	return out
}

// halfGOP marks a random-access point halfway between each two of every video
// track's, which halves the capture's GOP.
func halfGOP(units []fixtureUnit) []fixtureUnit {
	out := slices.Clone(units)
	runs := map[api.TrackID][]int{}
	for i, unit := range out {
		if unit.track == "a-main" {
			continue
		}
		if unit.randomAccess {
			if run := runs[unit.track]; len(run) > 0 {
				out[run[len(run)/2]].randomAccess = true
			}
			runs[unit.track] = nil
		}
		runs[unit.track] = append(runs[unit.track], i)
	}
	return out
}

// trackSets is each opened Configuration's track set, for a failure message.
func trackSets(opened []api.ConfigurationOpened) [][]api.TrackID {
	sets := make([][]api.TrackID, 0, len(opened))
	for _, config := range opened {
		sets = append(sets, config.Tracks)
	}
	return sets
}

// countTrack is how many of units are track's.
func countTrack(units []fixtureUnit, track api.TrackID) int {
	n := 0
	for _, unit := range units {
		if unit.track == track {
			n++
		}
	}
	return n
}
