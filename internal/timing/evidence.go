package timing

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// offsetImplausible reports whether a unit's two timestamps disagree about it
// by a whole segment or more, either way (dev-727): no encoder reorders a picture
// by a segment. That is a corrupt timestamp, and the PTS is the one to
// distrust: the step arm reads DTS, so a flipped PTS over an intact DTS reads
// as a continuation, and below the 60 s plausibility clamp it was placed
// positions off, holding its track in the pacer behind it when it landed ahead
// (pacing.go's drainTrack).
//
// Symmetric, (−d, d) and not [0, d), on every timeline this stage authors:
// MPEG-TS forbids PTS < DTS, but CMAF-Ingest's trun v1 and eRTMP's signed
// CompositionTime carry it legally for a reordered picture, and the stage does
// not know the door. A backward flip by less than a segment is placed up to
// one position off, the accepted edge.
//
// Judged before anomalous, so the unit neither becomes a step baseline nor
// reaches the pacer. A unit with one timestamp has PTS equal to DTS (the demux
// and the ADTS framer copy it), so this never reads it; releaseConcealed is
// that shape's check. Never on an inherited timeline, where the timestamps are
// the encoder's own position (ING-14) and the door judges them.
func (s *stage) offsetImplausible(unit api.MediaUnit) bool {
	if s.options.InheritedTimeline {
		return false
	}
	bound, known := s.segmentTicks()
	return known && magnitude(unit.PTS-unit.DTS) >= bound
}

// heldImplausible is offsetImplausible for a unit held before the grid is
// built, on the declared segment duration, which is the grid's.
func (s *stage) heldImplausible(unit api.MediaUnit) bool {
	if s.options.InheritedTimeline {
		return false
	}
	bound := Rescale(s.options.SegmentDuration, s.options.Timescale, s.options.SourceTimescale)
	return bound > 0 && magnitude(unit.PTS-unit.DTS) >= bound
}

// releaseConcealed releases a track's held run on the anchor in force with no
// boundary, ADR-0008's concealment, refusing its lone timestamp outliers in
// place as it goes (dev-727). Every concealing release takes this path or
// releaseScreened under it: a unit continuing its track (send), a run that did
// not corroborate (Concealed, Absorbed), one that outgrew the evidence buffer
// undecided. So does every re-anchor's release (release, dev-820), and a held
// run drops one as soon as the unit after it shows it (screenHeld).
//
// On a feed with one timestamp per unit a corrupt timestamp moves PTS and DTS
// together, so offsetImplausible cannot see it. Its step leaves the timeline,
// anomalous holds it, and a concealing release placed it onto the anchor it had
// just failed, positions off and below the clamp. A held unit whose own step
// from the last unit placed is outside DriftTolerance is off the timeline the
// units either side of it agree on: that is a corrupt timestamp, and dropping
// it is the only answer left, since repairing it from its neighbours would be
// re-stamping it, which this build never does (the build's choice, dev-1254). It
// is dropped where it stands in decode order, so parameter sets it carried go
// to the next unit emitted after it (drop, carry) and never to one before it. A
// continuing unit that itself steps from the last unit placed by more than the
// tolerance (the end of a long concealed run) vouches for nothing, and the run
// is released whole.
//
// A unit held for any other reason has its own step inside the tolerance and
// is released as before: a late arrival with its timeline intact (a receiver
// catching up after a stall), a continuity break on a burst-delivered feed, a
// duplicate of the unit before it. So is a stretch whose own steps continue
// one another (inStretch), wherever it sits against the last unit placed: a
// forward run that did not corroborate (a frame rate that changed, a second gap
// inside the debounce) is media, and so is a stretch re-delivered from behind
// (a relay or an SRT reconnect sending again what it sent). And so is a single
// unit on a decode time its track has already placed (duplicates): an honest
// duplicate, refused one layer down by the packager's settled-position guard
// as before. Only a unit continuous with neither neighbour, and on no decode
// time placed, is a lone outlier. None of it reads arrival, so no
// receiver's stamping pattern reaches it. Never on an inherited timeline.
//
// flush releases what the stage holds at the input's end through here too.
func (s *stage) releaseConcealed(
	ctx context.Context, track api.TrackID, continuing *api.MediaUnit, out chan<- GridUnit,
) bool {
	unbroken := s.suspect[track] != nil && s.suspect[track].unbroken
	judge := true
	if continuing != nil {
		judge = continues(s.lastPlaced[track], continuing.DTS, s.stepTolerance())
	}
	// Its video placed there the run's step off, a track whose own timeline
	// continued across it follows that step, as at a break (followFrom): left
	// on the anchor in force, it sat the step off its video for as long as the
	// channel ran, or until a break moved the map by the step, and then the
	// step the other way (dev-2134, dev-2136). Not when the unit after the run
	// returns to the timeline the run left, and is not one frame on from the
	// run's last: the video has not stepped. One after a stretch the feed lost,
	// whose arrival paused for the stretch within half the run's step, a return
	// to the timeline the run left (pausedFor), continues the run (dev-2142, dev-2152).
	// Nor when releaseScreened refuses the run's head as a lone outlier: nothing
	// of the run is placed at the step, and a follow there moved the track's map
	// by a step its video never took (dev-2142).
	head, held := s.heldHead(track)
	tail, _ := s.heldTail(track)
	last, known := s.lastPlaced[track]
	refused := held && judge && known && !s.options.InheritedTimeline &&
		s.outlier(s.suspect[track].held, 0, last, s.stepTolerance())
	if step := s.unitStep[track]; unbroken && held && !refused && (continuing == nil || !judge ||
		oneStep(tail.DTS, continuing.DTS, step) ||
		known && s.pausedFor(tail.DTS, tail.ArrivalTS, continuing.DTS, continuing.ArrivalTS, last+step-head.DTS)) {
		s.followFrom(track, head, s.anchor)
	}
	run := s.take(track)
	if len(run) == 0 {
		return true
	}
	// A video run that corroborated a break and had no IDR to make it with
	// (breakAnchor) returned onto the anchor in force, so every override goes,
	// as at a same-map release (dev-1421): kept, the override a late audio track
	// was given meanwhile (dev-233) sat its lateness off this video for as long
	// as it played (dev-1429). The Interval offsets stay: the anchor did not
	// move, and the overridden track's was recorded at the offset its override
	// restored, which is where it sits on the anchor once caught up. Recorded
	// again here, mid catch-up, each read the lateness at that instant, and
	// the next late return was judged from it: more Intervals and video lost
	// at 2-4 s late, and audio put off its video at d = 1 s (dev-1429's sweep).
	if unbroken {
		s.trackAnchors = nil
	}
	return s.releaseScreened(ctx, track, run, judge, out)
}

