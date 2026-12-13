package timing

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// refuse drops a run this Interval's anchor cannot place, counting every unit.
//
// It is the outcome for a run ADR-0008 judged a real, continuing shift that the
// channel would not let break the anchor — one leg of a ladder whose encoder
// restarted alone. The units are honest content, but the anchor in force maps
// them onto grid positions this Configuration has already written, so emitting
// them would ask the archive to rewrite its own past and the store's monotonic
// cursor would refuse them one layer later anyway. Dropping them makes the leg
// produce nothing, which is what becomes a gap in its playlist, a missing span on
// the timeline, and DEGRADED on the channel — ADR-0012's blast radius, rather
// than a boundary the renditions that are still correct never needed.
//
// The SLI is UnitsUnanchorable, not the plausibility clamp's PTSImplausible: the
// units agree with each other (ADR-0008 corroborated them), so this is a fact
// about the node, not a corrupt feed (#233).
//
// Every unit goes through drop, Reporter or not, because a refusal is one of
// the places the stage declines a unit and drop is where a declined unit's
// parameter sets are kept for the track's next emitted one (#562). A restart
// is exactly when a run carries a new epoch, and an out-of-band door states
// it once per publish or session, so a refusal that discarded it would leave
// the leg, once something releases it, packaged under the old encode's init.
func (s *stage) refuse(run []api.MediaUnit) {
	for _, unit := range run {
		s.drop(unit)
		trackGrid, known := s.tracks[unit.TrackID]
		if !known {
			continue
		}
		s.counted++
		if s.options.Report == nil {
			continue
		}
		gridTime := s.anchorFor(unit.TrackID).GridTime(s.grid, unit.PTS, trackGrid.Timescale)
		s.options.Report.UnitsUnanchorable(unit.TrackID, trackGrid.Segment(gridTime))
	}
}

// canBreakAnchor reports whether a corroborated run on this track may break the
// anchor for the whole channel: only the reference leg's (#1262, decision O1
// of 2026-10-28).
//
// The run must be a video track's, because ADR-0002 anchors on a GOP-start IDR
// and only video has one — an audio run that corroborates is real evidence,
// but it is not evidence this stage can act on alone, so it waits for the video
// track that can. And an anchor is one per Interval and it maps the whole
// Configuration, so breaking it is a channel-level act, and one taken by the
// declaration rather than by arrival: ReferenceVideo, on every node and across
// restarts. Another leg restarting on its own is refused instead (refuse,
// counted by UnitsUnanchorable), the channel reports DEGRADED, and the
// rendition recovers when its keyframes open their positions again (band) —
// ADR-0012's blast radius rather than a channel-wide boundary. A whole ladder
// restarting holds every other leg's run until the reference leg's re-anchors
// and releases it. While the reference leg is silent nothing hands over: the
// sibling veto that let a leg move the map when no other had placed a unit
// since its run began read arrival order (#1104, #1106).
func (s *stage) canBreakAnchor(track api.TrackID) bool {
	return track == s.reference && s.options.Tracks[track].Video
}

// reanchor snaps a new anchor from a corroborated run and releases every held run
// against it.
//
// Neither the grid nor availabilityStartTime moves: an anchor is the map from the
// encoder's own timeline onto the grid, and re-establishing that map is TIME-1's
// whole point — the grid never bends to the GOP. The boundary is stamped on the
// first unit that actually goes out, which is the run's own anchoring IDR, so the
// truncation lands at the anomaly rather than where the decision fell (ADR-0008).
// Nothing that could be placed is dropped: the held units *are* the tail that
// would otherwise have had to be un-written.
//
// It reports false when the run cannot be acted on yet, which is not a failure:
// the caller keeps holding, bounded by maxSuspect.
func (s *stage) reanchor(ctx context.Context, track api.TrackID, cause ReanchorCause, out chan<- GridUnit) bool {
	return s.breakAnchor(ctx, track, s.grid, s.tracks, reanchorBoundary(cause), out)
}

// runCause is why a held run classify corroborated re-anchors (ReanchorCause):
// a rebind when a session that followed a lost one opened it and its first
// unit continues the timeline the lost one was on, a step from the last unit
// placed inside the drift tolerance (#471's shape); every other run began a
// timeline of its own. Read before breakAnchor drops the run with the anchor.
func (s *stage) runCause(track api.TrackID) ReanchorCause {
	if !s.holdingTorn(track) {
		return CauseTimeline
	}
	head, _ := s.heldHead(track)
	last, placed := s.lastPlaced[track]
	if placed && continues(last, head.DTS, s.stepTolerance()) {
		return CauseRebind
	}
	return CauseTimeline
}

// steppedWithItsVideo reports whether track's held run stepped back as far as
// the reference did inside its GOP (referenceStep), to within the lip-sync
// bound, max(20 ms, half a frame). Such a run is concealed onto the anchor in force
// rather than given a map of its own (#1470): the reference's run is concealed
// there by its own continuation, and its video placed there a step off until
// its next IDR moves the map, so the audio given its own map sat the step off
// its video for a position. Waiting for the break instead, audio arriving
// later than its video was still held when the map moved, below the new
// boundary, and dropped: seconds of it at a lag of a second, where the split
// had placed it (review r1 on #1897).
//
// Only a run that corroborated after the reference's run opened is judged so:
// audio arriving ahead of its video by more than its debounce corroborates
// first, takes its own map as before, and sits the step off its video until
// the map moves (a known limit).
//
// Nor is a run whose video re-anchors: that video is not placed on the anchor
// in force a step off but waits for its IDR to move the map, so the run
// concealed there was refused, whole as implausible past place's plausibility
// clamp (eight AAC frames on a 2^32 step, #1920), and under it, on a clean
// swap's 6 s step, as implausible from its first unit or by the packager at a
// position already settled (#1922). It takes its own map, as before #1470.
// Which of the two the video gets is its own verdict, not referenceStep's
// magnitude against the step tolerance: on a cut clock referenceStep, read off
// three timestamps each up to a quantum off its instant, and the drift the
// video is judged on, read off other units, fall either side of the tolerance
// within two quanta of it, and the audio took a map d/2 away while its video
// was placed a step off (#1926). So a run that asks while its video still
// holds the replay waits for that verdict (awaits, remapAwaiting).
func (s *stage) steppedWithItsVideo(track api.TrackID) bool {
	head, held := s.heldHead(track)
	last, placed := s.lastPlaced[track]
	frame := s.unitStep[track]
	if s.referenceStep == 0 || !held || !placed || frame <= 0 {
		return false
	}
	half, _ := s.grid.halfFrame()
	bound := TicksIn(max(maxTrackAnchorAVSkew, half), s.options.SourceTimescale)
	return magnitude(head.DTS-last-frame-s.referenceStep) <= bound
}

// remapPastDeadline gives a run that waited for its video's restart to open
// (#2711) the map of its own it would have taken, once the clock passes its
// deadline with no arrival to end the wait and no run of its video held
// (releaseLost): the restart's last audio unit, say, which waited for good.
func (s *stage) remapPastDeadline(ctx context.Context, now time.Time, out chan<- GridUnit) bool {
	if _, held := s.heldHead(s.reference); held {
		return true
	}
	for _, id := range s.heldTracks() {
		if run := s.suspect[id]; run.restart && !run.deadline.IsZero() && !now.Before(run.deadline) {
			run.awaits, run.restart = false, false
			if !s.reanchorTrack(ctx, id, out) {
				if ctx.Err() != nil {
					return false
				}
				run.refused = true
			}
		}
	}
	return true
}

// remapAwaiting gives every run that waited for its video's verdict (awaits)
// the map of its own that run would have taken had it not waited, measured on
// the anchor in force before the video breaks it (#1926). Left held through
// the break, the new anchor stranded its units ahead of the video's IDR: a
// fifth of a second of audio per step that the run's own map keeps.
//
// Not a run that waited for its video's restart (restart, #2496): that video's
// run opens on its IDR, so the new anchor places the audio of the same encode
// from there on, and releaseFrom releases it on that map. Unless that run
// opened past the deadline of audio that waited for it to open (#2711): that
// audio led by more than its Interval measured, and takes its own map as before.
func (s *stage) remapAwaiting(ctx context.Context, out chan<- GridUnit) bool {
	for _, id := range s.heldTracks() {
		if run := s.suspect[id]; run.awaits {
			run.awaits = false
			if run.restart {
				run.restart = false
				if run.deadline.IsZero() || s.awaitsItsRestart(id, run) {
					continue
				}
			}
			if !s.reanchorTrack(ctx, id, out) {
				if ctx.Err() != nil {
					return false
				}
				run.refused = true
			}
		}
	}
	return true
}

