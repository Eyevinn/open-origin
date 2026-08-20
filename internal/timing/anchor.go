package timing

import (
	"errors"
	"fmt"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// ADR-0002 and nothing more. The anchor is one formula —
//
//	anchor.At = floor(t_arrival / d) · d
//
// — evaluated on the wall-clock arrival of a GOP-start IDR, and the whole of the
// decision is what is *not* here. The anchor is never derived by counting IDRs:
// counting is fragile to stray and extra IDRs, and a stray mid-segment IDR must
// never move an anchor that is already established. So this file has no counter,
// no state, and no second entry point.
//
// It also does not decide *when* to re-anchor. That is ADR-0008's classification,
// which arrives with the evidence buffer in Phase 4; this file answers only "given
// that we are anchoring on this unit, where does the grid land".

// ErrNotGOPStart reports that a unit cannot anchor an Interval because it is not
// a random-access point. It is a sentinel because the caller's response is
// categorical: keep holding units until an IDR arrives, rather than anchor on
// something that is not one.
var ErrNotGOPStart = errors.New("timing: only a random-access unit can anchor an interval")

// Anchor is the map from an Interval's inbound media timestamps onto the grid,
// in the form the arithmetic uses: the source's own timestamp at the anchored
// unit, the timescale that timestamp is counted in, and the grid instant it was
// pinned to.
//
// It keeps the source timescale rather than converting on the way in because one
// anchor serves every track of the Configuration. Video counts in 240000 and
// audio in 48000 (TIME-2), but both tracks' timestamps come off the same
// transport clock, so pinning that clock once and converting per track is what
// preserves the A/V offset the encoder produced. Converting first would need one
// anchor per timescale, and two anchors are two things that can disagree.
type Anchor struct {
	// PTS is the anchored unit's own presentation timestamp, untouched (TIME-8).
	PTS int64

	// Timescale is the timescale PTS is counted in — 90000 for MPEG-2 TS.
	Timescale int64

	// At is the grid boundary PTS is pinned to: a wall-clock instant that is an
	// exact multiple of d from the grid's origin.
	At time.Time
}

// IsZero reports whether an interval has been anchored yet.
func (a Anchor) IsZero() bool { return a.Timescale == 0 }

// SnapToGrid establishes an Interval's anchor from a GOP-start IDR's arrival
// (ADR-0002).
//
// The unit's arrival time is snapped down to the grid boundary that contains it.
// Two NTP-synced nodes therefore agree unless the anchoring IDR's arrival
// straddles a boundary, in which case they differ by exactly one segment for the
// life of the anchor — the accepted cost the ADR names, and the reason
// arrival-time anchoring is flagged as non-deterministic in the metrics.
func SnapToGrid(g Grid, u api.MediaUnit, sourceTimescale int64) (Anchor, error) {
	if !u.RandomAccess {
		return Anchor{}, fmt.Errorf("timing: unit on track %s at pts %d: %w",
			u.TrackID, u.PTS, ErrNotGOPStart)
	}
	if sourceTimescale <= 0 {
		return Anchor{}, fmt.Errorf("timing: a source timescale must be positive, got %d", sourceTimescale)
	}
	if u.ArrivalTS.IsZero() {
		return Anchor{}, fmt.Errorf(
			"timing: unit on track %s carries no arrival time, so arrival-time anchoring has nothing to snap",
			u.TrackID)
	}

	arrival := g.TicksSince(u.ArrivalTS, g.cfg.Timescale)
	boundary := g.PresentationStart(g.Segment(arrival))

	return Anchor{
		PTS:       u.PTS,
		Timescale: sourceTimescale,
		At:        g.InstantOf(boundary, g.cfg.Timescale),
	}, nil
}

// GridTime maps a media timestamp onto the grid, in one track's timescale.
//
// It is the anchor's whole purpose: the offset from the anchored timestamp is the
// encoder's own, rescaled into the track's units and added to the grid position
// the anchor pinned. The source's PTS is never rewritten — TIME-8 — the map is
// applied where a grid position is needed and nowhere else.
func (a Anchor) GridTime(g Grid, pts int64, trackTimescale int64) int64 {
	base := g.TicksSince(a.At, trackTimescale)
	return base + Rescale(pts-a.PTS, a.Timescale, trackTimescale)
}

// Published is the anchor as the timeline records it and a follower adopts it:
// the anchored timestamp restated in the Configuration's timescale, because that
// is the timescale api.TimingAnchor documents.
func (a Anchor) Published(g Grid) api.TimingAnchor {
	return api.TimingAnchor{
		PTS: Rescale(a.PTS, a.Timescale, g.cfg.Timescale),
		At:  a.At,
	}
}