// releaseScreened places a track's held run, refusing its lone timestamp
// outliers in place (releaseConcealed's rule) where judge holds and there is a
// unit before it to judge it from: the last unit its track placed, or, on a
// track that has placed none (a re-anchor forgets every track's), the run's
// unit before it that was not refused here (dev-820).
//
// Each unit is judged against the band first, as send judges one (dev-1450). A
// leg arriving more than the drift tolerance behind the instant its units map
// to is held on arrival alone whenever the reference moves the map, since that
// forgets its last placed unit (breakAnchor), and released from the hold
// straight into place it skipped the band: the keyframe that shows its
// departure, the segment band holds from there, and its refusal after the WARN.
func (s *stage) releaseScreened(
	ctx context.Context, track api.TrackID, run []api.MediaUnit, judge bool, out chan<- GridUnit,
) bool {
	tolerance := s.stepTolerance()
	judge = judge && !s.options.InheritedTimeline
	trackGrid := s.tracks[track]
	var last int64
	known := false
	for i, unit := range run {
		if placed, ok := s.lastPlaced[track]; ok {
			last, known = placed, true
		}
		if judge && known && s.outlier(run, i, last, tolerance) {
			s.implausible(unit, trackGrid)
			continue
		}
		taken, alive := s.band(ctx, unit, trackGrid, out)
		if _, held := s.heldTail(track); taken && alive && held {
			// band sent what it was holding on through send, and the hold
			// took it again: the rest of the run follows it there, in order.
			return s.resend(ctx, run[i+1:], out)
		}
		if !taken && alive {
			_, alive = s.place(ctx, unit, out)
		}
		if !alive {
			s.unsent = append(s.unsent, run[i+1:]...)
			return false
		}
		if _, ok := s.lastPlaced[track]; !ok {
			last, known = unit.DTS, true
		}
	}
	return true
}

// outlier reports whether held unit i is a lone timestamp outlier, its
// track's last unit before it at last: a step from it outside the tolerance,
// continuous with neither neighbour in its run (inStretch), and on no decode
// time its track has placed (duplicates).
func (s *stage) outlier(run []api.MediaUnit, i int, last, tolerance int64) bool {
	unit := run[i]
	return magnitude(unit.DTS-last) > tolerance && !inStretch(run, i, tolerance) && !s.duplicates(unit.TrackID, unit, last)
}

// inStretch reports whether held unit i continues a neighbour in its run, or
// is continued by one: a step forward inside the tolerance either side. A
// stretch whose own steps are continuous is media, whether it runs on from
// the last unit placed or not (a frame-rate change, a second gap inside the
// debounce, a replay re-delivered from behind); a unit continuous with
// neither neighbour is a lone outlier.
func inStretch(run []api.MediaUnit, i int, tolerance int64) bool {
	return (i > 0 && continues(run[i-1].DTS, run[i].DTS, tolerance)) ||
		(i+1 < len(run) && continues(run[i].DTS, run[i+1].DTS, tolerance))
}

// continues reports whether a unit decoding at to continues a timeline whose
// last unit decoded at from: a step forward and no more than tolerance ticks.
// It is the one statement of that rule; a check that admits a zero or a
// backward step, or bounds only one side, is a different rule and says so.
func continues(from, to, tolerance int64) bool {
	step := to - from
	return step > 0 && step <= tolerance
}

// stepTolerance is the drift tolerance in source ticks, the bound a step
// between two units of one track is measured against.
func (s *stage) stepTolerance() int64 {
	return TicksIn(s.options.driftTolerance(), s.options.SourceTimescale)
}

// duplicates reports whether a held unit behind the last one placed carries a
// decode time its track has already placed (placed): a unit re-delivered,
// which the packager's settled-position guard refuses one layer down. Read off
// the placed units themselves, not a whole number of frame steps back, which a
// timeline whose frame duration is no whole number of ticks (59.94 fps at
// 90 kHz, a timeline stamped in milliseconds) never lands on.
func (s *stage) duplicates(track api.TrackID, unit api.MediaUnit, last int64) bool {
	return unit.DTS < last && slices.ContainsFunc(s.placed[track], func(p placedUnit) bool { return p.dts == unit.DTS })
}

