package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestARefusedRunHandsItsParameterSetsToTheLegsNextUnit is dev-562: refuse is one
// of the places the stage declines a unit, so the parameter sets a refused run
// carried go on to the next unit of its track the way every other decline's do
// (see drop and carry).
//
// The shape is ADR-0012's leg of a ladder whose encoder restarted alone, which
// is exactly when a run carries a new epoch: the restart's first IDR states it,
// and an out-of-band door — eRTMP's sequence header once per publish,
// CMAF-Ingest's header once per session — states it nowhere else. The stage
// refuses that run, because the leg is not the reference and only the
// reference moves the map (dev-1262). Then the reference's encoder restarts too,
// onto the leg's new clock, and its re-anchor places the leg's timeline from
// its first keyframe that opens its position (band, dev-1450): the leg's units
// before it would open theirs off a sync sample, and are refused with the rest.
// The first unit the leg places must carry the epoch its encoder restarted
// with: no later unit restates it, and a Configuration described without it is
// the old encode's init over the new encode's pictures.
//
// With a recording Reporter and with none, because refuse used to return before
// even counting when there was no Reporter, and what happens to a unit's
// parameter sets must not depend on whether anyone is watching.
func TestARefusedRunHandsItsParameterSetsToTheLegsNextUnit(t *testing.T) {
	t.Parallel()
	restarted := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d, 0x00, 0x28}, {0x68, 0xee}}}
	restart := stageEpoch.Add(time.Duration(int64(refusedLegRestartAt)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))

	units := refusedLegFeed(t)
	for i := range units {
		if units[i].TrackID == legLo && units[i].PTS == 0 && units[i].ArrivalTS.After(stageEpoch) {
			units[i].ParamSets = restarted
		}
	}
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
			if placed[i].Unit.TrackID == legLo && !placed[i].Unit.ArrivalTS.Before(restart) {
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
		if !first.Unit.RandomAccess {
			t.Errorf("reporting=%t: the restarted leg's first placed unit (PTS %d) is not a keyframe, want the "+
				"keyframe that opens its position: the units before it open theirs off a sync sample",
				reporting, first.Unit.PTS)
		}
	}
}

// TestALegRefusedWhoseSiblingsGoStaysRefused is refusedLegFeed with its
// siblings simply gone at refusedLegSiblingsGone instead of restarting onto
// the leg's clock: nothing moves the map, since only the reference does
// (dev-1262), so the leg stays refused to the input's end and places nothing of
// its new timeline, on A26 throughout (O3). Released at the input's end past
// the band, it went to positions it opened off a sync sample (dev-1450).
func TestALegRefusedWhoseSiblingsGoStaysRefused(t *testing.T) {
	t.Parallel()
	gone := stageEpoch.Add(time.Duration(int64(refusedLegSiblingsGone)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))
	restart := stageEpoch.Add(time.Duration(int64(refusedLegRestartAt)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))
	var units []api.MediaUnit
	for _, unit := range restartLadder(refusedLegRestartAt, 400, legLo) {
		if unit.TrackID == legLo || unit.ArrivalTS.Before(gone) {
			units = append(units, unit)
		}
	}
	report := &recordingReporter{}
	options := ladderTracks()
	options.MaxSuspect = 16
	options.Report = report

	placed := runStage(t, units, options)

	if len(report.unanchorable) == 0 {
		t.Fatal("the restarted leg's run was never refused")
	}
	for _, gu := range placed {
		if gu.Unit.TrackID == legLo && !gu.Unit.ArrivalTS.Before(restart) {
			t.Fatalf("the restarted leg placed its unit at PTS %d in position %d, want nothing of its new "+
				"timeline: nothing moved the map", gu.Unit.PTS, gu.Segment)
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
