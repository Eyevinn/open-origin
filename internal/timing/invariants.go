package timing

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The stage's state invariants, groups A to E (epic #1683, tasks #1676 and #1677):
// statements about the fields of stage that hold after every unit forward
// takes, judged by violated. The IDs and their wording are
// docs/timing/invariants.md's (PR #1673); the production call site, its
// counter and its WARN are #1678's. Every bound read here is the stage's own:
// suspectBound, the grid, the lip-sync bound max(20 ms, half a frame).
// D, conservation, reads no bound: the stage counts each unit it declines
// (counted) and the caller each unit it forwards.
//
// Several of the nineteen judge the output against the state, or the state
// against what it was (A2, A4, A5, B1–B4, C2, D1, E1, E2), and the stage keeps
// no record of either, so the caller does: a watch is what it saw go into and
// leave the stage, and what the state was, up to the last check. violated reads the
// stage and the watch and writes neither; watched is the next watch, also
// writing nothing on the stage.

// invariantIDs is every invariant violated judges, in the document's order.
var invariantIDs = []string{
	"A1", "A2", "A3", "A4", "A5",
	"B1", "B2", "B3", "B4", "B5", "B6",
	"C1", "C2", "C3", "C4",
	"D1", "D2",
	"E1", "E2",
}

// invariantClauses are the clauses violated keys apart from their invariant's
// ID, each red at HEAD on shapes where the invariant's other clauses still
// have to be judged: an expected-red class listed under one excuses that
// clause alone (review r1 of PR #1707). B1's repeated decode time is #1702's;
// A1's stage holding units with no grid is #1680 F1's.
var invariantClauses = []string{"A1 no grid", "B1 repeat"}

// watch is what a caller saw of a stage up to one check: the units it emitted
// since the check before (emitted), and the history the invariants that judge
// the output read.
type watch struct {
	// emitted is every unit that left the stage since the last check, in order.
	emitted []GridUnit

	// in is every unit on a declared track forwarded to the stage, and out
	// every unit emitted before the last check (D1).
	in, out int

	// The state at the last check. breaks is the stage's: an anchor is the
	// one at the last check only if it is equal and no break came between, as
	// a replay snapped to the anchor in force builds an equal one (#1821).
	anchor        Anchor
	breaks        int
	trackAnchors  map[api.TrackID]Anchor
	intervalDrift map[api.TrackID]int64
	boundaryOwed  map[api.TrackID]bool

	// waited is the reference's IDR held within the start wait at some check
	// (A4): the held units are gone once the grid replays them.
	waited bool

	// last is each track's last emitted unit; placed, every track that has
	// placed a unit (emitted or queued by the pacer); boundaries, how many
	// emitted units carried an Interval Boundary; overridden, whether a track
	// override was ever in force; on, every track an emitted unit carried the
	// anchor in force (anchor) on. Each is bounded by the declared tracks, so a
	// check costs the same on a channel's first unit and its billionth.
	last       map[api.TrackID]GridUnit
	placed     map[api.TrackID]bool
	boundaries int
	overridden bool
	on         map[api.TrackID]bool

	// steps is each track's decode times on the anchor of its last emitted
	// unit, E1's domain (stepBack).
	steps map[api.TrackID]decoded

	// queued is the units the pacer held of each track at the last check, and
	// stale those of them the stage placed before its last break (replaced).
	queued, stale map[api.TrackID]map[heldUnit]bool
}

// heldUnit tells a unit the pacer held apart from one placed after it.
type heldUnit struct {
	pts, dts int64
	arrival  time.Time
}

func held(u api.MediaUnit) heldUnit { return heldUnit{u.PTS, u.DTS, u.ArrivalTS} }

// replaced is track t's units the stage placed before its last break, on the
// anchor that break replaced, though that anchor may equal the one in force
// (#1888): all the pacer held at w if the stage broke since, and what was
// stale then if not. A unit the break discarded or the pacer refused never
// goes out, so a unit placed after the break is never among them.
func (s *stage) replaced(w watch, t api.TrackID) map[heldUnit]bool {
	if s.breaks != w.breaks {
		return w.queued[t]
	}
	return w.stale[t]
}