// reanchorTrack gives one track a map of its own onto the grid, for a
// corroborated run the channel anchor may not be moved for (#233).
//
// **What it is for.** canBreakAnchor answers false for every track without a
// GOP-start IDR, which is every audio track there has ever been. Before this,
// the only other answer was refuse: the run is held to maxSuspect and every
// unit of it dropped and counted. For one leg of a ladder that is right and
// ADR-0012 says why — the leg recovers when its own timestamps come back. For
// audio it is not right and never was, because "when its own timestamps come
// back" describes nothing an audio track can do: nothing will re-anchor for it,
// so the track is destroyed 256 units at a time for as long as it keeps
// sending. Measured on a live CMAF-Ingest channel whose audio feeder skipped
// one fragment on a reconnect: 4352 units, seventeen whole buffers, with the
// video half untouched and the channel LIVE throughout.
//
// **What it moves and what it does not.** One entry in trackAnchors. The
// channel anchor stays, so no rendition that still agrees with the grid is
// disturbed (ADR-0012); the grid stays, so availabilityStartTime cannot move
// (TIME-1); and the run is released with no boundary, so no Interval opens on a
// track that has no random-access point to open one at (ADR-0002). Nothing is
// published about it but a log line: an Interval boundary would be a lie and
// open_origin_reanchors_total counts channel-level acts, which this is not.
//
// **How A/V survives a second anchor.** The override is not derived from this
// track's own arrivals — that would snap it to a grid boundary up to a whole d
// away from where the pictures are — nor from another track's reading, which
// was the first attempt and is the phase mistake settledDrift's comment below
// describes. It is derived from the offset *this Interval established for this
// track*, so the track is put back exactly where it was before its own timeline
// moved. A track that has not moved relative to anything cannot have moved
// relative to the video, and that holds whether or not a video track is
// currently placing.
//
// That last clause is the whole of what #233's second wave changed. The repair
// used to require a fresh video reading to sync to and refused without one, so
// an audio track returning onto a channel whose video had also gone was still
// destroyed maxSuspect units at a time. With the arithmetic phase-consistent
// that condition was conservatism rather than correctness, and it cost more
// than it bought: the node held real audio it would not place, so the channel
// reported FILLER — whole loss — while it had one of its two tracks in hand.
// The track is now placed, the channel reports DEGRADED, and the absolute A/V
// guarantee is given up only for the span where there is no video to be in sync
// with. When video returns it breaks the channel anchor, or is placed on it
// with the map unmoved (#1421) or with no IDR to move it by (#1429), and each
// clears every override, so both tracks are re-established together.
//
// There is deliberately no bound on how far the override may shift the track.
// What licenses a shift is corroboration, exactly as it licenses a video
// re-anchor: classify has already seen Debounce units whose steps agree, which
// is the one thing a corrupt timestamp essentially never reproduces. A
// magnitude bound here would refuse a genuine audio restart for being large
// while admitting a small corruption, which is the wrong way round.
//
// It reports false when the run cannot be acted on, and the caller then holds
// it exactly as it did before.
func (s *stage) reanchorTrack(ctx context.Context, track api.TrackID, out chan<- GridUnit) bool {
	if s.options.Tracks[track].Video {
		// A video track that cannot break the anchor is ADR-0012's leg of a
		// ladder, and its answer is refusal by design: giving it a map of its
		// own would let one rendition number itself against a timeline the
		// others are not on, which is the cross-rendition tear the blast-radius
		// rule exists to prevent.
		return false
	}
	trackGrid, known := s.tracks[track]
	if !known {
		return false
	}
	run := s.suspect[track].held
	if len(run) == 0 {
		return false
	}
	first := run[0]

	drift, judgeable := s.drift(first, trackGrid)
	if !judgeable {
		return false
	}
	settled, from, anchored := s.settledDrift(track, trackGrid, first.ArrivalTS)
	if !anchored {
		return false
	}
	// A track with no offset of its own on this map is put where its video's
	// offset puts it plus the mux's arrival skew of it over that video, as the
	// closed Interval opened with them (abandonedSkew). On the video's offset
	// alone it was lined up with its video in arrival time, and a mux that
	// delivers its audio 300 ms ahead of its video left the audio 0.3 s off it
	// (#1844). A track with no such reading is put on the video's offset, as
	// before (#1843), read on the video's decode time: the video arrives in
	// decode order, so its reading carries its reorder delay, which the skew
	// cancels where there is one, and on the reading alone the audio sat that
	// far behind its video, 0.16 s on four reordered frames at 25 fps (#2095).
	// The reorder is the latest reading's; a carried older reading is paired with
	// it, which holds while both units present as far after they decode (an
	// encoder's IDRs do) and is off by the difference where they do not.
	if from != track {
		skew, kept := s.abandonedSkew[track]
		settled += TicksIn(skew, trackGrid.Timescale)
		if !kept {
			settled -= Rescale(s.intervalReorder[from], s.tracks[from].Timescale, trackGrid.Timescale)
		}
	}
	// The shift is how far this track has moved from *its own* offset under the
	// anchor in force — the same reading, on the same track, at the same phase.
	//
	// **Phase is the whole of why this is not measured against the video's
	// drift, which is what it used to be.** A drift reading is grid time minus
	// arrival, and a receiver that delivers whole fragments stamps every sample
	// of one with the instant that fragment was read (internal/ingest's
	// CMAF-Ingest door does exactly this), so the reading sawtooths across a
	// whole fragment: it is at its peak on a fragment's first sample and a
	// segment lower on its last. The unit opening a run is always a fragment's
	// first sample; the most recently placed *video* unit is at whatever phase
	// the interleaving left it. Subtracting the second from the first mixed two
	// phases of the same sawtooth and put up to a whole fragment of error into
	// the shift — measured on a live CMAF-Ingest channel as 0.6 s of A/V error
	// introduced by the repair itself.
	//
	// Both readings here are this track's own first-of-fragment samples, so the
	// sawtooth cancels exactly, and what is left is the step the track took.
	// A/V is preserved because the offsets the Interval began with were
	// established together, under one anchor, and this puts the track back on
	// the one it started with *as it stands now* — which is also why
	// intervalDrift is cleared whenever that anchor is replaced.
	//
	// On a drifting clock a continuing unit reads that offset plus however far
	// the clock has run against arrival since, and so does the video of the
	// same instant, so the restored track sits that far from its video until
	// the next channel re-anchor (#653): 150 ms fifty minutes into an Interval
	// at +50 ppm. That is drift correction's cost, accepted with it (ADR-0008's
	// 2026-10-12 addendum).
	base := s.anchorFor(track)
	// No shift is a run that already sits where an override would put it: an
	// audio run that led its video by more than DriftTolerance on the closed
	// Interval reads that lead from zero on the new map, so anomalous holds it,
	// and abandonedSkew puts it exactly there. It needs no map of its own and is
	// released on the one in force. Refused as a run this could not act on, it
	// was dropped maxSuspect units at a time (#1959).
	shift := drift - settled
	if shift == 0 {
		s.carryRemapped(track, base, 0, trackGrid.Timescale)
		return s.release(ctx, track, s.take(track), out)
	}
	override := Anchor{
		PTS:       base.PTS + Rescale(shift, trackGrid.Timescale, base.Timescale),
		Timescale: base.Timescale,
		At:        base.At,
	}

	// And the bound is checked against the anchor that was built rather than
	// assumed from the arithmetic that built it: Rescale is integer, the two
	// timescales need not divide, and a residue that survived into the override
	// is exactly the A/V offset this must not introduce.
	if s.trackAnchors == nil {
		s.trackAnchors = map[api.TrackID]Anchor{}
	}
	was, overridden := s.trackAnchors[track]
	s.trackAnchors[track] = override
	if placed, still := s.drift(first, trackGrid); !still ||
		magnitude(placed-settled) > TicksIn(maxTrackAnchorAVSkew, trackGrid.Timescale) {
		if overridden {
			s.trackAnchors[track] = was
		} else {
			delete(s.trackAnchors, track)
		}
		return false
	}

	// The track's memory of the timeline it was on goes with the map that
	// placed it, for breakAnchor's reasons: a step measured against the
	// abandoned numbering can never resolve, and an Interval offset is a
	// reading taken under the anchor it was measured on.
	//
	// Only the reference owes a step (stepOn), and a video track returned
	// above, so the stepped delete is defence for a non-video reference, which
	// config.Load refuses: a standby redeclaring the reference's name with
	// another kind is the one known document that built one (#2736, #2727).
	last, placed := s.lastPlaced[track]
	delete(s.lastPlaced, track)
	delete(s.stepped, track)
	delete(s.intervalDrift, track)
	delete(s.carriedDrift, track)
	s.reanchored = true

	s.noteRemap(track, first.ArrivalTS, ticksDuration(shift, trackGrid.Timescale))
	s.carryRemapped(track, base, shift, trackGrid.Timescale)

	return s.released(track, last, placed, s.release(ctx, track, s.take(track), out))
}

