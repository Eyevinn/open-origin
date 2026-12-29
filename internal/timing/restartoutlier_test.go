package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A lone timestamp outlier inside a restart's debounce window (dev-822). An encoder
// restarts after an outage on timestamps begun again at zero, and one unit of the
// restart is moved forward by 2^17 ticks. The outlier used to break the run's
// equal steps and conceal the restart onto the anchor it had left, placing
// audio past every deadline. Both tests compare against an unflipped control:
// the outlier is dropped and counted once, and on the video track the Interval
// opens on the control's IDR, as many frames later as the run had held.
// restartloss_test.go is the same restart with a unit lost instead (dev-914).

// TestALoneOutlierInARestartsDebounceWindowLeavesItsReanchor is dev-822: an
// encoder restarts after a 10 s outage on timestamps begun again at zero, with
// its video or without it, and one AAC unit of the restart has its single
// timestamp (PTS = DTS) moved forward by 2^17 ticks, at each of the restart's
// first 13 audio units. Inside the classification's eight-unit debounce window
// the outlier broke the run's equal steps, the run was concealed onto the
// anchor it had left, the concealing release dropped the restart's genuine
// first unit with the outlier (from the last unit placed, which the outlier was
// its only neighbour against), and the old anchor placed the audio past every
// deadline: 937 units late without video, 7 with it.
// The outlier is now dropped from the held run, counted once, before classify
// reads it, and the run re-anchors as the control does.
func TestALoneOutlierInARestartsDebounceWindowLeavesItsReanchor(t *testing.T) {
	t.Parallel()
	for _, video := range []bool{true, false} {
		f := restartFixture{before: 20 * time.Second, gap: 10 * time.Second, after: 20 * time.Second, videoReturns: video}
		options := twoTracks()
		options.PaceToArrival = true
		options.Classification = issue233Policy()
		feed := f.units()
		seam := stageEpoch.Add(f.before + f.gap)
		restarted := func(u api.MediaUnit) bool { return u.TrackID == "a-main" && !u.ArrivalTS.Before(seam) }

		control := runOutlier(t, feed, options)
		if control.implausible != 0 || !control.balanced || control.late != 0 {
			t.Fatalf("video=%t: the control counted %d implausible, balanced %t, %d late",
				video, control.implausible, control.balanced, control.late)
		}
		for nth := range 13 {
			t.Run(fmt.Sprintf("video=%t/unit=%d", video, nth), func(t *testing.T) {
				k := -1
				at := slices.IndexFunc(feed, func(u api.MediaUnit) bool {
					if restarted(u) {
						k++
					}
					return k == nth
				})
				units := flipped(feed, at, 1<<17)
				got := runOutlier(t, units, options)
				if got.emitted || got.implausible != 1 || !got.balanced {
					t.Errorf("emitted %t, counted %d implausible, balanced %t; want it dropped and counted once",
						got.emitted, got.implausible, got.balanced)
				}
				if got.late != control.late {
					t.Errorf("%d units missed their deadline, the control %d", got.late, control.late)
				}
				if got.boundary.DTS != control.boundary.DTS || !got.opened.Equal(control.opened) {
					t.Errorf("the first Interval opened %s, the control's %s", got.reanchor(), control.reanchor())
				}
				if nth == 0 {
					return
				}
				// The restart's own first unit is no outlier, whatever its
				// neighbour is.
				placed := runStageClocked(t, units, options)
				if !slices.ContainsFunc(placed, func(u clockedUnit) bool { return restarted(u.Unit) && u.Unit.DTS == 0 }) {
					t.Error("the restart's first audio unit was not placed")
				}
			})
		}
	}
}

// TestALoneVideoOutlierInARestartsDebounceWindowOpensFramesLater is dev-822's
// rule on the anchoring track: the same restart with its video, one video unit
// of the restart (the 4th, inside the debounce window) moved forward by 2^17
// ticks. It made the video run conceal onto the anchor it had left, 7 units
// late. It is now dropped and counted once, and the re-anchor is the control's
// IDR. What it costs is when: a dropped unit counts toward no Debounce and
// classify reads the run from the unit after it, so the Interval opens as many
// video frames after the control's as the run had held by then, the outlier
// included (4).
func TestALoneVideoOutlierInARestartsDebounceWindowOpensFramesLater(t *testing.T) {
	t.Parallel()
	const nth = 3
	f := restartFixture{before: 20 * time.Second, gap: 10 * time.Second, after: 20 * time.Second, videoReturns: true}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	feed := f.units()
	seam := stageEpoch.Add(f.before + f.gap)

	control := runOutlier(t, feed, options)
	if control.implausible != 0 || !control.balanced || control.late != 0 {
		t.Fatalf("the control counted %d implausible, balanced %t, %d late",
			control.implausible, control.balanced, control.late)
	}
	at := slices.IndexFunc(feed, func(u api.MediaUnit) bool {
		return u.TrackID == "v720" && !u.ArrivalTS.Before(seam) && u.DTS == nth*videoStep
	})
	got := runOutlier(t, flipped(feed, at, 1<<17), options)
	if got.emitted || got.implausible != 1 || !got.balanced {
		t.Errorf("emitted %t, counted %d implausible, balanced %t; want it dropped and counted once",
			got.emitted, got.implausible, got.balanced)
	}
	if got.late != control.late {
		t.Errorf("%d units missed their deadline, the control %d", got.late, control.late)
	}
	frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
	if want := control.opened.Add((nth + 1) * frame); got.boundary.DTS != control.boundary.DTS || !got.opened.Equal(want) {
		t.Errorf("the first Interval opened %s, want DTS %d at %v (the control's %s, %d frames later)",
			got.reanchor(), control.boundary.DTS, want.Sub(stageEpoch), control.reanchor(), nth+1)
	}
}