// onAnchor says whether gu, emitted since w, went out on the anchor in force: a
// unit placed before the break went out on the one it replaced, unless the
// break re-placed it with its Boundary (replaceCarried).
func (s *stage) onAnchor(w watch, gu GridUnit) bool {
	return gu.Anchor == s.anchor && (gu.Boundary || !s.replaced(w, gu.Unit.TrackID)[held(gu.Unit)])
}

// decoded is what E1's domain reads of one track's emitted units on one anchor:
// the newest decode time emitted on it (high, on high.Anchor), and whether the
// last unit folded in decodes behind it (back).
type decoded struct {
	high GridUnit
	back bool
}

// newWatch is the watch of a stage nothing has been forwarded to.
func newWatch() watch {
	return watch{last: map[api.TrackID]GridUnit{}, placed: map[api.TrackID]bool{}, on: map[api.TrackID]bool{},
		steps: map[api.TrackID]decoded{}}
}

// watched is w with what this check saw folded in, for the next check. It
// reads the stage and copies what it keeps; it writes nothing on it.
func (s *stage) watched(w watch) watch {
	next := watch{
		anchor:        s.anchor,
		breaks:        s.breaks,
		trackAnchors:  maps.Clone(s.trackAnchors),
		intervalDrift: maps.Clone(s.intervalDrift),
		boundaryOwed:  map[api.TrackID]bool{},
		in:            w.in,
		out:           w.out + len(w.emitted),
		last:          maps.Clone(w.last),
		placed:        maps.Clone(w.placed),
		boundaries:    w.boundaries,
		overridden:    w.overridden || len(s.trackAnchors) > 0,
		waited:        w.waited || s.referenceWaited() >= 0,
		on:            map[api.TrackID]bool{},
		steps:         maps.Clone(w.steps),
		queued:        map[api.TrackID]map[heldUnit]bool{},
		stale:         map[api.TrackID]map[heldUnit]bool{},
	}
	if s.anchor == w.anchor && s.breaks == w.breaks {
		maps.Copy(next.on, w.on)
	}
	for t, owed := range s.boundaryOwed {
		next.boundaryOwed[t] = owed.interval
	}
	for _, gu := range w.emitted {
		t := gu.Unit.TrackID
		next.last[t], next.placed[t] = gu, true
		next.steps[t] = stepBack(next.steps[t], gu)
		if gu.Boundary {
			next.boundaries++
		}
		if s.onAnchor(w, gu) {
			next.on[t] = true
		}
	}
	for t, queue := range s.paced {
		if len(queue) > 0 {
			next.placed[t] = true
			next.queued[t], next.stale[t] = map[heldUnit]bool{}, map[heldUnit]bool{}
			for _, waiting := range queue {
				u := held(waiting.unit.Unit)
				next.queued[t][u], next.stale[t][u] = true, s.replaced(w, t)[u]
			}
		}
	}
	return next
}

