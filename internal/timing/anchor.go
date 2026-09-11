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
// anchor describes: both halves advance by the same span, so PTS→grid is the
// identical function afterwards and no media timestamp is rewritten (TIME-8) —
// only where the numbering begins moves.
//
// It is ADR-0004's "pushed forward rather than overlapping" rule one identity
// up. Two Configurations can hand over at one position — ADR-0002 snaps anchors
// down to a shared boundary, and a paramset epoch mints a Configuration against
// the anchor already in force — and a document whose only ordering is that
// position then drops the earlier Period from a dynamic MPD it already
// published (TestAResolutionChangeKeepsBothProtocolsContinuous reproduced it).
//
// occupied is a grid position rather than an instant because two nodes
// replaying the same rows must reach the same answer with nothing to
// synchronize (HA-4). A caller with no predecessor passes a position below
// every real one and gets its anchor back untouched.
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

// PullBackTo restates a published anchor so that the Interval it opens takes its
// grid numbering over *at* position rather than where the stream put it —
// PushPast's mirror, and it moves the map exactly as little: both halves step
// back by the same span, so PTS→grid is the identical function afterwards and no
// media timestamp is rewritten (TIME-8).
//
// It exists for one caller. A restart that resumes its Configuration (#116) has
// the previous run's media on the volume under the live namespace, and both
// renderers floor what they list at the position the Configuration's earliest
// Interval anchored to — so an Interval opened at the live edge is a whole
// window of media that is fetchable and listed by nobody (#119). Reaching the
// anchor back to the oldest position the volume holds is how the Configuration
// says where its content begins, rather than where this process did; the outage
// between them is a SegmentsMissing span, which is what makes the claim honest.
//
// A position at or above where the anchor already opens leaves it untouched,
// which is every mint: there is nothing behind a Configuration nobody resumed.
func PullBackTo(anchor api.TimingAnchor, grid api.GridConfig, position int64) api.TimingAnchor {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		// A grid that states no arithmetic cannot say which position an anchor
		// opens at, so there is nothing to reach back to.
		return anchor
	}
	opens := SegmentAt(grid, anchor.At)
	if position >= opens {
		return anchor
	}

	// Whole cells, for PushPast's reason: a handover is a grid position, and an
	// anchor that opened part-way into a cell would be an Interval whose first
	// segment starts before its own start.
	ticks := (opens - position) * grid.SegmentDuration
	return api.TimingAnchor{
		PTS: anchor.PTS - ticks,
		At:  anchor.At.Add(-time.Duration(ticksToNanos(ticks, grid.Timescale))),
	}
}
