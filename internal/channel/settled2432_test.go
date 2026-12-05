package channel

import (
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// restartedFragmentFeed is #2432's shape, as the Sink is handed it: a
// per-fragment CMAF-Ingest encoder (2 s fragments POSTed whole when complete)
// runs 2.2 s of media, is killed and started again on the timestamps it began
// on. Its first fragment arrives `again` after the first run's, and its video
// `videoLag` after its audio. internal/timing's restartedFragmentFeed is the
// same shape at the stage.
func restartedFragmentFeed(base time.Time, again, videoLag time.Duration) []api.MediaUnit {
	const frag, ran = 2 * time.Second, 2200 * time.Millisecond
	ticks := func(d time.Duration) int64 { return int64(d) * 90000 / int64(time.Second) }
	videoSets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	audioSets := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
	var all []api.MediaUnit
	session := func(first, span time.Duration, lag map[api.TrackID]time.Duration) {
		for _, tr := range []struct {
			id    api.TrackID
			step  int64
			video bool
			sets  *api.ParamSets
		}{{"v720", reconfVideoStep, true, videoSets}, {"a-main", reconfAudioStep, false, audioSets}} {
			for pts := int64(0); pts < ticks(span); pts += tr.step {
				media := time.Duration(pts) * time.Second / 90000
				end := min((media/frag+1)*frag, span)
				unit := api.MediaUnit{
					TrackID: tr.id, PTS: pts, DTS: pts, Payload: []byte{0, 0, 0, 1, byte(pts / tr.step)},
					ArrivalTS:    base.Add(first + end - frag + lag[tr.id]),
					RandomAccess: !tr.video || pts%ticks(frag) == 0,
				}
				if pts == 0 {
					unit.ParamSets = tr.sets
				}
				all = append(all, unit)
			}
		}
	}
	session(frag, ran, nil)
	session(frag+again, 6*time.Second, map[api.TrackID]time.Duration{"v720": videoLag})
	slices.SortStableFunc(all, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return all
}

// drainRestartedFragmentFeed runs restartedFragmentFeed through a live Sink
// and returns the audio track's count on the packager edge and the WARN lines.
func drainRestartedFragmentFeed(t *testing.T, again, videoLag time.Duration) (audioDropped int, warnings string) {
	t.Helper()
	report := newRefusalRecorder()
	logged := &restartMintLog{}
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	options := sinkOptions(store.NewMemory(store.Options{}), events, sinkEpoch)
	options.Report = report
	options.Live = true
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range restartedFragmentFeed(sinkEpoch, again, videoLag) {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return report.droppedOnTracks(packager.StageEdge)["a-main"], logged.String()
}

// TestARestartedAudioReturningPastDCutsTheRestOfItsPosition is #2461's shape,
// the past-d half of #2432: the restarted audio returns 2.3 s after the first
// run's, so its media 0 lands 0.1 s after the first run's last frame, inside
// the position that frame left open. A forward step of two frames or more is a
// hole inside a position (GEN-8; ADR-0008 correction 2026-10-19, #1156): the
// packager ends the position's media at the hole and drops every later unit of
// the track for it. The user's decision of 2026-11-26 on #2461 keeps that
// behaviour; this test holds that each unit is counted on the packager edge and
// the hole is said once.
//
// The count is worked out from the feed, not asked of the packager: the
// whole first fragment of restarted audio arrives at once, and the stage's
// pacer releases it on the clock: when the restarted video opens the stage's
// next Interval, videoLag later, the pacer has released the units whose media
// time is before videoLag, and the re-anchor discards the rest it still holds
// (timing-reanchor). While again + videoLag stays under 2d every released unit
// lands in the open position, so each one is cut: ceil(videoLag / frame) units,
// worked in nanoseconds since a frame is not a whole number of them, 71 here.
func TestARestartedAudioReturningPastDCutsTheRestOfItsPosition(t *testing.T) {
	t.Parallel()
	const (
		warning  = "packager: a hole inside a position; its media ends at the hole"
		d        = 2 * time.Second
		again    = 2300 * time.Millisecond
		videoLag = 1500 * time.Millisecond
	)
	if again+videoLag >= 2*d {
		t.Fatalf("again %s + videoLag %s reaches past the open position's end at 2d", again, videoLag)
	}
	lag, frame := int64(videoLag)*90000, int64(reconfAudioStep)*int64(time.Second)
	cut := int((lag + frame - 1) / frame)

	dropped, logged := drainRestartedFragmentFeed(t, again, videoLag)
	if dropped != cut {
		t.Errorf("audio restarted %s after the first run's counted %d units on %q, want %d: the hole cuts "+
			"every restarted unit the open position would have held (GEN-8, #2461)",
			again, dropped, packager.StageEdge, cut)
	}
	if got := strings.Count(logged, warning); got != 1 {
		t.Errorf("audio restarted %s after the first run's logged %d %q lines, want one: the hole is said once",
			again, got, warning)
	}
}

// TestARestartedAudioReturningInsideDIsCountedAndSaidOnce is the whole of
// #2432's decision, end to end through the Sink: the restarted encoder's audio,
// back less than d after the first run's, lands behind the position its track
// holds open. The packager refuses those units as settled (#869) and the user's
// decision of 2026-11-25 is that the refusal is the behaviour, not a defect:
// each unit is counted on the packager edge, and the position is said once.
// internal/live's matrix lane only allows the WARN (expectsWarning); nothing
// asserted the count or the once.
//
// The edge also counts the units a lost head, a concluded position and the
// #264 held-audio overlap (fragment.go:866) drop, so "something was counted"
// cannot see this branch. What can is the audio track's count across two
// returns inside d: the units that differ between them are the units the later
// one lands further behind, a number worked out from the arithmetic of the feed
// and not asked of the packager. The delta assumes the #264 branch counts the
// same at both returns (9 at each); it is not constant in `again`, so these two
// returns are chosen where it is flat. A constant per-position miscount cancels
// in the delta: TestEveryFedUnitIsPublishedOrCounted holds it, not this test.
func TestARestartedAudioReturningInsideDIsCountedAndSaidOnce(t *testing.T) {
	t.Parallel()
	const (
		warning = "packager: refusing a unit for a position already settled"
		d       = 2 * time.Second
	)

	run := func(again time.Duration) (audioDropped, warnings int) {
		dropped, logged := drainRestartedFragmentFeed(t, again, 1500*time.Millisecond)
		return dropped, strings.Count(logged, warning)
	}

	// behind is how many of the restarted audio's units land below the boundary
	// the first run had already crossed: those starting less than d - again in.
	behind := func(again time.Duration) int {
		ticks := int64(d-again) * 90000 / int64(time.Second)
		return int((ticks + reconfAudioStep - 1) / reconfAudioStep)
	}

	const early, late = 1500 * time.Millisecond, 1977 * time.Millisecond
	earlyDropped, earlyWarned := run(early)
	lateDropped, lateWarned := run(late)

	if earlyWarned != 1 || lateWarned != 1 {
		t.Errorf("audio restarted %s and %s after the first run's logged %d and %d %q lines, want one "+
			"each: a position is said once however many units it refuses (#869, #2432)",
			early, late, earlyWarned, lateWarned, warning)
	}
	if got, want := earlyDropped-lateDropped, behind(early)-behind(late); got != want {
		t.Errorf("the audio track counted %d units more on %q when it returned %s after the first run's "+
			"than %s after, want %d: the count grows with the units refused for a settled position (#2432); "+
			"the exact per-unit count is TestEveryFedUnitIsPublishedOrCounted's",
			got, packager.StageEdge, early, late, want)
	}

	// The control: a return past d is not refused as settled, and says nothing.
	if _, warnings := run(2300 * time.Millisecond); warnings != 0 {
		t.Errorf("audio restarted 2.3 s after the first run's: %d %q lines, want none: "+
			"only a return inside d lands behind the open position", warnings, warning)
	}
}