// violated is every invariant the stage's state breaks against w, each as
// "KEY: what broke", KEY the invariant's ID or one of invariantClauses; none
// when all hold. It is pure:
// it reads the stage (its options are the option vector it is judged under)
// and w, and writes neither.
func (s *stage) violated(w watch) []string {
	var out []string
	broke := func(id, format string, args ...any) {
		out = append(out, id+": "+fmt.Sprintf(format, args...))
	}
	video := func(t api.TrackID) bool { return s.options.Tracks[t].Video }
	inForce := s.anchor != (Anchor{})

	// A1: an anchor in force has a grid of whole frames per d, at a broadcast
	// rate or the declared one (TIME-1, TIME-9; #1467's class).
	//
	// A1 no grid: once the anchoring track has run the rate window
	// (maxRateSteps steps since its IDR, the start wait's included), the stage holds no units
	// without a grid, unless the rate it refused is a broadcast rate, whose d
	// the MaxHeld fault names (#1467's capture; #1680 F1). The window is the
	// stage's own deadline: at its last step observeRate fits, falls back or
	// refuses.
	detection := s.rates[s.anchorTrack]
	if inForce && !s.built {
		broke("A1", "an anchor is in force with no grid built")
	} else if inForce {
		rate := s.grid.Config().FrameRate
		frame, err := s.grid.frameDuration()
		switch {
		case err != nil || frame <= 0 || s.options.SegmentDuration%frame != 0:
			broke("A1", "d = %d is no whole number of frames at %d/%d", s.options.SegmentDuration, rate.Num, rate.Den)
		case !isBroadcastRate(rate) && rate != s.options.FrameRate:
			broke("A1", "the grid's rate %d/%d is no broadcast rate and was not declared", rate.Num, rate.Den)
		}
	} else if s.anchored && !s.built && detection != nil && detection.steps >= maxRateSteps && len(s.held) > 0 &&
		(s.gridRefusal == nil || !isBroadcastRate(s.refusedRate)) {
		broke("A1 no grid", "%s has taken %d steps since the anchoring IDR, past the rate window of %d, "+
			"and %d units are held with no grid", s.anchorTrack, detection.steps, maxRateSteps, len(s.held))
	}

	// A2: the anchor moves only with a Boundary: every track owes one on the
	// new anchor, or one went out on it (on state; #1482).
	if w.anchor != (Anchor{}) && s.anchor != w.anchor && !s.owesBoundary() &&
		!slices.ContainsFunc(w.emitted, func(gu GridUnit) bool { return gu.Boundary && gu.Anchor == s.anchor }) {
		broke("A2", "the anchor moved from %v to %v with no Boundary emitted or owed", w.anchor, s.anchor)
	}

	// A3: the start wait (C16; #1416).
	if s.waiting {
		switch {
		case s.anchored:
			broke("A3", "waiting for the reference's IDR while anchored")
		case s.firstIDR < 0 || s.firstIDR >= len(s.held):
			broke("A3", "firstIDR %d indexes nothing of %d held", s.firstIDR, len(s.held))
		case !video(s.held[s.firstIDR].TrackID) || !s.held[s.firstIDR].RandomAccess:
			broke("A3", "firstIDR %d is no video IDR (%s)", s.firstIDR, s.held[s.firstIDR].TrackID)
		}
	}

	// A4: an arrival-time stage given a reference anchors on it, unless its
	// IDR never came within the wait (C16; decision O1; #1416). It checks the
	// latch against the wait's end and not the end itself: that end is
	// waitEnd's, the one chooseAnchor reads, so a count that ends too early
	// counts nothing here, and only the tests on referenceanchor_test.go's
	// ladders see it.
	if s.estimating() && s.anchored && s.options.ReferenceVideo != "" && s.anchorTrack != s.options.ReferenceVideo &&
		(w.waited || s.referenceWaited() >= 0) {
		broke("A4", "anchored on %s although the reference's IDR came within the wait", s.anchorTrack)
	}

	// A5: a replaced or overridden anchor has opened an Interval, or a track
	// has a map of its own. It holds only until the first re-anchor's
	// Boundary: w.boundaries counts every Boundary emitted since the watch
	// began and is never reset, so once one has gone out A5 can no longer fail.
	// A2 judges the channel anchor after that, on each move.
	if s.reanchored && w.boundaries == 0 && !s.owesBoundary() && !w.overridden && len(s.trackAnchors) == 0 &&
		!slices.ContainsFunc(w.emitted, func(gu GridUnit) bool { return gu.Boundary }) {
		broke("A5", "reanchored, and no Interval Boundary was emitted or owed and no track has a map of its own")
	}

	for _, t := range slices.Sorted(maps.Keys(s.options.Tracks)) {
		s.trackViolations(w, t, broke)
	}
	// B5 on the units parked behind the reference's epoch (epochLapsed, #1864).
	if bound := s.suspectBound(s.reference); len(s.parked) > bound {
		broke("B5", "%d units are parked behind %s's epoch, past its bound %d", len(s.parked), s.reference, bound)
	}

	// C4: an inherited timeline sets none of the cut rule's or the band's
	// state (timing/predicates.md §2). Not noise: the residual estimator is
	// reported and read by no decision (decision 15), on any timeline (user,
	// 2026-11-09 on #1704).
	if s.options.InheritedTimeline {
		if n := len(s.judging) + len(s.baseline) + len(s.lastIDR) + len(s.bands); n > 0 {
			broke("C4", "an inherited timeline holds arrival-time state: %d judging, %d baseline, %d lastIDR, %d bands",
				len(s.judging), len(s.baseline), len(s.lastIDR), len(s.bands))
		}
	}

	// D1: every unit in is emitted, still held, or counted on a named edge
	// (discardOn's, refuse's, refusePaced's): the hub's ledger
	// (internal/hub/ledger_test.go) brought inside the stage.
	held, holding := s.holding()
	if emitted := w.out + len(w.emitted); w.in != emitted+held+s.counted {
		broke("D1", "%d units in, %d emitted, %d held (%s), %d counted", w.in, emitted, held, holding, s.counted)
	}

	// D2: flush and abandon leave every holding field empty, what they held
	// emitted or counted (D1). In production it is judged once at the end of
	// abandon, which every stop ends in: a stop by context, a failed forward,
	// a failed releaseLost and flush (#1763).
	if s.stopped && held > 0 {
		broke("D2", "stopped holding %d units (%s)", held, holding)
	}

	// E2: every unit emitted carries an anchor that was in force for its track
	// since the last check: the one then, the one now, the one the last break
	// replaced (the channel's, or the track's own if that break fell since the
	// last check), the one still carrying the track in flight (carriedOn,
	// #2048), the channel's first, or one a unit emitted since opened with a
	// Boundary, in the order they went out.
	opened := map[Anchor]bool{w.anchor: true, s.anchor: true, s.abandonedAnchor: true}
	for i, gu := range w.emitted {
		t := gu.Unit.TrackID
		if gu.Boundary || w.anchor == (Anchor{}) && i == 0 {
			opened[gu.Anchor] = true
		}
		before, overridden := w.trackAnchors[t]
		replaced, abandoned := s.abandonedOverrides[t]
		kept, carried := s.carriedOn[t]
		if !opened[gu.Anchor] && gu.Anchor != s.anchorFor(t) && (!overridden || gu.Anchor != before) &&
			(!abandoned || w.breaks == s.breaks || gu.Anchor != replaced) && (!carried || gu.Anchor != kept.anchor) {
			broke("E2", "%s pts %d emitted on %v, no anchor in force", t, gu.Unit.PTS, gu.Anchor)
		}
	}
	return out
}

