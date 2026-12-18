package timing

import (
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: a late return whose keyframe stays on the anchor's map opens no new
// interval (#1421), and the guards that keep a real rate or map change opening one.

// lateCut is one tap cut under a running encoder: video frames [from, to) and
// the audio beside them never come, and the units after it arrive late by
// late, catching up linearly over three seconds, as a relay or a node that
// resumed behind delivers them. flagged sets the demux's continuity flag on
// the first video unit after it.
type lateCut struct {
	from, to int
	late     time.Duration
	flagged  bool
}

// lateReturn is v720 at 25 fps with an IDR every 50 frames, and audio, cut
// by cuts. Each track arrives in its own order (one leg each, the HEVC lane's
// shape), and the timestamps continue the encoder's own timeline.
func lateReturn(frames int, cuts ...lateCut) []api.MediaUnit {
	const catchUp = 75 // frames, three seconds
	behind := func(src int64) time.Duration {
		frame := int(src / videoStep)
		for _, cut := range cuts {
			if frame >= cut.to && frame < cut.to+catchUp {
				return cut.late * time.Duration(cut.to+catchUp-frame) / catchUp
			}
		}
		return 0
	}
	last := map[api.TrackID]time.Time{}
	arrival := func(track api.TrackID, src int64) time.Time {
		at := stageEpoch.Add(time.Duration(src)*time.Second/time.Duration(MPEG2TSTimescale) + behind(src))
		if at.Before(last[track]) {
			at = last[track]
		}
		last[track] = at
		return at
	}
	var units []api.MediaUnit
	for frame := range frames {
		lost, flagged := false, false
		for _, cut := range cuts {
			lost = lost || frame >= cut.from && frame < cut.to
			flagged = flagged || cut.flagged && frame == cut.to
		}
		if lost {
			continue
		}
		pts := int64(frame) * videoStep
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts, ArrivalTS: arrival("v720", pts),
			RandomAccess: frame%50 == 0, Discontinuity: flagged})
		for _, pts := range audioBetween(frame) {
			units = append(units, api.MediaUnit{TrackID: "a-main", PTS: pts, DTS: pts, RandomAccess: true,
				ArrivalTS: arrival("a-main", pts)})
		}
	}
	sortByArrival(units)
	return units
}

// TestALateReturnWhoseIDRStaysOnTheAnchorsMapOpensNoInterval is #1421. A tap
// cut under a running encoder returns on the encoder's own timeline, and a
// return late by more than DriftTolerance is held and corroborated as a break
// (anomalous's backward half, #253). The anchor its IDR snaps from its arrival
// (ADR-0002, down) lands in the position the anchor in force already maps that
// IDR to whenever the lateness left the IDR's arrival inside it: the same map.
// Opened as an Interval, it was an anchor-broken row with nothing moved, which
// the HEVC filler lane read as a recovery that re-anchored (ee54f2c0: 106.000 s
// of PTS against 106.000 s of anchor). Such a run is placed on the anchor in
// force. A return late enough that its IDR arrives a position on moves the map
// by that position, and still opens one.
func TestALateReturnWhoseIDRStaysOnTheAnchorsMapOpensNoInterval(t *testing.T) {
	t.Parallel()
	const frames = 1000
	for _, tc := range []struct {
		name       string
		late       time.Duration
		boundaries int
	}{
		// The IDR at frame 700 (28 s), ten frames after the return, arrives at
		// 29.727 s, in its own position, after the run's verdict (Debounce).
		{"1.3 s late, the IDR inside its own position", 1300 * time.Millisecond, 0},
		// At 30.247 s, a position on: the map moves by d.
		{"1.9 s late, the IDR a position on", 1900 * time.Millisecond, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			placed := runStage(t, lateReturn(frames, lateCut{from: 503, to: 690, late: tc.late}), options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != tc.boundaries {
				t.Fatalf("%d boundaries, want %d: %v", len(boundaries), tc.boundaries, describe(boundaries))
			}
			for _, b := range boundaries {
				first := placed[0].Anchor
				if SameMap(api.TimingAnchor{PTS: first.PTS, At: first.At}, api.TimingAnchor{PTS: b.Anchor.PTS, At: b.Anchor.At},
					b.Anchor.Timescale) {
					t.Errorf("the Interval opened at %s pts %d maps every timestamp where the one before it did",
						b.Unit.TrackID, b.Unit.PTS)
				}
			}
			// The returning video from its IDR on is placed, all of it, and once it
			// is, every track is on the one map again: the offset the late audio
			// was given meanwhile (#233's override) goes, as a re-anchor clears it.
			sent, got := 0, 0
			for _, unit := range lateReturn(frames, lateCut{from: 503, to: 690, late: tc.late}) {
				if unit.TrackID == "v720" && unit.PTS >= 700*videoStep {
					sent++
				}
			}
			for _, p := range placed {
				if p.Unit.TrackID == "v720" && p.Unit.PTS >= 700*videoStep {
					got++
				}
				first := placed[0].Anchor
				if tc.boundaries == 0 && got > 0 && !SameMap(api.TimingAnchor{PTS: first.PTS, At: first.At},
					api.TimingAnchor{PTS: p.Anchor.PTS, At: p.Anchor.At}, p.Anchor.Timescale) {
					t.Fatalf("%s pts %d is placed on a map of its own: %+v against %+v", p.Unit.TrackID, p.Unit.PTS,
						p.Anchor, first)
				}
			}
			if got != sent {
				t.Errorf("v720 placed %d of the %d units sent from the IDR after the cut", got, sent)
			}
			heads := openers(placed, "v720")
			first := int64(math.MaxInt64)
			for segment := range heads {
				first = min(first, segment)
			}
			for idr := 700; idr < frames; idr += 50 {
				if segment := first + int64(idr/50+tc.boundaries); !heads[segment] {
					t.Errorf("the IDR at frame %d does not open position %d on its boundary", idr, segment)
				}
			}
		})
	}
}

