package timing

import (
	"errors"
	"fmt"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// ADR-0002 and nothing more. The anchor is one formula —
//
//	anchor.At = floor(t_arrival / d) · d
//
// — evaluated on the wall-clock arrival of a GOP-start IDR, and the whole of the
// decision is what is *not* here. The anchor is never derived by counting IDRs:
// counting is fragile to stray and extra IDRs, and a stray mid-segment IDR must
// never move an anchor that is already established. So this file has no counter
// and no state.
//
// It has a second entry point, and that is ING-14's subject. A contribution
// encoder that owns its own timeline states where its fragments sit: the tfdt of
// a CMAF-Ingest fragment is a decode time the encoder counted against the
// segment duration the operator configured, so on such a channel the position is
// tfdt / d and no arrival is read anywhere in the derivation (InheritTimeline,
// m3-contribution AD-6). The two constructors are two anchors rather than one
// with a flag: they derive the same Anchor from different facts, each refuses
// what it cannot derive, and neither knows the other exists.
//
// It also does not decide *when* to re-anchor. That is ADR-0008's classification,
// which arrives with the evidence buffer in Phase 4; this file answers only "given
// that we are anchoring on this unit, where does the grid land".

// ErrNotGOPStart reports that a unit cannot anchor an Interval because it is not
// a random-access point. It is a sentinel because the caller's response is
// categorical: keep holding units until an IDR arrives, rather than anchor on
// something that is not one.
var ErrNotGOPStart = errors.New("timing: only a random-access unit can anchor an interval")

// ErrOffGrid reports that a fragment's own decode time does not land on the
// channel's grid: tfdt is not a whole multiple of d.
//
// It is a sentinel because the caller's response is categorical and is not the
// stage's. On an inherited timeline the encoder owns the numbering (ING-14), so
// a boundary it put between two grid positions is a fragment this packager
// cannot place — re-fragmenting it would be re-timing, which PKG-6 forbids — and
// the door refuses it by name and drops it while the channel keeps running
// (m3-contribution AD-6, internal/ingest's cmaf-ingest branch).
var ErrOffGrid = errors.New("timing: a fragment boundary is not on the channel's grid")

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
	// PTS is the timestamp the anchored unit stated, untouched (the build's
	// choice, epic #1254 decision 10): the unit's own presentation timestamp
	// under SnapToGrid, and the fragment's tfdt — a decode time — under
	// InheritTimeline. Which of the two it is follows from the fact the anchor
	// was derived from, and the arithmetic below reads it the same way either
	// way: it is the origin the offsets are measured from.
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

// InheritTimeline establishes an Interval's anchor from the encoder's own
// timeline: the position is the fragment's tfdt divided by d, exactly (ING-14,
// m3-contribution AD-6).
//
// It reads no arrival stamp, and that is the whole of what it buys. Two nodes
// running this anchor agree because the position is a division of two integers
// the encoder chose — its own tfdt, and the segment duration the operator
// configured it against — neither of which either node measured. The ±1-segment
// straddle risk ADR-0002 accepts for arrival-time anchoring does not exist here,
// which is what makes a CMAF-Ingest channel able to participate in
// byte-identical scenarios (HA-4) and why the nondeterminism series reads 0 on
// it rather than being absent.
//
// It pins the fragment's **decode** time and not its first sample's
// presentation time, and the difference matters for one reason: an encoder that
// reorders pictures gives its fragments a composition offset that can differ
// between fragments, so pinning a presentation time would make the map depend on
// which fragment a node happened to anchor on — and two nodes that joined at
// different instants would then place the same sample differently. The tfdt is
// the value every node reads identically whatever fragment it started from, and
// it is also the value TIME-3 has the packager write out as d·N.
//
// It refuses rather than rounds, twice over. d has to be a whole number of the
// source's ticks — TrackSegmentDuration's refusal, with both numbers in the
// message, because a rounded d makes tfdt / d a rounded position and two nodes
// rounding identically is not determinism — and the tfdt has to be a multiple of
// it (ErrOffGrid).
//
// sourceTimescale is the timescale the unit's timestamps are counted in, which
// for the CMAF-Ingest receiver is the 90 kHz it converts every track into: the
// tracks of one encoder do not agree on a timescale (ffmpeg's dash muxer
// declares 90000 video and 48000 audio), so the door delivers one clock and the
// video tfdt reaches here verbatim. See internal/ingest's cmafingest.go.
func InheritTimeline(g Grid, u api.MediaUnit, sourceTimescale int64) (Anchor, error) {
	if !u.RandomAccess {
		// A segment can only start on a random-access point, whichever fact the
		// anchor was derived from.
		return Anchor{}, fmt.Errorf("timing: unit on track %s at dts %d: %w",
			u.TrackID, u.DTS, ErrNotGOPStart)
	}
	if sourceTimescale <= 0 {
		return Anchor{}, fmt.Errorf("timing: a source timescale must be positive, got %d", sourceTimescale)
	}

	d, err := TrackSegmentDuration(g.cfg, sourceTimescale)
	if err != nil {
		return Anchor{}, err
	}
	segment, err := InheritedSegment(u.DTS, d)
	if err != nil {
		return Anchor{}, fmt.Errorf("timing: unit on track %s: %w", u.TrackID, err)
	}

	return Anchor{
		PTS:       u.DTS,
		Timescale: sourceTimescale,
		At:        InstantOfSegment(g.cfg, segment),
	}, nil
}

// InheritedSegment is the grid position a fragment's own decode time names:
// tfdt / d, exactly, or ErrOffGrid.
//
// It is package-level and takes two tick counts because two callers need the
// same answer and must not each write the division. The anchor above is one;
// the other is the CMAF-Ingest door, which checks every fragment as it arrives
// and has no Grid to hand — a door knows the channel's d and the timescale it
// delivers in, and nothing about the frame rate a Grid needs (grid.go:72-75).
// Two divisions would be two chances for a fragment the door accepted to be one
// the anchor cannot place.
func InheritedSegment(tfdt, d int64) (int64, error) {
	if d <= 0 {
		return 0, fmt.Errorf("timing: a grid needs a positive segment duration, got %d", d)
	}
	if tfdt < 0 {
		// Before the grid's origin, which for an inherited timeline is the
		// Unix epoch: a negative decode time names no position on it, and
		// flooring towards negative infinity here would invent one.
		return 0, fmt.Errorf("timing: a decode time of %d is before the grid's origin", tfdt)
	}
	if tfdt%d != 0 {
		return 0, fmt.Errorf("timing: a fragment at tfdt %d is %d ticks past position %d of a "+
			"%d-tick grid: %w", tfdt, tfdt%d, tfdt/d, d, ErrOffGrid)
	}
	return tfdt / d, nil
}

// GridTime maps a media timestamp onto the grid, in one track's timescale.
//
// It is the anchor's whole purpose: the offset from the anchored timestamp is
// the encoder's own, rescaled into the track's units and added to the grid
// position the anchor pinned. The source's PTS is never rewritten to grid time
// (the build's choice, epic #1254 decision 10); the map is applied where a grid
// position is needed and nowhere else. It is unwound across a 33-bit wrap
// before it gets here (the stage's unwrap), which moves it by whole multiples
// of 2^33 and is no grid position.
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
// identical function afterwards and no media timestamp is rewritten (the
// build's choice, epic #1254 decision 10) — only where the numbering begins
// moves.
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
// media timestamp is rewritten (the build's choice, epic #1254 decision 10).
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

// SameMap reports whether two published anchors state the identical PTS→grid
// function: b's timestamp lands on b's instant under a's map, so every media
// timestamp lands where it did, which is b.At − a.At == (b.PTS − a.PTS) /
// timescale exactly. timescale is the Configuration's, the one
// api.TimingAnchor.PTS is stated in.
//
// It is how a renderer tells a later Interval that moved the map, a re-anchor
// a client has to be told about, from one that did not. The second kind is an
// in-process resume whose feed ran on through the restart (#1076): it opens a
// new Interval, because IntervalIDs are monotonic within a Configuration, on
// the timeline the one before it already published. PushPast and PullBackTo
// restate an anchor without moving its map, and this answers true across them.
//
// A 33-bit MPEG-2 TS rollover between the two is a continuation, not a move
// (#1061): the 90 kHz clock wrapped, and the map is the one it was, modulo
// 2^33 ticks. A resumed stage counts its wraps from zero (#1076's review), so
// the resumed Interval's anchor states the raw wrapped PTS where the one
// before it stated the PTS from before the wrap. The anchor does not carry its
// source timescale, so the same exact comparison is made again on the 90 kHz
// timestamps the two anchors were rescaled from (sourceTicks), modulo 2^33. A
// source on another clock is read the same way. Its map can be judged the same
// only if it moved by a whole non-zero multiple of 2^33 90 kHz ticks (26.5 h),
// exact to the nanosecond. A 64-bit door's tfdt at 90 kHz is read the same way,
// though it never wraps; why the clause stays keyed on the timescale: DS2
// (docs/contracts/assumptions.md).
//
// It reads the two rows alone, so two nodes replaying one log agree (HA-4).
func SameMap(a, b api.TimingAnchor, timescale int64) bool {
	if timescale <= 0 {
		return false
	}
	span := b.At.Sub(a.At).Nanoseconds()
	if exactly(span, b.PTS-a.PTS, timescale) {
		return true
	}
	if timescale < MPEG2TSTimescale {
		// The 90 kHz value an anchor was rescaled from is recoverable only from
		// a timescale at least as fine as 90 kHz.
		return false
	}
	expected := nanosToTicks(span, MPEG2TSTimescale)
	moved := expected - (sourceTicks(b.PTS, timescale) - sourceTicks(a.PTS, timescale))
	return exactly(span, expected, MPEG2TSTimescale) && moved != 0 && moved%ptsWrap == 0
}

// exactly reports whether span nanoseconds are exactly ticks at timescale.
// Both conversions floor, so each bounds the product from one side and together
// they hold only when span·timescale == ticks·1e9 exactly, with no product that
// can overflow an int64.
func exactly(span, ticks, timescale int64) bool {
	return nanosToTicks(span, timescale) == ticks && ticksToNanos(ticks, timescale) == span
}

// sourceTicks is the 90 kHz timestamp a published PTS was rescaled from
// (Published floors it into timescale). The floor is one-to-one when timescale
// is at least 90 kHz, so the timestamp is the least one that rescales to pts,
// ceil(pts·90000/timescale).
func sourceTicks(pts, timescale int64) int64 {
	return -Rescale(-pts, timescale, MPEG2TSTimescale)
}