// carryRemapped carries a track in flight on the channel's replaced anchor,
// which reanchorTrack re-maps by shift off base, on its map of its own there:
// the replaced anchor moved by the same shift, since the shift is the track's
// step off its own offset, the same reading under either anchor. Carried on
// the replaced anchor unshifted, its run sat that step off its video (#2106).
//
// Below a stepped IDR's lattice boundary the video is on its continuation, not
// the replaced anchor (#2149), and the continuation is base's map to within
// half a frame (steppedOffLattice), so a re-mapped track is carried on it moved
// by the shift. On the replaced anchor it sat the video's step off its video,
// 3 s on an encoder restart 75 frames into a ladder's 4 s GOP.
func (s *stage) carryRemapped(track api.TrackID, base Anchor, shift, timescale int64) {
	c := s.carrierOf(track)
	if !s.inFlight[track] || base != s.anchor || c.anchor != s.abandonedAnchor && c.anchor != s.continuation {
		return
	}
	if s.continuation != (Anchor{}) {
		c.anchor = s.continuation
	}
	c.anchor.PTS += Rescale(shift, timescale, c.anchor.Timescale)
	s.carriedOn[track] = c
}

// released is ok, the outcome of the release that was to replace track's
// lastPlaced, which its caller deleted. A release a stop cancelled before it
// placed anything puts that placement back: it is still the track's last, and
// with it gone B2 read a track that placed with nothing holding where (#1763).
func (s *stage) released(track api.TrackID, last int64, placed, ok bool) bool {
	if _, again := s.lastPlaced[track]; !ok && placed && !again {
		s.lastPlaced[track] = last
	}
	return ok
}

// remapNoteEvery is how often reanchorTrack says so about one track (#351).
//
// One moved timeline is one line, said at once: a track re-maps once for an
// encoder that restarted, and the next line is at least this far away. A
// timeline that goes on moving is a line per interval, each counting the
// re-maps it stands for, rather than a line per re-map — which was 12,147 lines
// and 6 MB of log in three minutes on the player pass, from an audio-only
// ffmpeg feed running 193 times faster than real time whose track re-mapped
// every eight units. The interval is on the units' own arrival stamps, the
// only clock this stage reads.
const remapNoteEvery = 10 * time.Second

// remapNote is what reanchorTrack last said about one track: the arrival of the
// run the line was about, and the re-maps since then it has not said.
type remapNote struct {
	at     time.Time
	remaps int
	shift  time.Duration
}

// noteRemap says that a track took a map of its own, at most once per
// remapNoteEvery for that track. A re-map inside the interval is counted and
// its shift summed onto the next line, which says how many it stands for — so
// the moves are never lost, only folded, and the last of a run that stopped
// moving is said with the track's next re-map.
func (s *stage) noteRemap(track api.TrackID, at time.Time, shift time.Duration) {
	if s.remapped == nil {
		s.remapped = map[api.TrackID]*remapNote{}
	}
	last, said := s.remapped[track]
	if said && at.Sub(last.at) < remapNoteEvery {
		last.remaps++
		last.shift += shift
		return
	}
	args := []any{"track", track, "shift", shift.String()}
	if said && last.remaps > 0 {
		args = append(args, "remapsSincePrevious", last.remaps, "shiftSincePrevious", last.shift.String())
	}
	s.note("timing: a track's own timeline moved and the channel's did not, so the track takes a "+
		"map of its own onto the grid; the channel anchor, the grid and every other track are "+
		"untouched", args...)
	s.remapped[track] = &remapNote{at: at}
}

// settledDrift is the offset this Interval gives a track: how far behind its own
// arrival the track's units sit under the anchor in force.
//
// The track's own reading where it has one. Where it has not — a track that has
// placed nothing since the anchor was established, which is what breakAnchor
// leaves behind on every track whose held run mapped below the new anchor
// (#176, #184) — the offset the Interval gave the track it was *anchored from*.
// That is the only reading that describes this Interval at all, and it is the
// right one for A/V: it puts the track where the video sits, which is what
// ADR-0002's snap decided for the whole Configuration.
//
// Both are first-unit-under-this-anchor readings, so they share the phase of
// whatever sawtooth the receiver's arrival stamping imposes — see reanchorTrack
// for why that matters more than it looks. A run whose first unit, arrived,
// came before the reading was taken was held across the break, and where that
// break was a realign it is measured against the offset carried over it
// (carriedDrift), read at the run's own phase: the reading on the realigned
// IDR carried the burst's lateness that the run's first unit did not (#2092).
// The carried offset is the replaced anchor's first reading moved by the map,
// so it leaves out the clock drift accumulated since that reading (#653, as
// carryDrift says). A zero arrived asks for the reading in force, carried or
// not: aheadOfItsVideo's, which no test reaches across a realign.
//
// The reference leg first, since it alone holds the map (#1262, decision O1;
// #1455), then the other video tracks in name order, because Go's map iteration
// is not an order and which of two legs' offsets is adopted must not be a coin
// flip. It also names the track whose reading it is.
func (s *stage) settledDrift(track api.TrackID, trackGrid TrackGrid, arrived time.Time) (int64, api.TrackID, bool) {
	from, settled, known := track, int64(0), false
	if settled, known = s.intervalDrift[track]; !known {
		anchors := make([]api.TrackID, 0, len(s.options.Tracks))
		for id, declared := range s.options.Tracks {
			if declared.Video {
				anchors = append(anchors, id)
			}
		}
		slices.Sort(anchors)
		for _, id := range append([]api.TrackID{s.reference}, anchors...) {
			if _, declared := s.tracks[id]; !declared {
				continue
			}
			if settled, known = s.intervalDrift[id]; known {
				from = id
				break
			}
		}
	}
	if !known {
		return 0, from, false
	}
	if carried, kept := s.carriedDrift[from]; kept && !arrived.IsZero() && arrived.Before(s.intervalDriftAt[from]) {
		settled = carried
	}
	return Rescale(settled, s.tracks[from].Timescale, trackGrid.Timescale), from, true
}

// maxTrackAnchorAVSkew is how far a per-track anchor may leave a track from the
// offset reanchorTrack puts it on (its own, or its video's plus the mux's skew
// between them), once it has been applied.
//
// It is a residue bound and not a policy: reanchorTrack computes the override
// so that the track's drift *becomes* that offset again, so the only thing that
// can survive is the rounding of one integer rescale between two timescales. Twenty milliseconds is two orders of magnitude inside what an
// audio track's own frame quantum already costs alignment on this grid (a
// 1024-sample AAC frame at 48 kHz is 21.3 ms, and TIME-4 says a segment
// boundary falls inside one), and it is half the tighter side of EBU R37's
// window (audio 40 ms early, 60 ms late) that decides whether anybody can see
// the difference. A repair that cannot
// hold that has not repaired anything and the track is better refused, which is
// what exceeding this does.
const maxTrackAnchorAVSkew = 20 * time.Millisecond

// rerate opens a Configuration for a run that settled at a new frame rate.
//
// It is reanchor's shape and not a second implementation of it, which is the
// whole reason breakAnchor exists: the two differ in exactly two things — the
// grid the new anchor is snapped against, and what the boundary says it opens —
// and everything else about acting on a corroborated run is identical. Building
// the grid is regrid's, the same builder observeRate locks the first one with.
//
// The rate is refitted here rather than carried out of classify, so that the
// verdict stays a pure function of the run and the decision to act on it stays
// the stage's. Both call settledRate and both get the same answer from it.
//
// It reports false when the run cannot be acted on, for reanchor's reasons plus
// one of its own: a rate the configured timescale cannot express exactly is a
// grid NewGrid refuses to build (TIME-2), and the run keeps being held rather
// than the channel going on air on a rounded rate.
func (s *stage) rerate(ctx context.Context, track api.TrackID, cause ReanchorCause, out chan<- GridUnit) bool {
	rate, settled := settledRate(s.suspect[track].held, s.lockedRate())
	if !settled {
		return false
	}
	grid, tracks, err := s.regrid(rate)
	if err != nil {
		s.refuseGrid(rate, err)
		return false
	}

	was := s.grid.Config().FrameRate
	if !s.breakAnchor(ctx, track, grid, tracks, reconfigureBoundary(cause), out) {
		return false
	}
	// Both rationals, exactly as the grid carries them: an operator reading
	// "29.97 to 30" cannot tell which of the two 30s it was, and a rate is the
	// one number in this system that is never rounded (TIME-3).
	s.log("timing: the source settled at a new frame rate; a Configuration opens",
		"track", track,
		"from", fmt.Sprintf("%d/%d", was.Num, was.Den),
		"to", fmt.Sprintf("%d/%d", rate.Num, rate.Den))
	return true
}

// arrivedLate reports whether a unit arrived more than the drift tolerance
// behind the place the anchor in force maps it to, measured from its track's
// offset under that anchor (intervalDrift), as anomalous's backward half
// measures a late return. A track with no offset yet has nothing to be late
// against.
func (s *stage) arrivedLate(unit api.MediaUnit) bool {
	trackGrid := s.tracks[unit.TrackID]
	drift, judgeable := s.drift(unit, trackGrid)
	settled, known := s.judgedFrom(unit.TrackID)
	return judgeable && known && settled-drift > TicksIn(s.options.driftTolerance(), trackGrid.Timescale)
}