// audioOffItsVideo counts the a-main units placed more than 100 ms off the map
// of the v720 unit placed last before them: grid time less media time, each on
// its own track's map.
func audioOffItsVideo(placed []GridUnit) int {
	offset := func(p GridUnit) time.Duration {
		timescale := int64(VideoTimescale)
		if p.Unit.TrackID == "a-main" {
			timescale = AudioTimescale
		}
		return ticksDuration(p.Anchor.GridTime(p.Grid, p.Unit.PTS, timescale)-p.Grid.TicksSince(stageEpoch, timescale),
			timescale) - time.Duration(p.Unit.PTS)*time.Second/time.Duration(MPEG2TSTimescale)
	}
	off, have := 0, false
	var video time.Duration
	for _, p := range placed {
		if p.Unit.TrackID == "v720" {
			video, have = offset(p), true
			continue
		}
		if d := offset(p) - video; have && (d > 100*time.Millisecond || d < -100*time.Millisecond) {
			off++
		}
	}
	return off
}

// TestALateReturnAfterASameMapReleaseKeepsTheAudioOnItsVideosMap is review B1
// on #1430. A same-map release re-measures every track's Interval offset, as a
// re-anchor does, and a re-anchor's new Interval measures it from units at or
// past its boundary. Measured instead from the audio that returned ahead of the
// IDR, 3.55 s late where the IDR, 19 frames on, was 2.65 s late, the audio's
// offset sat about 0.9 s off the video's, and the next late return (#233's
// override, judged from it) put 259 audio units more than 100 ms off their
// video (at 6b87c0a6). Three cuts, each
// returning late (the reviewer's seed 98, without its jitter): the first moves
// the map by d, the second lands its IDR on the map in force, and the third
// returns 2 s late.
func TestALateReturnAfterASameMapReleaseKeepsTheAudioOnItsVideosMap(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	placed := runStage(t, lateReturn(1300,
		lateCut{from: 250, to: 453, late: 3550 * time.Millisecond},
		lateCut{from: 612, to: 831, late: 3550 * time.Millisecond},
		lateCut{from: 1007, to: 1162, late: 2040 * time.Millisecond},
	), options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 1 {
		t.Errorf("%d boundaries, want 1, the first cut's: %v", len(boundaries), describe(boundaries))
	}
	if off := audioOffItsVideo(placed); off != 0 {
		t.Errorf("%d audio units placed more than 100 ms off their video's map, want 0", off)
	}
}

// TestARateChangeOnTheMapInForceStillOpensAConfiguration is the guard's other
// side (review N2 on #1430): a run that settled at a new frame rate opens a
// Configuration whatever its anchor, since the rate is the Configuration's
// (TIME-1). Here the encoder stopped for 10 s and came back at 50 fps on the
// wall clock, 1.3 s late, so its IDR snaps onto the map in force.
func TestARateChangeOnTheMapInForceStillOpensAConfiguration(t *testing.T) {
	t.Parallel()
	at := func(pts int64) time.Time {
		return stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	var units []api.MediaUnit
	for frame := range 200 {
		pts := int64(frame) * videoStep
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts, ArrivalTS: at(pts),
			RandomAccess: frame%50 == 0})
	}
	for frame := range 300 {
		pts := 450*videoStep + int64(frame)*videoStep/2
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts,
			ArrivalTS: at(pts).Add(1300 * time.Millisecond), RandomAccess: frame%100 == 0})
	}
	options := videoOnly()
	options.Classification = ladderPolicy()
	placed := runStage(t, units, options)

	reconfigures := 0
	for _, p := range placed {
		if p.Reconfigures {
			reconfigures++
			first := placed[0].Anchor
			if !SameMap(api.TimingAnchor{PTS: first.PTS, At: first.At}, api.TimingAnchor{PTS: p.Anchor.PTS, At: p.Anchor.At},
				p.Anchor.Timescale) {
				t.Errorf("the fixture's new Configuration is not on the map in force: %+v against %+v", p.Anchor, first)
			}
		}
	}
	if reconfigures != 1 {
		t.Errorf("the rate change opened %d Configurations, want 1", reconfigures)
	}
	if got, want := placed[len(placed)-1].Grid.Config().FrameRate, (api.Rational{Num: 50, Den: 1}); got != want {
		t.Errorf("the run ended at %d/%d, want %d/%d", got.Num, got.Den, want.Num, want.Den)
	}
}

