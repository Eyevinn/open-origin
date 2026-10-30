package timingshapes

import (
	"math"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Outside says why a feed is outside the input contract, or "" when the
// contract covers it: the domain of laws 1b, 5 and 8 (and of #1480's 1a and
// 4), while laws 2, 3,
// 6 and 7 and monotonic hold on every input (user, 2026-10-28 and 2026-10-29
// on #1256; docs/user-guide.md "Input requirements"). Each reason is
// a predicate on what the feed sent, never on what a run made of it, and
// names the clause or the dated decision that puts the feed out. Accepted
// limits a law states for itself (#1446's restarts, law 5) stay with that law.
func (f Feed) Outside() string {
	units := f.Units()
	for _, u := range units {
		if u.TrackID != Audio && 2*abs(u.Jitter) > f.LegFrameTicks(u.TrackID) {
			return "a frame jittered past half a frame (the jitter clause; decision 11)"
		}
	}
	// The user guide's "Video and audio" clause, from ADR-0012's amendment of
	// 2026-10-04: "the inputs of a channel must share a clock, as they must
	// share GOP and timestamp alignment".
	if f.StepAt >= 0 && f.Audio && f.StepAudio != f.Legs[0].Stepped {
		return "video and audio step apart (ADR-0012's 2026-10-04 amendment: the inputs share timestamp alignment)"
	}
	if f.OutOfBand(units) {
		return "a rendition outside the band (the guide's alignment row; #1262, #1476)"
	}
	if f.Audio && max(f.AudioLead, -f.AudioLead) > f.Policy().DriftTolerance {
		return "audio arriving more than half a segment ahead of or behind its video (#1109, accepted on #1263; user 2026-10-28, #1465)"
	}
	return ""
}

// OutOfBand is whether a rendition's keyframe leaves the band, as the user
// guide's alignment row states it: more than half a frame of the reference
// early, or one of the rendition's own frames or more late, a frame being, on
// a millisecond clock, the frame as the clock stamps it (33 ms at 29.97 fps;
// user, 2026-10-29 on #1476). A rendition that steps apart from the reference
// is outside only where the step takes its keyframes out of it.
func (f Feed) OutOfBand(units []Unit) bool {
	for track, offsets := range f.KeyframeOffsets(units) {
		for _, rel := range offsets {
			if 2*float64(rel) < -f.FrameTicks() || float64(rel) >= f.stampedFrame(track) {
				return true
			}
		}
	}
	return false
}

// stampedFrame is one frame of track as its clock stamps it, in source ticks:
// the whole quanta of the clock one frame spans.
func (f Feed) stampedFrame(track api.TrackID) float64 {
	quantum := float64(max(f.Clock, 1))
	return math.Floor(f.LegFrameTicks(track)/quantum) * quantum
}

// KeyframeOffsets is, for each rendition but the reference, how far each of
// its keyframes is stamped from the reference's keyframe of the same instant,
// in source ticks, as the units carry them (skew, step, jitter and the
// clock's cut together).
func (f Feed) KeyframeOffsets(units []Unit) map[api.TrackID][]int64 {
	instant := func(u Unit) float64 { return float64(u.Frame) * f.LegFrameTicks(u.TrackID) }
	reference := map[float64]int64{}
	for _, u := range units {
		if u.TrackID == f.Reference() && u.RandomAccess && u.Frame >= 0 {
			reference[instant(u)] = u.PTS
		}
	}
	out := map[api.TrackID][]int64{}
	for _, u := range units {
		if u.TrackID == f.Reference() || u.TrackID == Audio || !u.RandomAccess {
			continue
		}
		if pts, both := reference[instant(u)]; both {
			out[u.TrackID] = append(out[u.TrackID], u.PTS-pts)
		}
	}
	return out
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}
