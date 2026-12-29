package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A re-anchor discards media: what the pacer held ahead of the clock for the
// anchor it abandons, and what maps below the new anchor's boundary. Both are
// content a viewer never sees, and both are counted on
// open_origin_dropped_units_total{edge="timing-reanchor"} (dev-645). Each test
// counts the units that went missing itself and holds the edge to that number.

// TestAFastClocksReanchorCountsTheMediaThePacerHeld is discardPaced's path: a
// +1 % clock has run three seconds ahead of its arrival when its encoder
// restarts, and the units the pacer held ahead of the clock for the old anchor
// are discarded with it.
func TestAFastClocksReanchorCountsTheMediaThePacerHeld(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := lateReturnOptions(false)
	options.Report = report

	units := jumped(skewedVideoUnits(25*400, +10000), 300*time.Second, 10*time.Second)
	placed := runStage(t, units, options)
	if len(boundaryUnits(placed)) == 0 {
		t.Fatal("the fixture never re-anchored, so this test asserts nothing about its discards")
	}

	// Every unit sent and not emitted, less the tail the pacer still held when
	// the stream ended, which a stream's end drops and counts on StageEdge (dev-658).
	emitted := map[int64]bool{}
	var last int64
	for _, unit := range placed {
		emitted[unit.Unit.DTS] = true
		last = max(last, unit.Unit.DTS)
	}
	missing := 0
	for _, unit := range units {
		if !emitted[unit.DTS] && unit.DTS < last {
			missing++
		}
	}
	if missing == 0 {
		t.Fatal("no unit went missing before the end, so this test asserts nothing about discardPaced")
	}
	if got := report.dropped[ReanchorEdge]; got != missing {
		t.Errorf("%d units went missing at the re-anchors and %q counted %d", missing, ReanchorEdge, got)
	}
}

// TestAudioBelowARestartsNewAnchorIsCounted is place's path, at an encoder
// restart's re-anchor: the audio frame the mux puts on the wire ahead of the
// restarted IDR maps below the new Interval's first position and is dropped.
// The channel's first anchor drops nothing counted here, because a channel
// starting is not a re-anchor.
func TestAudioBelowARestartsNewAnchorIsCounted(t *testing.T) {
	t.Parallel()
	const restartAt = 100

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	// A second of audio ahead of the restarted IDR, inside the 0.26 s to
	// 1.19 s dev-176 measured, so that burst maps below the new anchor.
	units := restartLadderLeadingAudio(restartAt, 150, 90000, legLo, legMid, legHi, legAud)
	placed := runStage(t, units, options)
	if len(boundaryUnits(placed)) != 1 {
		t.Fatalf("the fixture opened %d boundaries, want the restart's one", len(boundaryUnits(placed)))
	}

	missing := len(units) - len(placed)
	if missing == 0 {
		t.Fatal("no unit went missing, so this test asserts nothing about the drop below the anchor")
	}
	if got := report.dropped[ReanchorEdge]; got != missing {
		t.Errorf("%d units went missing at the restart and %q counted %d", missing, ReanchorEdge, got)
	}

	// And a channel that only starts counts nothing on ReanchorEdge, though its
	// first anchor drops the same second of audio: the fixture from the restart
	// on, which is a channel whose very first IDR has that audio ahead of it.
	// That audio is a channel starting, counted on StageEdge (dev-658).
	_, restarted := splitUnitsAtRestart(units, restartAt)
	quiet := &recordingReporter{}
	options = ladderTracks()
	options.Report = quiet
	started := runStage(t, restarted, options)
	if len(started) == len(restarted) {
		t.Fatal("the channel's first anchor dropped nothing, so the quiet half asserts nothing")
	}
	if got := quiet.dropped[ReanchorEdge]; got != 0 {
		t.Errorf("a channel that never re-anchored counted %d units on %q", got, ReanchorEdge)
	}
}

// splitUnitsAtRestart is splitAtRestart for the fixture rather than the output.
func splitUnitsAtRestart(units []api.MediaUnit, restartAt int) (before, after []api.MediaUnit) {
	at := stageEpoch.Add(time.Duration(int64(restartAt)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))
	for _, unit := range units {
		if unit.ArrivalTS.Before(at) {
			before = append(before, unit)
			continue
		}
		after = append(after, unit)
	}
	return before, after
}

// TestARetiredEncodesTailIsCounted is stranded's path: the old encode's audio
// that arrives after the new anchor is in force is a closed Interval's tail,
// and it is discarded and counted (strandingLadder's six AAC frames).
func TestARetiredEncodesTailIsCounted(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	units := strandingLadder(100, 200, 12, 6)
	placed := runStage(t, units, options)
	if len(boundaryUnits(placed)) == 0 {
		t.Fatal("the fixture never re-anchored, so this test asserts nothing about its tail")
	}
	missing := len(units) - len(placed)
	if missing < 6 {
		t.Fatalf("%d units went missing, want at least the six of the retired encode's tail", missing)
	}
	if got := report.dropped[ReanchorEdge]; got != missing {
		t.Errorf("%d units went missing at the re-anchor and %q counted %d", missing, ReanchorEdge, got)
	}
}

// TestTheRunAheadOfTheAnchoringIDRIsCounted is breakAnchor's own drop: an
// encoder that restarts mid-GOP sends inter pictures before its first IDR, the
// re-anchor can only be taken on the IDR, and the run ahead of it is discarded
// and counted.
func TestTheRunAheadOfTheAnchoringIDRIsCounted(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100
		ahead     = 10 // inter pictures of the new encode before its first IDR
		frames    = 300
	)
	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		dts := int64(frame) * videoStep
		idr := frame%50 == 0
		if frame >= restartAt {
			dts = int64(frame-restartAt) * videoStep
			idr = frame-restartAt >= ahead && (frame-restartAt-ahead)%50 == 0
		}
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          dts,
			DTS:          dts,
			ArrivalTS:    stageEpoch.Add(time.Duration(int64(frame)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: idr,
		})
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.Report = report
	placed := runStage(t, units, options)
	if len(boundaryUnits(placed)) != 1 {
		t.Fatalf("the fixture opened %d boundaries, want the restart's one", len(boundaryUnits(placed)))
	}
	missing := len(units) - len(placed)
	if missing < ahead {
		t.Fatalf("%d units went missing, want at least the %d ahead of the new IDR", missing, ahead)
	}
	if got := report.dropped[ReanchorEdge]; got != missing {
		t.Errorf("%d units went missing at the re-anchor and %q counted %d", missing, ReanchorEdge, got)
	}
}