// flvDoor says the channel's input is the FLV door, Enhanced RTMP, the one
// transport whose source timescale is FLV's millisecond clock: a sender's muxer
// may put a unit on its track's last decode time there, and place and B1
// repeat let it (dev-1786).
func (s *stage) flvDoor() bool { return s.options.SourceTimescale == FLVTimescale }

// flvRepeat is the one definition of the repeat flvDoor lets through: unit on
// last, its track's last decode time, opening no parameter-set epoch. A unit
// that opens one starts a new Configuration, placed whatever its DTS on every
// door, so it is no repeat. Placement, the B1 repeat clause and judge ask it,
// each beside flvDoor (dev-1817). It is true on every door; callers add the door.
func (s *stage) flvRepeat(unit api.MediaUnit, last int64) bool {
	return unit.DTS == last && unit.ParamSets == nil
}

// implausible counts a unit whose own timestamps this stage refuses on
// open_origin_pts_implausible_total and drops it (refusePaced), at the segment
// its PTS names.
func (s *stage) implausible(unit api.MediaUnit, trackGrid TrackGrid) {
	anchor := s.anchorFor(unit.TrackID)
	s.refusePaced(unit, trackGrid.Segment(anchor.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)))
}

// anomalous reports whether a unit is evidence of a break this channel has to do
// something about: the track's own timeline moved (a step from the last unit
// this stage placed, beyond ClassificationPolicy's DriftTolerance) *and* the
// anchor in force can no longer place the unit where its arrival says it
// belongs. One without the other is a false positive each half has already cost
// a live run: drift alone reads a fast-replayed capture as one continuous
// discontinuity, and a step alone strands every non-anchoring track after a
// re-anchor, waiting for a verdict ADR-0002's video-anchoring can never give it.
//
// The demux's flag substitutes for the step and not for the drift. It is a
// transport fact — a signalled PCR discontinuity, a continuity-counter break, or
// a gap in the input's own arrivals (dev-252) — and ordinary datagram loss raises it
// on a feed whose timestamps never moved, so on its own it must not hold a unit
// up at all. The third source raises it *more often* than the counter alone did,
// on exactly the losses the counter's four bits could not see, and this arm is
// why that costs nothing here: a torn unit whose timing is intact still agrees
// with the anchor, so it is placed (TestATransportFlagWithIntactTimingIsConcealed).
// The signalled source alone, which no loss raises, substitutes for the drift
// too when its step is not one frame (signalled, dev-1062).
//
// A steady clock skew never moves the step at any magnitude — what is skewed
// is when the datagrams arrive and not what the timestamps say — so the two
// halves together never both fire for it and its drift merely grows. That is
// accepted and not corrected (ADR-0008's 2026-10-12 addendum): a fast clock's
// lead grows until the pacer refuses units at MaxLead and, after half a segment
// of refusals, the stage re-anchors and skips the ~30 s it held (dev-1045), and a
// slow clock's lateness until positions pass the packager's deadline grace.
//
// And a track with *nothing placed* has no step to read, which is the second case
// where the anchor half stands alone (dev-184). The absence of a step is not
// evidence of a small one: such a track is un-anchored, not trivially in
// tolerance. It is the state a re-anchor leaves behind on every track whose held
// run mapped entirely below the new anchor — audio needs no random-access point
// and resumes at once, so the frames between a break and the IDR ADR-0002 pins
// the anchor to are all below it and all dropped (0.26 s to 1.19 s of them,
// measured under dev-176) — and breakAnchor clears lastPlaced besides. Read as a
// small step, the first unit to arrive on such a track went out unchecked and
// *became the baseline*, so every unit after it had a small step against a
// position nothing had ever judged. Measured on a paced stage with one
// re-anchor and one later audio-only timeline break: 619 audio units placed
// 8.4 s above where their own arrival put them, none of them counted, and —
// because the pacer is one queue for the whole stage — every video track's
// output behind them, permanently 8.39 s late.
func (s *stage) anomalous(unit api.MediaUnit, trackGrid TrackGrid) bool {
	step, comparable := s.sourceStep(unit)
	// A unit decoding before the last one its track placed does not continue
	// that timeline at any size (dev-269). DTS only moves forward within one run
	// of an encoder, so what steps back is a timeline begun again — an encoder
	// restarted less than the tolerance into its run replays the timestamps it
	// began on, a step no larger than a continuation's — and the anchor in
	// force can only place it behind media already placed, where the packager
	// refuses it for a settled position or the sink drops it behind the fill.
	// The step arm read that as a continuation and placed it, silently. So a
	// backward unit is held on that fact alone, and the run it opens is judged
	// on the anchor, from the offset the Interval started with, once its later
	// units pass the old timeline's last timestamp and step forward again;
	// a video run that opened on a GOP start is not, and stays held while each
	// unit is its next frame (holdingRestart, dev-755). A lone backward unit — a
	// jitter, a duplicate — is held for one unit and released by the next one
	// that continues the track.
	backward := comparable && step < 0
	replayed := backward || (comparable && s.holdingReplay(unit.TrackID))
	if step < 0 {
		step = -step
	}
	tolerance := s.options.driftTolerance()

	// Did the unit break its track's own timeline? A step below the tolerance is
	// absorbed inside the segment it lands in, which is what conceal means — for
	// a step forward. The step is on DTS, which B-frame reordering does not move
	// backwards, so a backwards step of any size is a replay and skips this arm.
	//
	// A track with nothing placed has no step at all, and the absence of a step is
	// not evidence of a small one (dev-184). Such a track is un-anchored rather than
	// trivially-in-tolerance, so it skips this arm and is judged on the anchor
	// alone below — which is the only evidence about it that exists.
	//
	// The demux's flag stands in for the step on the unit that carries it. On a
	// run a session's first unit after a lost one opened, it stands in to the
	// run's end (dev-471): a source that returned late with its timeline intact —
	// its step in tolerance, its arrival seconds behind — would otherwise have
	// its first unit held and the next one, stepping one frame from the last
	// unit placed, read as a continuation that released the run on the anchor
	// it had just failed. Only that flag: a continuity break on a burst-
	// delivered feed or an arrival gap before a receiver's catch-up is judged
	// on its own unit, since the units after it are as early or as late as the
	// delivery and not as the timeline.
	//
	// A break the encoder signalled is not judged on the anchor at all when its
	// step is not one frame (signalled, dev-1062): it is the source's own word that
	// its timeline moved, so a step inside the tolerance, which this arm and the
	// anchor's margin both absorb, re-anchors rather than being placed up to d/2
	// off.
	torn := unit.Discontinuity || s.holdingTorn(unit.TrackID)
	signalled := s.signalled(unit)
	if comparable && !torn && !replayed && !signalled && step <= s.stepTolerance() {
		return false
	}

	// And does the anchor in force still place it where its arrival says it
	// belongs? If it does, the unit is content whatever its timeline did — the
	// anchor is the only thing a grid position comes from, and one that still
	// works needs nothing done about it.
	//
	// The margin is one segment plus DriftTolerance, and the extra segment is not
	// slack: ADR-0002 snaps an anchor *down* to the grid boundary containing the
	// anchoring unit's arrival, so every unit of the Interval inherits up to a
	// whole d of systematic offset, uniformly, by design. A margin of d/2 would
	// therefore read a perfectly healthy Interval as anomalous whenever the snap
	// happened to round down by more than half a segment — which is half the time.
	// The per-track share of that offset also carries whatever arrival latency the
	// mux gives one track over another, which is why this is measured per track
	// rather than once for the channel.
	//
	// What it has to reject is drift on the scale of the elapsed stream, and there
	// is no ambiguity there: a leg whose encoder restarted alone maps onto the
	// anchor in force at *minus the whole run so far*, seconds to hours out, not
	// one segment.
	//
	// The forward half is measured from where this Interval's own units sit and
	// not from zero, which is dev-233's half of this rule. The snap that makes the
	// argument above also gives every unit of the Interval up to a whole d of
	// negative offset, so a margin read from zero hands a forward step that
	// residue as extra headroom: the same one-segment step destroys a track on
	// a channel whose anchor snapped by 0.6 s and is absorbed on one whose
	// anchor snapped by 1.4 s, which is a coin flip rather than a rule.
	// intervalDrift is that residue, recorded once per track per anchor, so
	// what the tolerance bounds is the step the track *took* rather than the
	// step plus an accident of where the channel started. It cannot reopen
	// dev-186: that unit was a retired encoder's audio mapped through an anchor it
	// was never numbered on, and measuring its excursion from the live
	// Interval's offset makes it larger, not smaller.
	//
	// That argument is one-sided and so is the margin (dev-198). The snap rounds an
	// anchor *down*, so the offset it hands the Interval is negative: it explains a
	// unit sitting behind its own arrival and it cannot put one ahead. Nor could
	// anything else the tree can name — a probe over the whole live suite measured
	// maximum positive drift **0** against maximum negative −36.6 s. What the
	// forward half admitted instead was real loss: at a resolution change the
	// retired encode's audio, mapped through an anchor it was never numbered on,
	// landed 2.558 s ahead of its own arrival, inside a 3.000 s symmetric margin, so
	// it was placed and opened a position the wall clock had not reached — and the
	// new encode's own audio, for the position below it, was refused (dev-186). So
	// ahead of its arrival a unit gets the tolerance and no segment with it,
	// except audio with nothing placed before any track is re-anchored (dev-1465,
	// below). A
	// steady skew never reaches it: the step arm above returns first, its steps
	// being exactly one frame duration.
	drift, judgeable := s.drift(unit, trackGrid)
	if !judgeable || s.takenOver(unit) {
		return false
	}
	// A catch-up's units arrive a downtime late on the map the log left (dev-2520),
	// so neither a track's first unit nor a step is judged on its arrival: only
	// a timeline that broke, by a step past the tolerance, a replay or the
	// encoder's own signal, is a break.
	if s.catchingUp(unit) {
		return comparable && (replayed || signalled || step > s.stepTolerance())
	}
	// A ladder leg other than the reference with nothing placed goes on the map
	// in force behind the margin below, and band judges it there by its
	// keyframes as any leg (dev-1459; dev-1262). Held, its run was one only the
	// reference may act on (canBreakAnchor), so it was refused, and with nothing
	// placed every later run was judged on the same margin and refused again: a
	// leg whose units arrived more than d + DriftTolerance behind its map never
	// started. The map does not move (O1).
	//
	// Only while the unit sits less than the packager's grace behind its map
	// (DeadlineGraceSegments·d): later than that its position closes past the
	// deadline and the packager drops what it placed with no line naming the
	// leg, and further off it is no ladder's latency. Ahead, the same grace
	// (dev-1459 and dev-1794): what such a leg has waiting in the pacer at the
	// reference's re-anchor is re-placed on the new anchor (replaceCarried).
	// Outside these the margin judges it as before, and the leg is refused on
	// A26 with the WARN.
	//
	// Except a leg still on the timeline the reference left (offItsReference):
	// a sibling the reference left behind (dev-1262, dev-2042), which the band cannot
	// judge when the move is whole positions, back (dev-2113) or forward (dev-2124).
	if !comparable && unit.TrackID != s.reference && s.options.Tracks[unit.TrackID].Video {
		if s.offItsReference(unit, trackGrid) {
			return true
		}
		if magnitude(drift) < DeadlineGraceSegments*trackGrid.SegmentDuration {
			return false
		}
	}
	if backward || replayed && s.holdingRestart(unit) || signalled {
		return true
	}
	// An audio run held across a re-anchor is judged against its video on the
	// new map, and stays held while its units continue it there (dev-1840).
	if _, holding := s.heldHead(unit.TrackID); holding && s.aheadOfItsVideo(unit, trackGrid) {
		return true
	}
	margin := trackGrid.SegmentDuration + TicksIn(tolerance, trackGrid.Timescale)
	judged, _ := s.judgedFrom(unit.TrackID)
	if forward := drift - judged; forward > 0 {
		// Except for a track other than video with nothing placed on the
		// channel's first map, before any track is re-anchored (dev-1109, dev-1465):
		// the snap that leaves the reference up to a segment behind its arrival
		// leaves audio arriving ahead of its video that far ahead of its own,
		// which the forward half read as a step and gave the audio a map of its
		// own, its lead off its picture for the whole run. After a break,
		// aheadOfItsVideo judges it.
		if _, placed := s.intervalDrift[unit.TrackID]; !placed && !s.reanchored && !s.options.Tracks[unit.TrackID].Video {
			return forward > margin
		}
		return forward > TicksIn(tolerance, trackGrid.Timescale)
	}
	// The backward half is measured from the same offset once the track has
	// one and its step moved (dev-253), for the forward half's reason: the margin
	// read from zero spends a segment on the snap that intervalDrift already
	// accounts for. That segment was room for an encoder restarted two seconds
	// into its run to replay the timestamps it began on — its units landed
	// 2.3 s behind their arrival, inside the 3 s margin, so the replay was
	// placed on the anchor it abandoned and the packager refused it for a
	// position already settled, or appended it into the open one. Only on a
	// step: late arrival alone moves drift and not the step.
	stepped := comparable && (step > s.stepTolerance() || replayed)
	if settled, known := s.judgedFrom(unit.TrackID); known && stepped &&
		settled-drift > TicksIn(tolerance, trackGrid.Timescale) {
		s.heldLate = ticksDuration(settled-drift, trackGrid.Timescale)
		return true
	}
	return magnitude(drift) > margin
}