// TestAnAudioOverrideAfterASameMapReleaseStaysWithinTheFeedsLateness is the
// re-measured offset's other half (#1421). The audio's own late return can be
// repaired by an override (#233) after the video's IDR was released on the map
// in force, and every unit placed on that override reads the override's offset.
// Recorded only from the IDR's PTS on, that reading came seconds into the
// catch-up, a different phase from the one the override was measured at, and
// the next late return's override stacked on it: the audio sat 4.3 s off its
// video in a feed never more than 3.64 s late (the reviewer's seed 242, without
// its jitter). A unit on an override records as the re-anchor did, at once.
// The audio still sits 1.88 s off here, on the override its first return was
// given, as at the epic's base, where the re-anchor left the same override.
func TestAnAudioOverrideAfterASameMapReleaseStaysWithinTheFeedsLateness(t *testing.T) {
	t.Parallel()
	const latest = 3640 * time.Millisecond
	options := twoTracks()
	options.Classification = ladderPolicy()
	placed := runStage(t, lateReturn(1100,
		lateCut{from: 250, to: 403, late: 3070 * time.Millisecond},
		lateCut{from: 584, to: 759, late: latest},
	), options)

	origin := func(a Anchor) time.Time {
		return a.At.Add(-time.Duration(a.PTS) * time.Second / time.Duration(a.Timescale))
	}
	var video *GridUnit
	for i := range placed {
		if placed[i].Unit.TrackID == "v720" {
			video = &placed[i]
			continue
		}
		if video == nil {
			continue
		}
		if d := origin(placed[i].Anchor).Sub(origin(video.Anchor)); d > latest || d < -latest {
			t.Fatalf("a-main pts %d sits %v off its video, more than the feed was ever late (%v)",
				placed[i].Unit.PTS, d, latest)
		}
	}
}

