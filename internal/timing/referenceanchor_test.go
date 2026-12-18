package timing

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: how the channel's first anchor treats an absent or late reference
// leg (#1390, decision 31).

// TestAnAbsentReferenceLegDoesNotHoldTheChannelOffAir is #1390's fallback: the
// channel's first anchor waits for ReferenceVideo's IDR (decision 31), and when
// that leg never comes it anchors on the first video IDR held once that IDR is
// a segment old by arrival, or once MaxHeld has no more room than the rate
// measurement needs, whichever is first (#1416). A degraded start goes on air
// without an absent track, the reference one included (internal/channel's
// TestADocumentsDegradedStartPolicyGoesOnAirWithoutAnAbsentTrack), so waiting
// for it without bound would hold the channel until MaxHeld faulted it. Both
// rows feed lo alone with hi the reference: one at the frame rate, which a
// segment's arrival ends, and one as a burst all stamped at one instant, as a
// capture replayed at socket speed arrives, which only the held count can end:
// lo's rate, measured during the wait, then builds the grid at once, so
// nothing reaches MaxHeld without one (ING-12). Every lo unit is placed in
// each, and the stage breaks no invariant.
func TestAnAbsentReferenceLegDoesNotHoldTheChannelOffAir(t *testing.T) {
	for _, tc := range []struct {
		name   string
		frames int64
		paced  bool
	}{
		// Fewer than the count's end, so only the arrival bound can end it.
		{"paced, a segment's arrival ends the wait", DefaultMaxHeld/2 - 1, true},
		{"a burst, the held count ends the wait", DefaultMaxHeld + 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := ladderTracks()
			delete(options.Tracks, legMid)
			delete(options.Tracks, legAud)
			options.ReferenceVideo = legHi
			report := &recordingReporter{}
			options.TimingInvariants, options.Report = true, report
			var units []api.MediaUnit
			for n := range tc.frames {
				src := n * videoStep
				at := stageEpoch
				if tc.paced {
					at = at.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
				}
				units = append(units,
					api.MediaUnit{TrackID: legLo, PTS: src, DTS: src, RandomAccess: n%ladderGOP == 0, ArrivalTS: at})
			}

			placed := runStage(t, units, options)

			if got := placedOn(placed, legLo); got != int(tc.frames) {
				t.Errorf("%s placed %d of %d units sent", legLo, got, tc.frames)
			}
			if got := lostPositions(placed, legLo); got != 0 {
				t.Errorf("%s lost %d positions, want 0", legLo, got)
			}
			noInvariantCounted(t, report)
		})
	}
}

// referenceLadder is #1416's ladder: lo, hi (the reference) and AAC at 25 fps,
// paced by arrival, d = segment, both legs on one GOP of gop frames. hi joins
// at frame join and its first IDR is frame idr, 30 ms early against lo, as
// #1262's ladders are. It returns the units and where in held hi's first IDR
// comes, counted from 1.
func referenceLadder(segment time.Duration, gop, join, idr int) (StageOptions, []api.MediaUnit, int) {
	const frames = 900
	options := ladderTracks()
	delete(options.Tracks, legMid)
	options.SegmentDuration = int64(segment/time.Second) * VideoTimescale
	options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
	var units []api.MediaUnit
	held := 0
	for frame := range frames {
		src := int64(frame) * videoStep
		at := stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
		units = append(units, api.MediaUnit{TrackID: legLo, PTS: src + 2700, DTS: src + 2700,
			ArrivalTS: at, RandomAccess: frame%gop == 0})
		if frame >= join {
			if frame == idr {
				held = len(units) + 1
			}
			units = append(units, api.MediaUnit{TrackID: legHi, PTS: src, DTS: src,
				ArrivalTS: at, RandomAccess: frame >= idr && (frame-idr)%gop == 0})
		}
		for _, a := range audioBetween(frame) {
			units = append(units, api.MediaUnit{TrackID: legAud, PTS: a, DTS: a, RandomAccess: true,
				ArrivalTS: stageEpoch.Add(time.Duration(a) * time.Second / time.Duration(MPEG2TSTimescale))})
		}
	}
	return options, units, held
}

