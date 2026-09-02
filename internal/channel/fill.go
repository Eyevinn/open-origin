package channel

import (
	"errors"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// GEN-4 is the join wave 1 left open: loss.go decides which tracks the generator
// feeds, internal/slate produces what fills them, and this file is the thing that
// puts the second producer's units into the same sink the ingest's go through.
//
// AD-1 in one sentence: a filled track's units are api.MediaUnits carrying the
// live Configuration's parameter sets and the grid's own timestamps, handed to
// the packager by the same deliver call an ingested unit reaches it by. Nothing
// below this file learns that filler exists — so "unbroken segment numbering, one
// byte-identical init, no EXT-X-GAP, no hole in the DASH timeline" is a property
// of where the switch was put rather than four features to build and four more
// conformance surfaces to hold down. A filler branch inside internal/packager was
// the alternative, and it doubles every one of them for nothing.
//
// # Where slate lands, and why it needs no anchor
//
// internal/slate lays frame k of segment N at N·stride + k·frameDuration, in the
// track's own timescale — grid time already. So the anchor those units travel
// under is the identity map: PTS 0 pinned to the grid's origin, in that track's
// timescale. That is not a shortcut around internal/timing. An anchor exists to
// map an encoder's arbitrary clock onto the grid (TIME-1, ADR-0002), and a
// producer that counts in grid time has no such clock to map; the identity is the
// honest statement of that, and it is the one internal/slate's own tests already
// place their units under.
//
// It is also why a fill never opens an Interval. An Interval is a run under one
// PTS-to-grid map, its boundary is a re-anchor, and slate is the absence of a map
// to break. The Interval that matters is the one *recovery* opens: real media
// comes back on the encoder's own clock, the anchoring stage classifies the jump
// as a break (ADR-0008), and reanchor opens the next Interval through exactly the
// TIME-8/DEMUX-10 path it opened one through before this file existed.
// availabilityStartTime cannot move across any of it, because the grid is the
// writer's and a fill never builds a writer.
//
// # The cadence, and why a slate channel is fresh
//
// Filling runs on the tick that already carries presence's silence clause and the
// packager's deadline backstop (AD-4) — twice per segment, on the injected clock,
// with no timer and no goroutine of its own. Each pass fills every position from
// where the track's media stopped up to the position the clock is in, so the
// position before the current one is completed within half a segment of its own
// end. That is what keeps segment_freshness_seconds under d for a track nothing
// is arriving on: a slate channel is fresh because it is producing, and the SLI
// says so rather than having to be excused.
//
// It runs *before* CheckDeadlines on that tick, which is the whole of the
// no-hole property. The backstop gives a position d of lateness plus ADR-0002's
// snap residual before it gives up on it, and the schema defaults the loss
// timeout to two segments — so the positions lost while GEN-7 was deciding are
// still writable when the decision lands, and the fill takes them rather than
// leaving the renderers a gap to advertise. The two numbers agree at the default
// without either file importing the other's, and fillFrom below is where the
// disagreement is bounded when an operator moves one of them.
//
// # Live wins the slot
//
// A position the ingest already produced is never generated for. That is the
// whole of "live is preferred": the decision is made once per grid position, at
// the moment the position would be filled, and a generated unit for a position
// media already reached is discarded there and then rather than queued behind it.
// It is reachable in ordinary operation and not only in theory — the hysteresis
// keeps a track filled for a window after its media returns, and every position
// inside that window is one both producers can serve.
//
// # A fill outlives the Configuration it opened under
//
// The detector and the cursors below hang off the Sink and not off the
// generation, because an outage is not a Configuration. An encoder that dies and
// comes back in a new format interrupts a fill with a reconfiguration: the old
// Configuration closes short at the boundary, the new one opens, and the same
// outage is still the reason the channel is on slate. A fill scoped to the
// generation would end there and re-open one tick later, which is two timeline
// spans, two state transitions and a visible re-init for a channel whose input
// never came back. What *is* scoped to the Configuration is the filler span's
// rows: FillerOpened carries a ConfigID, so the span is closed on the way out of
// the old generation and re-opened under the new one's identity.

// slateState is everything GEN-4 keeps between ticks.
type slateState struct {
	// fills is the open fill per track: where its slate resumes and where it
	// began. Absent means the track is on its ingest.
	fills map[api.TrackID]*slateFill

	// produced is the highest grid position the *ingest* reached for each
	// track. It is what live-wins is decided against, and it is deliberately
	// not presence's leading edge: that one advances on filled units too,
	// which would let slate hold a position against itself.
	produced map[api.TrackID]int64

	// fillable is the tracks the generator can fill under the open
	// Configuration, asked once when it opens. api.SlateGenerator.Supports is
	// answered from the codec and the parameter sets alone precisely so that
	// this is a per-Configuration question rather than a per-outage one, and an
	// HEVC ladder is then refused once instead of on every tick of the outage.
	fillable map[api.TrackID]bool

	// open is whether a filler span is recorded open on the timeline, and
	// through is the position after the last one any track filled — the
	// instant FillerClosed names.
	open    bool
	through int64
}

// slateFill is one track's open fill.
type slateFill struct {
	// next is the grid position its slate resumes at.
	next int64

	// first is the position it started at, which is what the overlay clock
	// counts from. The clock is therefore a function of two grid positions and
	// of nothing else — no clock reading enters it — which is what lets the
	// same span be regenerated on read (AD-3, ARC-3) and what makes two nodes
	// filling one position produce the same bytes (HA-4).
	first int64
}

func newSlateState() slateState {
	return slateState{
		fills:    map[api.TrackID]*slateFill{},
		produced: map[api.TrackID]int64{},
		fillable: map[api.TrackID]bool{},
	}
}

// fillLost is GEN-7's evaluation and GEN-4's switchover, on the tick both share
// with presence and the deadline backstop (AD-4).
//
// The verdict's Dead is read and deliberately not acted on. loss.go already
// wrote the alarm the max-filler duration exists to arm, and the alarm is the
// whole of the response: a channel does not stop serving media because a
// threshold elapsed, so the state stays FILLER and the slate keeps going out.
// An unattended slate is better than dead air, which is why the schema defaults
// the bound to none at all.
func (s *Sink) fillLost(now time.Time) error {
	if s.detector == nil {
		return nil
	}
	verdict := s.detector.evaluate(now, s.presence.starving())
	s.presence.fill(verdict.Tracks)
	return s.fillTracks(verdict, now)
}

// fillTracks sources every track the detector named from the generator, up to the
// position the clock has reached, and releases every track it did not.
func (s *Sink) fillTracks(verdict fill, now time.Time) error {
	if s.options.Slate == nil {
		return nil
	}

	grid := s.current.grid.Config()
	edge := timing.SegmentAt(grid, now)

	var failures []error
	for _, track := range s.presentTracks() {
		if !verdict.Filled(track.id) || !s.slate.fillable[track.id] {
			// Either the ingest has it back, or nothing here can stand in for
			// it. A track whose codec has no backend stays starved and stays
			// flagged missing, which is the honest picture and the one TRANS-2
			// answers with a subprocess later.
			delete(s.slate.fills, track.id)
			continue
		}
		if err := s.fillTrack(track, edge); err != nil {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return err
	}

	if s.slate.open && len(s.slate.fills) == 0 {
		return s.closeFillerSpan()
	}
	return nil
}

// fillTrack generates and delivers one track's missing positions, one at a time.
//
// One at a time rather than one Generate call over the whole run, because the
// overlay clock is a function of the position: a span carries a single Elapsed,
// so filling three positions in one call would burn one second's digits onto
// three segments and make the span unregenerable position by position. The cost
// is nothing — internal/slate encodes each distinct frame once per Configuration
// and hands the same bytes back — and the ordinary case is one position anyway,
// because the tick runs twice per segment.
func (s *Sink) fillTrack(track trackSpec, edge int64) error {
	open, filling := s.slate.fills[track.id]
	if !filling {
		from := s.fillFrom(track.id, edge)
		open = &slateFill{next: from, first: from}
		s.slate.fills[track.id] = open
	}
	return s.fillOpen(track, open, edge)
}

// fillToMeet runs an open fill up to the position before returning media.
//
// It is the other half of the cadence, and it is not an optimisation. The tick
// fills up to wherever the clock is; a feed that comes back at a position past
// that leaves every position in between to nobody, because the packager cannot
// reopen a position once this unit has moved it past — the store's numbering is
// monotonic per track (ADR-0004) and going back is a refusal rather than a
// segment. So the fill runs up to meet the returning feed here, at the one
// instant the position it came back at is known, rather than at whatever
// position the next tick happens to be at.
//
// A track with no fill open is the ordinary case and does nothing, which is what
// keeps this off the cost of a healthy channel: one map lookup per unit.
func (s *Sink) fillToMeet(track api.TrackID, resumed int64) error {
	open, filling := s.slate.fills[track]
	if !filling || s.options.Slate == nil {
		return nil
	}
	for _, declared := range s.presentTracks() {
		if declared.id == track {
			return s.fillOpen(declared, open, resumed-1)
		}
	}
	return nil
}

// fillOpen is the loop both entries share: generate and deliver every position
// from where this track's slate stands to edge.
func (s *Sink) fillOpen(track trackSpec, open *slateFill, edge int64) error {
	if !s.slate.fillable[track.id] {
		return nil
	}

	target, ok := s.slateTarget(track)
	if !ok {
		return nil
	}
	grid := s.current.grid
	anchor := timing.Anchor{
		PTS:       0,
		Timescale: target.Timescale,
		At:        grid.Config().AvailabilityStart,
	}

	for ; open.next <= edge; open.next++ {
		if open.next <= s.slate.produced[track.id] {
			// The ingest already reached this position. Live wins it, and the
			// slate for it is discarded here rather than queued behind media
			// that is already published.
			continue
		}

		units, err := s.options.Slate.Generate(target, api.SlateSpan{
			FirstSegment: open.next,
			Segments:     1,
			Elapsed:      s.elapsed(open.first, open.next),
		})
		if err != nil {
			// Categorical, per api.ErrUnsupportedCodec's contract: nothing
			// behind the seam can fill this track under this Configuration, so
			// asking again every tick of the outage would be the same refusal
			// at the cadence of the poll. The track stays starved and stays
			// flagged missing, which is what an operator reads.
			s.slate.fillable[track.id] = false
			delete(s.slate.fills, track.id)
			return nil
		}
		if err := s.deliverFilled(units, grid, anchor, open.next); err != nil {
			return err
		}
	}
	return nil
}

// deliverFilled places one position's generated units and hands them to the same
// packager an ingested unit reaches.
func (s *Sink) deliverFilled(units []api.MediaUnit, grid timing.Grid,
	anchor timing.Anchor, segment int64) error {

	if segment < s.current.handover {
		// Below this Configuration's handover, which its predecessor owns and
		// has very likely already published. push drops an ingested unit here
		// for the reason spelt out there, and a generated one has no better
		// claim on a position this Configuration does not own.
		return nil
	}

	if err := s.openFillerSpan(segment); err != nil {
		return err
	}
	// Before the first byte reaches the store, because by the time the packager
	// turns a placed unit into an append there is nobody left who knows which
	// producer it came from. The durable tiers refuse what this marks (AD-6):
	// the archive holds real content only and a read regenerates this position
	// from the Configuration (ARC-2, ARC-3).
	s.current.writer.MarkFiller(units[0].TrackID, segment)
	for _, unit := range units {
		err := s.deliver(timing.GridUnit{
			Unit:    unit,
			Grid:    grid,
			Anchor:  anchor,
			Segment: segment,
			// No Boundary, and no GOP. A generated run breaks no anchor, so
			// there is nothing for reanchor to open an Interval about; and its
			// IDR cadence is the grid's by construction, so there is no
			// measured cadence for checkGOP to judge d against.
		}, s.options.Clock.Now())
		if err != nil {
			return err
		}
	}

	if segment+1 > s.slate.through {
		s.slate.through = segment + 1
	}
	if s.options.Report != nil {
		s.options.Report.SegmentFilled(units[0].TrackID, segment)
	}
	return nil
}

// fillFrom is the position a track's slate takes over at: the one after the last
// the ingest produced, so the filled run abuts the live one and neither protocol
// has a gap to advertise.
//
// Bounded below by the loss timeout, which is the only span a fill is ever
// responsible for. The channel spent it deciding, so it is the channel's to
// repair; a position older than that went missing for a reason this file did not
// cause and cannot repair, the packager's backstop has already recorded it as a
// missing span (PKG-5), and reaching further back would be writing into
// positions the renderers have already published as absent. At the schema's
// default of two segments the bound is exactly the backstop's own grace, which is
// why the default configuration leaves no hole at all.
func (s *Sink) fillFrom(track api.TrackID, edge int64) int64 {
	from := edge
	if at, produced := s.slate.produced[track]; produced && at+1 < from {
		from = at + 1
	}
	if oldest := edge - s.fillBacklog(); from < oldest {
		from = oldest
	}
	return from
}

// fillBacklog is the loss timeout in whole grid positions, and never negative: a
// channel with no clock-driven timeout fills from the position it is in.
func (s *Sink) fillBacklog() int64 {
	segment := s.segmentDuration()
	if s.options.Filler.LossTimeout <= 0 || segment <= 0 {
		return 0
	}
	return int64(s.options.Filler.LossTimeout / segment)
}

// elapsed is what the overlay clock reads at a position: the wall-clock span
// between the position the fill started at and this one, taken off the grid
// rather than off any clock (AD-3).
func (s *Sink) elapsed(first, at int64) time.Duration {
	grid := s.current.grid.Config()
	return timing.InstantOfSegment(grid, at).Sub(timing.InstantOfSegment(grid, first))
}

// slateTarget is one track's Configuration as api.SlateTarget states it: the
// live parameter sets, the grid, and the timescale the track counts in.
//
// The parameter sets are the live records themselves and not a copy of a
// description of them, which is the whole of the shared-init property: the units
// that come back carry these, the packager builds no second init from them
// because it already holds one built from the same bytes, and a player crossing
// live→filler→live is never handed a second init to load.
func (s *Sink) slateTarget(track trackSpec) (api.SlateTarget, bool) {
	sets, stated := s.observed.sets[track.id]
	if !stated {
		return api.SlateTarget{}, false
	}
	return api.SlateTarget{
		Track:     track.id,
		Timescale: track.timescaleOn(s.current.grid),
		Grid:      s.current.grid.Config(),
		ParamSets: sets,
	}, true
}

// adoptFills is what a generation opening does about a fill: it asks the
// generator which of this Configuration's tracks it can stand in for, and it is
// where a reconfiguration that interrupted an outage re-acquires the answer for
// the format it just adopted.
func (s *Sink) adoptFills() {
	clear(s.slate.fillable)
	if s.options.Slate == nil {
		return
	}
	for _, track := range s.presentTracks() {
		sets, stated := s.observed.sets[track.id]
		if !stated {
			continue
		}
		s.slate.fillable[track.id] = s.options.Slate.Supports(api.SlateTarget{
			Track:     track.id,
			Timescale: track.timescaleOn(s.current.grid),
			Grid:      s.current.grid.Config(),
			ParamSets: sets,
		})
	}
}

// openFillerSpan records the span beginning, once, at the first position the
// generator actually filled.
//
// At the position and not at the tick that decided it: FillerOpened's instant is
// a grid boundary, so a view service replaying the log knows which positions to
// regenerate rather than which millisecond a poll ran at (ARC-3).
func (s *Sink) openFillerSpan(segment int64) error {
	if s.slate.open {
		return nil
	}
	err := s.current.writer.PublishFiller(true, timing.InstantOfSegment(s.current.grid.Config(), segment))
	if err != nil {
		return err
	}
	s.slate.open = true
	return nil
}

// closeFillerSpan records the span ending, at the boundary after the last
// position it filled.
//
// It is called from three places and they are one fact: the ingest took every
// track back, a reconfiguration is about to mint a Configuration this span
// cannot belong to, or the channel is stopping. A span left open by any of them
// would be a span a replay reads as still running.
func (s *Sink) closeFillerSpan() error {
	if !s.slate.open || s.current == nil {
		return nil
	}
	s.slate.open = false
	return s.current.writer.PublishFiller(false,
		timing.InstantOfSegment(s.current.grid.Config(), s.slate.through))
}
