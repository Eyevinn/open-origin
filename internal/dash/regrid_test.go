package dash

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestARetiredPeriodOnAnotherDIsServedForExactlyOneWindow (#533). A
// segmentDuration change mints a Configuration whose row carries the new grid,
// and the retired Period is still bounded on its own grid. Its bound was the
// successor's handover as a number on the successor's grid. After a d increase
// that is a third of the retired numbers, so the Period left at the handover.
// After a decrease it is twice them, so the Period never left, listing
// positions its writer never produced.
//
// Swept at one-second refreshes from the handover to past one window, in both
// addressing modes, for the same d, a d increase, a d decrease, and a handover
// off the retired grid's boundary in each direction. The retired Period is
// described from the handover, continuously, until the window's start passes
// the end of its last position; its init is named exactly while it is
// described; and its timeline ends at that position, the last one that ends by
// the handover. Off the boundary that is one before the cell the handover falls
// in, because that cell runs past the instant the successor took over
// (timing.BoundOn).
func TestARetiredPeriodOnAnotherDIsServedForExactlyOneWindow(t *testing.T) {
	const d1 = 2 * time.Second
	for _, c := range []struct {
		name     string
		d2       time.Duration
		handover time.Duration // past reconfigureEpoch, on the successor's grid
	}{
		{"same d", d1, 30 * time.Second},
		{"d up", 6 * time.Second, 30 * time.Second},
		{"d down", time.Second, 30 * time.Second},
		{"d up off the retired grid", 3 * time.Second, 33 * time.Second},
		{"d down off the retired grid", time.Second, 31 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			handoverAt := reconfigureEpoch.Add(c.handover)
			// The end of the last position that ends by the handover.
			lastEnd := handoverAt.Truncate(d1)
			goneAt := lastEnd.Add(retirementWindow)
			wantEnd := strconv.FormatInt(lastEnd.Unix()*240000, 10)

			gone := time.Time{}
			for step := range 75 {
				at := handoverAt.Add(time.Duration(step) * time.Second)
				in := regridded(at, c.d2, handoverAt)
				number := mustRender(t, in)
				timeline := mustRenderTimeline(t, in)

				described := strings.Contains(number, `id="cfg-1"`)
				if described != strings.Contains(timeline, `id="cfg-1"`) {
					t.Fatalf("at %s the two modes disagree about cfg-1:\n%s\n---\n%s", at, number, timeline)
				}
				if named := strings.Contains(number, `initialization="../1/v720/init-1.mp4"`); named != described {
					t.Errorf("at %s cfg-1's init named = %v, described = %v:\n%s", at, named, described, number)
				}
				if !described {
					if gone.IsZero() {
						gone = at
					}
					continue
				}
				if !gone.IsZero() {
					t.Fatalf("cfg-1 was dropped at %s and described again at %s:\n%s", gone, at, number)
				}
				if got := retiredTimelineEnd(t, timeline); got != wantEnd {
					t.Fatalf("at %s cfg-1's video timeline ends at tick %s, want %s (%s):\n%s",
						at, got, wantEnd, lastEnd, timeline)
				}
			}
			if !gone.Equal(goneAt) {
				t.Errorf("cfg-1 stopped being described at %s, want %s — one %s window after the end"+
					" of its last position", gone, goneAt, retirementWindow)
			}
		})
	}
}

// regridded is reconfigured with the successor on d2 and taking over at
// handoverAt: its row, its Interval and the grid in force all say d2, and cfg-1
// keeps d = 2 s, its writer stopping at the handover.
func regridded(at time.Time, d2 time.Duration, handoverAt time.Time) api.ManifestInput {
	in := reconfigured(at)
	in.Grid.SegmentDuration = int64(d2/time.Second) * in.Grid.Timescale
	closed := in.Events[2].(api.IntervalClosed)
	closed.Closed = handoverAt
	second := in.Events[3].(api.ConfigurationOpened)
	second.Grid, second.Opened = in.Grid, handoverAt
	opened := in.Events[4].(api.IntervalOpened)
	opened.Anchor.At, opened.Opened = handoverAt, handoverAt
	in.Events[2], in.Events[3], in.Events[4] = closed, second, opened
	return in
}

// retiredTimelineEnd is the tick cfg-1's first S run ends at, t + d·(r+1), read
// off the document rather than recomputed. The video AdaptationSet comes first
// and the fixture records no outage, so that run is the video's whole timeline.
func retiredTimelineEnd(t *testing.T, timeline string) string {
	t.Helper()
	period, _, _ := strings.Cut(timeline, `<Period id="cfg-2"`)
	_, run, found := strings.Cut(period, "<S ")
	if !found {
		t.Fatalf("cfg-1 lists no S run:\n%s", timeline)
	}
	run, _, _ = strings.Cut(" "+run, ">")
	attr := func(name string) int64 {
		_, value, found := strings.Cut(run, " "+name+`="`)
		if !found {
			return 0
		}
		value, _, _ = strings.Cut(value, `"`)
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			t.Fatalf("S@%s = %q: %v", name, value, err)
		}
		return n
	}
	return strconv.FormatInt(attr("t")+attr("d")*(attr("r")+1), 10)
}
