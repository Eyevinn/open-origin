package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: audio arriving ahead of its video across a break (dev-1099's lane at
// d = 1 s): the leading audio run is kept, not lost to the break.

// leadCutShape is dev-1099's gap lane at d = 1 s: one encoder, video at 25 fps
// with a 2 s GOP and AAC audio arriving lead ahead of the video of the same
// PTS, both lagging the wall clock by 1 s at the anchor and closing to 200 ms
// ahead of it by media 20 s, a cut from media 4 s to 100 ms before the IDR at
// media 46 s, and each track's first unit after it flagged as a resumed
// session.
func leadCutShape(lead, phase time.Duration) []api.MediaUnit {
	const vStep, aStep, base = MPEG2TSTimescale / 25, MPEG2TSTimescale * 1024 / 48000, 126000
	const total, cutFrom, cutTo = 60 * time.Second, 4 * time.Second, 46*time.Second - 100*time.Millisecond
	lag := func(m time.Duration) time.Duration {
		const l0, l1 = time.Second, -200 * time.Millisecond
		switch {
		case m < 500*time.Millisecond:
			return l0
		case m > 20*time.Second:
			return l1
		}
		return l0 + (l1-l0)*(m-500*time.Millisecond)/(19500*time.Millisecond)
	}
	var units []api.MediaUnit
	add := func(track api.TrackID, step int64, ra func(int) bool, lead time.Duration) {
		flagged := false
		for i := 0; ; i++ {
			m := time.Duration(int64(i)*step) * time.Second / time.Duration(MPEG2TSTimescale)
			if m >= total {
				return
			}
			if m >= cutFrom && m < cutTo {
				continue
			}
			unit := api.MediaUnit{TrackID: track, PTS: base + int64(i)*step, DTS: base + int64(i)*step,
				RandomAccess: ra(i), ArrivalTS: stageEpoch.Add(phase + m + lag(m) - lead)}
			if m >= cutTo && !flagged {
				unit.Discontinuity, flagged = true, true
			}
			units = append(units, unit)
		}
	}
	add("v720", vStep, func(i int) bool { return i%50 == 0 }, 0)
	add("a-main", aStep, func(int) bool { return true }, lead)
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// TestAnAudioRunLeadingItsVideoIsKeptAcrossABreak is dev-1959. Audio that led its
// video by more than DriftTolerance on the closed Interval reads that lead from
// zero on the new map, so the re-anchor holds it, and the re-map puts it where
// its video's offset plus the lead the closed Interval measured puts it
// (abandonedSkew), which is exactly where it already sits. That shift of zero
// was read as a run the re-map could not act on, and the run was refused, 256
// units at a time. Every unit sent is placed or counted on one of the stage's
// counters, and none of the audio is unanchorable.
func TestAnAudioRunLeadingItsVideoIsKeptAcrossABreak(t *testing.T) {
	for _, row := range []struct{ lead, phase time.Duration }{
		{700 * time.Millisecond, 600 * time.Millisecond},
		{900 * time.Millisecond, 800 * time.Millisecond},
		{1400 * time.Millisecond, 300 * time.Millisecond},
	} {
		t.Run(fmt.Sprintf("%v/%v", row.lead, row.phase), func(t *testing.T) {
			options := twoTracks()
			options.SegmentDuration = VideoTimescale
			options.PaceToArrival = true
			options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: 500 * time.Millisecond, Debounce: 8}
			options.Resumed = func(u api.MediaUnit) bool { return u.Discontinuity }
			report := &recordingReporter{}
			options.Report = report
			units := leadCutShape(row.lead, row.phase)
			placed := runStageClocked(t, units, options)

			counted := map[api.TrackID]int{}
			for _, u := range units {
				counted[u.TrackID]++
			}
			for _, p := range placed {
				counted[p.Unit.TrackID]--
			}
			for _, tracks := range report.droppedTracks {
				for track, n := range tracks {
					counted[track] -= n
				}
			}
			unanchorable := map[api.TrackID]int{}
			for _, u := range report.unanchorable {
				counted[u.track]--
				unanchorable[u.track]++
			}
			for _, u := range report.implausible {
				counted[u.track]--
			}
			for track, n := range counted {
				if n != 0 {
					t.Errorf("%s: %d units sent and neither placed nor counted, want every unit placed, dropped, "+
						"unanchorable or implausible", track, n)
				}
			}
			if n := unanchorable["a-main"]; n != 0 {
				t.Errorf("%d audio units unanchorable, want 0: a run that already sits on its video's offset plus "+
					"the closed Interval's lead is released on the map in force", n)
			}
		})
	}
}
