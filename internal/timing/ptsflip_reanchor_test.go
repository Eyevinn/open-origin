package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is dev-820: dev-727's lone timestamp outlier on the release paths dev-809
// left unscreened. A re-anchor's releases (breakAnchor, reanchorTrack) placed
// a held run whole. Each outlier is now counted once on
// open_origin_pts_implausible_total and the unit dropped.

// outlierRun is what one run of a feed with a one-byte-payload outlier came to:
// whether the outlier reached the output, how many units were counted
// implausible, the first boundary's unit and the stage's clock when it came
// out, how many units missed their deadline, and whether every unit sent is
// accounted for (placed, counted implausible, counted unanchorable, or
// dropped on an edge).
type outlierRun struct {
	emitted     bool
	implausible int
	boundary    api.MediaUnit
	opened      time.Time
	late        int
	balanced    bool
}

func runOutlier(t *testing.T, units []api.MediaUnit, options StageOptions) outlierRun {
	t.Helper()
	report := &recordingReporter{}
	options.Report = report
	placed := runStageClocked(t, units, options)
	got := outlierRun{
		emitted:     slices.ContainsFunc(placed, func(u clockedUnit) bool { return len(u.Unit.Payload) == 1 }),
		implausible: len(report.implausible),
		late:        len(lateDeliveries(t, placed, options.Tracks)),
	}
	if at := slices.IndexFunc(placed, func(u clockedUnit) bool { return u.Boundary }); at >= 0 {
		got.boundary, got.opened = placed[at].Unit, placed[at].clock
	}
	accounted := len(placed) + len(report.implausible) + len(report.unanchorable)
	for _, n := range report.dropped {
		accounted += n
	}
	got.balanced = accounted == len(units)
	return got
}

// reanchor says where the run's first boundary opened.
func (r outlierRun) reanchor() string {
	if r.opened.IsZero() {
		return "nowhere"
	}
	return fmt.Sprintf("on DTS %d at %v", r.boundary.DTS, r.opened.Sub(stageEpoch))
}

// flipped moves one unit's single timestamp (PTS = DTS, a TS feed with no
// B-frames, or AAC) by shift ticks and marks it with a one-byte payload.
func flipped(units []api.MediaUnit, at int, shift int64) []api.MediaUnit {
	units = slices.Clone(units)
	units[at].PTS += shift
	units[at].DTS = units[at].PTS
	units[at].Payload = []byte{1}
	return units
}

// TestAnOutlierInARunAnAudioTrackRemapsIsCounted is reanchorTrack's release
// (dev-233): an audio track restarts alone and its fifth unit restates its
// parameter sets, so the run is a Configuration change (Reconfigured) the
// audio cannot break the anchor for, and the track takes a map of its own.
// The run's third unit, its timestamp moved forward by 2^17 ticks, was placed
// on that map, uncounted.
func TestAnOutlierInARunAnAudioTrackRemapsIsCounted(t *testing.T) {
	t.Parallel()
	f := restartFixture{before: 20 * time.Second, gap: 10 * time.Second, after: 20 * time.Second}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	feed := f.units()
	seam := stageEpoch.Add(f.before + f.gap)
	var returned []int
	for i, u := range feed {
		if u.TrackID == "a-main" && !u.ArrivalTS.Before(seam) {
			returned = append(returned, i)
		}
	}
	feed[returned[4]].ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}}
	control := runOutlier(t, feed, options)
	if control.implausible != 0 || !control.balanced {
		t.Fatalf("the control counted %d implausible, balanced %t", control.implausible, control.balanced)
	}
	got := runOutlier(t, flipped(feed, returned[2], 1<<17), options)
	if got.emitted || got.implausible != 1 || !got.balanced {
		t.Errorf("AAC unit 2 of the remapped run +2^17: emitted %t, counted %d implausible, balanced %t; "+
			"want it dropped and counted once", got.emitted, got.implausible, got.balanced)
	}
	if got.late > control.late {
		t.Errorf("%d units missed their deadline, the control %d", got.late, control.late)
	}
}
