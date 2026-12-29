package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A segmentDuration change mints a Configuration on a live node, and its row
// carries its own grid (dev-498). These tests hold the projection's arithmetic to
// each Configuration's own grid wherever a number of one grid meets a number
// of another (dev-533, dev-539).

// regrid is pushGrid at another d: the same origin and timescale (TIME-1).
func regrid(d time.Duration) api.GridConfig {
	grid := pushGrid
	grid.SegmentDuration = TicksIn(d, grid.Timescale)
	return grid
}

// TestBoundOnRestatesATakeoverOnTheBoundedSpansGrid is BoundOn's rounding: a
// takeover on the other grid's boundary is the same instant on this one, and a
// takeover inside one of this grid's positions bounds the span below it, so no
// position it bounds runs past the instant the successor took over.
func TestBoundOnRestatesATakeoverOnTheBoundedSpansGrid(t *testing.T) {
	t.Parallel()
	two, three, six := regrid(2*time.Second), regrid(3*time.Second), regrid(6*time.Second)
	for _, c := range []struct {
		name            string
		grid, successor api.GridConfig
		takeover, want  int64
	}{
		{"one grid", two, two, 15, 15},
		{"d up, on the boundary", two, six, 5, 15},      // 30 s
		{"d down, on the boundary", six, two, 15, 5},    // 30 s
		{"d down, inside a position", six, two, 16, 5},  // 32 s falls in [30 s, 36 s)
		{"d up, inside a position", two, three, 11, 16}, // 33 s falls in [32 s, 34 s)
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := BoundOn(c.grid, c.successor, c.takeover); got != c.want {
				t.Errorf("BoundOn = %d, want %d", got, c.want)
			}
		})
	}
}

// TestFillBoundsStatesEachBoundOnItsOwnSpansGrid: the bound is compared with
// positions of the span it bounds, so it is stated on that span's grid. On the
// successor's grid, a d increase bounds the retired span below its own
// handover, dropping it outright, and a decrease bounds it past the live edge.
func TestFillBoundsStatesEachBoundOnItsOwnSpansGrid(t *testing.T) {
	t.Parallel()
	type gridded struct {
		takeover, bound int64
		grid            api.GridConfig
	}
	fill := func(spans []gridded) []gridded {
		return FillBounds(spans,
			func(s gridded) int64 { return s.takeover },
			func(s gridded) api.GridConfig { return s.grid },
			func(s gridded, bound int64) gridded { s.bound = bound; return s })
	}
	two := regrid(2 * time.Second)
	for _, c := range []struct {
		name      string
		successor gridded
		want      int64
	}{
		{"d up", gridded{takeover: 297784205, grid: regrid(6 * time.Second)}, 893352615},
		{"d down", gridded{takeover: 1786705230, grid: regrid(time.Second)}, 893352615},
		{"d down, off the boundary", gridded{takeover: 1786705231, grid: regrid(time.Second)}, 893352615},
	} {
		t.Run(c.name, func(t *testing.T) {
			kept := fill([]gridded{{takeover: 893352600, grid: two}, c.successor})
			if len(kept) != 2 {
				t.Fatalf("FillBounds kept %d spans, want 2", len(kept))
			}
			if kept[0].bound != c.want {
				t.Errorf("the retired span's bound = %d, want %d on its own grid", kept[0].bound, c.want)
			}
		})
	}
}

// TestARetiredConfigurationsOpenSpanIsExtendedOnItsOwnGrid (dev-539). A retired
// Configuration whose outage row was never amended, because its process died
// before the span closed, is extended to its bound. The frontier that caps the
// extension is taken on the retired grid. On the live grid after a d increase
// it is a third of the number, so the outage stopped at its first row and every
// position after it was listed as a segment that 404s.
func TestARetiredConfigurationsOpenSpanIsExtendedOnItsOwnGrid(t *testing.T) {
	t.Parallel()
	retired := regrid(2 * time.Second)
	const from, bound = int64(893352600), int64(893352615)
	now := InstantOfSegment(retired, bound).Add(30 * time.Second)
	in := api.ManifestInput{
		Grid: regrid(6 * time.Second),
		Events: []api.TimelineEvent{api.SegmentsMissing{
			ConfigID: 1, Track: "v", From: from, To: from + 1, Detected: InstantOfSegment(retired, from),
		}},
		NowMS: now.UnixMilli(),
	}

	gaps := MissingSegments(in, 1, retired, "v", SegmentRun{First: from, Last: bound - 1})
	for seg := from; seg < bound; seg++ {
		if !gaps[seg] {
			t.Errorf("position %d, inside the retired Configuration's open outage and below its bound %d,"+
				" is not marked missing", seg, bound)
		}
	}
	if len(gaps) != int(bound-from) {
		t.Errorf("%d positions marked missing, want %d", len(gaps), bound-from)
	}
}