// TestALateReturnAfterARestartBelowASameMapReleaseIsStillHeld is review N5 on
// #1430: the re-measure a same-map release starts is tied to the anchor it
// released on. Here the release is at the IDR's PTS P (28 s), and an encoder
// restarted from zero 40.5 s into the channel re-anchors with a timeline that
// runs below P. Its next cut returns 1.9 s late: more than DriftTolerance past
// the restart's own offset, so #253's backward half holds it and its IDR moves
// the map by d, as at the epic's base. Untied, no track would record its
// offset under the restart's anchor until its PTS passed P, so the return was
// judged from zero, inside a segment plus the tolerance, and placed late on
// the restart's anchor.
func TestALateReturnAfterARestartBelowASameMapReleaseIsStillHeld(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	units := lateReturn(1000, lateCut{from: 503, to: 690, late: 1300 * time.Millisecond})
	for _, unit := range lateReturn(500, lateCut{from: 250, to: 440, late: 1900 * time.Millisecond}) {
		unit.ArrivalTS = unit.ArrivalTS.Add(40500 * time.Millisecond)
		units = append(units, unit)
	}
	placed := runStage(t, units, options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 2 {
		t.Fatalf("%d boundaries, want 2, the restart's and its late return's: %v", len(boundaries),
			describe(boundaries))
	}
	if restart, held := boundaries[0].Anchor, boundaries[1].Anchor; SameMap(api.TimingAnchor{PTS: restart.PTS,
		At: restart.At}, api.TimingAnchor{PTS: held.PTS, At: held.At}, held.Timescale) {
		t.Errorf("the late return's Interval at pts %d maps every timestamp where the restart's did",
			boundaries[1].Unit.PTS)
	}
}

// TestALateReturnWithNoIDRInItsHoldPutsTheAudioBackOnItsVideosMap is #1429.
// Both tracks return 1.3 s late on the encoder's own timeline and are held as a
// break (#253). The audio cannot break the anchor, so #233 gives it an override
// shifted by its lateness. The video's run corroborates, but its IDR (frame 700)
// is not in it when frame 688 reads inside the tolerance again and releases the
// run onto the anchor in force (send), so breakAnchor never ran and nothing
// cleared the override: every returning audio unit sat 1.3 s off its video
// (1556 of 1556 at the epic's base). The release clears every override, as a
// same-map one does (#1430), and the audio is back on its video's map from the
// video's release on. What the audio placed during the
// hold stays where the override put it, and no returning unit is refused.
func TestALateReturnWithNoIDRInItsHoldPutsTheAudioBackOnItsVideosMap(t *testing.T) {
	t.Parallel()
	for _, end := range []int{670, 680} {
		t.Run(fmt.Sprintf("cut ends at frame %d", end), func(t *testing.T) {
			options := twoTracks()
			options.Classification = ladderPolicy()
			units := lateReturn(1500, lateCut{from: 503, to: end, late: 1300 * time.Millisecond})
			placed := runStage(t, units, options)

			if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
				t.Errorf("%d boundaries, want 0: %v", len(boundaries), describe(boundaries))
			}
			if len(placed) != len(units) {
				t.Errorf("%d units placed of the %d sent", len(placed), len(units))
			}
			released := slices.IndexFunc(placed, func(p GridUnit) bool {
				return p.Unit.TrackID == "v720" && p.Unit.PTS >= int64(end)*videoStep
			})
			if released < 0 {
				t.Fatal("no returning v720 unit was placed")
			}
			if off := audioOffItsVideo(placed[released:]); off != 0 {
				t.Errorf("%d audio units placed more than 100 ms off their video's map after the video's release, want 0",
					off)
			}
		})
	}
}

// TestAnOnTimeReturnAfterANoIDRReleaseIsPlacedWhereItBelongs pins what the
// no-IDR release keeps (#1429, the user's narrowing of 2026-10-27): the
// overrides go and the Interval offsets stay. The anchor did not move, and an
// offset recorded again at the release reads the lateness at that instant: the
// video's at the run's first unit, 1.3 s late, against the 0.6 s the snap left
// it. A later cut whose return is on time then reads 1.3 s ahead of that offset,
// more than DriftTolerance, and was held as a forward break: its video before
// the next IDR was dropped. Kept, the offset the Interval began with judges the
// on-time return as the continuation it is.
func TestAnOnTimeReturnAfterANoIDRReleaseIsPlacedWhereItBelongs(t *testing.T) {
	t.Parallel()
	options := twoTracks()
	options.Classification = ladderPolicy()
	units := lateReturn(1500,
		lateCut{from: 503, to: 670, late: 1300 * time.Millisecond},
		lateCut{from: 900, to: 1013},
	)
	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Errorf("%d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if len(placed) != len(units) {
		t.Errorf("%d units placed of the %d sent", len(placed), len(units))
	}
}
