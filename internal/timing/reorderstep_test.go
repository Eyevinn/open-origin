package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: a reordered GOP stepped across a position boundary no IDR opens
// (#2019): no unit is placed in a position behind the one before it.

// TestAReorderedGOPSteppedAcrossABoundaryNeverGoesBack is #2019: a feed sent in
// decode order with two B-frames, stepped on an arrival anchor so that a
// mini-GOP's tail crosses a boundary no IDR opens. Its P frame presents past
// the boundary and opens N+1. The B-frames decoded after it present before the
// boundary, which places them back in N (TIME-1, presentation placement). They
// reference a P that N does not hold, so the stage refuses them and counts them
// on StageEdge (user, 2026-11-16 on #2019). Before this, it passed them on one
// position back, and the packager dropped them.
//
// The shapes are the issue's forward step and three members of the oracle's
// draw at seed 1256: a step back on the stepped track, a step back larger than
// a frame, and a ladder whose double-rate sibling lags its re-anchored
// reference. Each one went back on its own: on the stepped track, or on the sibling.
func TestAReorderedGOPSteppedAcrossABoundaryNeverGoesBack(t *testing.T) {
	for _, feed := range []timingshapes.Feed{
		{Name: "named", Family: "step", Source: 90000, Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 50,
			Segment: 2 * time.Second, Frames: 500, Phase: 600 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
			Audio: true, StepAt: 130, Step: 7200, StepAudio: true, Reorder: 2},
		{Family: "step", Source: 90000, Rate: api.Rational{Num: 30000, Den: 1001}, Declared: true, GOP: 60,
			Segment: 2002 * time.Millisecond, Frames: 600, Phase: 1776 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true, Jitter: map[int]int64{420: -402}}},
			Audio: false, StepAt: 310, Step: -3450, StepAudio: true, Reorder: 2},
		{Family: "step", Source: 90000, Clock: 90, Round: true, Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 50,
			Segment: 2 * time.Second, Frames: 500, Phase: 1197 * time.Millisecond,
			Legs:   []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
			StepAt: 175, Step: -28800, Reorder: 2},
		{Family: "ladder", Source: 90000, Clock: 90, Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 25,
			Segment: time.Second, Frames: 250, Phase: 540 * time.Millisecond,
			Legs: []timingshapes.Leg{{ID: timingshapes.V1080, Stepped: true},
				{ID: timingshapes.V720, Skew: -144, Stepped: true},
				{ID: timingshapes.V540, Double: true, Skew: 273, Stepped: true}},
			Audio: true, StepAt: 75, Step: 43200, StepAudio: true,
			Order: []api.TrackID{timingshapes.V720, timingshapes.V540, timingshapes.V1080}, Reorder: 2},
	} {
		if why := feed.Outside(); why != "" || !feed.ReorderedAndStepped() {
			t.Fatalf("%s: not #2019's shape inside the input contract (%q)", feed, why)
		}
		r := runOracle(t, feed)
		if r.fault != nil {
			t.Fatalf("%s: %v", feed, r.fault)
		}
		if why := neverBehindOnOneAnchor(r.placed); why != "" {
			t.Errorf("%s: %s", feed, why)
		}
		// The audio's own StageEdge count is its early units below the first
		// anchor (#658); the refused B-frames are video's.
		if video := r.report.dropped[StageEdge] - r.report.droppedTracks[StageEdge][timingshapes.Audio]; video == 0 {
			t.Errorf("%s: no video unit refused on StageEdge, so the B-frames behind their P were passed on or dropped uncounted", feed)
		}
	}
}

// neverBehindOnOneAnchor is monotonic held on one anchor: no unit of a track
// is placed in a lower position than one of its track placed before it.
func neverBehindOnOneAnchor(placed []GridUnit) string {
	last := map[api.TrackID]GridUnit{}
	for _, gu := range placed {
		if was, seen := last[gu.Unit.TrackID]; seen && was.Anchor == gu.Anchor && gu.Segment < was.Segment {
			return string(gu.Unit.TrackID) + " went back a position on one anchor"
		}
		last[gu.Unit.TrackID] = gu
	}
	return ""
}
