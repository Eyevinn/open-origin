package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// restartedFragmentFeed is dev-2432's shape: a per-fragment CMAF-Ingest encoder
// (ffmpeg's dash muxer, 2 s fragments POSTed whole when complete) runs 2.2 s of
// media, is killed and started again at once on the timestamps it began on.
// The restarted encoder's first audio fragment arrives `again` after the first
// run's first, and its video `videoLag` after that audio.
func restartedFragmentFeed(again, videoLag time.Duration) []api.MediaUnit {
	const frag, ran = 2 * time.Second, 2200 * time.Millisecond
	ticks := func(d time.Duration) int64 { return int64(d) * MPEG2TSTimescale / int64(time.Second) }
	var all []api.MediaUnit
	// first is when the session's first fragment arrives; later fragments
	// follow at media pace.
	session := func(first, span time.Duration, lag map[api.TrackID]time.Duration) {
		for _, tr := range []struct {
			id    api.TrackID
			step  int64
			video bool
		}{{"v720", videoStep, true}, {"a-main", audioStep, false}} {
			for pts := int64(0); pts < ticks(span); pts += tr.step {
				media := time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)
				end := min((media/frag+1)*frag, span)
				all = append(all, api.MediaUnit{
					TrackID: tr.id, PTS: pts, DTS: pts,
					ArrivalTS:    stageEpoch.Add(first + end - frag + lag[tr.id]),
					RandomAccess: !tr.video || pts%ticks(frag) == 0,
				})
			}
		}
	}
	session(frag, ran, nil)
	session(frag+again, 6*time.Second, map[api.TrackID]time.Duration{"v720": videoLag})
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].ArrivalTS.Before(all[j-1].ArrivalTS); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	return all
}

// TestARestartedAudioMappedOnItsOwnLandsBehindItsOpenPositionWhenItReturnsInsideD
// is dev-2432's mechanism at unit level. The restarted audio arrives ahead of its
// video and takes a map of its own (dev-233), which puts it back on the offset
// the Interval gave it: its first unit lands `again` after the first run's
// first unit. The first run reached 2.2 s, a position past its first boundary,
// so a return inside d sends units for the position before the one the track
// holds open, which the packager refuses as settled (dev-869). The live run that
// logged it had its restarted audio 1.977 s after the first; the twenty that
// did not, 2.19 s to 2.62 s.
func TestARestartedAudioMappedOnItsOwnLandsBehindItsOpenPositionWhenItReturnsInsideD(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		again time.Duration
		back  bool
	}{
		{1977 * time.Millisecond, true},
		{1800 * time.Millisecond, true},
		{2190 * time.Millisecond, false},
		{2300 * time.Millisecond, false},
	} {
		options := twoTracks()
		options.PaceToArrival = true
		options.Classification = issue233Policy()
		top, behind := int64(-1), 0
		for _, u := range runStage(t, restartedFragmentFeed(c.again, 1500*time.Millisecond), options) {
			if u.Unit.TrackID != "a-main" {
				continue
			}
			if u.Segment < top {
				behind++
			}
			top = max(top, u.Segment)
		}
		if (behind > 0) != c.back {
			t.Errorf("restarted audio %s after the first run's: %d units below the track's open position, "+
				"want any=%t", c.again, behind, c.back)
		}
	}
}
