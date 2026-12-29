package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Enumerating a missing span bounded by what a caller can use. Since dev-721 a
// predecessor's tail runs to its successor's handover however late that came, so
// a SegmentsMissing row can span a million positions. MissingSegments returns
// only the positions inside the window and below the live edge, and IsMissing
// answers one position of such a span without a window, as internal/output's
// filler asks it.

// TestMissingSegmentsEnumeratesOnlyTheListableRun: a recorded span's extent is
// a fact of the log, and since dev-721 a predecessor's tail runs to its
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

// TestALoneUnkeptRowIsReadAtItsOwnExtent is dev-2664: an unkept span is written
// closed, as two identical rows, so a lone row is one whose second append was
// refused (a closed log, a moved term) and not a span still open. Every
// renderer reads it at its own [From, To), and the media produced after it is
// not marked missing. A lone row the packager wrote is still extended, as
// MissingSegments states.
func TestALoneUnkeptRowIsReadAtItsOwnExtent(t *testing.T) {
	t.Parallel()
	grid := api.GridConfig{SegmentDuration: 2 * VideoTimescale, Timescale: VideoTimescale, AvailabilityStart: Epoch()}
	now := Epoch().Add(200 * 2 * time.Second)
	edge := SegmentAt(grid, now) - 1
	for _, c := range []struct {
		name   string
		unkept bool
		wantTo int64
	}{
		{"unkept", true, 15},
		{"packager", false, min(edge+1, SegmentAt(grid, now)-DeadlineGraceSegments)},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			row := api.SegmentsMissing{ConfigID: 1, Track: "v", From: 10, To: 15, Detected: now, Unkept: c.unkept}
			in := api.ManifestInput{Grid: grid, Events: []api.TimelineEvent{row}, NowMS: now.UnixMilli()}
			gaps := MissingSegments(in, 1, grid, "v", SegmentRun{First: 0, Last: edge})
			for seg := int64(0); seg <= edge; seg++ {
				want := 10 <= seg && seg < c.wantTo
				if gaps[seg] != want {
					t.Errorf("MissingSegments marks %d %v, want %v: the lone row reads as [10,%d)",
						seg, gaps[seg], want, c.wantTo)
				}
				if got := IsMissing(in, 1, grid, "v", edge, seg); got != want {
					t.Errorf("IsMissing(%d) = %v, want %v", seg, got, want)
				}
			}
		})
	}
}
