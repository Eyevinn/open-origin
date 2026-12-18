package timing

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// legBand is where one video leg other than the reference stands against the
// channel's map (band).
type legBand struct {
	anchor Anchor          // the map cell was read on
	cell   int64           // the position the leg's newest unit was given
	sync   bool            // the leg's first unit in cell was a sync sample
	opener api.MediaUnit   // that first unit
	last   api.MediaUnit   // the leg's newest unit
	mark   api.MediaUnit   // opener when the hold began: what held is judged against on a moved map
	in     bool            // placed inside the band: a keyframe opened the position after the leg's last
	held   []api.MediaUnit // the leg's units since a keyframe outside the band, up to one segment
	out    bool            // outside the band for a segment: its media is refused
}

// legBandOf is track's band, made on first use.
func (s *stage) legBandOf(track api.TrackID) *legBand {
	if s.bands == nil {
		s.bands = map[api.TrackID]*legBand{}
	}
	leg, known := s.bands[track]
	if !known {
		leg = &legBand{}
		s.bands[track] = leg
	}
	return leg
}

// band judges a video leg other than the reference against the channel's map,
// on an arrival-time anchor (#1262; decisions O2 and O3 of 2026-10-28, and 1
// and 2 of the same day on PR #1449, as revised on the issue the same day). The
// leg is inside the band while its keyframes open the positions the map gives
// them: one early by more than half a frame sits in the position before (the
// cut rule, cellOf, as the packager moves a position's presentation by at most
// that much, decision 28), and one late by its own frame or more sits behind
// the frame before it, so either way its position opens on a frame the
// packager drops whole (loseHead). A keyframe in a position its leg opened on a
// sync unit is a scene cut, not this.
//
// Only a leg placed inside the band is judged: one of its keyframes opened its
// position with the leg's frame before it in the position before (noteBand).
// A rendition whose keyframes miss the grid from its first segment is never
// judged here, and the sink's PKG-6 check stops the channel on it as a
// permanent defect (checkSegmentStart). What a leg that leaves the band places
// before the keyframe that shows it is placed as it comes, and the packager
// drops it once: nothing before that keyframe says the leg left. Late, that is
// the frames it stamps past a boundary, at most floor(offset / frame). Early,
// it is up to one position (d/frame − 1 units on a GOP of d): the first early
// keyframe lands in a position the leg opened on a keyframe, as a scene cut
// does, and the GOP after it opens the next position off a sync sample (the
// user's decision of 2026-10-28 on #1262, after review r3 of PR #1449).
//
// Outside the band, the leg's units are held for one segment, the grid's own
// unit for "persistently" (decision of 2026-10-21): a keyframe that opens its
// position within it was an excursion, and what was held is placed as it came;
// the reference moving the map within it judges what was held again on the
// new map, from where the unit that opened the hold's position sits on it, so
// a ladder stepping together loses nothing to the order its legs' units
// arrive in (HA-4), and a map moved by less, as a reference's own jitter
// moves it (#1101), leaves the departure shown. A leg whose own timeline goes
// on across a re-anchor is judged on the new map against where its last unit
// sits on it (noteBand). The hold's last instant, one segment on, is judged
// once all of it has come: the leg's unit then is held, and the leg's next
// unit decides (heldSegment), since the reference's unit of that instant, the
// one that moves the map when a GOP is d, may arrive after the leg's (#1700).
// Held a whole segment, the leg is outside the band:
// one WARN names it (leaveBand), and every unit of it is refused and counted on
// UnitsUnanchorable (A26) until a keyframe opens its position again, which one
// INFO says. Only units the packager would have dropped are refused: each sits
// in a position that opened off a sync unit. That is ADR-0012's missing data:
// the filler covers the leg's span, and no other leg loses a position for it.
//
// An inherited timeline is not judged here, and its doors judge no band:
// CMAF-Ingest refuses a video fragment off d·N (RefusedOffGrid), and HLS pull
// one off it by more than the PDT's printed resolution plus one tick
// (RefusedPDTOffGrid; ADR-0012's correction of 2026-10-29).
//
// taken says band kept or refused unit; otherwise it goes on as any other.
func (s *stage) band(ctx context.Context, unit api.MediaUnit, trackGrid TrackGrid, out chan<- GridUnit) (taken, alive bool) {
	if !s.estimating() || unit.TrackID == s.reference || !s.options.Tracks[unit.TrackID].Video {
		return false, true
	}
	leg := s.legBandOf(unit.TrackID)
	anchor := s.anchorFor(unit.TrackID)
	if gop := s.gopOf(unit.TrackID); gop > 0 && s.options.SegmentDuration%gop != 0 {
		// A cadence d cannot use is decision 2's: the sink refuses the channel
		// naming it (checkGOP), so the leg is not judged here, and what it held
		// goes on as it came.
		held := leg.held
		leg.held = nil
		return len(held) > 0, len(held) == 0 || s.resend(ctx, append(held, unit), out)
	}
	if len(leg.held) > 0 && leg.anchor != anchor {
		// Judged again from where the unit that opened the hold's position
		// sits on the new map: a map the reference moved along with the leg
		// puts the held keyframe at its position's head, and one it moved by
		// less leaves the departure shown, so the hold goes on rather than
		// placing what it held (decision 3).
		held := leg.held
		leg.held = nil
		leg.anchor, leg.cell, leg.sync = anchor, s.cellOf(leg.mark, trackGrid, anchor), leg.mark.RandomAccess
		return true, s.resend(ctx, append(held, unit), out)
	}
	opens := s.noteBand(unit, anchor, s.cellOf(unit, trackGrid, anchor))
	if !leg.in {
		return false, true
	}
	switch {
	case leg.out && unit.RandomAccess && opens:
		s.backInBand(leg, unit, trackGrid)
	case leg.out:
		s.refuse([]api.MediaUnit{unit})
		return true, true
	case len(leg.held) > 0 && unit.RandomAccess && opens:
		held := leg.held
		leg.held = nil
		return true, s.resend(ctx, append(held, unit), out)
	case len(leg.held) > 0:
		leg.held = append(leg.held, unit)
		if s.heldSegment(leg.held) {
			s.leaveBand(leg.held[0], "offset", s.offset(leg.held[0], trackGrid).String())
			s.refuse(leg.held)
			leg.held = nil
		}
		return true, true
	case unit.RandomAccess && !opens && !leg.sync:
		leg.held, leg.mark = []api.MediaUnit{unit}, leg.opener
		return true, true
	}
	return false, true
}

