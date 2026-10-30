package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Concern: how the channel's first anchor treats an absent or late reference
// leg (#1390, decision 31).

// TestAnAbsentReferenceLegDoesNotHoldTheChannelOffAir is #1390's fallback: the
// channel's first anchor waits for ReferenceVideo's IDR (decision 31), and when
// that leg never comes it anchors on the first video IDR held once that IDR is
// a segment old by arrival, or once half of MaxHeld is held, whichever is
// first. A degraded start goes on air without an absent track, the reference
// one included (internal/channel's
// TestADocumentsDegradedStartPolicyGoesOnAirWithoutAnAbsentTrack), so waiting
// for it without bound would hold the channel until MaxHeld faulted it. Both
// rows feed lo alone with hi the reference: one at the frame rate, which a
// segment's arrival ends, and one as a burst all stamped at one instant, as a
// capture replayed at socket speed arrives, which only the held count can end.
// Every lo unit is placed in each.
func TestAnAbsentReferenceLegDoesNotHoldTheChannelOffAir(t *testing.T) {
	options := ladderTracks()
	delete(options.Tracks, legMid)
	delete(options.Tracks, legAud)
	options.ReferenceVideo = legHi
	for _, tc := range []struct {
		name   string
		frames int64
		paced  bool
	}{
		// Fewer than half of MaxHeld, so only the arrival bound can end it.
		{"paced, a segment's arrival ends the wait", DefaultMaxHeld/2 - 1, true},
		{"a burst, half of MaxHeld ends the wait", DefaultMaxHeld + 100, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
		})
	}
}

// TestAReferenceLegPastHalfOfMaxHeldIsNotWaitedFor pins the cost of the count
// bound, accepted by the user on #1390 (2026-10-27). The stage waits for
// ReferenceVideo's IDR for one segment or half of MaxHeld held units, whichever
// ends first, and on a paced ladder with a long segment the count ends first:
// two legs and one AAC track at 25 fps hold about 97 units a second, so half of
// MaxHeld is about 2.6 s. Here d is 6 s, lo's IDR comes at 0 s, and hi's, the
// reference, 30 ms early against lo, comes at 4.0 s with 295 units held. The
// stage anchors on lo, as before #1390. A longer wait is #1416's.
//
// lo gives the map and no authority (#1262, decision O1 of 2026-10-28): hi's
// first IDR, more than half a frame early, opens no position on lo's map, so it
// re-anchors the channel once, and hi loses that one position where it lost
// every one it spanned. lo, 30 ms late on hi's map, still opens its own.
func TestAReferenceLegPastHalfOfMaxHeldIsNotWaitedFor(t *testing.T) {
	const frames, hiIDR = 900, 100 // hi joins five frames before its first IDR, at 4.0 s
	options := ladderTracks()
	delete(options.Tracks, legMid)
	options.SegmentDuration = 6 * VideoTimescale
	options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
	var units []api.MediaUnit
	held := 0
	for frame := range frames {
		src := int64(frame) * videoStep
		at := stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
		units = append(units, api.MediaUnit{TrackID: legLo, PTS: src + 2700, DTS: src + 2700,
			ArrivalTS: at, RandomAccess: frame%ladderGOP == 0})
		if frame >= hiIDR-5 {
			if frame == hiIDR {
				held = len(units) + 1
			}
			units = append(units, api.MediaUnit{TrackID: legHi, PTS: src, DTS: src,
				ArrivalTS: at, RandomAccess: frame >= hiIDR && (frame-hiIDR)%ladderGOP == 0})
		}
		for _, a := range audioBetween(frame) {
			units = append(units, api.MediaUnit{TrackID: legAud, PTS: a, DTS: a, RandomAccess: true,
				ArrivalTS: stageEpoch.Add(time.Duration(a) * time.Second / time.Duration(MPEG2TSTimescale))})
		}
	}
	if held <= DefaultMaxHeld/2 {
		t.Fatalf("hi's IDR is held %dth, within half of MaxHeld (%d): the row does not reach the count bound",
			held, DefaultMaxHeld/2)
	}

	placed := runStage(t, units, options)

	if placed[0].Unit.TrackID != legLo || !placed[0].Unit.RandomAccess {
		t.Errorf("the channel's first unit is %s's (sync %t), want lo's IDR: the stage waited for %s (#1416)",
			placed[0].Unit.TrackID, placed[0].Unit.RandomAccess, legHi)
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
}