// offItsReference reports whether a ladder leg with nothing placed on the new
// map is still on the timeline the reference left: the reference's timeline
// began again behind the last unit it placed (dev-269's reading, holdingReplay's,
// applied to the reference to judge its siblings: dev-2113), and the abandoned
// anchor places the unit nearer the reference's last placed unit than the
// anchor in force does. Its timeline did not follow the reference's, so the
// map, which only the reference moves (dev-1262), left it.
//
// A reference that stepped forward is judged here only when it stepped ahead of
// its own clock (aheadOfItsClock: dev-2124). Its timestamps stepped while its
// siblings' did not, and a step of whole positions keeps their keyframes
// aligned, so the band placed them one position or more behind it, uncounted. An
// outage whose timestamps step with the clock and whose return is late moves the
// map by the lateness too, but the siblings sharing that clock arrive ahead of
// the new map, not behind it, and the comparison below would refuse them
// (dev-2121): they stay placed.
//
// Read off the timestamps and the two maps, never the unit's arrival. The
// dev-1459 exemption measures from arrival, where the snap's residue on the new
// map is headroom (dev-233): a reference restarting alone four seconds into its
// run put its siblings 3.4 s ahead of their arrival, inside the exemption's
// 2·d, and the band, judging keyframes, saw them open the positions two
// segments on and placed them there, uncounted (dev-2113). And a ladder that
// restarts together, whose legs' arrivals then move apart, is the reference's
// timeline on every leg whatever the arrival says (dev-2121). So the two
// maps are the two hypotheses, and the unit is judged by which one puts it
// with its reference. That reading is the order the units reached the stage
// in, so it holds while the legs arrive less than half the map's move apart.
//
// The anchor's PTS against the reference's last DTS is exact for the direction:
// a unit's PTS is never below its own DTS, so a timeline that continued puts
// the anchored unit's PTS above the last DTS placed before it (under
// InheritTimeline the anchor is a tfdt, a DTS).
func (s *stage) offItsReference(unit api.MediaUnit, trackGrid TrackGrid) bool {
	_, closed := s.abandoned[unit.TrackID]
	left, known := s.abandoned[s.reference]
	latest, placed := s.lastPlaced[s.reference]
	if !closed || !known || !placed || s.anchor.PTS >= left && !s.aheadOfItsClock(unit, trackGrid) {
		return false
	}
	referenceGrid := s.tracks[s.reference]
	at := Rescale(s.anchorFor(s.reference).GridTime(s.grid, latest, referenceGrid.Timescale),
		referenceGrid.Timescale, trackGrid.Timescale)
	inForce := s.anchorFor(unit.TrackID).GridTime(s.grid, unit.DTS, trackGrid.Timescale) - at
	abandoned := s.abandonedAnchor.GridTime(s.grid, unit.DTS, trackGrid.Timescale) - at
	return magnitude(abandoned) < magnitude(inForce)
}

