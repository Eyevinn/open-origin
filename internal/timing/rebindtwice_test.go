package timing

import (
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file holds why the stage keeps its own copy of a resumption stamp
// (dev-476, dev-501). internal/ingest's Resumptions holds one stamp per track, the
// latest, so a second rebind of a track overwrites the first's. The stage
// copies the stamp into stage.resumed when the stamped unit arrives and judges
// the run it opened on that copy (holdingTorn), which keeps the judgement
// independent of what the ingest does next. rebind_test.go in this package and
// in internal/packager and internal/ingest hold the rest of dev-471.

// TestASecondRebindDuringAHeldRunLeavesTheFirstRunJudgedOnTheAnchor is the
// case dev-476's declined design loses. A source returns 4.5 s late with its
// timeline intact on a fresh session (B), flaps again 0.4 s later and returns
// on another (C) with its timeline running on through that short outage. The
// ingest is 200 ms ahead of the stage, so C's stamp replaces B's in the
// ingest's per-track record while the stage still holds B's run, before it
// has the Debounce's eight units to judge it.
//
// With the stage's copy, B's run is judged on the anchor to its end and
// re-anchors at B's first unit; C then agrees with that new anchor. Asking
// the ingest for B's head on every held unit instead stops matching as soon as
// C is stamped, the next unit of B steps one frame from the last unit placed,
// and B's run is released onto the anchor it had just failed — placed 4.5 s
// behind its arrival, past the packager's 2·d — and the Interval opens at C.
func TestASecondRebindDuringAHeldRunLeavesTheFirstRunJudgedOnTheAnchor(t *testing.T) {
	t.Parallel()
	const (
		firstSpan  = 250 // 10 s of A, the session before the loss
		returnSpan = 10  // 0.4 s of B, fewer frames than the ingest's lead plus the Debounce
		lead       = 5   // how many units the ingest is ahead of the stage
		lateBy     = 4500 * time.Millisecond
		flapFrames = 13 // C's outage, 0.52 s, inside the 1 s DriftTolerance
	)
	frameDur := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)

	var units []api.MediaUnit
	stamped := map[int]bool{}
	add := func(frame int, arrival time.Duration, idr, stamp bool) {
		pts := int64(frame) * videoStep
		if stamp {
			stamped[len(units)] = true
		}
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts,
			ArrivalTS: stageEpoch.Add(arrival), RandomAccess: idr, Discontinuity: stamp})
	}
	// A: arrival is its timeline.
	for frame := range firstSpan {
		add(frame, time.Duration(frame)*frameDur, frame%ladderGOP == 0, false)
	}
	// B: its timeline resumes where A stopped and arrives lateBy behind it.
	seamB := time.Duration(firstSpan)*frameDur + lateBy
	for i := range returnSpan {
		add(firstSpan+i, seamB+time.Duration(i)*frameDur, i == 0, i == 0)
	}
	// C: the timeline ran on through its 0.52 s outage, so it steps inside the
	// tolerance and agrees with an anchor made at B. Its encoder's cadence ran
	// on too, with an IDR at the reconnect: a cadence restarted there would
	// miss its boundaries and re-anchor again (dev-1077), which is not this case.
	fromC := firstSpan + returnSpan + flapFrames
	for i := range 250 {
		add(fromC+i, seamB+time.Duration(returnSpan+flapFrames+i)*frameDur, i == 0 || (fromC+i)%ladderGOP == 0, i == 0)
	}

	// ingest is internal/ingest's Resumptions as the declined design needed
	// it: the latest stamp per track, not forgotten when asked.
	var mu sync.Mutex
	ingest := map[api.TrackID]api.MediaUnit{}
	askedB := false
	mark := func(unit api.MediaUnit) {
		mu.Lock()
		defer mu.Unlock()
		ingest[unit.TrackID] = unit
	}

	options := videoOnly()
	options.Classification = ladderPolicy()
	options.Resumed = func(unit api.MediaUnit) bool {
		mu.Lock()
		defer mu.Unlock()
		stamp, known := ingest[unit.TrackID]
		match := known && stamp.DTS == unit.DTS && stamp.ArrivalTS.Equal(unit.ArrivalTS)
		if match && unit.ArrivalTS.Equal(stageEpoch.Add(seamB)) {
			askedB = true
		}
		return match
	}

	in := make(chan api.MediaUnit)
	out, err := Stage(t.Context(), in, options)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	go func() {
		defer close(in)
		for i, unit := range units {
			// The ingest stamps a unit when it produces it, lead units before
			// the stage reads it; B's own stamp is made before the stage can
			// read B.
			for _, ahead := range []int{i, i + lead} {
				if ahead < len(units) && stamped[ahead] {
					mark(units[ahead])
				}
			}
			in <- unit
		}
	}()
	var placed []GridUnit
	for unit := range out {
		placed = append(placed, unit)
	}

	mu.Lock()
	asked := askedB
	mu.Unlock()
	if !asked {
		t.Fatal("B's stamped unit never reached the stage's Resumed check as a match, so this " +
			"asks nothing of the copy")
	}
	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("the two returns opened %d Intervals, want 1", len(boundaries))
	}
	if at := boundaries[0].Unit.ArrivalTS; !at.Equal(stageEpoch.Add(seamB)) {
		t.Errorf("the Interval opened at the unit that arrived at %s, want B's first unit at %s — "+
			"a second rebind's stamp released the first return's run onto the anchor it had failed",
			at.Sub(stageEpoch), seamB)
	}
}
