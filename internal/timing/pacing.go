package timing

import (
	"context"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// pacing reports whether this unit goes through the delay line at all.
//
// A unit carrying no arrival stamp holds no evidence about the clock, and
// deciding on a fact this stage does not have is what drift already declines to
// do — so it is delivered as an unpaced stage's units are, and neither of the
// pacer's two bounds is consulted for it.
func (s *stage) pacing(unit api.MediaUnit) bool {
	return s.options.PaceToArrival && !unit.ArrivalTS.IsZero()
}

// emit hands one placed unit downstream, or holds it while the wall clock is
// still short of the grid position it landed on.
//
// A feed delivered faster than it plays publishes positions the clock has not
// reached, and a restart's anchor — snapped from the resumed IDR's arrival
// (ADR-0002) — then lands behind them, so the resuming Interval collides with
// cells the closed one owns. The unit's position is not wrong (the PTS that
// produced it is never rewritten, the build's choice, dev-1254); it is only
// early, so it waits on its own track's queue and goes out unchanged, with no
// SLI.
//
// # What the drain may and may not assume
//
// Every unit in a queue is ahead of the clock — that is what it is waiting for,
// and being ahead is therefore never on its own a fault. What separates the
// ordinary case from the one dev-186 measured is degree, and the degree is what
// overLead bounds.
//
// Releasing from the front of one track's queue and stopping at the first unit
// the clock has not reached preserves *insertion* order, and that is the only
// order this stage claims. Insertion order is decode order, which is what the
// packager needs, and it is why sorting the queue by grid time is not the repair:
// a stream with B-frames would arrive in presentation order (dev-199, dev-186).
//
// It does not claim that `at` rises along a queue. It does not, even within one
// track — decode and presentation order differ by the reorder depth — and at a
// resolution change the retired encode's tail and the new encode's opening units
// share a track while being numbered on two different anchors. Nothing here needs
// it to rise: a unit the clock has not reached is simply the end of that track's
// drain for now, and a later unit with an earlier position is not a problem this
// stage has to have an opinion about.
//
// Across tracks it claims nothing whatever. Each queue drains alone, so a unit
// waiting on one track holds no other track's output — which is what a single
// stage-wide FIFO did for 3.4 s and 8.4 s, permanently, in dev-184.
//
// The comparison is strict so that, on a feed whose arrivals land on grid
// boundaries, the closing Interval never opens the very position the next one
// anchors at — TestAClosedIntervalPublishesNothingAboveWhereTheResumingOneAnchored
// carries the arithmetic.
//
// # Where the two bounds are tested
//
// Both of them here, on the way in, and that is the point rather than an
// accident of structure. A unit's *place* in a queue is never wrong — insertion
// order is decode order and has to stay that way — so what a bound can be about
// is only its `at`, and the moment `at` is decided is the moment it arrives.
// With one queue per track a wrongly dated unit would otherwise sit behind a
// hundred healthy ones, unseen until they had all drained: the bound would find
// it exactly when it began doing harm, which is too late to have a choice about.
//
// drainTrack tests overLead again on what it releases. That is a backstop and
// not a second detector — s.arrived only moves forward, so a position inside the
// bound on the way in stays inside it — and it is there because dev-184 and dev-186
// each closed one upstream route into the bad state and the defect came back
// through a new route both times. What the queue holds should be true of the
// queue, not only of everything that has ever reached it.
//
// The first result says whether the unit is now the pacer's to deliver; the
// second is the stage's usual "keep going".
func (s *stage) emit(
	ctx context.Context, placed GridUnit, at time.Time, out chan<- GridUnit,
) (carried, alive bool) {
	if !s.pacing(placed.Unit) {
		if !s.deliver(ctx, placed, out) {
			s.unsent = append(s.unsent, placed.Unit)
			return true, false
		}
		return true, true
	}
	track := placed.Unit.TrackID
	if s.overLead(at) || s.pacedFull(track) {
		s.refusePaced(placed.Unit, placed.Segment)
		return false, s.drainPaced(ctx, out)
	}
	if s.paced == nil {
		s.paced = map[api.TrackID][]pacedUnit{}
	}
	if len(s.paced[track]) == 0 && !slices.Contains(s.pacedOrder, track) {
		s.pacedOrder = append(s.pacedOrder, track)
	}
	s.paced[track] = append(s.paced[track], pacedUnit{unit: placed, at: at})
	return true, s.drainPaced(ctx, out)
}

// drainPaced releases every unit the clock has reached, on every track.
//
// Track by track in pacedOrder, so that what one scrape of the output looks like
// does not depend on Go's map iteration. Within a track, oldest first.
//
// Not while a stepped IDR waits for the next position (steppedOffLattice,
// dev-2149): a restart's break then discards what the queue held when the IDR
// arrived, as it did without the wait, rather than what the wait left in it.
func (s *stage) drainPaced(ctx context.Context, out chan<- GridUnit) bool {
	if s.waits == waitStep {
		return true
	}
	return s.drainTo(ctx, s.arrived, out)
}

// drainTo is drainPaced on a given reading of the clock: the newest arrival, or
// the wall clock once a session's arrivals have stopped (releaseLost).
func (s *stage) drainTo(ctx context.Context, clock time.Time, out chan<- GridUnit) bool {
	for _, track := range s.pacedOrder {
		if !s.drainTrack(ctx, track, clock, out) {
			return false
		}
	}
	return true
}

// releaseLost releases what the queue holds for a session whose arrivals have
// stopped, by the wall clock rather than the next arrival (dev-889).
//
// The arrivals are the clock while they come, and a lost session stops with its
// queue still holding the media it was ahead by: about 1.75 s on an eRTMP door,
// whose analysis replay is stamped at bind. Left to the arrivals, that tail
// waits for the next session's, by which time the backstop has padded its
// position and the fill has written the next one, and the sink discards the
// tail and the return's overlap together. Released here, it lands in its own
// position while that position is still open, as its arrivals would have
// released it.
//
// Only after lostAfter with no arrival, so a feed arriving at its own rate is
// paced as before; and a function of the tick's instant alone, so a tick
// delivered twice (ScriptedClock.SettleTicks) does nothing the second time.
func (s *stage) releaseLost(ctx context.Context, now time.Time, out chan<- GridUnit) bool {
	if s.arrived.IsZero() || now.Sub(s.arrived) < s.lostAfter() {
		return true
	}
	// An undecided run waits for its track's next unit, which says whether the
	// session skipped the gap or runs through it (hold, dev-2033, dev-2077).
	for _, run := range s.suspect {
		run.lost = len(run.held)
	}
	if !s.remapPastDeadline(ctx, now, out) {
		return false
	}
	// A lost session's epoch has no next unit coming to end its wait (dev-1864).
	if s.waits == waitEpoch && !s.endWait(ctx, out) {
		return false
	}
	// A stepped IDR's wait holds the queue here as in drainPaced: a pause in it
	// releases nothing, and a stall's tail goes out once the next position's
	// unit ends the wait (dev-2149, 2026-11-18).
	if s.waits == waitStep {
		return true
	}
	return s.drainTo(ctx, now, out)
}

// lostAfter is how long a paced stage waits with no arrival before it reads its
// session as lost: a twentieth of a position, or two frame intervals where
// those are longer (D4.1 on dev-955). 100 ms at d = 2 s and 25 fps; 133 ms at
// d = 1 s and 15 fps, where d/20 alone, 50 ms, was under one frame and read a
// feed arriving at its own rate as lost between every two of its units. Two
// intervals rather than one, so one unit arriving late by less than a frame is
// not a lost session either.
//
// The frame is the built grid's, or before it the declared rate; with neither,
// which is a stage whose channel declared no rate and whose grid no video has
// built yet (an audio-only feed never builds one), it is d/20 alone: above two
// AAC frames at 48 kHz (42.7 ms) for any d of 0.86 s or more.
//
// It is also the ticker's cadence, set once in newStage from what is known
// then, so a grid built later can leave the wait longer than the cadence. A
// unit due inside the wait goes out within the wait plus one cadence of its own
// instant, against a backstop that pads a position only after its end.
func (s *stage) lostAfter() time.Duration {
	rate := s.options.FrameRate
	if s.built {
		rate = s.grid.Config().FrameRate
	}
	return LostAfter(ticksDuration(s.options.SegmentDuration, s.options.Timescale), rate)
}

// drainTrack releases one track's queue from the front, stopping at the first
// unit that is neither due on clock nor past the bound.
//
// Its refusal is a backstop with an ordering hazard (dev-718): carry hands a
// declined unit's parameter sets to the next unit *placed*, so sets refused
// here would skip the units already queued behind it on its track, and they
// would go out under the old epoch. It stays unreachable: overLead reads
// s.arrived, which only forward sets and never moves back, so a unit inside the
// bound when it was queued is inside it here. releaseLost drains on the wall
// clock (dev-889), but the wall clock decides only what is due, never the lead
// (dev-945). A route that makes it reachable owes the refusal a hand-on to the
// next queued unit of its track.
func (s *stage) drainTrack(ctx context.Context, track api.TrackID, clock time.Time, out chan<- GridUnit) bool {
	for len(s.paced[track]) > 0 {
		head := s.paced[track][0]
		refuse := s.overLead(head.at)
		if !refuse && !head.at.Before(clock) {
			// Not due. Everything behind it on this track waits too, because
			// insertion order is decode order — and only on this track.
			return true
		}
		// A head a stop keeps from its send stays queued: it is placed, which
		// lastPlaced says, and abandon discards it with the rest (dev-1677).
		if !refuse && !s.deliver(ctx, head.unit, out) {
			return false
		}
		s.paced[track][0] = pacedUnit{}
		s.paced[track] = s.paced[track][1:]
		if refuse {
			s.refusePaced(head.unit.Unit, head.unit.Segment)
		}
	}
	return true
}

// overLead reports whether a grid position leads the clock by more than MaxLead.
//
// This is the *plausibility* bound, and the quantity is the one MaxLead's own
// documentation names: how far ahead of the clock a position sits. It is not the
// queue's internal span, which is what it used to be — a difference between the
// newest and oldest positions waiting, which goes negative exactly when the
// oldest is the unit in the future, so the one state the bound existed to catch
// was the one state it could never fire on (dev-196). Head-versus-tail also has no
// defined sign once the queue stops being ordered by time, which per-track
// queues make explicit and B-frames made true all along.
//
// The clock is s.arrived, the newest arrival this stage has seen on any track,
// which is the only reading of the wall clock this package is allowed (see
// arrived). Before any unit has arrived there is no clock and so no judgement to
// make: without that guard a zero s.arrived would put every position decades
// ahead and refuse the entire stream.
func (s *stage) overLead(at time.Time) bool {
	if s.arrived.IsZero() {
		return false
	}
	return at.Sub(s.arrived) > s.options.maxLead()
}

// pacedFull reports whether a track's queue is at the bound on what it may hold.
//
// This is the *memory* bound, and it is a separate obligation from overLead's
// rather than a second spelling of it: ING-12 forbids hostile input from
// amplifying memory, and a duration bounds staleness, not quantity. See
// defaultMaxPaced for why the quantity is counted in units.
func (s *stage) pacedFull(track api.TrackID) bool {
	return len(s.paced[track]) >= s.options.maxPaced()
}

// refusePaced drops one unit the pacer will not carry and counts it.
//
// The SLI is the plausibility clamp's: what is being reported is a unit whose
// timestamp does not agree with when it arrived, which is exactly what a position more than MaxLead ahead of the
// clock is — the same fact the clamp judges at 60 s, judged here at the tighter
// bound a paced stage can afford because it has the stage's clock and not only
// the unit's own arrival.
//
// Counted rather than absorbed, because anomalous is where a mis-dated unit is
// meant to be caught and a refusal here therefore means something upstream let
// one through. An uncounted refusal answers for nothing (dev-191, dev-194) — and this
// one in particular went uncounted through two whole investigations (dev-184, dev-196).
func (s *stage) refusePaced(unit api.MediaUnit, segment int64) {
	s.counted++
	if s.options.Report != nil {
		s.options.Report.PTSImplausible(unit.TrackID, segment)
	}
	s.drop(unit)
}

// discardPaced empties the queue and returns what it held, for the caller to
// drop: a re-anchor discards it and counts it on ReanchorEdge (dev-645), and a
// stream's end or a stop counts it on StageEdge (abandon, dev-658).
//
// It is the answer to a question with no other answer: the units are mapped by an
// anchor this stage has just abandoned, onto positions at or above the boundary
// its Interval closed at, and the clock never reached them so nothing published
// them. There is no Interval left that could place them — the closed one ends at
// that boundary and the new one begins there — which is the same rule place
// applies below an Interval's own start, from the other side.
//
// Counted at a re-anchor, on ReanchorEdge, because it is content a viewer
// never sees (dev-645); and dropped through drop either way, because the sets it
// carried are what a Configuration is described from, so those go on to the
// next unit of the track.
// Every track's queue, in pacedOrder for the same reason drainPaced uses it: the
// sets handed on are per track, but which of two tracks' sets is recorded first
// should not be a coin flip. pacedOrder itself is kept — it is the tracks this
// stage paces, not the tracks it is pacing right now, and the queues it names
// are all empty afterwards.
func (s *stage) discardPaced() []api.MediaUnit {
	var discarded []api.MediaUnit
	for _, track := range s.pacedOrder {
		for _, waiting := range s.paced[track] {
			discarded = append(discarded, waiting.unit.Unit)
		}
		delete(s.paced, track)
	}
	return discarded
}