// aheadOfItsClock reports whether the reference's timeline stepped forward of its
// own arrival at the break, judged from a sibling: how far behind its arrival the
// new map puts the unit, against the reference's own offset on that map, less the
// lead the closed Interval measured of the leg over the reference
// (abandonedLead). The differences cancel both snaps' residues and the mux's
// steady skew, leaving the move the reference made against its own clock: one
// whose timestamps stepped ahead moves its siblings behind (dev-2124), one that came
// back late after an outage moves them ahead (dev-2121).
func (s *stage) aheadOfItsClock(unit api.MediaUnit, trackGrid TrackGrid) bool {
	lead, measured := s.abandonedLead[unit.TrackID]
	own, reading := s.intervalDrift[s.reference]
	drift, judgeable := s.drift(unit, trackGrid)
	if !measured || !reading || !judgeable {
		return false
	}
	moved := ticksDuration(drift, trackGrid.Timescale) - ticksDuration(own, s.tracks[s.reference].Timescale) - lead
	return moved < -s.options.driftTolerance()
}

// holdingReplay reports whether the run a track is holding began behind the
// last unit that track placed — a timeline begun again (dev-269).
func (s *stage) holdingReplay(track api.TrackID) bool {
	head, holding := s.heldHead(track)
	if !holding {
		return false
	}
	previous, placed := s.lastPlaced[track]
	return placed && head.DTS < previous
}

