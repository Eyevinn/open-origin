package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Enumerating a missing span bounded by what a caller can use. Since #721 a
// predecessor's tail runs to its successor's handover however late that came, so
// a SegmentsMissing row can span a million positions. MissingSegments returns
// only the positions inside the window and below the live edge, and IsMissing
// answers one position of such a span without a window, as internal/output's
// filler asks it.

// TestMissingSegmentsEnumeratesOnlyTheListableRun: a recorded span's extent is
// a fact of the log, and since #721 a predecessor's tail runs to its
// successor's handover however late that came. A span of a million positions —
// a restart three weeks later at d = 2 s — under a one-minute window is thirty
// positions a document can list, and the answer holds exactly those: nothing
// below the window's first position and nothing above the live edge the caller
// passes.
func TestMissingSegmentsEnumeratesOnlyTheListableRun(t *testing.T) {
	t.Parallel()
	grid := api.GridConfig{SegmentDuration: 2 * VideoTimescale, Timescale: VideoTimescale, AvailabilityStart: Epoch()}
	now := Epoch().Add(1_000_000 * 2 * time.Second)
	edge := SegmentAt(grid, now) - 1
	span := api.SegmentsMissing{ConfigID: 1, Track: "v", From: 0, To: edge + 1_000, Detected: now}
	in := api.ManifestInput{
		Grid:   grid,
		Events: []api.TimelineEvent{span, span},
		Window: api.Window{From: now.Add(-time.Minute)},
		NowMS:  now.UnixMilli(),
	}

	first := SegmentAt(grid, in.Window.From)
	gaps := MissingSegments(in, 1, grid, "v", SegmentRun{First: first, Last: edge})
	if want := int(edge - first + 1); len(gaps) != want {
		t.Fatalf("MissingSegments holds %d positions for a window that lists %d", len(gaps), want)
	}
	for position := first; position <= edge; position++ {
		if !gaps[position] {
			t.Fatalf("position %d, inside the window and the span, is not marked", position)
		}
	}
}

// TestIsMissingAnswersOnePositionWithoutAWindow: a caller with no window —
// internal/output's filler deciding whether to regenerate one position of a
// retired namespace — asks about one position of a span a million positions
// long and gets the span's answer, far below any window too.
func TestIsMissingAnswersOnePositionWithoutAWindow(t *testing.T) {
	t.Parallel()
	grid := api.GridConfig{SegmentDuration: 2 * VideoTimescale, Timescale: VideoTimescale, AvailabilityStart: Epoch()}
	now := Epoch().Add(1_000_000 * 2 * time.Second)
	edge := SegmentAt(grid, now) - 1
	span := api.SegmentsMissing{ConfigID: 1, Track: "v", From: 5, To: edge - 10, Detected: now}
	in := api.ManifestInput{Grid: grid, Events: []api.TimelineEvent{span, span}, NowMS: now.UnixMilli()}

	for _, c := range []struct {
		seg  int64
		want bool
	}{{4, false}, {5, true}, {500_000, true}, {edge - 11, true}, {edge - 10, false}, {edge, false}} {
		if got := IsMissing(in, 1, grid, "v", edge, c.seg); got != c.want {
			t.Errorf("IsMissing(%d) = %v, want %v", c.seg, got, c.want)
		}
	}
}