// breakAnchor acts on a corroborated run: it snaps a new anchor against the
// grid it is given, adopts that grid, and releases every held run against it.
//
// grid and tracks are the caller's because that is the one thing the two
// callers disagree about. reanchor hands it the grid already in force — an
// anchor is the map from the encoder's timeline onto the grid, and
// re-establishing that map is TIME-1's whole point, so the grid and
// availabilityStartTime do not move. rerate hands it a grid built at the
// settled rate, which is a Configuration change and the only thing that may
// move a grid at all.
func (s *stage) breakAnchor(
	ctx context.Context, track api.TrackID, grid Grid, tracks map[api.TrackID]TrackGrid,
	opens boundaryKind, out chan<- GridUnit,
) bool {
	run := s.suspect[track].held

	// A segment can only start on a random-access point, so the new Interval can
	// only start on one either. Units of this run ahead of it are dropped for the
	// same reason replay drops a leading partial GOP.
	idr := -1
	for i, unit := range run {
		if unit.RandomAccess {
			idr = i
			break
		}
	}
	if idr < 0 {
		return false
	}

	anchor, err := SnapToGrid(grid, run[idr], s.options.SourceTimescale)
	if err != nil {
		return false
	}
	// A stepped IDR whose snap lands behind media already placed is concealed
	// as its continuation, and the map moves at the next lattice IDR
	// (steppedOffLattice, #2149). Until that position's first unit arrives
	// the run waits; endWait breaks it as before if none comes.
	continued, onLattice := Anchor{}, false
	if suspect := s.suspect[track]; !suspect.judged && !suspect.misplaced && grid == s.grid && s.givenUp != waitStep && track == s.reference {
		var wait bool
		continued, anchor, onLattice, wait = s.steppedOffLattice(track, run, idr, anchor)
		if s.waitFor(waitStep, wait); wait {
			return false
		}
	}
	behind := !s.suspect[track].judged && !s.suspect[track].misplaced && s.behindItsAudio(track, run[idr]) && s.arrivedLate(run[idr])
	if suspect := s.suspect[track]; suspect.judged || suspect.misplaced && s.arrivedLate(run[idr]) || behind {
		// A judged jump moves the lattice by at most a frame and keeps the
		// position the cut rule placed its IDR in (decisions 13 and 16).
		// Snapped from its arrival instead, an IDR that came a millisecond
		// before its boundary took the one before (ADR-0002's straddle, here
		// on every jump rather than once a channel), and the new Interval
		// numbered every position after it a segment early.
		//
		// So does a misplaced IDR that arrived late by more than the
		// tolerance (user 2026-11-16, #2099), strays' included, since realign
		// marks both misplaced: its timeline continues, and
		// snapped from its arrival the map took on the stall that made it
		// late, the video seconds behind its lattice rows and its audio held.
		// Off the lattice, it sits inside the position the frames before it
		// opened on the anchor in force, so it opens the next one, where a
		// return late by less than the tolerance is snapped: put at its own
		// position's start, the map moved back by the IDR's offset in it, up
		// to a segment, and the media sat that much further behind its
		// arrival (-2.60 s against the lattice rows' -0.60 s at d = 2 s).
		// So does a return behind audio that went on on time past it
		// (behindItsAudio): snapped from its arrival, its audio took a map of
		// its own by the lateness and sat that far off its video (#2355).
		trackGrid, anchorInForce := s.tracks[track], s.anchorFor(track)
		position := s.cellOf(run[idr], trackGrid, anchorInForce)
		if t := anchorInForce.GridTime(s.grid, s.placedBy(run[idr]), trackGrid.Timescale); !suspect.judged &&
			!s.grid.WithinHalfFrame(t-trackGrid.PresentationStart(position), trackGrid.Timescale) {
			position++
		}
		anchor.At = grid.InstantOf(grid.PresentationStart(position), grid.cfg.Timescale)
	}
	// An anchor on the map in force, for an IDR past its track's last placed
	// unit, moves nothing, so it opens no Interval and the run is placed on the
	// anchor in force (#1421). A return late by more than the tolerance is held
	// and corroborated as a break (anomalous), and whenever its IDR still arrived
	// inside the position the anchor in force maps it to, the snap lands it there
	// again: an anchor-broken row on a timeline that never moved. The renderers
	// already draw no boundary for it (SameMap). A replay is not this: its IDR is
	// behind media already placed, and only a new Interval places it (#269).
	//
	// What a re-anchor re-measures still goes, since the run moved it: every
	// override (a late audio track's, which kept, sat its own lateness off the
	// video) and every track's offset under the anchor (intervalDrift, which
	// kept, judged the next late return from the old one and put the audio off
	// its video again). The offsets are measured again only from the IDR's PTS
	// on (remeasure), as a re-anchor's are from its boundary: from audio that
	// returned ahead of the IDR, later than the IDR, the audio's sat that much
	// off the video's (review B1 on #1430). A unit on its own override (#233)
	// records at once, as under a re-anchor: it reads the override's offset, and
	// read seconds into the catch-up, the next override stacked on a phase the
	// first was not measured at. And the IDR is judged from its run,
	// not from the unit before the cut: alone in the run, that step read it as a
	// lone outlier and refused it.
	if !s.remapAwaiting(ctx, out) {
		return false
	}
	s.abandonedOverrides = s.trackAnchors
	last, placed := s.lastPlaced[track]
	if grid == s.grid && placed && run[idr].DTS > last && SameMap(api.TimingAnchor{PTS: s.anchor.PTS, At: s.anchor.At},
		api.TimingAnchor{PTS: anchor.PTS, At: anchor.At}, anchor.Timescale) {
		// abandonedSkew stays: the map is the same, so the skew the first
		// break measured still holds on it, until the next break drops it.
		s.carriedDrift = s.carryDrift(track, s.anchor, anchor, grid, s.tracks)
		// Placed on the map in force behind audio that went on on time, a late
		// return opens no Interval, so it is said here instead, once, as the
		// one that re-anchors is below (user 2026-11-25 on #2355).
		if late := s.suspect[track].late; behind && late > 0 {
			s.note("timing: a track returned later than the drift tolerance behind audio that went on "+
				"on time, so it is placed on the anchor in force and no Interval opens",
				"track", track, "late", late.String(), "tolerance", s.options.driftTolerance().String())
		}
		s.followFrom(track, run[0], anchor)
		s.trackAnchors, s.intervalDrift, s.intervalDriftAt = nil, nil, nil
		s.remeasure.anchor, s.remeasure.from = s.anchor, run[idr].PTS
		delete(s.lastPlaced, track)
		return s.released(track, last, placed, s.releaseFrom(ctx, track, idr, out))
	}
	// A return held as late by more than the tolerance moves the map from here
	// on, which opens an Interval by design (#253, ADR-0002). Said once, so a
	// reader of the log can tell it from an Interval nothing explains (#1432).
	if late := s.suspect[track].late; late > 0 {
		s.note("timing: a track returned on its own timeline later than the drift tolerance, so "+
			"the channel re-anchors on its IDR and an Interval opens there",
			"track", track, "late", late.String(), "tolerance", s.options.driftTolerance().String())
	}
	// Which tracks a continuation carries is read on the map in force, before
	// the break replaces it: the run's own, and one whose next unit steps with
	// it to within one of its own units (#2149).
	var stepping map[api.TrackID]bool
	if onLattice {
		stepping = map[api.TrackID]bool{track: true}
		shift := run[idr].DTS - s.lastPlaced[track] - s.unitStep[track]
		for id := range s.tracks {
			next, ok := s.nextOf(id)
			last, placed := s.lastPlaced[id]
			stepping[id] = stepping[id] || ok && placed && magnitude(next.DTS-last-shift) <= s.unitStep[id]
		}
	}
	carried := s.stillCarried()
	replaced := s.anchor
	s.followFrom(track, run[0], anchor)
	s.grid, s.tracks, s.anchor = grid, tracks, anchor
	s.recordDrift(grid, anchor, run[idr])
	s.continuation = continued
	s.breaks++
	s.referenceStep = 0
	// The anchor moved, so every track owes a Boundary on its first unit on it
	// (TIME-8), not only this run's first unit: that one may never go out
	// (stranded, refused, dropped below the boundary, #1121), and a track the
	// new anchor places without one reaches the packager on a map it was never
	// told opened.
	s.boundaryOwed = make(map[api.TrackID]boundaryKind, len(tracks))
	for id := range tracks {
		s.boundaryOwed[id] = opens
	}

	// The old timeline is gone, so every track's memory of it goes with it.
	// lastPlaced names a timeline this channel has abandoned — kept, it makes a
	// track whose run had not opened at the verdict read every later unit as a
	// step break it can never resolve (audio cannot break the anchor, ADR-0002),
	// which stranded a live audio track for 512 placeable units.
	//
	// It is set aside rather than forgotten, because "which timeline was this
	// unit numbered on" is a different question from "what is this track's step",
	// and the tail of the closed Interval is still on the wire when the new
	// anchor is established — see stranded.
	//
	// Not after a splice the encoder signalled inside the step tolerance
	// (signalled, #1062), nor a misplaced IDR's re-anchor (realign, #1073,
	// #1077): the timeline continues, a step on, so nothing after the break
	// is media of another encode. stranded cannot tell that from the unit:
	// audio arriving ahead of its video is placed ahead of its arrival by its
	// lead, and the abandoned anchor, only the step off, can explain it
	// better, which dropped a segment of the splice's own audio.
	s.abandoned, s.abandonedAnchor = s.lastPlaced, replaced
	if s.holdingSplice(track) || s.suspect[track].misplaced {
		s.abandoned = nil
	}
	// The anchor a judged jump replaced still places what the closed Interval
	// has in flight on the other tracks, below the new boundary (carriedBy), and
	// the pacer's queue for it stays (decision 26): a transport stream muxes its
	// audio behind its video, and discarded, that audio cost the position before
	// every jump 200 to 700 ms of it on the live jitter lane. A jump within half
	// a frame moves the lattice by at most that; a late step past it moves it by
	// more, which is why the carry stops at the new boundary (decision 33).
	// A track still in flight stays on the anchor carrying it (#2048), and one
	// on a map of its own on that map: carried on the channel's, its tail moved
	// by its override's offset onto a map it was never on, about one step back
	// (#2125). A re-map opens no Interval, so neither does its carry.
	//
	// A misplaced IDR's re-anchor carries only a track still holding a run: the
	// run's media is the closed Interval's, and the replaced anchor placed that
	// Interval's video, but nothing placed the run. Released on a map of its own
	// on the new anchor, all of it fell below the new boundary and was
	// discarded, three seconds of audio across a stall (#2106); its map is
	// carried on the replaced anchor too (reanchorTrack).
	judged := s.suspect[track].judged
	s.inFlight, s.carriedOn = nil, nil
	if judged {
		for id, own := range s.trackAnchors {
			if _, kept := carried[id]; !kept {
				carried[id] = carrier{anchor: own}
			}
		}
		s.inFlight, s.carriedOn = map[api.TrackID]bool{}, carried
		for id := range tracks {
			s.inFlight[id] = id != track
		}
	} else if s.suspect[track].misplaced {
		s.inFlight, s.carriedOn = map[api.TrackID]bool{}, map[api.TrackID]carrier{}
		for id := range tracks {
			if run := s.suspect[id]; id != track && run != nil && len(run.held) > 0 {
				s.inFlight[id] = true
				if c, kept := carried[id]; kept {
					s.carriedOn[id] = c
				}
			}
		}
	}
	if onLattice {
		// The run is carried on its continuation up to the lattice IDR, and
		// so is every track stepping with it; the rest keep their own map
		// (carriedBy). One that stepped by another amount than the video is
		// re-mapped on its continuation, as on the replaced anchor (#2106).
		s.inFlight, s.carriedOn = map[api.TrackID]bool{}, map[api.TrackID]carrier{}
		for id := range tracks {
			s.inFlight[id] = true
			if stepping[id] {
				s.carriedOn[id] = carrier{anchor: continued}
			} else if own, mapped := s.trackAnchors[id]; mapped {
				s.carriedOn[id] = carrier{anchor: own}
			}
		}
	}
	s.lastPlaced, s.openings = nil, nil

	// Every per-track override goes too, and the Interval offsets with them.
	// An override is an offset *from* the channel anchor and an Interval offset
	// is the residue the snap left on one track; both are measured against the
	// anchor being replaced here, and kept, they would describe a map that no
	// longer exists (trackAnchors, intervalDrift). What the closed Interval
	// measured of each track's lead over the anchoring one is set aside first,
	// as lastPlaced is: see stranded.
	//
	// A lead is the mux's arrival skew between the two tracks only when it was
	// read on the channel's first map, a segment or more before the break: a
	// reading taken nearer the break, as audio that starts with a new encode a
	// moment before its video does, read the new encode's media on the old map
	// (#1843), and every later map was snapped from a restart, whose leads are
	// such readings. So the skew is measured once, at the first break, and
	// dropped at the next (abandonedSkew, #1844).
	s.abandonedLead = nil
	first := s.abandonedSkew == nil
	s.abandonedSkew = map[api.TrackID]time.Duration{}
	if video, known := s.intervalDrift[track]; known {
		s.abandonedLead = map[api.TrackID]time.Duration{}
		segment := ticksDuration(grid.cfg.SegmentDuration, grid.cfg.Timescale)
		for id, drift := range s.intervalDrift {
			s.abandonedLead[id] = ticksDuration(drift, tracks[id].Timescale) - ticksDuration(video, tracks[track].Timescale)
			if first && !s.intervalDriftAt[id].After(run[0].ArrivalTS.Add(-segment)) {
				s.abandonedSkew[id] = s.abandonedLead[id]
			}
		}
	}
	s.carriedDrift = s.carryDrift(track, replaced, anchor, grid, tracks)
	s.trackAnchors, s.intervalDrift, s.intervalDriftAt = nil, nil, nil
	s.haveReferenceVideo, s.haveReferenceAudio = false, false

	// And the media the pacer was still holding for the old anchor goes with it.
	// It maps at or above the boundary the closed Interval ends at, and the clock
	// never reached it, so it was never published and nothing can place it now —
	// see discardPaced. Counted, because it is content (#645). Not at a judged
	// jump, whose queue the replaced anchor placed where it still belongs, up to
	// the new boundary: from there it is the new anchor's (replaceCarried).
	if !judged {
		s.discard(s.discardPaced()...)
	} else {
		s.replaceCarried()
	}
	s.reanchored = true
	return s.releaseFrom(ctx, track, idr, out)
}