// awaitsItsRestart reports whether an audio track's held run waits for the
// verdict on a run the reference video holds from a random-access unit: an
// encoder begun again, whose IDR breaks the anchor once its run corroborates
// (dev-2496).
//
// Audio of a timeline begun again (holdingReplay) arriving ahead of that IDR
// by more than its debounce corroborates while the reference still holds
// nothing, and waits for that run to open (dev-2711) until its deadline: its
// first unit's arrival plus the lead the Interval in force measured of the
// track over the reference (what breakAnchor keeps as abandonedLead) and one
// video frame. A reference that arrived since that first unit without
// stepping, or a run that opens after the deadline, ends the wait, and the run
// takes its own map as before (remapAwaiting, remapPastDeadline). A track with
// no lead measured does not wait.
func (s *stage) awaitsItsRestart(track api.TrackID, run *suspicion) bool {
	if s.options.Tracks[track].Video {
		return false
	}
	if head, held := s.heldHead(s.reference); held {
		return head.RandomAccess && (run.deadline.IsZero() || !head.ArrivalTS.After(run.deadline))
	}
	first := run.held[0]
	if last, heard := s.stepBase[s.reference]; !s.holdingReplay(track) || heard && !last.ArrivalTS.Before(first.ArrivalTS) {
		return false
	}
	audio, measured := s.intervalDrift[track]
	video, reading := s.intervalDrift[s.reference]
	frame, err := s.grid.frameDuration()
	if run.deadline.IsZero() && measured && reading && err == nil {
		lead := ticksDuration(audio, s.tracks[track].Timescale) - ticksDuration(video, s.tracks[s.reference].Timescale)
		run.deadline = first.ArrivalTS.Add(lead + ticksDuration(frame, s.grid.cfg.Timescale))
	}
	return s.arrived.Before(run.deadline)
}

// holdingRestart reports whether the replay a video track is holding opened
// on a GOP start and this unit is its next frame: an encoder begun again
// (dev-755). Such a run stays held past the old timeline's last timestamp, so
// classify decides it on Debounce units as it decides any other run. Released
// on the anchor once a unit stepped forward, a restart fewer frames behind
// what was placed than Debounce was placed on the anchor it abandoned (ffmpeg
// 9, three frames): its IDR behind media already placed, its GOPs off the old
// boundaries, and the positions after it missing.
//
// The next frame, within half a frame (unitStep), and not any step inside the
// drift tolerance: a lone backward unit, an IDR delivered again or a corrupt
// timestamp, is followed by the old timeline's next unit, which steps from it
// by two frames or more, and releases it as before (TestARepeatedIDRIsNotARestart).
func (s *stage) holdingRestart(unit api.MediaUnit) bool {
	tail, holding := s.heldTail(unit.TrackID)
	frame := s.unitStep[unit.TrackID]
	head, _ := s.heldHead(unit.TrackID)
	step := unit.DTS - tail.DTS
	return holding && head.RandomAccess && s.options.Tracks[unit.TrackID].Video &&
		frame > 0 && step > 0 && 2*step <= 3*frame
}

