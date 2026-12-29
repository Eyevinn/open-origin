package packager

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestTheDeadlineBackstopIsTheWindowsPositions pins DeadlineBackstop's
// derivation, ceil(window / d), at the defaults and off them (dev-2677): 30 at a
// 60 s window on a 2 s grid, rounded up where the window is not whole positions.
func TestTheDeadlineBackstopIsTheWindowsPositions(t *testing.T) {
	for _, row := range []struct {
		window, d time.Duration
		want      int64
	}{
		{60 * time.Second, 2 * time.Second, 30}, // the defaults
		{4 * time.Hour, 2 * time.Second, 7200},  // the default window with node.segdir
		{61 * time.Second, 2 * time.Second, 31}, // a window that is not whole positions
		{60 * time.Second, 6 * time.Second, 10}, // a longer d
		{0, 2 * time.Second, 0},                 // no window: a box-level test's
	} {
		if got := DeadlineBackstop(row.window, row.d); got != row.want {
			t.Errorf("DeadlineBackstop(%s, %s) = %d, want %d", row.window, row.d, got, row.want)
		}
	}
}

// TestAStallLongerThanTheWindowFailsTheBackstop is what an operator sees of
// the derivation: one CheckDeadlines call that finds a 60 s window's 30
// positions overdue on a 2 s grid resolves them, and one that finds 31 fails,
// which restarts the channel (sink.go). It was 100000 positions, about 55 hours.
func TestAStallLongerThanTheWindowFailsTheBackstop(t *testing.T) {
	for _, row := range []struct {
		overdue int64
		fails   bool
	}{{30, false}, {31, true}} {
		media, err := New(Options{
			Writer: newRecordingWriter(),
			Tracks: []TrackSpec{videoSpec()},
			Clock:  frozenClock{at: packagerEpoch},
			Window: 60 * time.Second,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, unit := range fixtureUnits() {
			if unit.Unit.TrackID != videoSpec().ID {
				continue
			}
			unit.ConfigID = 3
			if err := media.Push(unit); err != nil {
				t.Fatalf("Push: %v", err)
			}
		}

		grid := fixtureGrid(t)
		videoGrid, err := grid.Track(timing.VideoTimescale)
		if err != nil {
			t.Fatal(err)
		}
		d := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
		openSeg := firstSegment + wholeSegments
		ordinaryClose := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale)
		// Position openSeg+k falls due its grace after its end, so at this
		// instant positions openSeg through openSeg+overdue-1 are overdue.
		at := ordinaryClose.Add(time.Duration(row.overdue-1)*d + time.Duration(timing.DeadlineGraceSegments)*d)

		err = media.CheckDeadlines(at)
		if row.fails {
			if err == nil || !strings.Contains(err.Error(), "in 30 checks") {
				t.Errorf("%d positions overdue at once gave %v, want the backstop's failure after 30", row.overdue, err)
			}
		} else if err != nil {
			t.Errorf("%d positions overdue at once failed: %v", row.overdue, err)
		}
	}
}
