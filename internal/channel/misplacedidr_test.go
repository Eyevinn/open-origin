package channel

import (
	"maps"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The re-anchor at a misplaced IDR as a client sees it (dev-1073, dev-1077, dev-1079): a
// step in the encoder's timestamps that nothing on the wire flags leaves every
// later IDR off its position's boundary, and the stage re-anchors at the first
// one. ADR-0008's 2026-10-16 note and the user guide say what that costs: one
// EXT-X-DISCONTINUITY, one Period under periodPolicy "interval", no hold, and
// the channel stays LIVE.

// steppedFeed is 16 s of v720 at 25 fps with an IDR every 2 s, and AAC, as one
// mux: from video frame at on, both tracks' timestamps run step ticks ahead of
// their arrivals, and nothing on the wire says so.
func steppedFeed(at int, step int64) []fixtureUnit {
	const frames = 400
	videoSets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	audioSets := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
	stepAt := int64(at) * reconfVideoStep
	unit := func(track api.TrackID, elapsed int64, sync bool, payload []byte) fixtureUnit {
		pts := elapsed
		if elapsed >= stepAt {
			pts += step
		}
		return fixtureUnit{track: track, pts: pts, dts: pts, randomAccess: sync, payload: payload,
			arrivalOffset: time.Duration(elapsed) * time.Second / 90000}
	}
	var units []fixtureUnit
	for frame := range frames {
		units = append(units, unit("v720", int64(frame)*reconfVideoStep, frame%reconfGOP == 0,
			[]byte{0x00, 0x00, 0x00, 0x01, byte(frame)}))
	}
	units[0].paramSets = videoSets
	audio := len(units)
	for frame := int64(0); frame*reconfAudioStep < frames*reconfVideoStep; frame++ {
		units = append(units, unit("a-main", frame*reconfAudioStep, true, []byte{0x21, byte(frame)}))
	}
	units[audio].paramSets = audioSets
	sort.SliceStable(units, func(i, j int) bool { return units[i].arrivalOffset < units[j].arrivalOffset })
	return units
}

// TestAMisplacedIDRIsOneDiscontinuityAndOnePeriodAndTheChannelStaysLive steps
// the feed 100 ms forward mid-GOP, at frame 163: the IDR at frame 200 lands 100
// ms past its boundary. Fed as a live encoder delivers it, the channel opens one
// Interval there, which HLS marks with one EXT-X-DISCONTINUITY and DASH, under
// periodPolicy "interval", with one Period, and it reports no state but LIVE
// while the feed runs.
func TestAMisplacedIDRIsOneDiscontinuityAndOnePeriodAndTheChannelStaysLive(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	run := startTrunkOn(t, sinkEpoch, segments, events, func(o *SinkOptions) {
		o.PeriodPolicy = func(api.ChannelID) string { return api.PeriodPerInterval }
	})
	units := steppedFeed(163, 9000)
	run.feedPaced(units)
	fed := run.clock.Now()
	run.starve(sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}

	if len(run.states.states) == 0 || run.states.states[0] != monitor.ChannelLive {
		t.Fatalf("the channel opened in %v, want %s first", run.states.states, monitor.ChannelLive)
	}
	for i, state := range run.states.states {
		if !run.states.stamps[i].After(fed) && state != monitor.ChannelLive {
			t.Errorf("the channel reported %s at %v into the feed; the whole sequence was %v",
				state, run.states.stamps[i].Sub(sinkEpoch), run.states.states)
		}
	}

	var intervals []api.IntervalID
	for _, event := range channelEvents(t, events) {
		if opened, ok := event.(api.IntervalOpened); ok && opened.ConfigID == 1 {
			intervals = append(intervals, opened.IntervalID)
		}
	}
	if want := []api.IntervalID{1, 2}; !slices.Equal(intervals, want) {
		t.Errorf("IntervalOpened IDs under ConfigID 1 = %v, want %v", intervals, want)
	}

	at := "?nowMS=" + decimal(sinkEpoch.Add(units[len(units)-1].arrivalOffset).UnixMilli())
	origin := originOver(t, run)
	for _, path := range []string{"hls/v720.m3u8", "hls/a-main.m3u8"} {
		if got := strings.Count(string(fetch(t, origin, "/channels/ch-a/"+path+at)), "#EXT-X-DISCONTINUITY\n"); got != 1 {
			t.Errorf("%s lists %d EXT-X-DISCONTINUITY, want 1", path, got)
		}
	}
	listed := periodElements(string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd"+at)))
	if got, want := slices.Sorted(maps.Keys(listed)), []string{"cfg-1", "cfg-1-i2"}; !slices.Equal(got, want) {
		t.Errorf("Periods = %v, want %v", got, want)
	}
}