// signalled reports whether a unit opens, or is the next frame of, a run its
// encoder signalled a break at (api.MediaUnit.SignalledDiscontinuity) whose
// step from the track's last placed unit is not one frame (dev-1062). Such a run
// stays held past the step arm, as holdingRestart's does, so classify decides
// it on Debounce units and a corroborated one re-anchors through breakAnchor at
// any step. A signalled unit that is the next frame is concealed as any flagged
// unit is, and a break the demuxer only detected never reaches this: on loss
// alone a small step would re-anchor on every lost datagram.
//
// One frame is a step within half of the track's own previous placed step
// either way (unitStep), read off the feed rather than a rate, so a fractional
// rate's steps, 1501 and 1502 ticks at 59.94 fps, are each one frame. A track
// with no step yet has no frame to compare with, and is judged as before.
func (s *stage) signalled(unit api.MediaUnit) bool {
	last, placed := s.lastPlaced[unit.TrackID]
	frame := s.unitStep[unit.TrackID]
	if !placed || frame <= 0 {
		return false
	}
	oneFrame := func(step int64) bool { return 2*magnitude(step-frame) <= frame }
	if head, holding := s.heldHead(unit.TrackID); holding && head.SignalledDiscontinuity {
		tail, _ := s.heldTail(unit.TrackID)
		return !oneFrame(head.DTS-last) && oneFrame(unit.DTS-tail.DTS)
	}
	return unit.SignalledDiscontinuity && !oneFrame(unit.DTS-last)
}

// holdingSplice reports whether the run a track is holding opens on a splice its
// encoder signalled inside the step tolerance: the head carries
// SignalledDiscontinuity and steps forward from the track's last placed unit by
// no more than the tolerance, so its timeline continues, a step on.
func (s *stage) holdingSplice(track api.TrackID) bool {
	head, holding := s.heldHead(track)
	last, placed := s.lastPlaced[track]
	return holding && placed && head.SignalledDiscontinuity && continues(last, head.DTS, s.stepTolerance())
}

// spliceConcealed reports whether a signalled splice this track holds, which
// may not break the anchor (canBreakAnchor), is concealed as it was before
// dev-1062 rather than refused: no other video track holds a signalled run that
// could break it and place this one on the new anchor. It was written for a
// ladder in one transport stream flagged on one leg alone, the other legs
// stepped as far and concealed: refused, the flagged leg lost its whole
// evidence buffer. Since dev-1124 the demuxer latches the PCR PID's indicator
// onto every declared track (ISO/IEC 13818-1 gives it its time-base meaning
// there alone), so that ladder arrives flagged on every leg; and since dev-1073 a
// leg left unflagged re-anchors on its misplaced IDRs whether or not this
// conceals. The shape that still needs it is a rung on its own
// transport stream stepping alone, its siblings on the anchor's timeline
// (ADR-0012's multi-input ladder): concealment is all that keeps its units
// (TestASignalledSpliceOnOneLegAloneIsRefusedNotReanchored).
//
// Decided once the run holds an IDR and not at its verdict: breakAnchor cannot
// act on a run without one, and a sibling's flag that lands later than Debounce
// frames but before that IDR can still break the anchor for every leg.
// Concealed, the splice costs every later position at the output until
// something re-anchors (dev-1073), so it is the last answer, not the first.
func (s *stage) spliceConcealed(track api.TrackID) bool {
	run, holding := s.suspect[track]
	if !s.holdingSplice(track) || !holding ||
		!slices.ContainsFunc(run.held, func(unit api.MediaUnit) bool { return unit.RandomAccess }) {
		return false
	}
	for id := range s.suspect {
		head, _ := s.heldHead(id)
		if id != track && s.options.Tracks[id].Video && head.SignalledDiscontinuity && s.canBreakAnchor(id) {
			return false
		}
	}
	return true
}

// resumedUnit is what identifies the unit StageOptions.Resumed named.
type resumedUnit struct {
	dts     int64
	arrival time.Time
}

// holdingTorn reports whether the run a track is holding was opened by the
// first unit of a session that followed a lost one — a unit the anchor in
// force had already failed to place, since a flagged unit that agrees with it
// is placed (dev-471).
func (s *stage) holdingTorn(track api.TrackID) bool {
	head, holding := s.heldHead(track)
	resumed, known := s.resumed[track]
	return holding && known && head.Discontinuity && head.DTS == resumed.dts &&
		head.ArrivalTS.Equal(resumed.arrival)
}

// screenHeld drops a held run's lone timestamp outlier (dev-822) by the rule a
// release screens it on (outlier) once the unit after it shows it one, before
// classify reads the run, so a restart whose debounce window carries one
// corrupt timestamp still corroborates (classify stays a pure function of what
// is held, ADR-0008). The run's head stepped off the last unit placed, which
// is why it is held, so that unit vouches for nothing here: the head is judged
// from the unit after it once the unit after that continues it, and is never
// what judges that unit. Judged from the last placed, a restart's genuine first
// unit beside an outlier was dropped with it.
func (s *stage) screenHeld(run *suspicion) {
	n := len(run.held)
	if n < 3 || s.options.InheritedTimeline {
		return
	}
	tolerance := s.stepTolerance()
	_, skewed := s.abandonedSkew[run.held[0].TrackID]
	switch i := n - 2; {
	case s.outlier(run.held, i, run.held[i-1].DTS, tolerance):
		s.dropHeld(run, i)
		run.from = i
	case i == 1 && inStretch(run.held, 1, tolerance) && s.outlier(run.held, 0, run.held[1].DTS, tolerance):
		s.dropHeld(run, 0)
	case i == 1 && skewed && run.held[1].DTS < run.held[0].DTS && inStretch(run.held, 1, tolerance) &&
		s.stranded(run.held[0], s.tracks[run.held[0].TrackID]):
		// The closed Interval's tail, which an arrival skew put after the
		// reference's re-anchor, heading the run the new encode's units
		// joined a step back inside the tolerance: read whole, the run was
		// Concealed off its video by the re-anchor's step. place discards a
		// tail, and so does this, for a track whose skew the re-map then
		// keeps (abandonedSkew): one with none is dev-1843's (dev-1845).
		s.discard(run.held[0])
		run.held = slices.Delete(run.held, 0, 1)
	case lostBefore(run.held, i, tolerance, s.lockedRate().tolerance()):
		// Units lost in transit inside the debounce window leave one step of
		// whole frames, and classify's equal steps read the restart Concealed
		// onto the anchor it had left, past every deadline: 937 units late
		// on an audio-only restart (dev-914). Nothing is there to drop, so the
		// run is read from the unit after the loss, as from an outlier.
		run.from = i
	}
}

