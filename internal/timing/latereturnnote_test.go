package timing

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the one-time note a late return writes when it moves the map (dev-1432).

// lateReturnLine is the fixed text of breakAnchor's line for a run dev-253's
// backward half held, which the HEVC filler lane counts (dev-1432).
const lateReturnLine = "a track returned on its own timeline later than the drift tolerance"

// TestALateReturnThatMovesTheMapSaysSoOnce is dev-1432. A return held as late by
// more than DriftTolerance whose IDR moves the map opens an Interval by design
// (dev-253, ADR-0002), and the node says so in one INFO line, so a reader can tell
// that Interval from one nothing explains. A return on time, one whose IDR
// stays on the map in force (dev-1421), and an encoder restart say nothing.
func TestALateReturnThatMovesTheMapSaysSoOnce(t *testing.T) {
	t.Parallel()
	restartThenLate := lateReturn(1000, lateCut{from: 503, to: 690, late: 1300 * time.Millisecond})
	for _, unit := range lateReturn(500, lateCut{from: 250, to: 440, late: 1900 * time.Millisecond}) {
		unit.ArrivalTS = unit.ArrivalTS.Add(40500 * time.Millisecond)
		restartThenLate = append(restartThenLate, unit)
	}
	for _, tc := range []struct {
		name              string
		units             []api.MediaUnit
		boundaries, lines int
	}{
		{"on time", lateReturn(1000, lateCut{from: 503, to: 690}), 0, 0},
		{"1.3 s late, the IDR on the map in force", lateReturn(1000, lateCut{from: 503, to: 690, late: 1300 * time.Millisecond}), 0, 0},
		{"1.9 s late, the IDR a position on", lateReturn(1000, lateCut{from: 503, to: 690, late: 1900 * time.Millisecond}), 1, 1},
		{"a restart, then a return 1.9 s late", restartThenLate, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			options := twoTracks()
			options.Classification = ladderPolicy()
			options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
			placed := runStage(t, tc.units, options)

			if boundaries := boundaryUnits(placed); len(boundaries) != tc.boundaries {
				t.Fatalf("%d boundaries, want %d: %v", len(boundaries), tc.boundaries, describe(boundaries))
			}
			var lines []string
			for _, line := range strings.Split(logged.String(), "\n") {
				if strings.Contains(line, lateReturnLine) {
					lines = append(lines, line)
				}
			}
			if len(lines) != tc.lines {
				t.Fatalf("%d late-return lines, want %d:\n%s", len(lines), tc.lines, logged.String())
			}
			for _, line := range lines {
				for _, field := range []string{"level=INFO", "track=v720", "late=", "tolerance=" + options.driftTolerance().String()} {
					if !strings.Contains(line, field) {
						t.Errorf("the line carries no %s: %s", field, line)
					}
				}
			}
		})
	}
}

// behindItsAudioLine is the fixed text of breakAnchor's line for a late return
// placed on the anchor in force behind audio that went on on time (dev-2355).
const behindItsAudioLine = "a track returned later than the drift tolerance behind audio that went on on time"

// TestALateReturnPlacedBehindItsAudioSaysSoOnce is dev-2355's note. A video
// return late by more than the tolerance, behind audio fetched apart that
// went on on time, is placed on the anchor in force and opens no Interval, so
// the node says so in one INFO line, as a return that moves the map does
// (dev-1432): an operator sees the lateness the map did not take. A feed that
// came back late on both tracks moves the map and says that line instead, and
// a pulled feed with nothing lost says nothing.
func TestALateReturnPlacedBehindItsAudioSaysSoOnce(t *testing.T) {
	t.Parallel()
	late := map[int]time.Duration{20: 11567 * time.Millisecond}
	for _, tc := range []struct {
		name            string
		lost, audioLost map[int]time.Duration
		behind, moved   int
	}{
		{"nothing lost", nil, nil, 0, 0},
		{"the video back 11.567 s late behind its audio", late, nil, 1, 0},
		{"both tracks back 11.567 s late", late, late, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logged bytes.Buffer
			const frame, perSeg = 3003, 180
			d := time.Duration(perSeg*frame) * time.Second / 90000
			options := twoTracks()
			options.SegmentDuration = perSeg * frame * VideoTimescale / 90000
			options.PaceToArrival = true
			options.NoTSFraming = true
			options.Classification = api.ClassificationPolicy{DriftTolerance: d / 2, Debounce: 8, JudgeFrames: 1}
			options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelInfo}))
			runStage(t, pulledFeed(60, perSeg, frame, tc.lost, tc.audioLost), options)

			var behind, moved []string
			for _, line := range strings.Split(logged.String(), "\n") {
				switch {
				case strings.Contains(line, behindItsAudioLine):
					behind = append(behind, line)
				case strings.Contains(line, lateReturnLine):
					moved = append(moved, line)
				}
			}
			if len(behind) != tc.behind || len(moved) != tc.moved {
				t.Fatalf("%d placed-behind-its-audio lines and %d late-return lines, want %d and %d:\n%s",
					len(behind), len(moved), tc.behind, tc.moved, logged.String())
			}
			for _, line := range behind {
				for _, field := range []string{"level=INFO", "track=v720", "late=", "tolerance=" + options.driftTolerance().String()} {
					if !strings.Contains(line, field) {
						t.Errorf("the line carries no %s: %s", field, line)
					}
				}
			}
		})
	}
}
