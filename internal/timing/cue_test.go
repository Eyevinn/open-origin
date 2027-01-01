package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

func TestTheCuesOfADroppedUnitGoToItsTracksNextOne(t *testing.T) {
	arrival := time.Unix(1_800_000_000, 0)
	unit := func(track api.TrackID, pts int64, after time.Duration, cues ...string) api.MediaUnit {
		u := api.MediaUnit{TrackID: track, PTS: pts, ArrivalTS: arrival.Add(after)}
		for _, cue := range cues {
			u.Cues = append(u.Cues, []byte(cue))
		}
		return u
	}
	said := func(u api.MediaUnit) (all string) {
		for _, cue := range u.Cues {
			all += string(cue)
		}
		return all
	}
	give := func(held *pendingCues, to api.MediaUnit) (string, int) {
		lost := held.give(&to, MPEG2TSTimescale, time.Second)
		return said(to), lost
	}

	t.Run("ahead of its own, once", func(t *testing.T) {
		var held pendingCues
		held.keep(unit("v", 90_000, 0, "a"))
		held.keep(unit("v", 93_600, 40*time.Millisecond, "b"))
		if got, _ := give(&held, unit("a", 97_200, 80*time.Millisecond)); got != "" {
			t.Errorf("another track's unit took %q", got)
		}
		if got, lost := give(&held, unit("v", 97_200, 80*time.Millisecond, "c")); got != "abc" || lost != 0 {
			t.Errorf("the next unit carries %q and %d were lost, want abc and none", got, lost)
		}
		if got, _ := give(&held, unit("v", 100_800, 120*time.Millisecond)); got != "" {
			t.Errorf("the unit after it carries %q again", got)
		}
	})
	t.Run("across the 33-bit wrap", func(t *testing.T) {
		var held pendingCues
		held.keep(unit("v", ptsWrap-3_600, 0, "a"))
		if got, lost := give(&held, unit("v", 0, 40*time.Millisecond)); got != "a" || lost != 0 {
			t.Errorf("the unit past the wrap carries %q and %d were lost, want a and none", got, lost)
		}
	})
	t.Run("never onto another timeline", func(t *testing.T) {
		var held pendingCues
		held.keep(unit("v", 90_000_000, 0, "a"))
		if got, lost := give(&held, unit("v", 0, 40*time.Millisecond)); got != "" || lost != 1 {
			t.Errorf("the restarted encoder's unit carries %q and %d were lost, want nothing and one", got, lost)
		}
	})
	t.Run("bounded", func(t *testing.T) {
		var held pendingCues
		for range maxPendingCues + 9 {
			held.keep(unit("v", 0, 0, "x"))
		}
		if got, _ := give(&held, unit("v", 0, 0)); len(got) != maxPendingCues {
			t.Errorf("%d cues were held, want %d", len(got), maxPendingCues)
		}
	})
}