// TestAReferenceLegWithinWhatMaxHeldHoldsIsWaitedFor is #1416: the stage
// waits for ReferenceVideo's IDR for one segment by arrival from lo's, or
// while MaxHeld has room for the rate measurement, whichever ends first
// (chooseAnchor). The count's end is derived, not tuned (user, 2026-11-10):
// lo's rate is measured during the wait, so a ladder on a broadcast rate
// waits until about two frames' units are left under MaxHeld, about 5.2 s
// for two legs and AAC at 25 fps (DefaultMaxHeld kept, criterion 1 narrowed
// to that window). Before #1416 the count was half of MaxHeld, about 2.6 s,
// and both rows anchored on lo (TestAReferenceLegPastHalfOfMaxHeldIsNotWaitedFor,
// accepted on #1390). Each row anchors on hi's IDR: the channel's first
// Interval is pinned on it, none re-opens, no leg loses a position, and
// invariant A4, which reads the same end, counts nothing.
func TestAReferenceLegWithinWhatMaxHeldHoldsIsWaitedFor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		join, idr int
	}{
		{"the reference joins at 3.8 s, its IDR at 4 s", 95, 100},
		{"the reference on air from the start, its IDR at 5 s", 0, 125},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options, units, held := referenceLadder(6*time.Second, 25, tc.join, tc.idr)
			if held <= DefaultMaxHeld/2 {
				t.Fatalf("hi's IDR is held %dth, within half of MaxHeld (%d): the row does not pass "+
					"the count before #1416", held, DefaultMaxHeld/2)
			}
			report := &recordingReporter{}
			options.TimingInvariants, options.Report = true, report

			placed := runStage(t, units, options)

			if got, want := placed[0].Anchor.PTS, int64(tc.idr)*videoStep; got != want {
				t.Errorf("the channel's first Interval is pinned on PTS %d, want %s's IDR at %d, held %dth: "+
					"the start wait ended before it (#1416)", got, legHi, want, held)
			}
			if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
				t.Errorf("the channel re-opened %v, want none: the reference took the first anchor", describe(boundaries))
			}
			for _, track := range []api.TrackID{legLo, legHi} {
				if got := lostPositions(placed, track); got != 0 {
					t.Errorf("%s lost %d positions, want 0", track, got)
				}
			}
			noInvariantCounted(t, report)
		})
	}
}

// TestAReferenceLegPastWhatMaxHeldHoldsIsNotWaitedFor pins what MaxHeld still
// costs (#1416, DefaultMaxHeld kept by the user on 2026-11-10). hi is on air
// from the start and its first IDR comes at 5.2 s, within d = 6 s by arrival
// but held about 506th, with less room under MaxHeld than its own rate
// measurement needs: latched there, it would have no rate when the held count
// reached MaxHeld, and the stage would fault (ING-12). The stage anchors on lo
// with lo's rate, measured during the wait, and places at once.
//
// lo gives the map and no authority (#1262, decision O1 of 2026-10-28): hi's
// first IDR, more than half a frame early, opens no position on lo's map, so it
// re-anchors the channel once, and hi loses that one position where it lost
// every one it spanned. lo, 30 ms late on hi's map, still opens its own.
func TestAReferenceLegPastWhatMaxHeldHoldsIsNotWaitedFor(t *testing.T) {
	const frames, hiIDR = 900, 130 // 5.2 s, on the 0.4 s GOP both legs share
	options, units, held := referenceLadder(6*time.Second, 10, 0, hiIDR)
	if held >= DefaultMaxHeld {
		t.Fatalf("hi's IDR is held %dth, past MaxHeld (%d): the row does not reach the count's end", held, DefaultMaxHeld)
	}
	report := &recordingReporter{}
	options.TimingInvariants, options.Report = true, report

	placed := runStage(t, units, options)

	if got := placedOn(placed, legLo); got != frames {
		t.Fatalf("%s placed %d of %d units: the stage stopped, at MaxHeld with no rate (ING-12)", legLo, got, frames)
	}
	if got, want := placed[0].Anchor.PTS, int64(2700); got != want {
		t.Errorf("the channel's first Interval is pinned on PTS %d, want lo's first IDR at %d: the stage waited "+
			"for %s past what MaxHeld holds", got, want, legHi)
	}
	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 || boundaries[0].Unit.TrackID != legHi || boundaries[0].Unit.PTS != hiIDR*videoStep {
		t.Fatalf("the channel opened %v, want one Interval on %s's first IDR: the reference leg re-anchors "+
			"a fallback start once", describe(boundaries), legHi)
	}
	if got := lostPositions(placed, legHi); got != 1 {
		t.Errorf("%s lost %d positions, want 1: the one its re-anchoring IDR opened", legHi, got)
	}
	if got := lostPositions(placed, legLo); got != 0 {
		t.Errorf("%s lost %d positions, want 0", legLo, got)
	}
	noInvariantCounted(t, report)
}

