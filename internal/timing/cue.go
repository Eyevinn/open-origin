package timing

import (
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// maxPendingCues bounds the cues held for one track, as the demuxer bounds the
// ones waiting for a unit (ING-12).
const maxPendingCues = 16

// pendingCue is a cue of a unit this stage did not emit, and the clock that unit
// was on: one PTS and when it arrived.
type pendingCue struct {
	section []byte
	pts     int64
	arrival time.Time
}

// pendingCues holds, per track, the cues of dropped units until a later unit of
// that track takes them. It is pendingSets for a fact that has a time.
type pendingCues map[api.TrackID][]pendingCue

// keep holds unit's cues, if it carries any, for its track's next unit.
func (p *pendingCues) keep(unit api.MediaUnit) {
	for _, section := range unit.Cues {
		if *p == nil {
			*p = pendingCues{}
		}
		held := append((*p)[unit.TrackID], pendingCue{section: section, pts: unit.PTS, arrival: unit.ArrivalTS})
		(*p)[unit.TrackID] = held[max(0, len(held)-maxPendingCues):]
	}
}

// give hands unit the cues held for its track, ahead of its own, and reports how
// many it could not.
//
// A splice time is a PTS, so a cue may only ride on a unit of the timeline it was
// sent on: across an encoder restart the same number is another instant, by up to
// half the 33-bit wrap. Two units are on one timeline where their PTS moved as far
// as the clock did, within the tolerance the stage judges a break by.
func (p pendingCues) give(unit *api.MediaUnit, timescale int64, tolerance time.Duration) (lost int) {
	held := p[unit.TrackID]
	if len(held) == 0 {
		return 0
	}
	delete(p, unit.TrackID)

	var given [][]byte
	for _, cue := range held {
		moved := ticksDuration(WrapNear(unit.PTS-cue.pts), timescale)
		if (moved - unit.ArrivalTS.Sub(cue.arrival)).Abs() > tolerance {
			lost++
			continue
		}
		given = append(given, cue.section)
	}
	unit.Cues = append(given, unit.Cues...)
	return lost
}

// WrapNear is the difference between two 33-bit timestamps read as the shortest
// way from one to the other, whatever wraps either has been carried across.
func WrapNear(delta int64) int64 {
	return delta - floorDiv(delta+ptsWrap/2, ptsWrap)*ptsWrap
}
