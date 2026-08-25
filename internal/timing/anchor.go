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

// PushPast restates a published anchor so that the Interval it opens takes its
// grid numbering over strictly after occupied, without moving the map that
// anchor describes.
//
// Both halves move by the same span, and that is the whole of the mechanism: the
// pinned timestamp advances exactly as far as the pinned instant does, so
// PTS→grid is the identical function afterwards and every unit still lands on
// the grid position it landed on before. What moves is only the position the
// Interval — and with it the Configuration the Interval opens under — declares
// its numbering to begin at. Nothing here rewrites a media timestamp (TIME-8):
// an anchor is a pair that names one point on a line, and this names a later
// point on the same line.
//
// ADR-0004 already states the rule for the identity it was written for: a
// resuming interval starts at max(wall-clock-snapped position, last_written + 1),
// and "if a restart's natural position would fall at or before last_written, it
// is pushed forward (a sub-second shift) rather than overlapping". This is that
// push one identity up. A *Configuration's* handover is the position its
// earliest Interval anchored to — internal/dash/period.go and
// internal/hls/configuration.go both read it exactly that way — and two
// Configurations that hand over at the same position are one Period too many for
// a document whose only way to order them is that position: the earlier one is
// truncated to nothing and dropped, which is a Period disappearing from a
// dynamic MPD that already published it.
//
// Two of them reach one position because ADR-0002 snaps an anchor *down* to the
// grid boundary containing an arrival, so every arrival inside one d snaps to
// the same instant — and because a Configuration boundary needs no re-anchor at
// all to be minted: a restated parameter-set epoch mints one against whatever
// anchor is in force, which is the same anchor the Configuration before it
// opened on. TestAResolutionChangeKeepsBothProtocolsContinuous measured both
// halves at once on a three-leg ladder: every ConfigurationOpened row of one
// restart cycle carried the identical `anchor {"pts":341120,"at":"…T14:45:38Z"}`,
// and the next update of the MPD had lost the Period for cfg-4
// (reconfiguration-prior-period-missing, cycle 2).
//
// occupied is a grid position rather than an instant because a position is what
// has to be compared: the caller knows which position an earlier Configuration's
// numbering already owns, and two nodes replaying the same rows must reach the
// same answer with nothing to synchronize (HA-4). A caller with no predecessor
// to clear passes a position below every real one and gets its anchor back
// untouched.
func PushPast(anchor api.TimingAnchor, grid api.GridConfig, occupied int64) api.TimingAnchor {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		// A grid that states no arithmetic cannot say which position an anchor
		// opens at, so there is no collision to resolve and nothing to push.
		return anchor
	}
	position := SegmentAt(grid, anchor.At)
	if position > occupied {
		return anchor
	}

	// The whole cells between the two, and never a fraction of one: a handover
	// is a grid position, and an anchor that opened part-way into a cell would
	// be an Interval whose first segment starts before its own start.
	ticks := (occupied + 1 - position) * grid.SegmentDuration
	return api.TimingAnchor{
		PTS: anchor.PTS + ticks,
		At:  anchor.At.Add(time.Duration(ticksToNanos(ticks, grid.Timescale))),
	}
}