// TestAReferenceLegOnAWideLadderIsWaitedFor is #1853: three legs and four AAC
// languages at 25 fps hold 10.5 units a frame, so maxRateSteps' frames are
// more units than MaxHeld, and a count that ended on that need before lo's
// rate was named ended at lo's first frame, before lo's exact clock could name
// it. The stage anchored on lo, and hi's IDR 0.4 s later re-anchored it and
// lost a position, where the count before #1416 (half of MaxHeld) waited for
// it. waitEnd does not end on that need within the frames an exact clock names
// its rate in, so the wait lasts until hi's IDR, paced or in a burst, and on a
// millisecond clock at 25 fps, whose 40 ms steps are as exact, without a fault.
func TestAReferenceLegOnAWideLadderIsWaitedFor(t *testing.T) {
	const frames, gop, hiIDR = 300, 10, 10 // hi on air from the start, its first IDR on the GOP all legs share
	audio := []api.TrackID{legAud, "a-two", "a-three", "a-four"}
	for _, ticks := range []int64{MPEG2TSTimescale, millisecondTimescale} {
		for name, paced := range map[string]bool{"paced": true, "a burst": false} {
			t.Run(fmt.Sprintf("%d Hz, %s", ticks, name), func(t *testing.T) {
				scale := MPEG2TSTimescale / ticks // a frame's 40 ms and an AAC frame's 1920 ticks are whole on both
				options := ladderTracks()
				options.SourceTimescale = ticks
				options.SegmentDuration = 2 * VideoTimescale
				for _, a := range audio[1:] {
					options.Tracks[a] = Track{Timescale: AudioTimescale}
				}
				options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
				var units []api.MediaUnit
				for frame := range frames {
					src := int64(frame) * videoStep
					at := stageEpoch
					if paced {
						at = at.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
					}
					src /= scale
					units = append(units,
						api.MediaUnit{TrackID: legLo, PTS: src, DTS: src, ArrivalTS: at, RandomAccess: frame%gop == 0},
						api.MediaUnit{TrackID: legMid, PTS: src, DTS: src, ArrivalTS: at, RandomAccess: frame%gop == 0},
						api.MediaUnit{TrackID: legHi, PTS: src, DTS: src, ArrivalTS: at,
							RandomAccess: frame >= hiIDR && frame%gop == 0})
					for _, p := range audioBetween(frame) {
						for _, a := range audio {
							units = append(units, api.MediaUnit{TrackID: a, PTS: p / scale, DTS: p / scale,
								RandomAccess: true, ArrivalTS: at})
						}
					}
				}
				report := &recordingReporter{}
				options.TimingInvariants, options.Report = true, report

				placed := runStage(t, units, options)

				if got, want := placed[0].Anchor.PTS, int64(hiIDR)*videoStep/scale; got != want {
					t.Errorf("the channel's first Interval is pinned on PTS %d, want %s's IDR at %d: the start "+
						"wait ended before lo's rate was named (#1853)", got, legHi, want)
				}
				if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
					t.Errorf("the channel re-opened %v, want none: the reference took the first anchor", describe(boundaries))
				}
				for _, track := range []api.TrackID{legLo, legMid, legHi} {
					if got := lostPositions(placed, track); got != 0 {
						t.Errorf("%s lost %d positions, want 0", track, got)
					}
				}
				noInvariantCounted(t, report)
			})
		}
	}
}

