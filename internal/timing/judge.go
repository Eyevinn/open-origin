package timing

import (
	"context"
	"maps"
	"slices"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// segmentTicks is one segment on the source clock, computed once per grid.
func (s *stage) segmentTicks() (int64, bool) {
	if s.segment.ok && s.segment.config == s.grid.Config() {
		return s.segment.ticks, true
	}
	ticks, err := TrackSegmentDuration(s.grid.Config(), s.options.SourceTimescale)
	if err != nil {
		return 0, false
	}
	s.segment = segmentOnSource{config: s.grid.Config(), ticks: ticks, ok: true}
	return ticks, true
}

// segmentOnSource is segmentTicks' answer and the grid it was computed for.
type segmentOnSource struct {
	config api.GridConfig
	ticks  int64
	ok     bool
}

// cellOf is a unit's position: the floor of its grid time, except that a video
// IDR within half a frame below a boundary opens that boundary's position (the
// cut rule, epic #1254 decision 10). Its timestamps are not rewritten: the
// packager moves the position's presentation by the IDR's offset, so its first
// picture lands at d·N (normOf). Placed by the floor, it opened the position
// before on a keyframe one tick early and left its own to open on a non-sync
// frame, which the packager dropped whole (loseHead, #1103). Never on an
// inherited timeline, whose positions are the encoder's (ING-14).
func (s *stage) cellOf(unit api.MediaUnit, trackGrid TrackGrid, anchor Anchor) int64 {
	t := anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)
	segment := trackGrid.Segment(t)
	if !unit.RandomAccess || !s.options.Tracks[unit.TrackID].Video || s.options.InheritedTimeline {
		return segment
	}
	if s.grid.WithinHalfFrame(trackGrid.PresentationStart(segment+1)-t, trackGrid.Timescale) {
		return segment + 1
	}
	return segment
}

// judgement is a video IDR held until the frames after it say whether its
// offset from its track's lattice moved for good (judge), with the frames
// judged so far that carried that offset.
type judgement struct {
	idr    api.MediaUnit
	anchor Anchor
	after  []api.MediaUnit
}

// idrOffset is a video track's IDR offset from its boundary under one anchor.
type idrOffset struct {
	anchor Anchor
	off    int64
}

// placedIDR is where a video track's last IDR was placed under one anchor: its
// position and its grid time, the latest grid time among it and the frames
// placed after it under that anchor, and the offset from its position's start
// of the last IDR that opened its position (lateAgain).
type placedIDR struct {
	anchor  Anchor
	segment int64
	at      int64
	latest  int64
	opened  int64
}

// judgeable reports whether a video IDR is held for judge: its offset from the
// boundary of the position it opens moved from its track's baseline by up to
// half a frame, either way, or it opens its position more than half a frame
// late (decisions 11 and 20). One whose offset moved by a whole number of
// frames is not, since no frame after it can tell a jump from jitter: frames
// missing while the next sits on the lattice are a gap, whatever the hole's
// length (decision 19). Nor, on a clock cut to the timestamp quantum, is one
// whose offset moved by less than a quantum: that move is the cut's (#2027).
// The baseline is the track's first IDR offset under the
// anchor in force, so a leg constantly off the map is not stepping, and a track
// with none yet judges nothing. Arrival-time anchors only (decision 16).
func (s *stage) judgeable(unit api.MediaUnit, trackGrid TrackGrid) bool {
	if !unit.RandomAccess || !s.options.Tracks[unit.TrackID].Video || s.options.InheritedTimeline {
		return false
	}
	anchor := s.anchorFor(unit.TrackID)
	base, known := s.baseline[unit.TrackID]
	if !known || base.anchor != anchor {
		return false
	}
	segment := s.cellOf(unit, trackGrid, anchor)
	off := anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale) - trackGrid.PresentationStart(segment)
	if moved, ok := s.grid.offFrame(off-base.off, trackGrid.Timescale); !ok || moved == 0 {
		return false
	}
	if s.grid.WithinHalfFrame(off-base.off, trackGrid.Timescale) {
		// On a clock cut to the timestamp quantum, two stamps' cuts differ by
		// less than one quantum, so an offset moved by less is the cut's and no
		// evidence of a step, and no frame after it can say otherwise: each
		// frame's cut sits as near. Held, a reordered feed's frame after the IDR
		// is three frames on, whose cut always read nearer the IDR's, and every
		// IDR opened an Interval (#2027).
		c := s.cadences[unit.TrackID]
		cut := c != nil && !c.exact && TicksIn(timestampQuantisation, s.options.SourceTimescale) > 1
		return !cut || magnitude(off-base.off) >= TicksIn(timestampQuantisation, trackGrid.Timescale)
	}
	opened := s.openings[unit.TrackID]
	return off > base.off && (opened == nil || segment > opened.current.segment)
}

