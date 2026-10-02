package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestARefusedRunHandsItsParameterSetsToTheLegsNextUnit is #562: refuse is one
// of the places the stage declines a unit, so the parameter sets a refused run
// carried go on to the next unit of its track the way every other decline's do
// (see drop and carry).
//
// The shape is ADR-0012's leg of a ladder whose encoder restarted alone, which
// is exactly when a run carries a new epoch: the restart's first IDR states it,
// and an out-of-band door — eRTMP's sequence header once per publish,
// CMAF-Ingest's header once per session — states it nowhere else. The stage
// refuses that run, because the two siblings still agree with the anchor in
// force. Then the siblings' feed goes and the restarted leg is the only video
// left, so it may break the anchor, and its timeline is placed from there. The
// first unit it places must carry the epoch its encoder restarted with: no
// later unit restates it, and a Configuration described without it is the old
// encode's init over the new encode's pictures.
//
// With a recording Reporter and with none, because refuse used to return before
// even counting when there was no Reporter, and what happens to a unit's
// parameter sets must not depend on whether anyone is watching.
func TestARefusedRunHandsItsParameterSetsToTheLegsNextUnit(t *testing.T) {
	const (
		restartAt = 100
		// The siblings' and the audio's feed ends here, after the leg's
		// restarted run has been refused at least once.
		siblingsGone = 160
		frames       = 400
	)
	restarted := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d, 0x00, 0x28}, {0x68, 0xee}}}
	gone := stageEpoch.Add(time.Duration(int64(siblingsGone)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))

	var units []api.MediaUnit
	for _, unit := range restartLadder(restartAt, frames, legLo) {
		if unit.TrackID != legLo && !unit.ArrivalTS.Before(gone) {
			continue
		}
		if unit.TrackID == legLo && unit.PTS == 0 && unit.ArrivalTS.After(stageEpoch) {
			unit.ParamSets = restarted
		}
		units = append(units, unit)
	}
	// The leg's own mux delivers each picture a moment after its siblings'
	// do, which is what makes the siblings' agreement *later* than the run's
	// first unit and so the reason the run may not break the anchor: an
	// out-of-band epoch is Reconfigured on its first held unit (classify), so
	// a restart that arrived first would be acted on before a sibling had
	// spoken (canBreakAnchor).
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int {
		if c := a.ArrivalTS.Compare(b.ArrivalTS); c != 0 {
			return c
		}
		return boolOrder(a.TrackID == legLo) - boolOrder(b.TrackID == legLo)
	})
	if !slices.ContainsFunc(units, func(u api.MediaUnit) bool { return u.ParamSets == restarted }) {
		t.Fatal("the fixture put the restart's parameter sets on no unit")
	}

	for _, reporting := range []bool{true, false} {
		report := &recordingReporter{}
		options := ladderTracks()
		options.MaxSuspect = 16
		if reporting {
			options.Report = report
		}

		placed := runStage(t, units, options)

		if reporting && len(report.unanchorable) == 0 {
			t.Fatal("the restarted leg's run was never refused, so this test asserts nothing about refuse")
		}
		var first *GridUnit
		for i := range placed {
			if placed[i].Unit.TrackID == legLo && placed[i].Unit.PTS < int64(restartAt)*videoStep &&
				!placed[i].Unit.ArrivalTS.Before(stageEpoch.Add(time.Duration(int64(restartAt)*videoStep)*
					time.Second/time.Duration(MPEG2TSTimescale))) {
				first = &placed[i]
				break
			}
		}
		if first == nil {
			t.Fatalf("reporting=%t: the restarted leg placed nothing of its new timeline, so nothing"+
				" released it: %v", reporting, describe(boundaryUnits(placed)))
		}
		if first.Unit.ParamSets != restarted {
			t.Errorf("reporting=%t: the restarted leg's first placed unit (PTS %d) carries parameter sets %v,"+
				" want the restart's own: the refused run dropped the epoch its encoder restarted with",
				reporting, first.Unit.PTS, first.Unit.ParamSets)
		}
	}
}

// boolOrder sorts false before true.
func boolOrder(b bool) int {
	if b {
		return 1
	}
	return 0
}
