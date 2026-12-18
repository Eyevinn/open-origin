package timing

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the one-time note a late return writes when it moves the map (#1432).

// lateReturnLine is the fixed text of breakAnchor's line for a run #253's
// backward half held, which the HEVC filler lane counts (#1432).
const lateReturnLine = "a track returned on its own timeline later than the drift tolerance"

// TestALateReturnThatMovesTheMapSaysSoOnce is #1432. A return held as late by
// more than DriftTolerance whose IDR moves the map opens an Interval by design
// (#253, ADR-0002), and the node says so in one INFO line, so a reader can tell
// that Interval from one nothing explains. A return on time, one whose IDR
// stays on the map in force (#1421), and an encoder restart say nothing.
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