// carryDrift is what breakAnchor keeps as carriedDrift: every track's
// intervalDrift moved from the anchor replaced onto anchor (#2092).
// Only a realign's break keeps any: its timeline continues (realign), so the
// offset each track sat at behind its arrival holds on the new map but for how
// far that map moved, and for the drift the receiver's clock accumulated over
// the replaced anchor's life, which a first-unit reading never sees (the cost
// #653 accepts for a track's own offset). Its intervalDrift is read again on the realigned IDR, which
// a feed that stalled and caught up delivers in its burst, late, and a run held
// across the realign, whose first unit arrived on time, measured against that
// reading mixed two arrival phases in one subtraction: an audio track with no
// offset of its own took a map that late reading's lateness off its video. A
// track on a map of its own keeps nothing, since its override goes with the
// anchor. Any other break keeps nothing: its timeline is new.
func (s *stage) carryDrift(
	track api.TrackID, replaced, anchor Anchor, grid Grid, tracks map[api.TrackID]TrackGrid,
) map[api.TrackID]int64 {
	if !s.suspect[track].misplaced || len(s.intervalDrift) == 0 {
		return nil
	}
	carried := map[api.TrackID]int64{}
	for id, drift := range s.intervalDrift {
		trackGrid, known := tracks[id]
		if _, own := s.trackAnchors[id]; own || !known {
			continue
		}
		carried[id] = drift + anchor.GridTime(grid, anchor.PTS, trackGrid.Timescale) -
			replaced.GridTime(grid, anchor.PTS, trackGrid.Timescale)
	}
	return carried
}

// following is how a track that is not the anchoring one follows its video's
// timestamp steps: lag is how far its own timestamps run behind its video's,
// carry the part of it the next break keeps (an owed step's kept), anchor the
// map that puts it there, and last the newest unit of its own timeline, which
// its next unit has to continue for it to stay on that map. by is the step a
// skip in its timeline is told from a lost stretch by (pausedFor): the break's
// own step as its video's arrival shows it, or lag for a sure follow.
type following struct {
	from, last, lag, carry, by int64
	at                         time.Time
	anchor                     Anchor
	seen                       int
	decided                    bool
	sure                       bool
}

// followFrom sets aside, at every break, the map each other track takes if
// its timeline continued across the video's: the new anchor, its timestamps
// behind the video's by the step the video's timeline took here, plus any it
// was already following (PKG-6, #2103). Its own arrival does not say where it
// goes: a feed that stalled and caught up delivers the audio from before the
// step in the burst with the video's IDR after it, so the drift a re-map
// reads off that audio is late by the span between, and at a same-map release
// (#1421) the audio is never re-mapped at all, the step off its video (user
// 2026-11-16). Only a timeline break steps: a judged jump, a realign and a
// splice place the video on its own timeline, and carry a lag already held.
// An encoder restart, whose audio steps too, does not continue, and follows
// nothing. The step a skip in the track's timeline is told from a lost stretch
// by is the video's own skip less its arrival's pause across the break, as
// stepOn reads a step: a break across a cut the feed returned late from has a
// step of the media lost and the lateness for this, and audio that returned as
// late stepped with it, not paused (#2152; user 2026-11-18).
func (s *stage) followFrom(track api.TrackID, first api.MediaUnit, anchor Anchor) {
	var step int64
	prev, placed := s.lastPlaced[track]
	if suspect := s.suspect[track]; placed && s.unitStep[track] > 0 && !suspect.judged && !suspect.misplaced && !s.holdingSplice(track) {
		step = first.DTS - prev - s.unitStep[track]
	}
	by := step
	if recent := s.placed[track]; step != 0 && len(recent) > 0 && !recent[len(recent)-1].at.IsZero() && !first.ArrivalTS.IsZero() {
		by = first.DTS - prev - TicksIn(first.ArrivalTS.Sub(recent[len(recent)-1].at), s.options.SourceTimescale)
	}
	s.followBy(track, step, by, first.ArrivalTS, anchor)
}