// heldSegment reports whether a leg's band hold spans a whole segment: its
// newest unit is a segment or more after its first, and not of the instant one
// segment on, which the cut rule's half a frame tells (band).
func (s *stage) heldSegment(held []api.MediaUnit) bool {
	segment, known := s.segmentTicks()
	if !known || len(held) == 0 {
		return false
	}
	span := held[len(held)-1].DTS - held[0].DTS
	return span >= segment && !s.grid.WithinHalfFrame(span-segment, s.options.SourceTimescale)
}

// outsideBand is band's refusal for a leg outside the band on the paths to
// place that band is not asked on, and reports whether it refused unit
// (#1450): an IDR judged (judge), what band itself held when the stream ended
// (releaseBands), a leg the hold refused before band ever placed it inside.
// After the WARN every unit the leg does not place is refused and counted on
// A26 until a keyframe brings it back (backInBand, the INFO), whichever path
// reaches place. The keyframe is judged by its own offset (onItsBoundary), not
// by where the leg's last unit sits on the map (noteBand): a held unit
// released at the stream's end, behind that last unit on a map the reference
// has since moved, read as opening its position.
func (s *stage) outsideBand(unit api.MediaUnit, trackGrid TrackGrid) bool {
	leg, known := s.bands[unit.TrackID]
	if !known || !leg.out {
		return false
	}
	anchor := s.anchorFor(unit.TrackID)
	s.noteBand(unit, anchor, s.cellOf(unit, trackGrid, anchor))
	if unit.RandomAccess && s.onItsBoundary(unit, trackGrid) {
		s.backInBand(leg, unit, trackGrid)
		return false
	}
	s.refuse([]api.MediaUnit{unit})
	return true
}

// backInBand says once that a leg outside the band is back in it, at unit, a
// keyframe that opens its position, and places its media from there (band).
func (s *stage) backInBand(leg *legBand, unit api.MediaUnit, trackGrid TrackGrid) {
	leg.out = false
	delete(s.baseline, unit.TrackID)
	s.note("timing: a rendition's keyframes open the positions the channel's map gives them again, "+
		"so its media is placed again", "track", unit.TrackID, "offset", s.offset(unit, trackGrid).String())
}

// noteBand records a video leg's unit given segment on anchor against its band,
// whichever path placed, held or refused it, and reports whether the unit
// opens that position for the leg. A keyframe that opens the position after
// the leg's last places the leg inside the band (legBand.in). The reference leg
// has no band.
func (s *stage) noteBand(unit api.MediaUnit, anchor Anchor, segment int64) bool {
	if !s.estimating() || unit.TrackID == s.reference || !s.options.Tracks[unit.TrackID].Video {
		return false
	}
	leg := s.legBandOf(unit.TrackID)
	if leg.anchor != anchor && leg.last.TrackID != "" && continues(leg.last.DTS, unit.DTS, s.stepTolerance()) {
		// The map moved under a leg whose own timeline went on: its last
		// unit is where the new map puts it, so a reference re-anchor
		// neither shows nor hides the leg's departure on its own. What
		// opened that position on the new map is not known, so a keyframe
		// landing in it is evidence, not a scene cut: kept as the old map's
		// sync opener, a keyframe the new map put more than half a frame
		// early stayed placed, and the GOP after it opened its position
		// off a sync sample.
		leg.anchor, leg.cell, leg.sync = anchor, s.cellOf(leg.last, s.tracks[unit.TrackID], anchor), false
	}
	leg.last = unit
	if leg.anchor == anchor && segment <= leg.cell {
		return false
	}
	if unit.RandomAccess && leg.anchor == anchor && segment == leg.cell+1 {
		leg.in = true
	}
	leg.anchor, leg.cell, leg.sync, leg.opener = anchor, segment, unit.RandomAccess, unit
	return true
}