// TestOccupiedOnRestatesAPredecessorsPositionOnTheSuccessorsGrid is OccupiedOn's
// rounding (dev-559): the last position of the successor's grid that still holds
// part of the predecessor's, which is the one holding the end of it unless that
// one begins exactly there.
func TestOccupiedOnRestatesAPredecessorsPositionOnTheSuccessorsGrid(t *testing.T) {
	t.Parallel()
	two, three, six := regrid(2*time.Second), regrid(3*time.Second), regrid(6*time.Second)
	for _, c := range []struct {
		name           string
		grid, prior    api.GridConfig
		occupied, want int64
	}{
		{"one grid", two, two, 15, 15},
		{"d up, ending on a boundary", six, two, 14, 4},          // [28 s, 30 s) ends where 5 begins
		{"d up, ending inside a position", six, two, 15, 5},      // [30 s, 32 s) ends inside [30 s, 36 s)
		{"d down, ending on a boundary", two, six, 5, 17},        // [30 s, 36 s) ends where 18 begins
		{"d down, ending inside a position", two, three, 10, 16}, // [30 s, 33 s) ends inside [32 s, 34 s)
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := OccupiedOn(c.grid, c.prior, c.occupied); got != c.want {
				t.Errorf("OccupiedOn = %d, want %d", got, c.want)
			}
		})
	}
}

// TestAnAnchorIsPushedPastAHandoverFromAnotherGridByAtMostOneD (dev-559) is
// PushPast fed the way Sink.open feeds it after a segmentDuration change: the
// predecessor's handover, a position on its own grid, restated by OccupiedOn. An
// anchor at or past the end of the predecessor's handover cell is left alone,
// and one inside it is pushed to the first boundary of its own grid at or after
// that end — never further, and never short of it, which is what BoundOn needs
// to keep the predecessor's span. Raw, a handover off a 2 s grid read on a 4 s
// one pushed the anchor half a century.
func TestAnAnchorIsPushedPastAHandoverFromAnotherGridByAtMostOneD(t *testing.T) {
	t.Parallel()
	handedOver := time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)
	for _, d := range []struct{ prior, grid time.Duration }{
		{2 * time.Second, 2 * time.Second},
		{2 * time.Second, 4 * time.Second},
		{2 * time.Second, 6 * time.Second},
		{4 * time.Second, 2 * time.Second},
		{6 * time.Second, 4 * time.Second},
		{3 * time.Second, 2 * time.Second},
	} {
		prior, grid := regrid(d.prior), regrid(d.grid)
		occupied := SegmentAt(prior, handedOver)
		end := InstantOfSegment(prior, occupied+1)
		for _, after := range []time.Duration{0, d.prior / 2, d.prior, 20 * time.Second} {
			name := d.prior.String() + "_to_" + d.grid.String() + "_at_+" + after.String()
			t.Run(name, func(t *testing.T) {
				at := InstantOfSegment(grid, SegmentAt(grid, InstantOfSegment(prior, occupied).Add(after)))
				stated := api.TimingAnchor{PTS: 90000, At: at}
				pushed := PushPast(stated, grid, OccupiedOn(grid, prior, occupied))

				if !at.Before(end) {
					if pushed != stated {
						t.Errorf("an anchor at %s, at or past the predecessor's end %s, was pushed to %s",
							at, end, pushed.At)
					}
					return
				}
				if pushed.At.Before(end) || !pushed.At.Before(end.Add(d.grid)) {
					t.Errorf("an anchor at %s was pushed to %s; want the first %s boundary at or after %s",
						at, pushed.At, d.grid, end)
				}
				if bound := BoundOn(prior, grid, SegmentAt(grid, pushed.At)); bound <= occupied {
					t.Errorf("the pushed handover bounds the predecessor at %d, at or below its handover %d",
						bound, occupied)
				}
			})
		}
	}
}
