package timing

import (
	"context"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// maxGOPSteps bounds how long the stage keeps looking for two agreeing IDR
// cadences. Past this many random-access points a feed whose cadence never repeats
// has no cadence to divide d by, and the check that would have used it stays quiet
// rather than failing a channel on a number nobody established.
const maxGOPSteps = 8

// cadence is one track's IDR-cadence detection. It is the same shape as the frame
// rate's, for the same reason: one observation is not a cadence. A stray
// random-access point produces a short step followed by the remainder, and the two
// disagree, so nothing is locked — which is the safe direction, because a channel
// must never be failed on a cadence that was never established. A *regular*
// mid-GOP IDR is a different matter: its steps do agree, and the cadence they
// agree on is the real one, since a segment boundary may land on any genuine
// random-access point.
type cadence struct {
	lastIDRPTS int64
	haveIDR    bool
	step       int64
	measured   int64 // step as a cadence in the grid's timescale, in frames when it fits (observeGOP)
	frames     int64 // the units that arrived in the step measured is
	arrived    int64 // the units that arrived in the last step, whatever it measured (misplaced)
	steps      int

	// torn is set when the step to the next random-access point spans frames
	// that never arrived, so it measures the outage rather than the encoder
	// (#73). Three things set it: the demux reporting a transport break, a gap
	// in this track's own arrivals — see lastArrival — and a step longer than
	// the frames that arrived inside it — see since.
	torn bool

	// lastArrival is when this track last delivered anything, and it is the
	// second half of #73's defence.
	//
	// **Why the demux's flag is not enough.** Over MPEG-2 transport stream that
	// flag comes from the continuity counter, which is four bits: a cut that
	// loses a multiple of sixteen payload packets on a PID advances the counter
	// exactly as an unbroken stream would, and the break is invisible. It is not
	// a rare corner either — measured on the hysteresis lane's own 6 s cuts, the
	// break was seen on three of three cuts for every PSI and audio PID and on
	// **one of three** for the video PID that decides this check, twice in one
	// run. Two consecutive misses lock the outage's period as the cadence, and
	// since the lane's period is 8 s against a 2 s grid, GOPDividesSegment then
	// fails the channel permanently. That is #73 reaching the same end by a
	// route its own fix does not cover.
	//
	// **Why an arrival gap is the right second signal, when PTS alone is not.**
	// A free-running encoder that the node stopped hearing for six seconds hands
	// back an 8 s PTS step, and an encoder that genuinely emits an IDR every
	// eight seconds hands back the same 8 s step: the two are indistinguishable
	// from timestamps. They are not indistinguishable from *arrivals*. In the
	// second case units keep arriving throughout at the frame rate; in the first
	// nothing arrives at all for six seconds, because the media that would have
	// arrived is the media that was lost. So a gap in a track's own arrivals is
	// exactly the evidence the timestamps cannot carry, and it is available on
	// every transport rather than only on the ones with a continuity counter.
	lastArrival time.Time

	// since is how many of this track's units have arrived since its last
	// random-access point, that point included, and it is the third signal. A
	// cut shorter than d leaves no arrival gap lastArrival can see, and over TS
	// its break may go unflagged too; if such cuts land on alternate IDRs, the
	// survivors sit twice the cadence apart, twice, and that re-locked a running
	// channel's 2 s GOP as 4 s, which checkGOP then refuses for good (#1168).
	// What those steps cannot hide is that they span more frames than arrived:
	// an IDR-to-IDR step is since frames, so one longer than that by half a
	// frame or more measures the loss and not the encoder.
	since int64

	// gop is the locked cadence in the grid's timescale, or 0.
	gop int64

	// exact is set once one of this track's stamps is no multiple of the
	// timestamp quantum: its clock is not cut to it (misplaced, #2028).
	exact bool
}

// observeGOP measures one track's IDR cadence, once.
//
// It runs on every video unit, before and after the grid exists, because the two
// random-access points it needs may straddle the moment the grid was built — the
// grid needs one IDR and two agreeing frame steps, which is typically a few frames
// in, and the second IDR is a whole GOP later.
//
// The cadence is measured on presentation timestamps rather than on arrival
// instants: a GOP is a property of the bitstream, and network jitter would make an
// arrival-measured cadence disagree with itself on every step.
//
// Presentation rather than *decode* timestamps is the other half of that choice,
// and it is stated because the measurements around it were wrong for a reason that
// does not reach this one. A reordering encoder holds the presentation clock a
// fixed number of frames ahead of the decode clock, and this step is a difference
// between two frames of the same kind, so that offset cancels: an IDR-to-IDR PTS
// step is the GOP duration exactly, as an IDR-to-IDR DTS step is. Which of two
// equal numbers to take is settled by what it is compared against —
// GOPDividesSegment weighs this against d, and d measures presentation time.
//
// The assumption is a *constant* reorder delay, which is what an encoder holding
// one B-frame structure gives. A stream that changed structure mid-run would make
// one step disagree, which locks nothing, which is this detector's safe direction.
func (s *stage) observeGOP(unit api.MediaUnit) {
	if s.cadences == nil {
		s.cadences = map[api.TrackID]*cadence{}
	}
	c, tracked := s.cadences[unit.TrackID]
	if !tracked {
		c = &cadence{}
		s.cadences[unit.TrackID] = c
	}
	if unit.Discontinuity {
		c.torn = true
	}
	if quantum := TicksIn(timestampQuantisation, s.options.SourceTimescale); quantum > 1 && unit.PTS%quantum != 0 {
		c.exact = true
	}
	// A gap in this track's own arrivals is media that never came, whatever the
	// transport said about it — see cadence.lastArrival.
	if !unit.ArrivalTS.IsZero() {
		if !c.lastArrival.IsZero() && unit.ArrivalTS.Sub(c.lastArrival) > s.maxArrivalGap() {
			c.torn = true
		}
		c.lastArrival = unit.ArrivalTS
	}
	if !unit.RandomAccess {
		c.since++
		return
	}
	// The step that ends here in frames (#1392, decision 30): the frames that
	// arrived in it times the grid's frame duration, when the step is within half
	// a frame of that, the cut rule's own threshold. Counted so, a whole-
	// millisecond jitter (#1255) cannot lock a cadence a millisecond off, which
	// PKG-6 would refuse. A step that does not fit (no grid yet, frames lost in
	// it, or a leg at another rate than the grid's) is taken in ticks as before.
	var counted int64
	if c.haveIDR && s.built {
		if frame, err := s.grid.frameDuration(); err == nil && s.grid.WithinHalfFrame(
			Rescale(unit.PTS-c.lastIDRPTS, s.options.SourceTimescale, s.options.Timescale)-c.since*frame,
			s.options.Timescale) {
			counted = c.since * frame
		}
	}
	// The frames the step that ends here spans that never arrived — see
	// cadence.since. Read off this track's own frame duration on the same clock
	// as the step (unitStep); unknown before anything is placed, when the gate
	// stays open as it always was. A step counted in frames has none.
	if frame := s.unitStep[unit.TrackID]; counted == 0 && c.haveIDR && frame > 0 &&
		unit.PTS-c.lastIDRPTS > c.since*frame+frame/2 {
		c.torn = true
	}
	frames := c.since
	c.since = 1
	c.arrived = 0
	if c.haveIDR {
		c.arrived = frames
	}

	if c.gop == 0 && c.steps >= maxGOPSteps {
		// Nothing was ever established and the search is over: the check that
		// would have used a cadence stays quiet rather than failing a channel on
		// a number nobody established.
		return
	}
	if !c.haveIDR || c.torn {
		// The first IDR seen, or the first after a transport break: either
		// way the interval that ends here is not the encoder's, so the
		// measurement starts over from this point. A periodic outage would
		// otherwise put the surviving IDRs its own period apart, twice, and
		// lock that as the cadence — which is how a 6 s off / 2 s on relay
		// failed a channel for an 8 s GOP (#73).
		c.lastIDRPTS, c.haveIDR, c.torn, c.step, c.measured = unit.PTS, true, false, 0, 0
		return
	}

	step := unit.PTS - c.lastIDRPTS
	c.lastIDRPTS = unit.PTS
	if step <= 0 {
		// A repeated or reordered random-access timestamp says nothing about the
		// cadence.
		return
	}

	gop := Rescale(step, s.options.SourceTimescale, s.options.Timescale)
	if counted > 0 {
		gop = counted
	}
	c.steps++
	agreed := gop == c.measured
	c.step, c.measured, c.frames = step, gop, frames
	if !agreed {
		return
	}

	switch {
	case c.gop == 0:
		c.gop = gop
	case gop != c.gop:
		// Once per change, with both cadences and as durations rather than as
		// tick counts, which is how align.go renders one to an operator. It is a
		// warning and not a fault: PKG-6's check is whether d is a multiple of
		// the cadence, and that is GOPDividesSegment's to fail on — what this
		// says is that the number that check reads has moved, which nothing
		// otherwise reports.
		//
		// After the torn gate above and not before it, which is the whole of
		// #73 staying closed: a cadence measured across a transport break is
		// the outage's period and not the encoder's. A 6 s off / 2 s on relay
		// put the surviving IDRs 8 s apart, twice, and locked that as an 8 s
		// GOP; with this warning added and that gate removed it would report a
		// cadence change on every outage instead.
		s.log("timing: the encoder's IDR cadence changed",
			"track", unit.TrackID,
			"from", renderTicks(c.gop, s.options.Timescale),
			"to", renderTicks(gop, s.options.Timescale))
		c.gop = gop
	}
}

// gopOf is a track's locked cadence, or 0 while it has none.
func (s *stage) gopOf(track api.TrackID) int64 {
	if c, tracked := s.cadences[track]; tracked {
		return c.gop
	}
	return 0
}

// misplaced reports whether a video IDR the anchor in force places is off
// the boundary its cadence should open (#1073, #1077, the user's decisions of
// 2026-10-15): the first IDR of a position that opened on a non-sync unit,
// after a position that opened on a sync one, and off the anchor's GOP
// lattice. That is a run whose IDRs the anchor no longer lands on boundaries:
// a step concealed inside the drift tolerance that is not a whole number of
// GOPs, or an encoder restarted on the wall clock after an outage. Left on
// the anchor, every later position opens on the previous GOP's last frames,
// which the packager drops whole (loseHead), for as long as the run lasts.
//
// Each clause keeps a cause that is not this out. A scene-cut IDR sits
// mid-position too, but its position opened on the cadence's IDR, on the
// boundary. A lost head IDR opens its position on a non-sync unit, and the
// position holds no other IDR or, at a GOP shorter than d, one still on the
// lattice: frames that never came move no IDR. A position after one that
// already opened off a sync unit is a run this rule has had its one IDR for
// (a cadence that stopped dividing d, say), not a new one, unless no IDR
// landed in that one: a step back whose next IDR jitter put within half a
// frame of its boundary lost the position before it, and opened its own on
// time with no IDR in the lost one, so the next IDR of that run, mid-position
// where a scene cut sits, is its first when it comes one cadence after its
// position's IDR, to within half a frame (#1384). Nor is it one while the
// locked cadence divides d, which the lattice test below then decides alone:
// a one-frame late step whose next IDR jitter put
// back to half a frame late opens that IDR's position on the frame before it,
// and the IDR, on the lattice to within half a frame, passes here, so every
// later position followed one that opened off a sync unit (review r1 B1 on
// #1408). Nor is a position's first IDR always the run's: at a GOP shorter
// than d, a step past half a frame, either way, whose next IDR jitter put onto
// the lattice lost the position that IDR then sits in, and the cadence's IDR
// after it, in the same position, is the first off the lattice. It is judged
// when it comes one cadence after the position's first IDR, to within half a
// frame (#1410); a scene cut comes off the cadence. A cadence that does not
// divide d keeps both refusals. A step of a
// whole number of GOPs, and a 33-bit wrap (unwrap), leave every IDR on a
// boundary. Before a
// cadence locks, a step in the first GOPs being what keeps two IDR steps from
// agreeing (#1401), an IDR that came d's frames after the track's last is
// judged on d's lattice: the encoder counted a GOP of d whatever its
// timestamps say (#1392). A feed whose IDRs keep no count of d's frames
// stays unjudged, as it was.
//
// A position whose first unit came a gap after the track's last is either a
// lost head IDR or a step that landed on the position's first frame. Frames
// that never came move no IDR, so a lost head IDR's position holds the
// cadence's IDRs on the lattice, and any other IDR in it is a scene cut: re-
// anchored on one, the cadence's IDRs then missed the new boundaries and
// re-anchored again (review B4 on #1079). A step moves every timestamp after
// it by the gap, so the cadence's IDR sits the gap past the lattice. That is
// the test: the first IDR re-anchors only if moving it back by the gap puts
// it on the lattice. A lost head IDR's position that holds neither leaves the
// next position to decide, which a step later in it then opens off a sync
// unit. A transport's loss flag changes none of this: the timestamps decide,
// flagged or not (#1062).
//
// Neither tolerance applies to an IDR exactly one locked cadence after the
// track's last, off the lattice: that one sat as far off it, so the run
// stepped (#1097). A backward step of less than a frame puts each IDR in the
// tail of the position before its boundary, and the next opens on the frame
// after it. Under half a frame the lattice's rounding read every such IDR as
// on it, and above half the step's own short interval, then the smallest in
// the window noteOpening reads the frame from, read the opener as a lost head
// IDR's gap until it left the window: every later position was lost, or six
// were. The window's median does not see that interval, so the step's next
// IDR is off the lattice whatever its jitter (#1384). Frames that never came
// move no IDR. Jitter at tick resolution moves each IDR on its own, so the
// step between two never equals the cadence. On
// a millisecond clock (the RTMP doors) two IDRs in a row often share an
// offset, and this re-anchors on them. The gate above lets that happen only on
// a position the anchor has already lost, and measured, it loses fewer
// positions than leaving the anchor in place did (review of #1101).
//
// It judges the timeline, not who may act on it: only the reference leg's
// misplaced IDR moves the map (realign, #1262), so no sibling is consulted.
func (s *stage) misplaced(unit api.MediaUnit, trackGrid TrackGrid) bool {
	opened := s.openings[unit.TrackID]
	frame := s.unitStep[unit.TrackID]
	cadence := s.cadences[unit.TrackID]
	gop := Rescale(s.gopOf(unit.TrackID), s.options.Timescale, s.options.SourceTimescale)
	if gop <= 0 && cadence != nil && cadence.arrived > 0 && s.built {
		if fd, err := s.grid.frameDuration(); err == nil && cadence.arrived*fd == s.options.SegmentDuration {
			gop, _ = s.segmentTicks()
		}
	}
	if !unit.RandomAccess || opened == nil || opened.count < 2 || s.options.InheritedTimeline ||
		unit.ArrivalTS.IsZero() || frame <= 0 || gop <= 0 {
		return false
	}
	anchor := s.anchorFor(unit.TrackID)
	segment := s.cellOf(unit, trackGrid, anchor)
	lost := !opened.previous.sync && opened.previous.gap == 0
	// An IDR whose step from the track's last came in one cadence's frames is
	// the cadence's, and no frame was lost in that step (#1392's count). Read
	// off the stamps alone, the step carries both IDRs' jitter and the clock's
	// cut: a millisecond clock took one under half a frame past it, and its
	// median step read the frame after a step's IDR, jittered back, as a lost
	// head IDR's gap (#1472). A step the same clock tore (observeGOP's
	// since, read off the last stamped step) leaves no last IDR but the count.
	fd, err := s.grid.frameDuration()
	counted := err == nil && cadence.gop > 0 && cadence.arrived*fd == cadence.gop
	gap, last := opened.current.gap, unit.PTS-cadence.step
	if counted && cadence.step > 0 && last < opened.current.pts {
		gap = 0
	}
	afterOwn := counted && (cadence.step == 0 || last == opened.current.pts) || cadence.gop > 0 && s.grid.WithinHalfFrame(
		Rescale(unit.PTS-opened.current.pts, s.options.SourceTimescale, s.options.Timescale)-cadence.gop, s.options.Timescale)
	unclaimed := opened.current.sync && lost && !opened.previous.idr && afterOwn
	again := !opened.current.idr && lost && opened.previous.idr && cadence.gop > 0 &&
		s.options.SegmentDuration%cadence.gop == 0
	next := opened.current.idr && !opened.current.sync && cadence.gop > 0 &&
		s.options.SegmentDuration%cadence.gop == 0 && afterOwn
	if segment != opened.current.segment || !unclaimed && (opened.current.idr && !next || lost && !again) {
		return false
	}
	if gap != 0 {
		frame = opened.current.frame
	}
	// Half a frame is the cut rule's (Grid.WithinHalfFrame) to a tick: Rescale
	// floors the offset, so at 23.976 and 59.94 an IDR exactly 1,877 (751)
	// ticks early reads as on the lattice where cellOf puts it in the position
	// before, an offset a millisecond clock cannot stamp. Half the track's
	// stamped step read one 1,890 ticks off as on it at 23.976 on a rounded
	// millisecond clock (3,780 / 2), so every later position was lost (#1700).
	// A lost head IDR's gap keeps the median step it was measured with.
	//
	// On a clock cut to the quantum an IDR up to a quantum past half a frame
	// may have been within it before the cut, and its decode step from the
	// frame before says whose offset it is. Within half a frame of one frame,
	// re-anchored on it the run's later IDRs sit within half a frame of it,
	// as #1700's did; past it, the offset is the IDR's own jitter, which the
	// uncut stamp read as on the lattice, and re-anchored on it every later IDR
	// sat past half a frame off the new anchor, and one more position was lost
	// (#2028).
	//
	// Only where half a frame is no whole number of quanta can the cut carry
	// an offset across it (at 25 or 50 fps on 90 kHz it cannot, and an exact
	// clock there reads as cut), and only where the run sat off the lattice
	// before the IDR's own step, so a step that starts at the IDR is judged as
	// before (review of #2041).
	quantum := TicksIn(timestampQuantisation, s.options.SourceTimescale)
	within := func(off int64) bool {
		return s.grid.WithinHalfFrame(Rescale(off, s.options.SourceTimescale, s.options.Timescale), s.options.Timescale)
	}
	offset := func(pts, gop int64) int64 {
		r := pts % gop
		return min(magnitude(r), gop-magnitude(r))
	}
	ticks := Rescale(fd, s.options.Timescale, s.options.SourceTimescale)
	prior, placed := s.lastPlaced[unit.TrackID]
	own := unit.DTS - prior - ticks
	alone := placed && quantum > 1 && err == nil && ticks%(2*quantum) != 0 && !cadence.exact &&
		!within(magnitude(own)) && !within(offset(unit.PTS-anchor.PTS-own, gop))
	onLattice := func(pts, gop int64) bool {
		off := offset(pts, gop)
		if gap == 0 {
			return within(off) || alone && within(off-quantum)
		}
		return 2*off <= frame
	}
	repeats := (unit.PTS-anchor.PTS)%gop != 0 && cadence.step > 0 &&
		Rescale(cadence.step, s.options.SourceTimescale, s.options.Timescale) == cadence.gop
	return repeats || !onLattice(unit.PTS-anchor.PTS, gop) &&
		(gap == 0 || onLattice(unit.PTS-anchor.PTS-gap, gop))
}

// realign re-anchors the channel on an IDR misplaced found, or one judge read as
// a jump, which opens the new Interval. Its timeline continues, so nothing is
// set aside as the closed Interval's tail. For misplaced's IDR (or strays') its
// own position is the cost: its first units reached the packager on the old
// anchor, off a sync sample, so the packager has already given that position
// up, and an IDR that lands in it is dropped with it; a judged IDR was held
// before its position opened, so it costs none. One that arrived late by more
// than the tolerance lands in none of it: it opens the position after the one
// the anchor in force maps it to, as a return late by less than the tolerance
// does, since snapped from its arrival the map took on its lateness
// (breakAnchor, #2099). Every later position opens on its IDR again. When no
// anchor can be snapped from it, it is placed as before.
//
// Only the reference leg's IDR moves the map (#1262, decision O1 of
// 2026-10-28). Another leg's is placed on the anchor in force, judged first or
// last, and its baseline is measured again from it, so a step inside the band
// is not judged again at every later IDR; one outside the band is band's.
func (s *stage) realign(ctx context.Context, unit api.MediaUnit, judged bool, out chan<- GridUnit) bool {
	if unit.TrackID != s.reference {
		delete(s.baseline, unit.TrackID)
		_, alive := s.place(ctx, unit, out)
		return alive
	}
	if s.suspect == nil {
		s.suspect = map[api.TrackID]*suspicion{}
	}
	s.suspect[unit.TrackID] = &suspicion{held: []api.MediaUnit{unit}, misplaced: true, judged: judged}
	if s.reanchor(ctx, unit.TrackID, CauseTimeline, out) {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	s.take(unit.TrackID)
	_, alive := s.place(ctx, unit, out)
	return alive
}

// noteOpening records a video unit placed in segment against its track's
// openings (misplaced). It runs before placedOn, so the track's last placed
// decode time and frame step are still the ones before this unit.
func (s *stage) noteOpening(unit api.MediaUnit, segment int64) {
	if !s.options.Tracks[unit.TrackID].Video {
		return
	}
	if s.openings == nil {
		s.openings = map[api.TrackID]*openings{}
	}
	opened, known := s.openings[unit.TrackID]
	if !known {
		opened = &openings{}
		s.openings[unit.TrackID] = opened
	}
	switch {
	case opened.count == 0 || segment > opened.current.segment:
		last, placed := s.lastPlaced[unit.TrackID]
		// The frame step is the median of the track's recent window, not
		// unitStep: a frame lost just before the opener widens the last step,
		// and read as the frame it hid a lost head IDR's gap (review B6 on
		// #1079: f298 and f300 lost read a gap of 0). Nor the smallest: a step
		// back by more than half a frame shortens one step below half a frame,
		// and read as the frame it made the next opener a lost head IDR's gap
		// for as long as it stayed in the window (#1384).
		var steps []int64
		for i := 1; i < len(s.placedDTS[unit.TrackID]); i++ {
			if step := s.placedDTS[unit.TrackID][i] - s.placedDTS[unit.TrackID][i-1]; step > 0 {
				steps = append(steps, step)
			}
		}
		var frame int64
		if len(steps) > 0 {
			slices.Sort(steps)
			frame = steps[len(steps)/2]
		}
		opened.previous = opened.current
		opened.current = opening{segment: segment, sync: unit.RandomAccess, idr: unit.RandomAccess, pts: unit.PTS}
		if gap := unit.DTS - last - frame; !unit.RandomAccess && placed && frame > 0 && 2*gap > frame {
			opened.current.gap, opened.current.frame = gap, frame
		}
		opened.count++
	case segment == opened.current.segment && unit.RandomAccess:
		if !opened.current.idr {
			opened.current.pts = unit.PTS
		}
		opened.current.idr = true
	}
}