// trackViolations is violated's per-track part: B, C1–C3 and E1 for track t.
func (s *stage) trackViolations(w watch, t api.TrackID, broke func(id, format string, args ...any)) {
	video := s.options.Tracks[t].Video
	var emitted []GridUnit
	for _, gu := range w.emitted {
		if gu.Unit.TrackID == t {
			emitted = append(emitted, gu)
		}
	}

	// B1: lastPlaced is the decode time of the track's last placed unit (the
	// pacer's newest, or the last emitted), unwrapped; placed is a window
	// of at most suspectBound decode times, which may still hold the closed
	// Interval's across an anchor break (user, 2026-11-09 on #1702); and two
	// units a track places one after the other on one anchor and one
	// Configuration never share a decode time (B1 repeat, #1702). The last is
	// read off the output: across a break two timelines may meet on one decode
	// time, which repeats nothing; nor does a unit opening a parameter-set
	// epoch, which a redundancy trunk forwards whatever its DTS (#719, #825;
	// user, 2026-11-09 on #1715: "Exempt epoch openers"); nor on the FLV door,
	// where place lets a sender's clamped stamp repeat (user, 2026-11-10 on
	// #1786: "Place on FLV door"). A stopped stage
	// discarded its pacer's tail (abandon): lastPlaced may name a unit of it,
	// placed and never emitted, so the first clause is not judged then (#1680).
	if last, placed := s.lastPlaced[t]; placed && !s.stopped {
		newest, known := w.last[t], w.placed[t]
		if len(emitted) > 0 {
			newest, known = emitted[len(emitted)-1], true
		}
		if queue := s.paced[t]; len(queue) > 0 {
			newest, known = queue[len(queue)-1].unit, true
		}
		switch {
		case !known:
			broke("B1", "%s's lastPlaced is %d with no unit placed", t, last)
		case newest.Unit.DTS != last:
			broke("B1", "%s's lastPlaced is %d, its last placed unit's DTS %d", t, last, newest.Unit.DTS)
		}
	}
	if recent, bound := s.placed[t], s.suspectBound(t); len(recent) > bound {
		broke("B1", "%s's placedDTS holds %d decode times, past its bound %d", t, len(recent), bound)
	}
	previous, seen := w.last[t]
	for _, gu := range emitted {
		if seen && gu.Anchor == previous.Anchor && s.flvRepeat(gu.Unit, previous.Unit.DTS) && !s.flvDoor() {
			broke("B1 repeat", "%s placed decode time %d twice in a row on one anchor", t, gu.Unit.DTS)
			break
		}
		previous, seen = gu, true
	}

	// B2: lastPlaced is cleared only by breakAnchor (both its branches) and
	// reanchorTrack; a track that has placed keeps its last placement in
	// lastPlaced, or in abandoned once a break replaced the anchor, unless that
	// break set nothing aside (a splice, a misplaced IDR) (#1458). Judged by its
	// consequence: a track with neither has not placed yet.
	if w.placed[t] {
		_, kept := s.lastPlaced[t]
		_, aside := s.abandoned[t]
		if !kept && !aside && (s.abandoned != nil || s.abandonedAnchor == (Anchor{})) {
			broke("B2", "%s has placed, and neither lastPlaced nor abandoned holds it", t)
		}
	}

	// B3: a Boundary owed means nothing went out on the track on the anchor in
	// force since the move; one paid went out on the first unit (#1482).
	// A unit placed before the move went out on the anchor it replaced, equal
	// in value or not (onAnchor; #1888).
	owed := s.boundaryOwed[t].interval
	onBefore := w.anchor == s.anchor && w.breaks == s.breaks && w.on[t]
	if owed && onBefore {
		broke("B3", "%s owes a Boundary on %v, and placed on it before this check", t, s.anchor)
	}
	for i, gu := range emitted {
		if !s.onAnchor(w, gu) {
			continue
		}
		if owed {
			broke("B3", "%s owes a Boundary on %v, and pts %d went out on it", t, s.anchor, gu.Unit.PTS)
		} else if w.boundaryOwed[t] && !onBefore &&
			!slices.ContainsFunc(emitted[:i], func(g GridUnit) bool { return s.onAnchor(w, g) }) && !gu.Boundary {
			broke("B3", "%s's Boundary on %v was cleared, and its first unit there, pts %d, carries none", t, s.anchor, gu.Unit.PTS)
		}
	}

	// B4: a track in flight is placed by the replaced anchor, below the new
	// boundary (epic #1254 decisions 26 and 33), read on the track's own map:
	// the channel's, or its map of its own (#2106); below a stepped IDR's
	// lattice boundary, on its carrier alone (carriedBy, #2149).
	if s.inFlight[t] && s.abandonedAnchor == (Anchor{}) {
		broke("B4", "%s is in flight with no replaced anchor", t)
	}
	// A unit emitted before the anchor moved, in the same check, was placed by
	// the anchor in force then, not carried.
	carried := slices.IndexFunc(w.emitted, func(gu GridUnit) bool { return gu.Anchor == s.anchor })
	if w.anchor == s.anchor || carried < 0 {
		carried = 0
	}
	_, judged := s.inFlight[t]
	if trackGrid, known := s.tracks[t]; known && judged && s.abandonedAnchor != (Anchor{}) {
		boundary := s.grid.TicksSince(s.anchor.At, trackGrid.Timescale)
		replaced := s.carrierOf(t).anchor
		for _, gu := range w.emitted[carried:] {
			if gu.Unit.TrackID == t && gu.Anchor == replaced && gu.Anchor != s.anchorFor(t) &&
				(s.continuation == (Anchor{}) && s.anchorFor(t).GridTime(s.grid, gu.Unit.PTS, trackGrid.Timescale) >= boundary ||
					replaced.GridTime(s.grid, gu.Unit.PTS, trackGrid.Timescale) >= boundary) {
				broke("B4", "%s pts %d carried by the replaced anchor at or past the new boundary", t, gu.Unit.PTS)
			}
		}
	}

	// B5: the suspect hold is in arrival order and within suspectBound (C4's
	// margin; #1459). A held unit may decode behind lastPlaced: a backward unit
	// is held on that fact alone (#269; user, 2026-11-09 on #1702).
	if run, holding := s.suspect[t]; holding && len(run.held) > 0 {
		for i := 1; i < len(run.held); i++ {
			if run.held[i].ArrivalTS.Before(run.held[i-1].ArrivalTS) {
				broke("B5", "%s's held run is out of arrival order at %d", t, i)
				break
			}
		}
		if bound := s.suspectBound(t); len(run.held) > bound {
			broke("B5", "%s holds %d units, past its bound %d", t, len(run.held), bound)
		}
		// B6: a track is in at most one of suspect and judging. In flight is no
		// hold: it names which anchor places the track's next unit, and carriedBy
		// judges every unit a hold later releases (user, 2026-11-09 on #1703).
		if _, judging := s.judging[t]; judging {
			broke("B6", "%s is suspect and judging at once", t)
		}
	}

	// C1: only audio has a map of its own (decision O1).
	override, overridden := s.trackAnchors[t]
	if overridden && video {
		broke("C1", "video track %s has a map of its own", t)
	}

	// C2: an override leaves its track within lip-sync of the offset the
	// Interval established for it, unless the track is the closed Interval's
	// (no track's map further off the audio than lip-sync, on state; #1470).
	if _, aside := s.abandoned[t]; overridden && !aside && override != w.trackAnchors[t] {
		before, from := w.intervalDrift[t], t
		known := false
		if _, known = w.intervalDrift[t]; !known {
			// The reference's offset plus the mux's skew between the two, as
			// reanchorTrack targets it (#1844), or on its decode time where
			// there is no skew (#2095). The reorder is the live reading's, paired
			// with the snapshot's drift: the same where both units present as far
			// after they decode.
			before, known = w.intervalDrift[s.reference]
			skew, kept := s.abandonedSkew[t]
			before += TicksIn(skew, s.tracks[s.reference].Timescale)
			if !kept {
				before -= s.intervalReorder[s.reference]
			}
			from = s.reference
		}
		now, measured := s.intervalDrift[t]
		if known && measured {
			gap := ticksDuration(now, s.tracks[t].Timescale) - ticksDuration(before, s.tracks[from].Timescale)
			half, _ := s.grid.halfFrame()
			if bound := max(maxTrackAnchorAVSkew, half); gap > bound || gap < -bound {
				broke("C2", "%s's own map leaves it %v off its Interval's offset, past %v", t, gap, bound)
			}
		}
	}

	// C3: the band is held for video legs other than the reference, and a leg
	// held a whole segment has been refused, and counted (C4; #1451, #1459).
	// The units of the instant one segment on, within half a frame of it, are
	// still held: the leg's next unit judges that instant (band, #1700).
	if leg, banded := s.bands[t]; banded {
		if !video || t == s.reference {
			broke("C3", "%s has a band, and is no video leg other than the reference", t)
		}
		if segment, known := s.segmentTicks(); known && len(leg.held) > 0 && leg.held[len(leg.held)-1].DTS-leg.held[0].DTS >= segment &&
			!s.grid.WithinHalfFrame(leg.held[len(leg.held)-1].DTS-leg.held[0].DTS-segment, s.options.SourceTimescale) {
			broke("C3", "%s's band holds %d units over a segment or more", t, len(leg.held))
		}
	}

	// E1: positions do not go back on one track within one Interval, read per
	// anchor: units on a track's own map (an audio override, which opens no
	// Interval) are compared with each other and not with the channel
	// anchor's before it. Its domain is every input but a step back of more
	// than a frame, which places content behind the units before it (user,
	// 2026-10-28 on #1256): a unit that stepped back so is not judged
	// (stepBack).
	previous, seen = w.last[t]
	record := w.steps[t]
	for _, gu := range emitted {
		record = stepBack(record, gu)
		if seen && !record.back && gu.Anchor == previous.Anchor && gu.Segment < previous.Segment {
			broke("E1", "%s went back from position %d to %d on one anchor", t, previous.Segment, gu.Segment)
		}
		previous, seen = gu, true
	}
}

