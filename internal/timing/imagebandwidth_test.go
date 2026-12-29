package timing

import (
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail track's arithmetic (PKG-12, ADR-0010), which projection.go
// holds beside the media's: k positions a tile, the bandwidth an image track
// states for one sheet a span, and the grid position a sheet is keyed by. Both
// renderers and the stage take these numbers from here, so each is pinned once.

// TestThumbnailCadenceIsAboutTenSecondsOnEveryGrid pins O2's three worked
// examples, the floor of one position, and a half rounding up.
func TestThumbnailCadenceIsAboutTenSecondsOnEveryGrid(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		duration int64 // ticks of 240000
		want     int64
	}{
		{"2 s", 480_000, 5},
		{"3.2 s (SVT1)", 768_000, 3},
		{"6 s", 1_440_000, 2},
		{"4 s, a half", 960_000, 3},
		{"30 s", 7_200_000, 1},
	} {
		grid := api.GridConfig{Timescale: 240_000, SegmentDuration: tc.duration}
		if got := ThumbnailCadence(grid); got != tc.want {
			t.Errorf("%s: k = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestAnImageTrackStatesItsSheetsRateAndNotASegments. The writer weighs a
// sheet as if it lasted d, so on a 2 s grid a 30 kB sheet reads 120 kbit/s
// when it really costs a fifteenth of that over the 30 s it stands for.
func TestAnImageTrackStatesItsSheetsRateAndNotASegments(t *testing.T) {
	t.Parallel()
	grid := api.GridConfig{Timescale: 240_000, SegmentDuration: 480_000}

	for _, tc := range []struct {
		name          string
		peak          int
		width, height int
		want          int
	}{
		{"measured, a whole division", 120_000, 960, 180, 8_000},
		{"measured, rounded up", 120_001, 960, 180, 8_001},
		// One 960x180 picture per 30 s is 288 bit/s by the rule, which its
		// floor raises.
		{"unmeasured, the rule's floor", 0, 960, 180, 200_000},
		// 16000x16000 at one per 30 s is 426 667 bit/s by the rule, rounded to
		// 100 kbit/s: the rule, not a constant.
		{"unmeasured, above the floor", 0, 16_000, 16_000, 400_000},
	} {
		if got := ImageBandwidth(tc.peak, grid, 15, tc.width, tc.height); got != tc.want {
			t.Errorf("%s: ImageBandwidth = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestASheetIsKeyedByItsLastTilesPosition pins V1 on dev-481: sheet s is stored
// under s·3k+2k, the position its last tile is taken at, on both of the
// issue's grids. SheetsIn is the same key read back: a run lists a sheet when
// that position is inside it and not one position earlier.
func TestASheetIsKeyedByItsLastTilesPosition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		duration int64 // ticks of 240000
		sheet    int64
		want     int64
	}{
		{"2 s, sheet 0 holds 0, 5 and 10", 480_000, 0, 10},
		{"2 s, sheet 2 holds 30, 35 and 40", 480_000, 2, 40},
		{"3.2 s, sheet 0 holds 0, 3 and 6", 768_000, 0, 6},
		{"3.2 s, sheet 1 holds 9, 12 and 15", 768_000, 1, 15},
	} {
		grid := api.GridConfig{Timescale: 240_000, SegmentDuration: tc.duration}
		position := SheetPosition(grid, tc.sheet)
		if position != tc.want {
			t.Errorf("%s: SheetPosition = %d, want %d", tc.name, position, tc.want)
		}
		if first, last, ok := SheetsIn(grid, SegmentRun{First: position, Last: position}); !ok || first != tc.sheet || last != tc.sheet {
			t.Errorf("%s: SheetsIn([%d, %d]) = %d..%d %t, want the sheet alone", tc.name, position, position, first, last, ok)
		}
		if first, last, ok := SheetsIn(grid, SegmentRun{First: position - 1, Last: position - 1}); ok {
			t.Errorf("%s: SheetsIn([%d, %d]) = %d..%d, want none: the sheet is not complete there",
				tc.name, position-1, position-1, first, last)
		}
	}
}