// lateAgain reports whether a video IDR opening its own position more than half
// a frame late follows its track's last IDR, which sat as late under the same
// anchor, to within half a frame (decisions 20 and 32): the offset persisted
// across a GOP, so the run stepped, and the IDR re-anchors on itself as a judged
// jump does. The frames after an IDR cannot tell a step of a whole number of
// frames from jitter (judgeable's gap rule, and judge's distances, are both
// within the jitter of 0 then), and under per-frame jitter the frame before the
// IDR often lands below the boundary, so its position opens on the IDR and
// misplaced, which reads a position opened off a sync unit, never sees it:
// every later position presented a frame late until a judgement happened to
// read jitter as a jump. Unjittered, the frame before a whole-frame step lands
// on the boundary and misplaced re-anchors as before. Arrival-time anchors only.
// The lateness compared is that of the last IDR that opened its position: with
// a GOP shorter than the position the last IDR sits mid-position, where its
// offset is never as late, and one that opened its position was held for judge,
// so a step judge re-anchored on never reaches here (#1927).
//
// The frames between the two IDRs carried the lateness too (decision 32 as
// reworked on reviews r2 and r3 of #1389): the frame presented last before this
// IDR is late itself, by the same measure, against its own slot one frame
// before this IDR's boundary. That is absolute, not taken modulo a frame, and
// counts no frames, so a frame lost in the GOP cannot fake it (it can only
// keep it from firing), and per-frame jitter cannot unless that frame is more
// than half a frame late. A keyframe stamped late on its own, the frames after
// it on the lattice, is judge's jitter (decision 11): read as a step, the
// lattice moved off the frames, and the next IDR on time opened its position
// off a sync unit.
func (s *stage) lateAgain(unit api.MediaUnit, trackGrid TrackGrid) bool {
	if !unit.RandomAccess || !s.options.Tracks[unit.TrackID].Video || s.options.InheritedTimeline {
		return false
	}
	anchor := s.anchorFor(unit.TrackID)
	base, known := s.baseline[unit.TrackID]
	last, placed := s.lastIDR[unit.TrackID]
	if !known || base.anchor != anchor || !placed || last.anchor != anchor {
		return false
	}
	segment := s.cellOf(unit, trackGrid, anchor)
	if opened := s.openings[unit.TrackID]; opened != nil && segment <= opened.current.segment {
		return false
	}
	off := anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale) - trackGrid.PresentationStart(segment)
	lastOff := last.opened
	frame, err := s.grid.frameDuration()
	if err != nil || last.latest <= last.at {
		return false
	}
	before := last.latest - trackGrid.PresentationStart(segment) +
		Rescale(frame, s.grid.cfg.Timescale, trackGrid.Timescale)
	late := func(off int64) bool {
		return off > base.off && !s.grid.WithinHalfFrame(off-base.off, trackGrid.Timescale)
	}
	return late(off) && late(lastOff) && s.grid.WithinHalfFrame(off-lastOff, trackGrid.Timescale) && late(before)
}