// followBy is followFrom with the step track's timeline took at the break,
// plus the one it took on the map in force before it (stepOn), which a track
// follows if its own timeline continued across it. A follow with no step of
// this break's in its lag, one carried or owed, is sure: its lag was known
// before the break, so the first unit that continues its track's timeline
// decides it, and its track is not placed on the new map unfollowed for a
// Debounce first, which stepped it back by the lag a second time (#2141).
// stepped is when the unit that took this break's step arrived, and by the
// step a follow tells a lost stretch from (following).
func (s *stage) followBy(track api.TrackID, step, by int64, stepped time.Time, anchor Anchor) {
	held := s.follow
	s.follow = nil
	owed := s.stepped[track]
	delete(s.stepped, track)
	prev, placed := s.lastPlaced[track]
	if !placed {
		return
	}
	lost := step > 0 && s.keptPace(track, prev+step+s.unitStep[track], stepped)
	lasts, ats := maps.Clone(s.lastPlaced), map[api.TrackID]time.Time{}
	for id, recent := range s.placed {
		if len(recent) > 0 {
			ats[id] = recent[len(recent)-1].at
		}
	}
	for id, f := range held {
		if f.decided && s.trackAnchors[id] == f.anchor {
			lasts[id], ats[id] = f.last, f.at
		}
	}
	for id, last := range lasts {
		f := held[id]
		// A follow its debounce has not decided yet is carried too: dropped at a
		// break that came inside the debounce, its track sat the step off its
		// video for as long as the feed ran (#2150).
		kept := f.decided && s.trackAnchors[id] == f.anchor
		var was int64
		if kept || !f.decided {
			was = f.carry
		}
		// A track that already placed past the end of the video's skip did not
		// step with it: the skip is media the video lost while its timeline went
		// on, as a segment given up at its deadline is, and followed as a step
		// it put the track the lost stretch off its video (#2355). A track
		// fetched a segment at a time is placed that far past a genuine forward
		// step shorter than a segment too: the video's return tells them apart,
		// kept pace after a lost stretch, early by the step after a step
		// (keptPace; review of #2407). A genuine step of X whose return arrives
		// more than X − DriftTolerance (d/2) late is read as loss, as base reads
		// it too. Below that limit keptPace alone holds the step; above it the
		// misplaced read in anomalous (evidence.go) decides, keptPace a second guard.
		skip := step
		if step > 0 && last >= prev+step && lost {
			skip = 0
		}
		lag, from := was+skip, prev
		carry := lag
		if owed.lag != 0 && (owed.continued[id] || s.continuedSince(id, owed.from, owed.lag, time.Time{})) {
			lag, from = lag+owed.lag, prev-owed.lag // its timeline is the step behind
			carry += owed.kept
		}
		// A break with no step of its own asks only whether the track continued
		// across the owed step, which it did: in a stall's burst its video comes
		// first, and a track that has not placed up to its video yet is still
		// before from, not stepped (#2142). The follow ends on its first unit that
		// does not continue (followItsVideo).
		_, mapped := s.trackAnchors[id]
		if id == track || s.options.Tracks[id].Video || lag == 0 ||
			!kept && (mapped || skip != 0 && !s.continuedSince(id, from, step, stepped)) {
			continue
		}
		if s.follow == nil {
			s.follow = map[api.TrackID]following{}
		}
		on := anchor
		on.PTS -= lag
		tell := by
		if step == 0 {
			tell = lag
		}
		s.follow[id] = following{last: last, at: ats[id], lag: lag, carry: carry, by: tell, anchor: on, sure: step == 0}
	}
}

// keptPace reports whether a track's unit at decode time dts, which arrived at
// at, came no earlier against its decode time than the track's units placed
// before it, within the drift tolerance: the timeline went on while the feed
// lost what lies between. A unit after a forward step arrives early against
// the units before it by the step. The pace is the earliest one in the window:
// units caught up after an earlier late return arrived late against their
// decode time, and against them a later loss's return reads early, as a step
// (review of #2407). It is read off the first unit of each arrival, not every
// unit: a pulled segment stamps one arrival on all its units, so its first one
// arrives a segment late against its last, as the return's own first unit
// does. The window's oldest unit may be part of an arrival and is not read.
func (s *stage) keptPace(track api.TrackID, dts int64, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	placed := s.placed[track]
	var pace int64
	paced := false
	for i := 1; i < len(placed); i++ {
		if p := placed[i]; !p.at.IsZero() && !p.at.Equal(placed[i-1].at) {
			if late := TicksIn(p.at.Sub(at), s.options.SourceTimescale) - p.dts; !paced || late < pace {
				pace, paced = late, true
			}
		}
	}
	return !paced || -dts-pace >= -TicksIn(s.options.driftTolerance(), s.options.SourceTimescale)
}

// owedStep is a step a reference video's timeline took on the map in force
// (stepOn): lag its size at the newest unit, kept its size carried past the
// break that follows it, from the decode time its first unit had without it
// (one frame after the last before it, where a track stepping with it steps
// too), at the decode time of the unit that took it, and continued each track
// seen to continue across from while it was owed (continuedAcross). scaled is
// the newest unit's offset counted exactly, on the source clock times the
// grid's timescale, and near the two offsets before it, 0 before the step.
type owedStep struct {
	lag, kept, from, at, scaled int64
	near                        [2]int64
	continued                   map[api.TrackID]bool
}

// stepOn notes a step the reference video's timeline takes on the map in force
// (#2138): a unit more than a frame off one frame after the last one measured
// or placed (stepBase), which no anomaly held. Forward within the drift tolerance it makes no break,
// and the other tracks, whose timelines did not step, are left the step off it
// until a break or the fallback follows it (followBy, followStep). The bound is
// the cut rule's: a frame within half a frame of its slot is on it, so two on
// their slots are within a frame of one frame apart, and a frame's own wobble is
// no step. A frame lost shows the same decode times; the arrival tells them
// apart. A step arrives one frame after the last unit, a lost stretch the step
// plus one frame after, and the step is counted when the arrival is nearer the
// first. The frame is the grid's, which is the reference's own rate
// (observeRate): the track's unitStep is the step itself once a step is placed.
// Once one is noted every unit after it adds its own offset, so a wobble on the
// step's frame is taken back by the next, and a sum within half a frame of none
// is none. A break at a jittered IDR re-anchors on the IDR, its jitter with it,
// so the track follows the newest offset there (lag). That jitter is no step of
// the timeline, and carried to the next break it left the audio half a frame
// off its video (review r1 on #2145): what is carried (kept) is, while a unit
// is within a frame of the one before, the middle of the newest three units'
// offsets, so one frame's wobble, the newest's or one the newest takes back, is
// none. So a real step of a frame or less that lands on the break's own IDR is
// read as that jitter: the follow takes it (lag), the carry does not (kept),
// and the next break leaves the audio up to a frame off its video (review r2
// on #2145). The sum is kept on the source clock times the grid's timescale,
// where the grid's frame is whole: a frame rounded to the source clock (3753
// ticks for 3753.75 at 23.976 fps on 90 kHz) would add its rounding as step on
// every unit.
func (s *stage) stepOn(unit api.MediaUnit) {
	last, placed := s.stepBase[unit.TrackID]
	s.baseSteps(unit)
	frame, err := s.grid.frameDuration()
	if unit.TrackID != s.reference || !placed || err != nil || frame <= 0 ||
		unit.ArrivalTS.IsZero() || last.ArrivalTS.IsZero() || s.options.InheritedTimeline {
		return
	}
	scale := s.grid.cfg.Timescale
	frame *= s.options.SourceTimescale
	dev := (unit.DTS-last.DTS)*scale - frame
	owed, open := s.stepped[unit.TrackID]
	if !open && magnitude(dev) <= frame {
		return
	}
	if magnitude(dev) > frame {
		advance := TicksIn(unit.ArrivalTS.Sub(last.ArrivalTS), s.options.SourceTimescale) * scale
		if magnitude(advance-frame) >= magnitude(advance-frame-dev) {
			return
		}
		if !open {
			owed.from = last.DTS + frame/scale
		}
		owed.at = unit.DTS
	}
	owed.scaled += dev
	kept := owed.scaled
	if magnitude(dev) <= frame {
		kept = max(min(owed.near[0], owed.near[1]), min(max(owed.near[0], owed.near[1]), kept))
	}
	owed.near = [2]int64{owed.near[1], owed.scaled}
	owed.lag, owed.kept = floorDiv(owed.scaled+scale/2, scale), floorDiv(kept+scale/2, scale)
	if 2*magnitude(owed.scaled) <= frame {
		delete(s.stepped, unit.TrackID)
		return
	}
	if s.stepped == nil {
		s.stepped = map[api.TrackID]owedStep{}
	}
	s.stepped[unit.TrackID] = owed
}