// resend sends units in order, for band and for the cut rule's held frames,
// leaving those after a failed send in unsent for abandon.
func (s *stage) resend(ctx context.Context, units []api.MediaUnit, out chan<- GridUnit) bool {
	for i, unit := range units {
		if !s.send(ctx, unit, out) {
			s.unsent = append(s.unsent, units[i+1:]...)
			return false
		}
	}
	return true
}

// leaveBand says once that a video leg other than the reference left the band,
// naming it, and refuses its media from here (band); attrs end the line. A leg
// whose corroborated run the channel would not let move the map (hold) has
// left it too, and its line carries no offset: that run is on another timeline
// altogether, and its distance to a boundary of this map says nothing (decision
// 4 of 2026-10-28 on PR #1449).
func (s *stage) leaveBand(unit api.MediaUnit, attrs ...any) {
	if !s.estimating() || unit.TrackID == s.reference || !s.options.Tracks[unit.TrackID].Video {
		return
	}
	leg := s.legBandOf(unit.TrackID)
	if leg.out {
		return
	}
	leg.out = true
	s.log("timing: a rendition's keyframes do not open the positions the channel's map gives them, "+
		"so its media is refused until they do; only the reference rendition moves the map",
		append([]any{"track", unit.TrackID, "reference", s.reference}, attrs...)...)
}

// offset is how far unit sits from the boundary nearest it on its track's map.
func (s *stage) offset(unit api.MediaUnit, trackGrid TrackGrid) time.Duration {
	at := s.anchorFor(unit.TrackID).GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)
	off := at - trackGrid.PresentationStart(trackGrid.Segment(at))
	if 2*off > trackGrid.SegmentDuration {
		off -= trackGrid.SegmentDuration
	}
	return ticksDuration(off, trackGrid.Timescale)
}

// releaseBands places what a leg outside the band was holding when the
// stream ended, as it came: nothing after it said whether it persisted.
func (s *stage) releaseBands(ctx context.Context, out chan<- GridUnit) bool {
	for _, track := range slices.Sorted(maps.Keys(s.bands)) {
		held := s.bands[track].held
		s.bands[track].held = nil
		for i, unit := range held {
			if _, alive := s.place(ctx, unit, out); !alive {
				s.unsent = append(s.unsent, held[i+1:]...)
				return false
			}
		}
	}
	return true
}

// strays reports whether the reference leg's first IDR under the anchor in
// force does not open the position that anchor gives it: by its offset, the
// frame before it sits in the same position (it is late by a frame or more of
// its own) or it sits in the position before (more than half a frame early).
// After a fallback start (chooseAnchor) the leg that anchored gives the map
// and no authority, and the reference leg's first IDR re-anchors the channel
// once when it lands outside the band (#1262, decision O1 of 2026-10-28). It
// has no baseline the cut rule could judge it by, so every position of it was
// lost. Arrival-time anchors only.
func (s *stage) strays(unit api.MediaUnit, trackGrid TrackGrid) bool {
	if !unit.RandomAccess || unit.TrackID != s.reference || !s.estimating() {
		return false
	}
	if last, placed := s.lastIDR[unit.TrackID]; placed && last.anchor == s.anchorFor(unit.TrackID) {
		return false
	}
	return !s.onItsBoundary(unit, trackGrid)
}

// onItsBoundary reports whether a keyframe opens the position the anchor in
// force gives it, by its offset alone: the cut rule puts one up to half a
// frame early in the boundary's position (cellOf), and one less than a frame
// of its own track late still has the frame before it in the position before.
// That is the band (#1262, decision 2 as revised); strays and outsideBand ask
// it where no keyframe of the leg before says what opened the position.
func (s *stage) onItsBoundary(unit api.MediaUnit, trackGrid TrackGrid) bool {
	frame, err := s.grid.frameDuration()
	if err != nil {
		return true
	}
	frame = Rescale(frame, s.grid.cfg.Timescale, trackGrid.Timescale)
	if step, known := s.unitStep[unit.TrackID]; known {
		frame = Rescale(step, s.options.SourceTimescale, trackGrid.Timescale)
	}
	anchor := s.anchorFor(unit.TrackID)
	segment := s.cellOf(unit, trackGrid, anchor)
	return anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)-trackGrid.PresentationStart(segment) < frame
}