// holding is how many units the stage holds, and in which of its holding
// fields, as "field n" for each that is not empty (D1, D2).
func (s *stage) holding() (int, string) {
	fields := []struct {
		name string
		n    int
	}{{"held", len(s.held)}, {"suspect", 0}, {"bands", 0}, {"judging", 0}, {"paced", 0}, {"unsent", len(s.unsent)}, {"parked", len(s.parked)}}
	for _, run := range s.suspect {
		fields[1].n += len(run.held)
	}
	for _, leg := range s.bands {
		fields[2].n += len(leg.held)
	}
	for _, j := range s.judging {
		fields[3].n += 1 + len(j.after)
	}
	for _, queue := range s.paced {
		fields[4].n += len(queue)
	}
	total, names := 0, []string{}
	for _, f := range fields {
		if f.n > 0 {
			total += f.n
			names = append(names, fmt.Sprintf("%s %d", f.name, f.n))
		}
	}
	return total, strings.Join(names, ", ")
}

// stepBack is r with one more of its track's emitted units folded in: on an
// anchor other than r's, or past the newest decode time, the record starts
// again from gu; otherwise gu is behind it or on it, and back says which. A
// unit behind the newest is outside E1's domain, and only that unit: decode
// order rises by one of the track's frames a unit, so it stepped back by more
// than a frame from where it was due (the runner's measure of the feed,
// monotonicApplies, read off the output), and the track's later units, ahead
// again, are judged (review r2 of PR #1730). The frame is the track's own
// duration, not the channel's (user, 2026-11-09).
func stepBack(r decoded, gu GridUnit) decoded {
	if r.high.Anchor != gu.Anchor || r.high.Unit.TrackID == "" || gu.Unit.DTS > r.high.Unit.DTS {
		return decoded{high: gu}
	}
	r.back = gu.Unit.DTS < r.high.Unit.DTS
	return r
}

