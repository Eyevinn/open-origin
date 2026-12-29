package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A unit lost in transit early in a restart (dev-914): the restart of
// restartoutlier_test.go (dev-822) with one unit of the restarted run deleted
// instead of corrupted, at each of its first 13 units, on the audio with and
// without video and on the video. The loss used to leave a two-frame step that
// concealed the run onto its old anchor. Every unit must now be on time, and a
// lost video unit opens the Interval on the control's IDR, as many frames later
// as the run had held.

// TestAUnitLostEarlyInARestartLeavesItsReanchor is dev-914: the restart of
// TestALoneOutlierInARestartsDebounceWindowLeavesItsReanchor, with one unit of
// the restarted run lost in transit instead of corrupted, at each of its first
// 13 units, on the audio with and without the video and on the video. Inside
// the eight-unit debounce window the loss left one step of two frames, the
// run's steps did not agree, and it was concealed onto the anchor it had left:
// without video the old anchor placed the audio past its deadline for good,
// 937 units late, and with it 8 or 9 units late, the video re-anchoring two seconds later. The
// run is now read from the unit after the loss, and every unit is on time. A
// lost video unit costs when, as dev-822's outlier does: the Interval opens on the
// control's IDR, as many frames after the control's as the run had held, the
// lost one included.
func TestAUnitLostEarlyInARestartLeavesItsReanchor(t *testing.T) {
	t.Parallel()
	cells := []struct {
		track api.TrackID
		video bool
	}{{"a-main", false}, {"a-main", true}, {"v720", true}}
	for _, cell := range cells {
		f := restartFixture{before: 20 * time.Second, gap: 10 * time.Second, after: 20 * time.Second, videoReturns: cell.video}
		options := twoTracks()
		options.PaceToArrival = true
		options.Classification = issue233Policy()
		feed := f.units()
		seam := stageEpoch.Add(f.before + f.gap)

		control := runOutlier(t, feed, options)
		if control.implausible != 0 || !control.balanced || control.late != 0 {
			t.Fatalf("video=%t: the control counted %d implausible, balanced %t, %d late",
				cell.video, control.implausible, control.balanced, control.late)
		}
		for nth := range 13 {
			t.Run(fmt.Sprintf("%s/video=%t/lost=%d", cell.track, cell.video, nth), func(t *testing.T) {
				k := -1
				at := slices.IndexFunc(feed, func(u api.MediaUnit) bool {
					if u.TrackID == cell.track && !u.ArrivalTS.Before(seam) {
						k++
					}
					return k == nth
				})
				got := runOutlier(t, slices.Delete(slices.Clone(feed), at, at+1), options)
				if got.implausible != 0 || !got.balanced {
					t.Errorf("counted %d implausible, balanced %t; a lost unit is no outlier", got.implausible, got.balanced)
				}
				if got.late != control.late {
					t.Errorf("%d units missed their deadline, the control %d", got.late, control.late)
				}
				if cell.track == "v720" && nth == 0 {
					return // the IDR itself lost: the next GOP start anchors
				}
				want := control.opened
				if cell.track == "v720" && nth < issue233Policy().Debounce {
					frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
					want = want.Add(time.Duration(nth+1) * frame)
				}
				if got.boundary.DTS != control.boundary.DTS || !got.opened.Equal(want) {
					t.Errorf("the first Interval opened %s, want DTS %d at %v (the control's %s)",
						got.reanchor(), control.boundary.DTS, want.Sub(stageEpoch), control.reanchor())
				}
			})
		}
	}
}
