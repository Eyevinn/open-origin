package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The cause a re-anchor records on the boundary it opens (dev-759), which
// open_origin_reanchors_total reads: an encoder restart or replay is a timeline
// break, a torn session back on the old timeline is a rebind (dev-471), and a torn
// session on a timeline of its own is a timeline break, not a rebind (dev-814).
// Only a boundary carries a cause. The jumped and rebindUnits fixtures here are
// shared with other tests in the package.

// TestAReanchorSaysWhyItOpened is dev-759: every boundary a re-anchor opens
// carries the cause the stage could tell at it, so open_origin_reanchors_total
// can read a rebind apart from an encoder restart.
func TestAReanchorSaysWhyItOpened(t *testing.T) {
	t.Parallel()
	late := lateShape{fps: 25, seconds: 200, snap: time.Second, returnAt: 120 * time.Second, outage: 6 * time.Second}
	torn := lateReturnOptions(false)
	torn.Resumed = func(u api.MediaUnit) bool { return u.Discontinuity }

	for _, c := range []struct {
		name    string
		units   []api.MediaUnit
		options StageOptions
		want    ReanchorCause
	}{
		// A timeline begun again: 10 s ahead, or half a second behind (an
		// encoder restarted less than the tolerance into its run, dev-269).
		{"an encoder restart", jumped(skewedVideoUnits(25*120, 0), 60*time.Second, 10*time.Second),
			lateReturnOptions(false), CauseTimeline},
		{"a replay", jumped(skewedVideoUnits(25*120, 0), 60*time.Second, -500*time.Millisecond),
			lateReturnOptions(false), CauseTimeline},
		// dev-471's shape: a session that followed a lost one, back on the
		// timeline the lost one was on.
		{"a rebind", rebindUnits(late.units(), late.returnAt), torn, CauseRebind},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantCauses(t, runStage(t, c.units, c.options), c.want)
		})
	}
	// And only a boundary carries one.
	for _, u := range runStage(t, jumped(skewedVideoUnits(25*120, 0), 60*time.Second, 10*time.Second), lateReturnOptions(false)) {
		if !u.Boundary && u.Cause != "" {
			t.Fatalf("a unit that opens nothing carries cause %q", u.Cause)
		}
	}
}

// TestATornSessionOnANewTimelineIsATimelineBreak (dev-814): every datagram
// session that follows a lost one is torn (its first unit is stamped, dev-471),
// so an SRT, UDP or RTP encoder killed and restarted comes back torn, on a
// timeline of its own. That is an encoder restart, timeline, not a rebind: a
// rebind is a torn session back on the old timeline. The cause read the stamp
// alone and counted it rebind.
func TestATornSessionOnANewTimelineIsATimelineBreak(t *testing.T) {
	t.Parallel()
	late := lateShape{fps: 25, seconds: 200, snap: time.Second, returnAt: 120 * time.Second, outage: 6 * time.Second}
	torn := lateReturnOptions(false)
	torn.Resumed = func(u api.MediaUnit) bool { return u.Discontinuity }

	for _, by := range []time.Duration{10 * time.Second, -60 * time.Second} {
		t.Run(by.String(), func(t *testing.T) {
			restarted := jumped(rebindUnits(late.units(), late.returnAt), late.returnAt, by)
			wantCauses(t, runStage(t, restarted, torn), CauseTimeline)
		})
	}
}

// wantCauses fails unless the run opened at least one Interval and every
// boundary carries want.
func wantCauses(t *testing.T, placed []GridUnit, want ReanchorCause) {
	t.Helper()
	boundaries := boundaryUnits(placed)
	if len(boundaries) == 0 {
		t.Fatal("the fixture opened no Interval")
	}
	for _, b := range boundaries {
		if b.Cause != want {
			t.Errorf("a boundary at %v carries cause %q, want %q",
				ticksDuration(b.Unit.DTS, MPEG2TSTimescale), b.Cause, want)
		}
	}
}

// jumped moves every unit from media time at on by a timeline jump, as an
// encoder that began its timestamps again does; arrivals are unchanged.
func jumped(units []api.MediaUnit, at, by time.Duration) []api.MediaUnit {
	from := int64(at) * MPEG2TSTimescale / int64(time.Second)
	jump := int64(by) * MPEG2TSTimescale / int64(time.Second)
	for i := range units {
		if units[i].DTS >= from {
			units[i].PTS += jump
			units[i].DTS += jump
		}
	}
	return units
}

// rebindUnits stamps the first unit of the return, as a door's rebind does
// (dev-471).
func rebindUnits(units []api.MediaUnit, returnAt time.Duration) []api.MediaUnit {
	for i := range units {
		if time.Duration(units[i].DTS)*time.Second/time.Duration(MPEG2TSTimescale) >= returnAt {
			units[i].Discontinuity = true
			break
		}
	}
	return units
}
