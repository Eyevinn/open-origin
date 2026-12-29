package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAPerTrackAnchorOnADriftingClockCarriesTheClocksDrift is dev-653's residue,
// accepted with drift correction's removal (ADR-0008's 2026-10-12 addendum).
// Both tracks ride one encoder clock that runs off by ppm; fifty minutes into
// the Interval the audio's timeline begins again at zero while the video's
// continues — dev-233's shape, an audio feeder reconnecting — and the audio takes
// a map of its own. Where it belongs is where the channel anchor puts its
// original timestamp, which is where the video of the same instant is.
//
// The map restores the audio to the offset its track began the Interval with.
// On a drifting clock a continuing unit no longer reads that: it reads it plus
// the drift the clock has run since, and so does the video, so the audio comes
// back that far from its pictures — 150 ms early at +50 ppm, 1.5 s either way
// at ±500 ppm, until the next channel re-anchor. That and no more: it is held
// to the clock's drift within maxTrackAnchorAVSkew, the bound reanchorTrack
// itself keeps a re-mapped track to, and at 0 ppm to that bound alone.
func TestAPerTrackAnchorOnADriftingClockCarriesTheClocksDrift(t *testing.T) {
	t.Parallel()
	const restartAt, after = 3000 * time.Second, 60 * time.Second
	for _, ppm := range []float64{0, +50, +500, -500} {
		rate := 1 + ppm/1e6
		wall := func(ticks int64) time.Time {
			return stageEpoch.Add(time.Duration(float64(ticks) * float64(time.Second) /
				float64(MPEG2TSTimescale) / rate))
		}
		ticks := func(d time.Duration) int64 { return int64(float64(TicksIn(d, MPEG2TSTimescale)) * rate) }
		restart, total := ticks(restartAt), ticks(restartAt+after)

		var units []api.MediaUnit
		for frame := 0; int64(frame)*videoStep < total; frame++ {
			v := videoUnit(frame, frame%50 == 0)
			v.ArrivalTS = wall(v.DTS)
			units = append(units, v)
		}
		for frame := 0; int64(frame)*audioStep < total; frame++ {
			a := audioUnit(frame)
			a.ArrivalTS = wall(a.DTS)
			if a.PTS >= restart {
				a.PTS -= restart
				a.DTS = a.PTS
			}
			units = append(units, a)
		}
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

		options := twoTracks()
		options.PaceToArrival = true
		options.Classification = issue233Policy()
		placed := runStage(t, units, options)

		var channel Anchor
		var worst time.Duration
		remapped := 0
		for _, p := range placed {
			if p.Boundary {
				t.Fatalf("%+.0f ppm: the audio's restart opened an Interval; the channel anchor must not move for it", ppm)
			}
			if p.Unit.TrackID == "v720" {
				channel = p.Anchor
				continue
			}
			if p.Unit.ArrivalTS.Before(wall(restart)) {
				continue
			}
			remapped++
			got := p.Anchor.GridTime(p.Grid, p.Unit.PTS, AudioTimescale)
			want := channel.GridTime(p.Grid, p.Unit.PTS+restart, AudioTimescale)
			if off := ticksDuration(got-want, AudioTimescale); off.Abs() > worst.Abs() {
				worst = off
			}
		}
		if remapped == 0 {
			t.Fatalf("%+.0f ppm: no audio after the restart was placed, so nothing was measured", ppm)
		}
		drifted := -time.Duration(float64(restartAt) * ppm / 1e6)
		if (worst - drifted).Abs() > maxTrackAnchorAVSkew {
			t.Errorf("%+.0f ppm: the re-mapped audio sits %v from the video of the same instant, want the %v "+
				"the clock had drifted since the anchor, within %v", ppm, worst, drifted, maxTrackAnchorAVSkew)
		}
	}
}