// judge decides a held IDR on the next unit of its track (decisions 11, 13, 16
// and 20). A frame nearer the IDR's offset than the baseline's carries the
// shift, so after JudgeFrames such frames, or fewer when the GOP ends first,
// the shift persists: a jump, and the IDR re-anchors and opens the new Interval
// itself (realign). A frame nearer the baseline says the offset was the IDR's
// alone: jitter, and the IDR is placed on the anchor in force. Each frame is
// measured against the IDR's own slot, so a tie at exactly half a frame is a
// jump either way. An anchor replaced while the IDR was held leaves it nothing
// to judge against, so it is placed. So is a unit that does not continue the
// last one judged (continues, within stepTolerance): another run's first unit
// is no evidence about the IDR, which is placed as jitter, and the unit goes
// on to anomalous, which re-anchors its step on its own IDR (#1624, T-Q1).
// One exemption, the FLV repeat: on the FLV door a unit on the last judged
// unit's own decode time is the same run, flvmux clamped onto it (#1786), so it
// stays evidence (user, 2026-11-10). A unit that carries parameter sets is no
// repeat (flvRepeat, #1817): it opens its own Interval, as on any other door.
//
// kept says unit was taken into the judgement; otherwise the IDR and the
// frames held with it are out, and unit goes on as any other.
func (s *stage) judge(
	ctx context.Context, held *judgement, unit api.MediaUnit, trackGrid TrackGrid, out chan<- GridUnit,
) (kept, alive bool) {
	anchor := s.anchorFor(unit.TrackID)
	jump := false
	if anchor == held.anchor {
		at := anchor.GridTime(s.grid, s.placedBy(held.idr), trackGrid.Timescale)
		t := anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)
		edge := trackGrid.PresentationStart(s.cellOf(held.idr, trackGrid, anchor))
		fromIDR, knownIDR := s.grid.offFrame(t-at, trackGrid.Timescale)
		fromBase, knownBase := s.grid.offFrame(t-edge-s.baseline[unit.TrackID].off, trackGrid.Timescale)
		last := held.idr
		if n := len(held.after); n > 0 {
			last = held.after[n-1]
		}
		// The FLV repeat: continues admits no zero step, and on the FLV door a
		// unit on its track's last decode time is lawful (#1786), so a P-frame
		// clamped onto the held IDR's stamp continues its run (user, 2026-11-10).
		// A keyframe that carries parameter sets is no repeat, as placement and
		// B1 say (#1817): it opens its own Interval, as on any other door.
		repeat := s.flvDoor() && s.flvRepeat(unit, last.DTS)
		jump = knownIDR && knownBase && magnitude(fromIDR) < magnitude(fromBase) &&
			(repeat || continues(last.DTS, unit.DTS, s.stepTolerance()))
		if jump && !unit.RandomAccess && len(held.after)+1 < s.options.Classification.JudgeFrames {
			held.after = append(held.after, unit)
			return true, true
		}
	}
	delete(s.judging, unit.TrackID)
	if jump {
		if s.options.Report != nil && s.withinNoise(held, unit, trackGrid) {
			s.options.Report.JumpWithinNoise(unit.TrackID)
		}
		alive = s.realign(ctx, held.idr, true, out)
	} else {
		_, alive = s.place(ctx, held.idr, out)
	}
	if !alive {
		s.unsent = append(s.unsent, held.after...)
		return false, false
	}
	return false, s.resend(ctx, held.after, out)
}

// noteIDR records a placed video IDR for the cut rule: where it was placed
// (lastIDR), and, as its track's first under the anchor in force within half a
// frame of its boundary, the baseline judgeable reads (decision 16). An IDR a
// judged jump anchored is placed here under its own anchor, so after a jump the
// baseline is that IDR's offset, 0, not the next IDR's.
//
// A frame placed after it under the same anchor moves the latest presentation
// lateAgain reads.
func (s *stage) noteIDR(unit api.MediaUnit, trackGrid TrackGrid, anchor Anchor, segment int64) {
	if !s.options.Tracks[unit.TrackID].Video || s.options.InheritedTimeline {
		return
	}
	at := anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)
	if !unit.RandomAccess {
		if last, placed := s.lastIDR[unit.TrackID]; placed && last.anchor == anchor {
			last.latest = max(last.latest, at)
			s.lastIDR[unit.TrackID] = last
		}
		return
	}
	if s.lastIDR == nil {
		s.lastIDR, s.baseline = map[api.TrackID]placedIDR{}, map[api.TrackID]idrOffset{}
	}
	off := at - trackGrid.PresentationStart(segment)
	opened := off
	if last, placed := s.lastIDR[unit.TrackID]; placed && last.anchor == anchor && last.segment >= segment {
		opened = last.opened
	}
	s.lastIDR[unit.TrackID] = placedIDR{anchor: anchor, segment: segment, at: at, latest: at, opened: opened}
	if anchor == s.slotted && unit.TrackID == s.anchorTrack && unit.PTS == s.stamped.PTS {
		// The anchoring IDR's slot's offset and not its own stamp's: the
		// channel is mapped on the slot (#1793), and the IDRs after it are
		// judged by the lattice.
		off = anchor.GridTime(s.grid, anchor.PTS, trackGrid.Timescale) - trackGrid.PresentationStart(segment)
	}
	if base, known := s.baseline[unit.TrackID]; (!known || base.anchor != anchor) &&
		s.grid.WithinHalfFrame(off, trackGrid.Timescale) {
		s.baseline[unit.TrackID] = idrOffset{anchor: anchor, off: off}
	}
}

// releaseJudged places every IDR still held for judgement, as jitter: nothing
// after it said otherwise. For a stream's end (flush).
func (s *stage) releaseJudged(ctx context.Context, out chan<- GridUnit) bool {
	for _, track := range slices.Sorted(maps.Keys(s.judging)) {
		held := s.judging[track]
		delete(s.judging, track)
		if _, alive := s.place(ctx, held.idr, out); !alive {
			s.unsent = append(s.unsent, held.after...) // in flight, for abandon (#1677)
			return false
		}
		if !s.resend(ctx, held.after, out) {
			return false
		}
	}
	return true
}