// TestAReferenceLegLatchedOnAQuantisedClockHasRoomForItsRate is why the start
// wait's count keeps maxRateSteps for a reference latch before lo's rate is
// named, and not the maxRateSteps − k left to lo after k of its steps
// (decision (a)'s letter, 2026-11-10 on #1416): a millisecond clock at
// 29.97 fps steps 33 and 34 ms, so no rate is named before maxRateSteps
// steps, and a reference IDR latched in its place starts its own count from
// none. Three legs and two AAC languages hold about 6.1 units a frame, all in
// one burst, so only the count ends the wait. Latched where lo still had k
// steps' room, hi had no rate at MaxHeld and the stage stopped (ING-12), as it
// did before #1416 behind half of MaxHeld. Every lo unit is placed.
func TestAReferenceLegLatchedOnAQuantisedClockHasRoomForItsRate(t *testing.T) {
	const frames, gop = 900, 15
	audio := []api.TrackID{legAud, "a-two"}
	for _, hiIDR := range []int64{30, 45} {
		t.Run(fmt.Sprintf("hi's first IDR at frame %d", hiIDR), func(t *testing.T) {
			options := ladderTracks()
			options.SourceTimescale = 1000
			options.SegmentDuration = 4 * gop * VideoTimescale * 1001 / 30000
			options.Tracks[audio[1]] = Track{Timescale: AudioTimescale}
			options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
			var units []api.MediaUnit
			aac := int64(0)
			for frame := range int64(frames) {
				ms := frame * 1001 / 30
				units = append(units,
					api.MediaUnit{TrackID: legLo, PTS: ms, DTS: ms, ArrivalTS: stageEpoch, RandomAccess: frame%gop == 0},
					api.MediaUnit{TrackID: legMid, PTS: ms, DTS: ms, ArrivalTS: stageEpoch, RandomAccess: frame%gop == 0},
					api.MediaUnit{TrackID: legHi, PTS: ms, DTS: ms, ArrivalTS: stageEpoch,
						RandomAccess: frame >= hiIDR && frame%gop == 0})
				for ; aac*1024*30000 < (frame+1)*1001*48000; aac++ { // the AAC frames before the next video frame
					p := aac * 1024 * 1000 / 48000
					for _, a := range audio {
						units = append(units, api.MediaUnit{TrackID: a, PTS: p, DTS: p, RandomAccess: true, ArrivalTS: stageEpoch})
					}
				}
			}
			report := &recordingReporter{}
			options.TimingInvariants, options.Report = true, report

			placed := runStage(t, units, options)

			if got := placedOn(placed, legLo); got != frames {
				t.Fatalf("%s placed %d of %d units: the stage stopped, at MaxHeld with no rate (ING-12)", legLo, got, frames)
			}
			noInvariantCounted(t, report)
		})
	}
}

// TestTheStartWaitEndsAtTheCapsTheUserGuideStates is #1416's two other
// figures, bracketed as the rows above bracket 5.2 s: about 4.1 s for three
// renditions and AAC at 25 fps on a 90 kHz clock, which names its rate in two
// steps, and about 2.8 s for two renditions and AAC on a millisecond clock at
// 29.97 fps, which names none before maxRateSteps steps (the user guide's
// start-wait paragraph). Each cap is derived from the feed, not tuned: waitEnd
// ends the wait where MaxHeld leaves no more room than need frames at the
// feed's r units a frame, so the cap is MaxHeld - need*r held units, and the
// test asserts that is the figure the docs state before it asserts where hi's
// IDR falls either side of it. All units arrive at one instant, so only the
// held count can end the wait. Inside the cap the channel's first Interval is
// pinned on hi's IDR, past it on lo's first, and lo loses no unit either way.
func TestTheStartWaitEndsAtTheCapsTheUserGuideStates(t *testing.T) {
	const frames, gop = 900, 5
	for _, tc := range []struct {
		name       string
		ms         bool    // a millisecond clock stepping x1001 at 29.97 fps, else 90 kHz at 25 fps
		mid        bool    // three renditions, else two
		need       int     // frames of rate the count leaves room for
		fps        float64 //
		docs       float64 // the figure the user guide states, seconds
		inside, at int64   // hi's first IDR: the last GOP-aligned frame inside the cap, then the first past it (the 90 kHz past row is bounded by MaxHeld: no GOP frame lies between the cap and it)
	}{
		{"three renditions and AAC, 90 kHz at 25 fps", false, true, 2, 25, 4.1, 100, 110},
		{"two renditions and AAC, milliseconds at 29.97 fps", true, false, maxRateSteps, 30000.0 / 1001, 2.8, 80, 85},
	} {
		// feed returns the units, and where in them hi's IDR is held, counted from 1.
		feed := func(hiIDR int64) (StageOptions, []api.MediaUnit, int) {
			options := ladderTracks()
			options.SegmentDuration = 6 * VideoTimescale
			options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
			if !tc.mid {
				delete(options.Tracks, legMid)
			}
			if tc.ms {
				options.SourceTimescale = 1000
				options.SegmentDuration = 60 * VideoTimescale * 1001 / 30000 // 60 whole frames, 2.002 s: the arrival bound ends nothing
			}
			var units []api.MediaUnit
			held, aac := 0, int64(0)
			for frame := range int64(frames) {
				pts := frame * videoStep
				if tc.ms {
					pts = frame * 1001 / 30
				}
				add := func(id api.TrackID, random bool) {
					units = append(units, api.MediaUnit{TrackID: id, PTS: pts, DTS: pts, ArrivalTS: stageEpoch, RandomAccess: random})
				}
				add(legLo, frame%gop == 0)
				if tc.mid {
					add(legMid, frame%gop == 0)
				}
				if frame == hiIDR {
					held = len(units) + 1
				}
				add(legHi, frame >= hiIDR && frame%gop == 0)
				stamps := audioBetween(int(frame))
				if tc.ms {
					stamps = nil
					for ; aac*1024*30000 < (frame+1)*1001*48000; aac++ { // the AAC frames before the next video frame
						stamps = append(stamps, aac*1024*1000/48000)
					}
				}
				for _, p := range stamps {
					units = append(units, api.MediaUnit{TrackID: legAud, PTS: p, DTS: p, RandomAccess: true, ArrivalTS: stageEpoch})
				}
			}
			return options, units, held
		}
		_, all, _ := feed(tc.inside)
		perFrame := float64(len(all)) / frames
		capHeld := float64(DefaultMaxHeld) - float64(tc.need)*perFrame
		if got := math.Round(capHeld/perFrame/tc.fps*10) / 10; got != tc.docs {
			t.Fatalf("%s: the feed's cap is %.1f s (%.0f held at %.2f units a frame), the docs state %.1f s",
				tc.name, got, capHeld, perFrame, tc.docs)
		}
		for _, row := range []struct {
			name   string
			idr    int64
			waited bool
		}{
			{"hi's IDR inside the cap", tc.inside, true},
			{"hi's IDR past the cap", tc.at, false},
		} {
			t.Run(tc.name+", "+row.name, func(t *testing.T) {
				options, units, held := feed(row.idr)
				if float64(held) < capHeld != row.waited {
					t.Fatalf("hi's IDR is held %dth, the cap is %.0f: the row is on the wrong side of it", held, capHeld)
				}
				report := &recordingReporter{}
				options.TimingInvariants, options.Report = true, report

				placed := runStage(t, units, options)

				if len(placed) == 0 {
					t.Fatalf("the stage placed nothing: it stopped at MaxHeld with no rate (ING-12)")
				}
				want := int64(0) // lo's first IDR, where the stage anchors past the cap
				if row.waited {
					want = row.idr * videoStep
					if tc.ms {
						want = row.idr * 1001 / 30
					}
				}
				if got := placed[0].Anchor.PTS; got != want {
					t.Errorf("the channel's first Interval is pinned on PTS %d, want %d, hi's IDR held %dth against a cap of %.0f",
						got, want, held, capHeld)
				}
				if got := lostPositions(placed, legLo); got != 0 {
					t.Errorf("%s lost %d positions, want 0", legLo, got)
				}
				if got := lostPositions(placed, legHi); row.waited && got != 0 {
					t.Errorf("%s lost %d positions, want 0: it took the first anchor", legHi, got)
				}
				noInvariantCounted(t, report)
			})
		}
	}
}