// lostBefore reports whether held unit i follows units lost in transit (dev-914):
// the step into it continues the run (inside the tolerance, as continuous
// reads one timeline) and is two or more whole steps of the one out of it, to
// a timestamp quantum a step, and the step before it, where the run has one,
// is the step out of it.
func lostBefore(run []api.MediaUnit, i int, tolerance, quantum int64) bool {
	if i < 1 || i+1 >= len(run) {
		return false
	}
	step, into := run[i+1].DTS-run[i].DTS, run[i].DTS-run[i-1].DTS
	if step <= 0 || into <= step || into > tolerance {
		return false
	}
	k := (into + step/2) / step
	if k < 2 || magnitude(into-k*step) > k*quantum {
		return false
	}
	return i < 2 || magnitude(run[i-1].DTS-run[i-2].DTS-step) <= quantum
}

// dropHeld counts held unit i as implausible and drops it from its run, its
// parameter sets going to the unit after it in decode order, as drop and carry
// hand them on.
func (s *stage) dropHeld(run *suspicion, i int) {
	dropped := run.held[i]
	handOn(dropped.ParamSets, &run.held[i+1])
	dropped.ParamSets = nil
	s.implausible(dropped, s.tracks[dropped.TrackID])
	run.held = slices.Delete(run.held, i, i+1)
}

// suspectBound is how many units one track's evidence buffer may hold
// (ING-12): MaxSuspect where the caller stated one, and otherwise as many as
// the track carries over two segments plus the debounce, and never fewer than
// defaultMaxSuspect.
//
// Two segments: room for a run held across a segment of arrivals and the GOP
// start after it, at most one more segment on a grid whose GOP divides it. A
// video track's rate is the grid's frame rate. Any other track's is read off
// its own placed units (unitStep), and is never taken above its timescale over
// 256 samples, the shortest audio frame a door carries (E-AC-3 with one block
// per syncframe), so the bound stays a bound however short a step a corrupt
// feed shows. Before it was derived, 256 units held 4.3 s of 60 fps video and
// 5.5 s of 48 kHz AAC, and at d = 6 s a held run's first seconds were refused
// (dev-804).
func (s *stage) suspectBound(track api.TrackID) int {
	if s.options.MaxSuspect > 0 || !s.built {
		return s.options.maxSuspect()
	}
	declared := s.options.Tracks[track]
	fps := s.grid.Config().FrameRate
	if declared.Video && fps.Den <= 0 {
		return defaultMaxSuspect
	}
	rate := UnitRate(declared.Video, declared.Timescale, fps)
	if step, known := s.unitStep[track]; known && step > 0 && !declared.Video {
		rate = min(rate, float64(s.options.SourceTimescale)/float64(step))
	}
	segments := 2 * ticksDuration(s.options.SegmentDuration, s.options.Timescale).Seconds()
	debounce := max(s.options.Classification.Debounce, 1)
	return max(defaultMaxSuspect, int(math.Ceil(rate*segments))+debounce)
}

// UnitRate is the most units a second a track carries: a video track's is the
// grid's frame rate, and any other track's its timescale over 256 samples, the
// shortest audio frame a door carries (E-AC-3 with one block per syncframe).
// suspectBound and internal/channel's observation bound both read it (dev-2677).
// A video track on a grid with no frame rate also takes timescale/256, but
// only the observation bound asks for that one: suspectBound returns
// defaultMaxSuspect for it first.
func UnitRate(video bool, timescale int64, frameRate api.Rational) float64 {
	if video && frameRate.Den > 0 {
		return float64(frameRate.Num) / float64(frameRate.Den)
	}
	return float64(timescale) / 256
}

// heldTail is the last unit of the run a track is holding.
func (s *stage) heldTail(track api.TrackID) (api.MediaUnit, bool) {
	run, holding := s.suspect[track]
	if !holding || len(run.held) == 0 {
		return api.MediaUnit{}, false
	}
	return run.held[len(run.held)-1], true
}

// heldHead is the first unit of the run a track is holding.
func (s *stage) heldHead(track api.TrackID) (api.MediaUnit, bool) {
	run, holding := s.suspect[track]
	if !holding || len(run.held) == 0 {
		return api.MediaUnit{}, false
	}
	return run.held[0], true
}