// baseSteps makes unit the one stepOn measures track's next unit against.
func (s *stage) baseSteps(unit api.MediaUnit) {
	if s.stepBase == nil {
		s.stepBase = map[api.TrackID]api.MediaUnit{}
	}
	s.stepBase[unit.TrackID] = unit
}

// followStep is the fallback when a step stepOn noted makes no break: the
// first IDR after it that opens its position on the map in force has the other
// tracks follow it there. A step's break is the IDR of the first position
// opened off a sync unit after it (misplaced), or one opening its position late
// (lateAgain) or off the lattice by part of a frame (judgeable). An IDR past
// all three that opens its own position says the step kept the cadence's IDRs
// on the boundaries, and no break comes for it: the bound is the feed's own
// IDR cadence. Not the step's own IDR, nor one inside a position: an encoder
// that put an IDR at the step and kept its cadence (stepidr) opens the next
// position off a sync unit and breaks at that position's IDR, which would
// take a track that followed earlier back by the step.
func (s *stage) followStep(unit api.MediaUnit, trackGrid TrackGrid) {
	owed, stepped := s.stepped[unit.TrackID]
	opened := s.openings[unit.TrackID]
	if !stepped || !unit.RandomAccess || unit.DTS <= owed.at ||
		opened != nil && s.cellOf(unit, trackGrid, s.anchor) <= opened.current.segment {
		return
	}
	s.followBy(unit.TrackID, 0, 0, time.Time{}, s.anchor)
	for id := range s.follow {
		delete(s.trackAnchors, id) // the follow it carried, which the next unit replaces
	}
}

// continuedAcross notes, for each step owed, whether track continued across
// it, read when its placed decode times are about to drop the first unit that
// reaches back past the step: they hold a few seconds only, and a break can come
// later (followBy). Read any earlier, a track that steps with its video a
// moment after it has not stepped yet.
func (s *stage) continuedAcross(track api.TrackID, first int64) {
	step := s.unitStep[track]
	for video, owed := range s.stepped {
		if owed.continued[track] || s.options.Tracks[track].Video || first <= owed.from-step ||
			!s.continuedSince(track, owed.from, owed.lag, time.Time{}) {
			continue
		}
		if owed.continued == nil {
			owed.continued = map[api.TrackID]bool{}
		}
		owed.continued[track] = true
		s.stepped[video] = owed
	}
}

// continuedSince reports whether track placed units across decode time from,
// each from a step before it on one unit step after the one before within half
// of one: the step its own feed shows, so a track that lost media there, or
// stepped, or never reached from on the timeline it numbers, has not. The
// check opens a step early and bounds the step on both sides, because a track
// that stepped back at the video's instant lands its first unit behind from
// (by more than its step) or less than a step after its last (#2103), and left
// on the anchor in force it sits that step off its video's lip sync.
// Stepped back by one, its first unit repeats the last and is refused (place),
// so the units placed read as continued and the repeat is what says it stepped.
// A run it holds says so too when its head is not one step after its last: it
// stepped with the video, and a concealed video run is released before the
// track's own (#2134). So does a stretch of its own timeline delivered again
// (a relay's resend) and held as suspect, though it did not step: that track
// does not follow, and stays on the anchor in force. No test draws that case.
// The step is the shortest its placed units show, when shorter than its unit
// step: a step within the drift tolerance is its unit step until the next, and
// read as one step it hides itself (#2138).
//
// A skip the track's arrival paused for (pausedFor, against by, the video's
// step being tested) is a stretch the feed lost while the timeline went on,
// and continues it (#2142, #2152). Not one that opened
// before the unit that took the break's step arrived (stepped): that step was
// measured across the same lost stretch and counts it as step, so following it
// put the track the stretch off. A zero stepped (the owed step's checks, which
// stepOn's arrival test already told from a lost stretch) admits every one.
// Nor one within one and a half of its own unit step, as followItsVideo bounds
// it: that is a frame, not a stretch lost, and fails only against a step the
// shortest gap shrank. An audio that stepped back with its video by less than
// one of its frames shows that gap, and read as paused, every frame after it
// had it continue and follow the step a second time, past lip sync (#2168).
func (s *stage) continuedSince(track api.TrackID, from, by int64, stepped time.Time) bool {
	placed, step := s.placed[track], s.unitStep[track]
	frame := step
	// The guard's edge: where the units' durations vary (Opus mixing 10 and 20
	// ms frames) or a splice leaves a short or half frame in the window, every
	// whole gap is past one and a half of the shortest, and a track that
	// continued reads as stepped and does not follow. AAC's frames, 1890 or 1980
	// ticks at 48 kHz (2070 or 2160 at 44.1 kHz) when stamped in whole
	// milliseconds on a 90 kHz clock, stay within half of the shortest.
	for i := 1; i < len(placed); i++ {
		if gap := placed[i].dts - placed[i-1].dts; gap > 0 && gap < step {
			step = gap
		}
	}
	if len(placed) == 0 || step <= 0 || placed[0].dts > from-step {
		return false
	}
	if head, held := s.heldHead(track); held && !oneStep(placed[len(placed)-1].dts, head.DTS, step) {
		return false
	}
	if repeat, refused := s.repeated[track]; refused && repeat > from-step {
		return false
	}
	for i := 1; i < len(placed); i++ {
		last, next := placed[i-1], placed[i]
		if max(last.dts, next.dts) > from-step && !oneStep(last.dts, next.dts, step) &&
			(last.at.Before(stepped) || continues(last.dts, next.dts, frame+frame/2) ||
				!s.pausedFor(last.dts, last.at, next.dts, next.at, by)) {
			return false
		}
	}
	return placed[len(placed)-1].dts > from
}

// pausedFor reports whether a skip in a track's timeline, from decode time
// from, which arrived at at, to to, which arrived at arrived, is a stretch the
// feed lost while the timeline went on: the skip less its arrival's pause is
// within half of by, the video's step the caller tests against, of none (user
// 2026-11-18 on #2152). Audio that lost the same second as its video continued
// across it; one that stepped with its video shows a skip longer than its
// pause by the step, and one off both by more is neither. Half the video's
// step, not the track's own frame: a demux stamps one arrival on every frame
// of a PES (demux.Session's emit), so with n AAC frames to a PES
// the pause is up to n-1 frames off the skip, and arrival jitters; half a frame
// missed both (#2152), while an audio co-step of less than a frame read as a
// frame's wobble to a bound of a whole frame, past lip sync's max(20 ms, half a
// frame).
func (s *stage) pausedFor(from int64, at time.Time, to int64, arrived time.Time, by int64) bool {
	return to > from && !at.IsZero() && !arrived.IsZero() &&
		2*magnitude(to-from-TicksIn(arrived.Sub(at), s.options.SourceTimescale)) <= magnitude(by)
}

// oneStep reports whether to is one step after from, within half of one.
func oneStep(from, to, step int64) bool {
	return to-from >= step-step/2 && to-from <= step+step/2
}

// followItsVideo puts a track on the map followFrom set aside for it when its
// first unit after the break continues the newest before it, and keeps it
// there while each next one does: the first that does not ends the follow,
// and the track is judged on its own from there. One after a skip its arrival
// paused for (pausedFor, against the follow's by) continues: the feed lost that
// stretch of every track (#2142, #2152).
func (s *stage) followItsVideo(unit api.MediaUnit) {
	f, pending := s.follow[unit.TrackID]
	if !pending || f.seen > 0 && unit.DTS >= f.from && unit.DTS <= f.last && !unit.ArrivalTS.After(f.at) {
		return // already followed: a held unit, released after it was sent
	}
	if step := s.unitStep[unit.TrackID]; !continues(f.last, unit.DTS, step+step/2) &&
		!s.pausedFor(f.last, f.at, unit.DTS, unit.ArrivalTS, f.by) {
		delete(s.follow, unit.TrackID)
		if f.decided && s.trackAnchors[unit.TrackID] == f.anchor {
			delete(s.trackAnchors, unit.TrackID)
		}
		return
	}
	if f.seen == 0 {
		f.from = unit.DTS
	}
	f.last, f.at, f.seen = unit.DTS, unit.ArrivalTS, f.seen+1
	if !f.decided && (f.sure || f.seen >= max(s.options.Classification.Debounce, 1)) {
		f.decided = true
		if s.trackAnchors == nil {
			s.trackAnchors = map[api.TrackID]Anchor{}
		}
		s.trackAnchors[unit.TrackID] = f.anchor
	}
	s.follow[unit.TrackID] = f
}

