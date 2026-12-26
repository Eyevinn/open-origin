package timing

import (
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// maxRateSteps bounds how long the stage waits for a rate it can name before it
// takes the last step it saw. It is both the point at which the quantised fit is
// attempted and the point at which the fallback fires.
//
// Sixty, and the number is derived rather than chosen. The fit has to separate
// 30 fps from 30000/1001, whose steps differ by one part in a thousand — 33.333
// against 33.367 ms — and the mean of n millisecond-quantised steps is within
// 1/n of a millisecond of the true one, because the span it is taken over is a
// difference of two rounded values. So the two are distinguishable exactly once
// 1/n < 0.033, which is n > 30; sixty doubles that, and it is also where a
// ×1001 feed's own arithmetic returns to a whole millisecond (60·1001/30 = 2002
// exactly), so a 60-step window over such a feed has no quantisation error at
// all.
//
// It was eight, which was the patience bound for two *agreeing* steps and
// nothing else. Sixty is the cost of admitting a feed whose timestamps cannot
// state its rate exactly: eight quantised steps name no rate, and the epic's
// survey found what taking one anyway does — see observeRate.
//
// The fallback still locks a rate rather than refusing the channel (ADR-0012's
// blast radius: with the measurement scoped to one track's decode timestamps,
// the only ways here are genuine VFR and repeated frame loss in the anchoring
// leg's first sixty frames — one input degrading, which a served-nothing channel
// answers worse than an approximate grid), and MaxHeld still bounds the wait.
// On a quantised clock the rate it locks is the broadcast rate nearest the
// run's mean, and no longer the last step's (#1467); elsewhere it is the last
// step's, as it always was.
// History: ae361c9 and the ladder-scope defect on observeRate.
const maxRateSteps = 60

// framerate is one video track's frame-rate detection. The rate is the exact
// reduced ratio of the source timescale to the step between two consecutive frames
// — but it is locked only when two consecutive steps agree, because the first step
// off a mid-GOP join or a container boundary is routinely not a frame duration at
// all, and a rate read off that one step yields a frame duration the grid cannot
// express.
//
// Decode timestamps, for the reason observeRate states. Nothing outside observeRate
// may write these: one of the two defects it closes was this state read on the
// wrong clock in one place, and the other was it being shared by four tracks.
type framerate struct {
	lastDTS int64
	haveDTS bool
	step    int64
	steps   int

	// fitFrom is the decode timestamp the run's first step started from, and
	// minStep/maxStep are the narrowest and widest step it has taken. Together
	// with steps they are everything fitBroadcastRate needs: the span, the
	// count, and the spread that tells a quantised constant rate apart from
	// genuine variable frame rate. Three scalars rather than the steps
	// themselves, so this stays one allocation per track (ING-12).
	fitFrom int64
	minStep int64
	maxStep int64

	// grain is the greatest common divisor of the run's steps: the clock the
	// stamps are counted on, which tells millisecond stamps on a 90 kHz clock
	// (a multiple of 90) from an exact clock (#1467).
	grain int64
}

// quantised reports whether r's run was stamped on a clock coarser than its
// source timescale: every step a multiple of the quantum (timestampQuantisation
// in source ticks, more than one tick), and the steps not all equal, which is
// the quantiser's signature (33 and 34 ms at 29.97). A constant step names its
// own rate exactly, however coarse its clock, and an exact clock is not
// quantised, so both keep the last step's rate (user, 2026-11-10 on #1467:
// "Only quantised clocks"). The stage never runs on a 15360 or 12800 Hz clock:
// the CMAF-Ingest door rescales every mdhd to 90 kHz, so SourceTimescale is
// 90000 or 1000. Millisecond stamps that crossed such an mdhd before that
// rescale have steps whose gcd (r.grain) is no multiple of the quantum, so they
// are not read as quantised either (#1934, grid.go); the operator declares
// frameRate there (#2059).
func quantised(sourceTimescale int64, r *framerate) bool {
	quantum := TicksIn(timestampQuantisation, sourceTimescale)
	return quantum > 1 && r.grain%quantum == 0 && r.minStep != r.maxStep
}

// observeRate turns the anchoring track's inter-frame steps into the
// Configuration's grid. It runs once: the rate is locked with the grid, and a
// settled change to it is a new Configuration rather than an adjustment
// (ADR-0008, and see classify's re-rate verdict).
//
// Two agreeing steps still lock the rate — but only when the ratio they name is
// a rate a broadcast feed carries, and that qualifier is the whole of this
// function's change. A feed whose timestamps are counted in milliseconds steps
// 33, 33, 34 at any ×1001 rate, so two consecutive steps *do* agree, on 33 —
// and the exact reduced ratio of that is 1000/33, 30.303 fps, which no encoder
// has ever produced. Locked, it puts the channel on air one frame duration off
// with nothing saying so (measured on this tree at 1a6c8b8, and worse than the
// PRD's claim that such a feed cannot lock at all). An agreement on a quantised
// clock is the quantiser's, and a rate outside the broadcast set is how that is
// recognised without knowing what the source timescale means.
//
// Anything the exact path will not take waits for maxRateSteps steps and is
// then fitted to the nearest broadcast rate (fitBroadcastRate). A run that
// fits nothing is a genuinely variable feed, which gets an approximate grid
// rather than no channel: on a quantised clock (see quantised) the broadcast
// rate nearest the run's mean, with one WARN
// (#1467), and otherwise the last step's rate, which on an exact clock with a
// constant step is the feed's own (10, 48, 120 fps).
//
// Invariants, each once the site of a live defect (history: 45a6efd, 84c04b0):
//   - The rate is the *anchoring* track's — the stream ADR-0002 snapped the
//     grid's origin from — so the Configuration's two timing facts describe one
//     named stream. Per-stage state measured the ladder's interleaving instead;
//     the per-track scope rule on stage's fields exists because of it.
//   - Audio never reaches here (forward gates on Track.Video, and one video
//     track is read by name); TestAudioNeverFeedsTheVideoFrameRate pins it.
//   - The step is measured on *decode* timestamps: DTS advances by exactly one
//     frame duration whatever picture reordering does, while B-frames make PTS
//     steps multiples and negatives of it —
//     TestPictureReorderingDoesNotChangeTheLockedFrameRate pins it. DTS is
//     always populated (pes sets it to PTS when absent), and there is
//     deliberately no PTS fallback on zero: zero is a legitimate first DTS.
//   - Every video track's timestamp is recorded (one writer per field; the
//     anchoring track is unknown until its IDR), but no step is measured before
//     an IDR — a mid-GOP join's first step is routinely not a frame duration,
//     and two steps must still agree. While the stage waits for the reference's
//     IDR, the first IDR's track is measured as an anchor's would be, and the
//     rate it names is held for chooseAnchor to lock if that IDR latches
//     (#1416); a reference IDR latched instead drops it and starts its own.
func (s *stage) observeRate(unit api.MediaUnit) {
	if s.built || s.anchored && unit.TrackID != s.anchorTrack {
		return
	}
	if s.rates == nil {
		s.rates = map[api.TrackID]*framerate{}
	}
	r, tracked := s.rates[unit.TrackID]
	if !tracked {
		r = &framerate{}
		s.rates[unit.TrackID] = r
	}

	previous, comparable := r.lastDTS, r.haveDTS
	r.lastDTS, r.haveDTS = unit.DTS, true

	if !comparable || !s.anchored && (!s.waiting || unit.TrackID != s.held[s.firstIDR].TrackID) {
		return
	}
	step := unit.DTS - previous
	if step <= 0 {
		// A repeated or non-advancing decode timestamp says nothing about the rate.
		return
	}

	if r.steps == 0 {
		r.fitFrom, r.minStep, r.maxStep = previous, step, step
	} else {
		r.minStep, r.maxStep = min(r.minStep, step), max(r.maxStep, step)
	}
	r.grain = gcd(r.grain, step)
	r.steps++
	agreed := step == r.step
	r.step = step

	exact, err := RateFromStep(s.options.SourceTimescale, step)
	if err != nil {
		return
	}

	rate, fellBack := exact, false
	switch declared := s.options.FrameRate; {
	case s.pending.rate.Num > 0:
		// Decided on an earlier step, while onSlot waited (below).
		rate, fellBack = s.pending.rate, s.pending.fellBack
	case declared.Num > 0 && declared.Den > 0:
		// TIME-3: the operator's declaration is the rate, and the stream is
		// checked against it rather than preferred over it. Once, because
		// observeRate itself runs once.
		if !stepFits(s.options.SourceTimescale, step, declared) {
			s.log("timing: the stream's inter-frame step contradicts the declared frame rate; "+
				"the declaration is kept",
				"track", unit.TrackID,
				"declared", fmt.Sprintf("%d/%d", declared.Num, declared.Den),
				"observed", fmt.Sprintf("%d/%d", exact.Num, exact.Den),
				"step", step,
				"sourceTimescale", s.options.SourceTimescale)
		}
		rate = declared
	case agreed && isBroadcastRate(exact):
		// The exact-step path, unchanged for every feed that can state its own
		// rate: two agreeing steps naming a rate a broadcast feed carries.
	case r.steps < maxRateSteps:
		return
	default:
		span := unit.DTS - r.fitFrom
		switch fitted, fits := fitBroadcastRate(s.options.SourceTimescale, span, r.steps, r.minStep, r.maxStep); {
		case fits:
			rate = fitted
		case quantised(s.options.SourceTimescale, r):
			// Not the last step, whose rate is whatever two quantised stamps
			// happen to be apart (40, 50, 45.45 fps for a 30 fps feed, #1467),
			// but the broadcast rate nearest the run's mean (user, 2026-11-10:
			// "Only quantised clocks").
			rate, fellBack = nearestBroadcastRate(s.options.SourceTimescale, span, r.steps), true
		}
		// And otherwise `exact` stands, as it always has: on an exact clock
		// the last step is the feed's own, broadcast or not (10, 48, 120 fps).
	}
	if !s.anchored {
		if s.pending.rate.Num == 0 {
			s.pending.rate, s.pending.fellBack = rate, fellBack
			s.named.units, s.named.steps = len(s.held)-1-s.firstIDR, r.steps
		}
		return
	}
	s.lockGrid(rate, fellBack, false)
}

// lockGrid builds the grid rate defines and maps the channel's first anchor on
// it, on the anchoring IDR's lattice slot (onSlot), or leaves it unbuilt with
// rate pending while onSlot waits. giveUp maps it on the IDR's own stamp
// instead, as before #1793: forward calls it when the wait has held MaxHeld
// units, which on a wide ladder or behind a late reference leg comes before
// the wait's own end, and stopping the channel there would refuse a feed that
// states its grid (review-1819 r3 B1 on #1793).
func (s *stage) lockGrid(rate api.Rational, fellBack, giveUp bool) {
	grid, tracks, err := s.regrid(rate)
	if err != nil {
		s.refuseGrid(rate, err)
		return
	}
	if !giveUp && s.awaitsKeptBoundary(grid) {
		s.pending.rate, s.pending.fellBack = rate, fellBack
		return
	}

	anchor, err := SnapToGrid(grid, s.held[s.anchorIndex], s.options.SourceTimescale)
	if err != nil {
		return
	}
	// The map is the anchoring IDR's lattice slot, not its own stamp (user,
	// 2026-11-10 on #1793): a jittered anchoring IDR otherwise puts every frame
	// after it off its slot by the jitter, and the stage moved the map back
	// with an Interval at the first IDR that opened a position, where jitter on
	// an IDR alone never re-anchors.
	slot, named := onSlot(grid, s.held[s.anchorIndex:], s.anchorTrack, s.options.SourceTimescale)
	if !named && !giveUp {
		s.pending.rate, s.pending.fellBack = rate, fellBack
		return
	}
	s.stamped = anchor
	anchor.PTS += slot
	adopted, continues := s.adopt(grid, s.held[s.anchorIndex])
	if continues {
		s.stamped, anchor = adopted, adopted
		// Said because a derived anchor is usually the same map: only this line
		// tells an operator, or a lane, which of the two the restart took.
		s.note("timing: kept the anchor the channel's log left, since the feed's timestamps continue it",
			"track", s.anchorTrack, "at", adopted.At.UTC().Format(time.RFC3339Nano), "takeover", s.takeover)
	}

	s.tracks, s.grid, s.anchor, s.slotted, s.built = tracks, grid, anchor, anchor, true
	s.recordDrift(grid, anchor, s.held[s.anchorIndex])
	if continues {
		// The map keeps the drift it opened with, which the next restart is
		// judged against as a live gap is: this run's own reading would let each
		// restart move the reference by up to the tolerance (review r2 on #2260).
		opened := *s.options.Adopt.Drift
		s.anchorDrift.ticks, s.anchorDrift.kept = &opened, true
	}
	if fellBack {
		// Once: observeRate stops at the grid it has just built.
		r := s.rates[s.anchorTrack]
		s.log("timing: the anchoring track's steps fit no broadcast frame rate to the timestamp quantum, "+
			"so the one nearest their mean is locked and the grid is approximate",
			"track", s.anchorTrack,
			"rate", fmt.Sprintf("%d/%d", rate.Num, rate.Den),
			"steps", r.steps, "minStep", r.minStep, "maxStep", r.maxStep,
			"sourceTimescale", s.options.SourceTimescale)
	}
	// A step measured before the grid was taken in ticks, and on a millisecond
	// clock two quantised steps agree a millisecond off (#1392). Now that there
	// is a grid, the last one is counted in its frames as observeGOP counts
	// (decision 30): the frames that arrived in it times the grid's frame, if
	// the step is within half a frame of that. A cadence locked on it is
	// counted with it, and one that did not lock on it is dropped. A step that
	// does not fit (frames lost, a leg at another rate) starts the measure over.
	frame, err := grid.frameDuration()
	for _, c := range s.cadences {
		if c.measured > 0 && err == nil &&
			grid.WithinHalfFrame(c.measured-c.frames*frame, s.options.Timescale) {
			if c.gop == c.measured {
				c.gop = c.frames * frame
			} else {
				c.gop = 0
			}
			c.measured = c.frames * frame
			continue
		}
		c.gop, c.measured, c.steps = 0, 0, 0
	}
}

// adopt is the map the channel's log last published (StageOptions.Adopt), on
// this stage's source clock, and whether the anchoring IDR continues it: a
// restarted node keeps the anchor it left rather than deriving one again (OUT-8,
// #2260; user, 2026-11-18: within the tolerance a live track is judged by).
//
// It keeps it exactly when a live gap of the same length would (user,
// 2026-11-23 on #2260): the IDR's drift under the map, grid time less arrival,
// within DriftTolerance of the drift in force when the node stopped, which the log
// records (the last api.IntervalDriftMeasured, else api.IntervalOpened.Drift),
// as anomalous judges a return against intervalDrift. Outside that the feed did not continue (an encoder that began
// its timeline again, a feed back later than the tolerance), and the anchor is
// derived as before. A log row with no drift, written before the field existed,
// adopts nothing, nor does a map published on another grid, which is another
// Configuration's.
//
// The published PTS is Published's floor undone. On a TS clock it moves by the
// whole 2^33 wraps that put the IDR nearest the map, because a new stage counts
// its wraps from zero (unwrap); SameMap reads the two as one map (#1061).
func (s *stage) adopt(grid Grid, idr api.MediaUnit) (Anchor, bool) {
	left, timescale := s.options.Adopt, s.options.SourceTimescale
	if left.Anchor.At.IsZero() {
		return Anchor{}, false
	}
	// An IDR with no arrival cannot come through lockGrid, whose snap refuses
	// it first; the clause keeps adopt whole for its direct test (#2727).
	if left.Drift == nil || left.Grid != grid.cfg || idr.ArrivalTS.IsZero() {
		s.note("timing: derived the anchor afresh, since the map the channel's log left is on another grid, "+
			"records no drift, or meets an IDR with no arrival",
			"track", s.anchorTrack, "drift", left.Drift != nil, "sameGrid", left.Grid == grid.cfg,
			"arrival", !idr.ArrivalTS.IsZero())
		return Anchor{}, false
	}
	adopted := s.keptMap(grid, idr)
	drift := adopted.GridTime(grid, idr.PTS, timescale) - grid.TicksSince(idr.ArrivalTS, timescale)
	opened := -Rescale(-*left.Drift, grid.cfg.Timescale, timescale)
	// A takeover skips it while the running node still runs (user, 2026-11-24
	// on #2333): drift is not read again on a gapless flow, so an encoder that
	// caught up from a late start fails it with no gap. A feed that reconnects
	// once that node stopped is judged as any restart is.
	s.takeover = left.Takeover != nil && left.Takeover()
	// A catch-up skips it too (#2520, D-2520-10): its first IDR is media the
	// origin listed while the node was down, fetched a downtime late.
	s.catchUp = left.CatchUp != nil && left.CatchUp(idr.ArrivalTS)
	if !s.takeover && !s.catchUp && magnitude(drift-opened) > TicksIn(s.options.driftTolerance(), timescale) {
		s.note("timing: derived the anchor afresh, since the feed's first IDR sits further from the map the "+
			"channel's log left than the drift tolerance",
			"track", s.anchorTrack, "drift", renderTicks(drift, timescale), "opened", renderTicks(opened, timescale),
			"tolerance", s.options.driftTolerance())
		return Anchor{}, false
	}

	// And the IDR opens a position on it, within half a frame of a boundary
	// (cellOf's cut rule): one that does not is a map the stage breaks at that
	// IDR, as it would mid-run, so it is derived at once instead. Restated at
	// that position, where SnapToGrid states a derived one, without moving the
	// map: the Interval's numbering takes over where this run's media begins,
	// not where the log's Interval did.
	cell, off, opens := opensOn(grid, adopted, idr)
	if !opens {
		s.note("timing: derived the anchor afresh, since the feed's first IDR is more than half a frame off "+
			"a position boundary on the map the channel's log left",
			"track", s.anchorTrack, "offBoundary", renderTicks(off, grid.cfg.Timescale))
		return Anchor{}, false
	}
	at := InstantOfSegment(grid.cfg, cell)
	adopted.PTS += grid.TicksSince(at, timescale) - grid.TicksSince(adopted.At, timescale)
	adopted.At = at
	return adopted, true
}

// keptMap is the map the channel's log left (StageOptions.Adopt) on this
// stage's source clock, moved on a TS clock by the whole 2^33 wraps that put
// idr nearest it (adopt).
func (s *stage) keptMap(grid Grid, idr api.MediaUnit) Anchor {
	left, timescale := s.options.Adopt, s.options.SourceTimescale
	kept := Anchor{
		PTS:       -Rescale(-left.Anchor.PTS, grid.cfg.Timescale, timescale),
		Timescale: timescale,
		At:        left.Anchor.At,
	}
	if timescale == MPEG2TSTimescale && !s.options.NoTSFraming {
		drift := kept.GridTime(grid, idr.PTS, timescale) - grid.TicksSince(idr.ArrivalTS, timescale)
		kept.PTS += floorDiv(drift+ptsWrap/2, ptsWrap) * ptsWrap
	}
	return kept
}

// opensOn is the position idr opens on the map kept, by the cut rule
// (cellOf): within half a frame of a boundary. Otherwise it opens none, and
// off is how far it sits past the start of the position it is in.
func opensOn(grid Grid, kept Anchor, idr api.MediaUnit) (cell, off int64, opens bool) {
	t := kept.GridTime(grid, idr.PTS, grid.cfg.Timescale)
	cell = grid.Segment(t)
	switch off = t - grid.PresentationStart(cell); {
	case grid.WithinHalfFrame(grid.PresentationStart(cell+1)-t, grid.cfg.Timescale):
		return cell + 1, off, true
	case grid.WithinHalfFrame(off, grid.cfg.Timescale):
		return cell, off, true
	}
	return cell, off, false
}

// awaitsKeptBoundary is a takeover of a feed whose GOP is shorter than d
// (#2476; user, 2026-11-27): its first IDR can sit inside a position on the map
// the running node keeps, which adopt would refuse and strays would break. So
// the anchoring leg's anchor moves on to its first IDR held that opens a
// position on that map, the reference's or not (#2479), and replay drops the
// GOPs before it (StageEdge), as it drops a partial leading GOP, while the
// running node serves them. It
// reports true while no such IDR is held yet. The wait is bounded by d by
// arrival, since a GOP divides d (decision 2), or by MaxHeld before that,
// where lockGrid gives up: either way adopt derives the anchor afresh as
// before.
func (s *stage) awaitsKeptBoundary(grid Grid) bool {
	left := s.options.Adopt
	if left.Takeover == nil || left.Anchor.At.IsZero() || left.Drift == nil ||
		left.Grid != grid.cfg || !left.Takeover() {
		return false
	}
	for i := s.anchorIndex; i < len(s.held); i++ {
		idr := s.held[i]
		if idr.TrackID != s.anchorTrack || !idr.RandomAccess || idr.ArrivalTS.IsZero() {
			continue
		}
		if _, _, opens := opensOn(grid, s.keptMap(grid, idr), idr); opens {
			s.anchorIndex = i
			return false
		}
	}
	// Held d past the IDR it anchored on by arrival with none: the feed's IDRs
	// keep no position on that map, and adopt says so as it did.
	first, last := s.held[s.anchorIndex].ArrivalTS, s.held[len(s.held)-1].ArrivalTS
	return last.Sub(first) <= ticksDuration(s.options.SegmentDuration, s.options.Timescale)
}

// recordDrift keeps the drift of the IDR an anchor was set on, grid time less
// arrival in the Configuration's timescale, for the log to record with the
// Interval it opens (api.IntervalOpened.Drift): the reading intervalDrift takes
// on that IDR when it is placed, taken here because the Interval is opened
// before it is. None for an IDR with no arrival.
func (s *stage) recordDrift(grid Grid, anchor Anchor, idr api.MediaUnit) {
	s.anchorDrift.on, s.anchorDrift.track, s.anchorDrift.ticks, s.anchorDrift.kept = anchor, idr.TrackID, nil, false
	if idr.ArrivalTS.IsZero() {
		return
	}
	drift := anchor.GridTime(grid, idr.PTS, grid.cfg.Timescale) - grid.TicksSince(idr.ArrivalTS, grid.cfg.Timescale)
	s.anchorDrift.ticks = &drift
}

// remeasured records again the drift of the anchor in force when a same-map
// release (#1421) has read its track's offset under it afresh: a live gap is
// judged from that reading on, so the log records it for a restart to be
// judged from the same one (user, 2026-11-23 on #2260). A fresh pointer, since
// units already placed carry the old one.
func (s *stage) remeasured(unit api.MediaUnit, anchor Anchor) {
	if unit.TrackID != s.anchorDrift.track || anchor != s.anchorDrift.on || s.remeasure.anchor != anchor ||
		s.anchorDrift.ticks == nil {
		return
	}
	drift := anchor.GridTime(s.grid, unit.PTS, s.grid.cfg.Timescale) - s.grid.TicksSince(unit.ArrivalTS, s.grid.cfg.Timescale)
	s.anchorDrift.ticks, s.anchorDrift.kept = &drift, false
}

// judgedFrom is the offset a live gap on track is judged from: its
// intervalDrift, except on a map a restart kept, where the anchoring track is
// judged from the drift the map opened with, as the next restart is (user,
// 2026-11-23 on #2260). Only once the track has a reading: until then it has
// nothing to be late against, kept or not.
func (s *stage) judgedFrom(track api.TrackID) (int64, bool) {
	settled, known := s.intervalDrift[track]
	if !known || !s.anchorDrift.kept || track != s.anchorDrift.track || s.anchor != s.anchorDrift.on {
		return settled, known
	}
	return -Rescale(-*s.anchorDrift.ticks, s.grid.cfg.Timescale, s.tracks[track].Timescale), true
}

// takenOver is whether unit is the first a takeover places on a video track,
// any leg, on the map it kept (#2333; #2551, D-2551-1). It continues the
// running node's track, which that node judged by its one-frame step and never
// on its drift, so it is not judged on the drift adopt skipped either (user,
// 2026-11-24 and 2026-12-05): a reference leg judged so while another leg
// anchored broke the kept map one position off the running node's. Audio is
// still judged (user, 2026-11-24 on #2341): it is what caught #2340's wrong
// map. The units after it are judged as the running node's are.
func (s *stage) takenOver(unit api.MediaUnit) bool {
	_, placed := s.intervalDrift[unit.TrackID]
	return s.takeover && s.anchorDrift.kept && !placed && s.options.Tracks[unit.TrackID].Video &&
		s.anchor == s.anchorDrift.on
}

// catchingUp is whether unit is of a resumed arrival-time channel's catch-up,
// on the map adopt kept (#2520, D-2520-10). Such units are the media the origin
// listed while the node was down, fetched back to back, so they arrive a
// downtime late and their arrival says nothing of the map: they are judged by
// PTS continuity alone (anomalous). A unit that arrived once the catch-up was
// over, or on a map that is no longer the one the log left (a re-anchor clears
// kept, recordDrift), is judged as any unit is.
func (s *stage) catchingUp(unit api.MediaUnit) bool {
	return s.catchUp && s.anchorDrift.kept && s.options.Adopt.CatchUp(unit.ArrivalTS)
}

// driftOn is anchor's recorded drift, and nil for an anchor recordDrift did not
// set (an inherited one, the map a break replaced). The anchor check is for
// api.IntervalOpened.Drift: Sink.recordDrift compares the anchor itself, so for
// an api.IntervalDriftMeasured row the check is redundant.
func (s *stage) driftOn(anchor Anchor) *int64 {
	if anchor != s.anchorDrift.on {
		return nil
	}
	return s.anchorDrift.ticks
}

// onSlot is how far, in source ticks, the anchoring IDR's lattice slot sits
// from its stamp, and false while the frames held cannot tell yet. Each frame
// held after the IDR on its track sits some residual off the IDR's decode time
// plus that many frames. A frame is no whole number of ticks at 59.94 or
// 23.976 fps on 90 kHz, so there k frames are counted exactly and rounded once,
// and residuals are read to the tick that rounding leaves; elsewhere exactly,
// since a map a tick off its slot judges every IDR after it a tick off too.
// Where every frame to the end of the anchoring position agrees, or every frame
// in the rate window (maxRateSteps) where that ends first, the IDR's own stamp
// carries the jitter they share and the slot is their residual (the lowest,
// where they differ by the tick). Fewer cannot tell: a jittered IDR and a run of
// frames after it jittered alike leave the same steps between them, and taking
// those steps moved the map of a feed whose IDR was on its slot (review-1819 r1
// B1 and r2 N1 on #1793). The anchoring IDR always opens a position
// (SnapToGrid), so the position bounds the wait at d less a frame, and the rate
// window is the stage's own deadline for holding units with no grid (invariant
// A1; user, 2026-11-10 on #1793: "Cap at rate window"). Held units count every
// track, so on a wide ladder or behind a late reference leg MaxHeld can come
// first, and there forward gives the wait up and keeps the stamp (lockGrid).
// Only a start waits, and only on a feed whose frames all agree off the IDR's
// stamp; a frame on the lattice or two that disagree decide at once.
// Zero, which leaves the map on the stamp as it was, where every
// residual is zero (the IDR on its slot); where one is more than half a frame
// off (a frame lost between them, a stream off its declared rate), which names
// no slot; where they disagree (a frame after the IDR jittered, whether the
// IDR is or not); and where every stamp held sits on the millisecond and a
// frame does not (a millisecond clock at 30, 29.97 or 59.94 fps), whose stamps
// are the quantiser's and say nothing of the slot.
func onSlot(g Grid, held []api.MediaUnit, track api.TrackID, sourceTimescale int64) (int64, bool) {
	frame, err := g.frameDuration()
	if err != nil {
		return 0, true
	}
	ticks, per := frame*sourceTimescale, g.cfg.Timescale // a frame is ticks/per source ticks
	if quantum := TicksIn(timestampQuantisation, sourceTimescale); quantum > 1 && ticks%(quantum*per) != 0 &&
		!slices.ContainsFunc(held, func(u api.MediaUnit) bool { return u.DTS%quantum != 0 }) {
		return 0, true
	}
	tick := min(1, ticks%per) // the residual rounding leaves, or none
	position, _, _ := g.framesPerSegment()
	window := min(position-1, maxRateSteps) // the frames after the IDR that must agree
	var frames, lo, hi int64
	for _, u := range held[1:] {
		if u.TrackID != track {
			continue
		}
		frames++
		r := u.DTS - held[0].DTS - (2*frames*ticks+per)/(2*per)
		if !g.WithinHalfFrame(r, sourceTimescale) {
			return 0, true
		}
		if frames == 1 {
			lo, hi = r, r
		}
		lo, hi = min(lo, r), max(hi, r)
	}
	switch {
	case lo >= -tick && hi <= tick, hi-lo > tick:
		return 0, true
	case frames < window:
		return 0, false
	}
	return lo, true
}

// regrid builds the grid a frame rate defines, and the per-track restatement of
// it every placed unit is measured against.
//
// It is one builder and not two on purpose. A settled rate change has to
// produce a grid the same way the first lock does — the same api.GridConfig
// fields, the same refusal for a rate the timescale cannot express, the same
// per-track derivation — and the only difference between the two callers is
// which rate they hand it. A second builder is a second place for a
// Configuration's grid to be computed slightly differently, which is what
// TIME-1's "the grid is immutable arithmetic" cannot survive.
func (s *stage) regrid(rate api.Rational) (Grid, map[api.TrackID]TrackGrid, error) {
	grid, err := NewGrid(api.GridConfig{
		SegmentDuration:   s.options.SegmentDuration,
		Timescale:         s.options.Timescale,
		FrameRate:         rate,
		AvailabilityStart: s.options.AvailabilityStart,
	}, s.options.ChunkDuration)
	if err != nil {
		return Grid{}, nil, err
	}

	tracks := make(map[api.TrackID]TrackGrid, len(s.options.Tracks))
	for id, track := range s.options.Tracks {
		trackGrid, trackErr := grid.Track(s.trackTimescale(track))
		if trackErr != nil {
			return Grid{}, nil, trackErr
		}
		tracks[id] = trackGrid
	}
	return grid, tracks, nil
}

// refuseGrid reports a grid the stream asked for and NewGrid would not build.
//
// It exists because both regrid callers used to drop that error, and dropping it
// tells the operator something true about a state the node is not in. On the
// discovered-rate path the channel then stopped saying it "held N units without
// the stream stating a grid" — but the stream had stated one, precisely, and it
// was refused; on the settled-rate path the Configuration change simply did not
// happen, with no error, no log and no counter. NewGrid's refusal is the only
// sentence that names the duration to type back in (#189), so it is what goes
// out, verbatim.
//
// Said once. Both callers run per unit while the stage is still holding — bounded
// by MaxHeld and by maxSuspect respectively — and the refusal does not change
// between two units of the same rate, so repeating it would bury it under its own
// copies. A *different* refusal is a different fact and is said once too: not
// again each time the stream turns back to it (#1467: 500/17 and 1000/33 in
// turn, 102 lines).
func (s *stage) refuseGrid(rate api.Rational, err error) {
	s.gridRefusal, s.refusedRate = err, rate
	if s.refusalsSaid[err.Error()] {
		return
	}
	if s.refusalsSaid == nil {
		s.refusalsSaid = map[string]bool{}
	}
	s.refusalsSaid[err.Error()] = true
	s.log("timing: the frame rate the stream states needs a segment duration this channel "+
		"does not have, so no grid is built and the rate is not adopted",
		"rate", fmt.Sprintf("%d/%d", rate.Num, rate.Den),
		"refused", err.Error())
}

// inherit establishes the anchor from the encoder's own timeline, on the unit
// the latch just picked (InheritTimeline).
//
// It is observeRate's last three lines and nothing else: the grid and the
// per-track restatement of it already exist, so the only thing missing is the
// map from the encoder's timestamps onto them. A unit the constructor refuses
// un-latches rather than failing the channel — a fragment boundary off the grid
// is refused at the door (ingest.RefusedOffGrid), so what reaches here is a
// producer that never went through one, and the honest answer is to keep holding
// until a unit that *can* anchor arrives. MaxHeld bounds that wait exactly as it
// bounds the wait for a rate.
func (s *stage) inherit(unit api.MediaUnit) {
	anchor, err := InheritTimeline(s.grid, unit, s.options.SourceTimescale)
	if err != nil {
		s.anchorIndex, s.anchored = -1, false
		return
	}
	s.anchor = anchor
}

// maxArrivalGap is how long a track may deliver nothing before the run across
// that silence stops being evidence about its encoder's cadence.
//
// One segment, and it is the grid's own d rather than a constant because what
// it has to separate is "this track is delivering" from "this track is not". A
// video track on air delivers at the frame rate — 40 ms apart at 25 fps — and
// an audio track more often still, so a whole segment of silence is one to two
// orders of magnitude past anything a healthy feed does, while every outage
// worth calling one passes it inside one position. A capture replayed at socket
// speed arrives *faster* than real time, so the bound is slack there rather than
// tight (TestABurstDeliveredFeedIsNotADiscontinuity).
//
// It is read off the *declaration* and not off the built grid, so it applies
// from the first unit. observeGOP runs during the held phase too — a stage
// estimating its rate is still measuring a cadence, and an outage that lands
// before the first grid is built would otherwise lock its own period with
// nothing to stop it. newStage refuses a non-positive SegmentDuration, so this
// is always a real bound.
func (s *stage) maxArrivalGap() time.Duration {
	return ticksDuration(s.options.SegmentDuration, s.options.Timescale)
}