// referenceWaited is where in held the reference's IDR sits within the start
// wait, min(d by arrival from the IDR the channel anchored on, the count's
// end) (chooseAnchor), or -1: on an anchored arrival-time stage given a
// reference, while the grid has not yet replayed what it held. forward holds
// a unit before chooseAnchor reads it, and the count ends the wait first, so
// a reference IDR held where the count ends came after the wait, by design
// (#1390): the scan stops one short (review r1 of PR #1707). The end is
// waitEnd's, the room under MaxHeld the rate measurement needs (#1416).
func (s *stage) referenceWaited() int {
	if !s.estimating() || !s.anchored || s.options.ReferenceVideo == "" || s.anchorIndex < 0 || s.anchorIndex >= len(s.held) {
		return -1
	}
	first := s.held[s.anchorIndex].ArrivalTS
	for i, u := range s.held[:s.waitEnd(s.held, s.anchorIndex)] {
		if u.TrackID == s.options.ReferenceVideo && u.RandomAccess && u.ArrivalTS.Sub(first) <= s.maxArrivalGap() {
			return i
		}
	}
	return -1
}

// owesBoundary reports whether the anchor in force still owes some track an
// Interval Boundary.
func (s *stage) owesBoundary() bool {
	for _, owed := range s.boundaryOwed {
		if owed.interval {
			return true
		}
	}
	return false
}