// onItsVideosMap reports whether unit's track follows its video's map and
// unit is on its timeline there: late, and not stepped, so no drift read off
// its arrival moves it off its video (#2103).
func (s *stage) onItsVideosMap(unit api.MediaUnit) bool {
	f := s.follow[unit.TrackID]
	return f.decided && s.trackAnchors[unit.TrackID] == f.anchor && unit.DTS <= f.last
}

// releaseFrom releases track's held run from its IDR at idr, and then every
// other track's held run.
func (s *stage) releaseFrom(ctx context.Context, track api.TrackID, idr int, out chan<- GridUnit) bool {
	// This run first, so the boundary lands on the unit that carries the anomaly.
	// The units ahead of the IDR go through drop rather than simply off the end of
	// a slice: a restart routinely restates its parameter sets, and on a mux that
	// leads with audio the frame carrying them is one of these.
	held := s.take(track)
	s.discard(held[:idr]...)
	if !s.release(ctx, track, held[idr:], out) {
		return false
	}
	// Every other track's held run is evidence of the same break and the new
	// anchor is what places it. In a stable order, because a map's is not one.
	// One the new anchor cannot place either (anomalous) is judged as hold
	// judges it: a ladder leg's refused, an audio track's re-mapped (#233),
	// and still held while its verdict is open. Placed unjudged, it ran on
	// off its map (#1809; user, 2026-11-10).
	for _, id := range s.heldTracks() {
		for _, unit := range s.suspect[id].held {
			s.followItsVideo(unit)
		}
		if head, held := s.heldHead(id); held && id != s.reference && s.anomalous(head, s.tracks[id]) {
			if !s.judgeHeld(ctx, id, out) {
				return false
			}
			continue
		}
		if !s.release(ctx, id, s.take(id), out) {
			return false
		}
	}
	return true
}

// aheadOfItsVideo reports whether an audio unit with no offset of its own on
// the new map sits more than DriftTolerance ahead of where its video puts it
// there: the reference's offset under the new anchor (settledDrift) plus the
// lead the closed Interval measured of the track over it (abandonedLead), as
// stranded reads that lead (#1099). anomalous's forward half measures from the
// track's own offset, which breakAnchor cleared, and so from zero, where the
// snap's residue on the new map is headroom again (#233): a run releaseFrom
// held 1.5 s ahead of its video drifted 0.9 s from its own arrival and was
// placed there (#1840). Asked only of a held run: asked of every unit, it also
// held the retired encode's tail on #186's restart shapes, and their positions
// went backward. A track the closed Interval placed none of has no lead, so
// its arrival skew against its video is unknown and an in-band PTS offset
// arriving early reads as a step: it is left as before (#1843). The same-map
// release (#1421) clears no lead, so there the arm reads the last break's; it
// enters as max(lead, 0), so a stale lead can only raise the bar over a fresh
// break's zero, toward the behaviour without this arm.
func (s *stage) aheadOfItsVideo(unit api.MediaUnit, trackGrid TrackGrid) bool {
	lead, kept := s.abandonedLead[unit.TrackID]
	if _, own := s.intervalDrift[unit.TrackID]; own || !kept || s.options.Tracks[unit.TrackID].Video {
		return false
	}
	drift, judgeable := s.drift(unit, trackGrid)
	video, _, anchored := s.settledDrift(unit.TrackID, trackGrid, time.Time{})
	return judgeable && anchored &&
		drift-video-TicksIn(max(lead, 0), trackGrid.Timescale) > TicksIn(s.options.driftTolerance(), trackGrid.Timescale)
}

// steppedOffLattice decides a reference video run whose stepped IDR would
// snap behind media already placed (#2149, user 2026-11-17, V1). Breaking
// there truncates every frame until the next fragment, so the IDR is instead
// concealed on the anchor in force as its continuation (continued maps the
// stepped stream the way the anchor in force mapped the old one), and the map
// moves at the first unit of the next position, provided that unit is an IDR
// on that position's lattice, as the lattice variant does (#1470). The anchor
// returned then is that IDR's snap, timed from its position's start.
//
// It does not decide, and the break stays as it was, when the snap is not
// behind placed media, when the continuation lands within half a frame of a
// position edge (the lattice variant's own case), or when the next position
// opens on a unit off its lattice: a restart keeps its cost (V2, #271). wait
// is true while no unit of the next position has arrived yet.
func (s *stage) steppedOffLattice(track api.TrackID, run []api.MediaUnit, idr int, snapped Anchor) (continued, anchor Anchor, onLattice, wait bool) {
	anchor = snapped
	trackGrid, inForce := s.tracks[track], s.anchorFor(track)
	last, placed := s.lastPlaced[track]
	step := s.unitStep[track]
	if !placed || step <= 0 || !s.options.Tracks[track].Video || s.options.InheritedTimeline ||
		snapped.GridTime(s.grid, run[idr].DTS, trackGrid.Timescale) > inForce.GridTime(s.grid, last, trackGrid.Timescale) {
		return continued, anchor, false, false
	}
	shift := run[idr].DTS - last - step
	gop := Rescale(s.gopOf(track), s.options.Timescale, s.options.SourceTimescale)
	if gop <= 0 {
		gop, _ = s.segmentTicks()
	}
	if gop <= 0 {
		return continued, anchor, false, false
	}
	if off := (run[idr].PTS - shift - Rescale(inForce.PTS, inForce.Timescale, s.options.SourceTimescale)) % gop; s.grid.WithinHalfFrame(
		Rescale(min(magnitude(off), gop-magnitude(off)), s.options.SourceTimescale, s.options.Timescale), s.options.Timescale) {
		return continued, anchor, false, false
	}
	continued = inForce
	continued.PTS += Rescale(shift, s.options.SourceTimescale, continued.Timescale)
	t := continued.GridTime(s.grid, s.placedBy(run[idr]), trackGrid.Timescale)
	position := trackGrid.Segment(t)
	if magnitude(t-s.grid.TicksSince(run[idr].ArrivalTS, trackGrid.Timescale)) > TicksIn(s.options.driftTolerance(), trackGrid.Timescale) ||
		s.grid.WithinHalfFrame(t-trackGrid.PresentationStart(position), trackGrid.Timescale) ||
		s.grid.WithinHalfFrame(trackGrid.PresentationStart(position+1)-t, trackGrid.Timescale) {
		return continued, anchor, false, false
	}
	for _, unit := range run[idr+1:] {
		next := s.cellOf(unit, trackGrid, continued)
		if next <= position {
			continue
		}
		u := continued.GridTime(s.grid, s.placedBy(unit), trackGrid.Timescale)
		if !unit.RandomAccess || !s.grid.WithinHalfFrame(u-trackGrid.PresentationStart(next), trackGrid.Timescale) {
			return continued, anchor, false, false
		}
		lattice, err := SnapToGrid(s.grid, unit, s.options.SourceTimescale)
		if err != nil {
			return continued, anchor, false, false
		}
		lattice.At = s.grid.InstantOf(s.grid.PresentationStart(next), s.grid.cfg.Timescale)
		return continued, lattice, true, false
	}
	return continued, anchor, false, true
}

// behindItsAudio reports whether idr, the first random-access unit of a
// track's return past its last placed unit, comes after audio that already
// placed past it, and whose unit at its decode time arrived more than the
// drift tolerance before it: the skip before it is media the track lost while
// its timeline went on, and only its delivery was late. An hls-pull feed
// fetches video and audio apart, and gives up a segment at its deadline: the
// next video segment came back 11.567 s late on a 3.003 s tolerance while its
// audio did not (#2355). The audio unit read is the first placed at or after
// the IDR's decode time, not the newest: a pulled segment stamps one arrival
// on all its units, so the newest of a segment that returned late with the
// video sits up to a segment past the IDR at the same arrival, and read
// against the IDR it was a segment early. When the window has moved past the
// IDR, the oldest unit still in it is read: it arrived no earlier than the
// one at the IDR, so the check fires only on a narrower margin.
func (s *stage) behindItsAudio(track api.TrackID, idr api.MediaUnit) bool {
	if own, placed := s.lastPlaced[track]; !placed || idr.DTS <= own {
		return false
	}
	tolerance := TicksIn(s.options.driftTolerance(), s.options.SourceTimescale)
	for id, recent := range s.placed {
		if s.options.Tracks[id].Video {
			continue
		}
		at := slices.IndexFunc(recent, func(p placedUnit) bool { return p.dts >= idr.DTS })
		if at < 0 || recent[at].at.IsZero() {
			continue
		}
		if p := recent[at]; TicksIn(idr.ArrivalTS.Sub(p.at), s.options.SourceTimescale)-(idr.DTS-p.dts) > tolerance {
			return true
		}
	}
	return false
}

// nextOf is a track's next unit to place: the head of its held run, else its
// first parked unit.
func (s *stage) nextOf(track api.TrackID) (api.MediaUnit, bool) {
	if head, held := s.heldHead(track); held {
		return head, true
	}
	for _, unit := range s.parked {
		if unit.TrackID == track {
			return unit, true
		}
	}
	return api.MediaUnit{}, false
}
