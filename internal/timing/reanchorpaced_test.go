package timing

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: a paced feed, and a burst that ends before the reference's first
// keyframe, across a reference re-anchor (dev-1872, dev-1914): that keyframe comes
// late and re-anchors it, and no track has a unit refused.

// reanchorRefusals runs two video legs (the lower one, and the reference, whose
// first keyframe comes late and re-anchors it) and AAC at 29.97 fps over 900
// frames, and returns the units refused on every track and the reference's
// Boundaries, which say it re-anchored. delivered gives the arrival instant of
// a frame (dev-1872).
func reanchorRefusals(t *testing.T, clock, referenceIDR int64, delivered func(frame int64) time.Duration) (refused, boundaries int) {
	t.Helper()
	const gop, frames = 15, 900
	options := ladderTracks()
	delete(options.Tracks, legMid)
	options.SourceTimescale = clock
	options.SegmentDuration = 4 * gop * VideoTimescale * 1001 / 30000
	options.ReferenceVideo, options.ReferenceAudio = legHi, legAud
	var units []api.MediaUnit
	aac := int64(0)
	for frame := range int64(frames) {
		pts := frame * 1001 * clock / 30000
		at := stageEpoch.Add(delivered(frame))
		units = append(units,
			api.MediaUnit{TrackID: legLo, PTS: pts, DTS: pts, ArrivalTS: at, RandomAccess: frame%gop == 0},
			api.MediaUnit{TrackID: legHi, PTS: pts, DTS: pts, ArrivalTS: at,
				RandomAccess: frame >= referenceIDR && (frame-referenceIDR)%gop == 0})
		for ; aac*1024*30000 < (frame+1)*1001*48000; aac++ {
			p := aac * 1024 * clock / 48000
			units = append(units, api.MediaUnit{TrackID: legAud, PTS: p, DTS: p, RandomAccess: true, ArrivalTS: at})
		}
	}
	report := &recordingReporter{}
	options.TimingInvariants, options.Report = true, report
	options.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, u := range runStage(t, units, options) {
		if u.Boundary && u.Unit.TrackID == legHi {
			boundaries++
		}
	}
	return len(report.unanchorable), boundaries
}

// TestPacedFeedRefusesNothingAcrossAReferenceReanchor: at live pace (one frame
// per frame interval) no track loses anything to the refusal when the
// reference re-anchors, on a millisecond and a 90 kHz clock (dev-1872). Delivery
// faster than real time across the re-anchor (a burst that crosses it) is the
// documented limit (dev-1872, runbook A26), not asserted here.
func TestPacedFeedRefusesNothingAcrossAReferenceReanchor(t *testing.T) {
	for _, clock := range []int64{1000, MPEG2TSTimescale} {
		refused, boundaries := reanchorRefusals(t, clock, 150, func(frame int64) time.Duration {
			return time.Duration(frame*1001) * time.Second / 30000
		})
		if boundaries == 0 {
			t.Errorf("clock %d: the reference never re-anchored, so nothing crossed one", clock)
		}
		if refused != 0 {
			t.Errorf("clock %d: %d units refused at live pace, want 0", clock, refused)
		}
	}
}

// TestABurstEndingBeforeTheReferenceKeyframeRefusesNothing: every frame before
// the reference's first keyframe arrives at one instant, the rest at live pace,
// and no track loses anything when the reference re-anchors (dev-1914). A burst
// that runs past that keyframe can refuse; that is the documented limit (dev-1872),
// not asserted here.
func TestABurstEndingBeforeTheReferenceKeyframeRefusesNothing(t *testing.T) {
	const referenceIDR = 150
	for _, clock := range []int64{1000, MPEG2TSTimescale} {
		refused, boundaries := reanchorRefusals(t, clock, referenceIDR, func(frame int64) time.Duration {
			if frame < referenceIDR {
				return 0
			}
			return time.Duration(frame*1001) * time.Second / 30000
		})
		if boundaries == 0 {
			t.Errorf("clock %d: the reference never re-anchored, so nothing crossed one", clock)
		}
		if refused != 0 {
			t.Errorf("clock %d: %d units refused after a burst ending before the reference keyframe, want 0", clock, refused)
		}
	}
}
