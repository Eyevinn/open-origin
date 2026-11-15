package timing

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// the reference did inside its GOP (referenceStep), to within law 5's bound,
// max(20 ms, half a frame). Such a run is concealed onto the anchor in force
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

// remapAwaiting gives every run that waited for its video's verdict (awaits)
// the map of its own that run would have taken had it not waited, measured on
// the anchor in force before the video breaks it (#1926). Left held through
// the break, the new anchor stranded its units ahead of the video's IDR: a
// fifth of a second of audio per step that the run's own map keeps.
func (s *stage) remapAwaiting(ctx context.Context, out chan<- GridUnit) bool {
	for _, id := range s.heldTracks() {
		if run := s.suspect[id]; run.awaits {
			run.awaits = false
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
// fluxpackr_reanchors_total counts channel-level acts, which this is not.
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
	settled, anchored := s.settledDrift(track, trackGrid)
	if !anchored {
		return false
	}
	// A track with no offset of its own on this map is put where its video's
	// offset puts it plus the mux's arrival skew of it over that video, as the
	// closed Interval opened with them (abandonedSkew). On the video's offset
	// alone it was lined up with its video in arrival time, and a mux that
	// delivers its audio 300 ms ahead of its video left the audio 0.3 s off it
	// (#1844). A track with no such reading is put on the video's offset, as
	// before (#1843).
	if _, own := s.intervalDrift[track]; !own {
		settled += TicksIn(s.abandonedSkew[track], trackGrid.Timescale)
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
	shift := drift - settled
	if shift == 0 {
		return false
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
	last, placed := s.lastPlaced[track]
	delete(s.lastPlaced, track)
	delete(s.intervalDrift, track)
	s.reanchored = true

	s.noteRemap(track, first.ArrivalTS, ticksDuration(shift, trackGrid.Timescale))

	return s.released(track, last, placed, s.release(ctx, track, s.take(track), out))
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
// for why that matters more than it looks.
//
// The reference leg first, since it alone holds the map (#1262, decision O1;
// #1455), then the other video tracks in name order, because Go's map iteration
// is not an order and which of two legs' offsets is adopted must not be a coin
// flip.
func (s *stage) settledDrift(track api.TrackID, trackGrid TrackGrid) (int64, bool) {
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
		return 0, false
	}
	return Rescale(settled, s.tracks[from].Timescale, trackGrid.Timescale), true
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
	if s.suspect[track].judged {
		// A judged jump moves the lattice by at most a frame and keeps the
		// position the cut rule placed its IDR in (decisions 13 and 16).
		// Snapped from its arrival instead, an IDR that came a millisecond
		// before its boundary took the one before (ADR-0002's straddle, here
		// on every jump rather than once a channel), and the new Interval
		// numbered every position after it a segment early.
		position := s.cellOf(run[idr], s.tracks[track], s.anchorFor(track))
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
	carried := s.stillCarried()
	replaced := s.anchor
	s.grid, s.tracks, s.anchor = grid, tracks, anchor
	s.breaks++
	s.referenceStep = 0
	// The anchor moved, so every track owes a Boundary on its first unit on it
	// (law 2, TIME-8), not only this run's first unit: that one may never go out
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
	// A track still in flight stays on the anchor carrying it (#2048).
	judged := s.suspect[track].judged
	s.inFlight, s.carriedOn = nil, nil
	if judged {
		s.inFlight, s.carriedOn = map[api.TrackID]bool{}, carried
		for id := range tracks {
			s.inFlight[id] = id != track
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
	video, anchored := s.settledDrift(unit.TrackID, trackGrid)
	return judgeable && anchored &&
		drift-video-TicksIn(max(lead, 0), trackGrid.Timescale) > TicksIn(s.options.driftTolerance(), trackGrid.Timescale)
}