func noInvariantCounted(t *testing.T, report *recordingReporter) {
	t.Helper()
	for id, n := range report.invariants {
		if n > 0 {
			t.Errorf("the production check counted %s %d times", id, n)
		}
	}
}

// TestAStreamThatEndsInTheStartWaitBreaksNoInvariant is #1761: a channel
// whose reference leg is absent and whose stream ends within the start wait,
// under a segment by arrival, stops with the wait still open. flush counts
// what the stage held (abandon, #658), and the production check that follows
// judges a stage that holds nothing, so nothing is still waited for: a stage
// left waiting on an index into the emptied held, A3's "firstIDR indexes
// nothing", is a false red the sweep after every live lane reads (review r1
// of #1760, finding 2).
func TestAStreamThatEndsInTheStartWaitBreaksNoInvariant(t *testing.T) {
	t.Parallel()
	options := ladderTracks()
	delete(options.Tracks, legMid)
	delete(options.Tracks, legAud)
	options.ReferenceVideo = legHi
	report := &recordingReporter{}
	options.TimingInvariants, options.Report = true, report
	s, err := newStage(options)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan GridUnit, 8)
	for n := range int64(3) {
		src := n * videoStep
		at := stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
		if !s.forward(t.Context(), api.MediaUnit{TrackID: legLo, PTS: src, DTS: src,
			RandomAccess: n == 0, ArrivalTS: at}, out) {
			t.Fatalf("the stage stopped on %s's unit %d", legLo, n)
		}
	}
	if !s.waiting || s.anchored || len(s.held) != 3 {
		t.Fatalf("before flush the stage is waiting %t, anchored %t, holding %d: the row does not end "+
			"in the start wait", s.waiting, s.anchored, len(s.held))
	}

	s.flush(t.Context(), out)

	for id, n := range report.invariants {
		if n > 0 {
			t.Errorf("the production check counted %s %d times at flush", id, n)
		}
	}
	if v := s.violated(s.invariants.watch); len(v) > 0 {
		t.Errorf("after flush the stage breaks %v", v)
	}
}
