package timing

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: a run judged refused and still held when the input ends (dev-2090) is
// refused at the flush, as its bound would have refused it.

// TestARefusedRunStillHeldWhenTheInputEndsIsRefused is dev-2090:
// TestOneLegRestartingAloneNeverMovesTheGridUnderTheOthers with the input
// ending before the leg's run reaches the evidence buffer's bound, which is the
// default here (256 units, about 10 s at 25 fps) and not that test's 16.
//
// The run corroborated and was judged refused (dev-1262) within its debounce;
// what was left was to hold it to the bound. flush released it concealed
// instead, onto the positions the map gives the timeline the leg left, which
// this Configuration had already written, with no A26 count and no WARN
// (ADR-0012's dev-1262 note, "Missing data"). Refused at the input's end, it has
// the outcome its bound would have given it: nothing of the new timeline
// placed, every unit on A26, one WARN naming the leg with no offset.
func TestARefusedRunStillHeldWhenTheInputEndsIsRefused(t *testing.T) {
	t.Parallel()
	const restartAt, frames = 100, 150
	restart := stageEpoch.Add(time.Duration(int64(restartAt)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))

	var logged bytes.Buffer
	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// suspectBound is never below defaultMaxSuspect when MaxSuspect is unset.
	if frames-restartAt >= defaultMaxSuspect {
		t.Fatalf("the restarted run is %d units and its bound at least %d: the bound refuses it before the "+
			"input ends, so this test asserts nothing about flush", frames-restartAt, defaultMaxSuspect)
	}

	placed := runStage(t, restartLadder(restartAt, frames, legLo), options)

	for _, gu := range placed {
		if gu.Unit.TrackID == legLo && !gu.Unit.ArrivalTS.Before(restart) {
			t.Errorf("v540 placed its restarted run's unit at PTS %d in position %d, want nothing of its new "+
				"timeline: the run was judged refused, and the input's end does not unjudge it",
				gu.Unit.PTS, gu.Segment)
			break
		}
	}
	for _, track := range []api.TrackID{legMid, legHi} {
		if got := placedOn(placed, track); got != frames {
			t.Errorf("%s placed %d of %d units; a sibling's restart must cost it nothing", track, got, frames)
		}
	}
	refused := 0
	for _, unit := range report.unanchorable {
		if unit.track != legLo {
			t.Errorf("the stage refused a unit on %s; only the restarted leg may lose units", unit.track)
			continue
		}
		refused++
	}
	if refused != frames-restartAt {
		t.Errorf("A26 counted %d of v540's units, want the %d of its refused run", refused, frames-restartAt)
	}
	if warned := linesNaming(logged.String(), leftBand, legLo); len(warned) != 1 || strings.Contains(warned[0], "offset=") {
		t.Errorf("the refused run wrote %q, want one WARN naming v540 with no offset", warned)
	}
}
