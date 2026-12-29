package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAHealthyJoinGoesFromFillerStraightToLive is dev-319: a cold start joined by
// a healthy encoder leaves FILLER for LIVE and never reads DEGRADED between.
//
// The two tracks of a joining feed start their runs of real media a few frames
// apart: a muxer interleaves by decode time, so a reordered feed's audio reaches
// the node behind the video it presents with (dev-314). Each track's fill ends on
// its own hysteresis, measured from its own first unit, and the decision is
// taken on a poll. A poll that landed between the two windows closing released
// video and kept audio filled, and the channel read DEGRADED for that poll —
// "some track is not producing" — on a channel whose every track was carrying
// the encoder's media. The live cold-start lane measured it on half of its
// B-frame runs.
//
// The join video arrives 900 ms past a poll, so with a lag of three frames the
// audio's window closes 20 ms past the poll the video's closes before. LIVE is
// asserted at the poll the audio's window closes by, which is the other half:
// the fix may not buy the missing DEGRADED by holding the whole channel back.
func TestAHealthyJoinGoesFromFillerStraightToLive(t *testing.T) {
	t.Parallel()
	for _, shape := range []struct {
		name string
		lag  time.Duration
	}{
		{"audio arrives with its video", 0},
		{"audio arrives three frames behind its video", 3 * 40 * time.Millisecond},
	} {
		t.Run(shape.name, func(t *testing.T) {
			join := joinWithLaggingAudio(t, shape.lag)

			if slices.Contains(join.states, monitor.ChannelDegraded) {
				t.Errorf("a healthy join read DEGRADED: states %v at %v. Every track was carrying "+
					"the encoder's media; a release its sibling's follows inside a poll is one "+
					"release, not a partial loss", join.states, join.stamps)
			}
			if live, want := join.entered(monitor.ChannelLive), join.audioReleased; live != want {
				t.Errorf("the channel went LIVE at %s, want %s — the poll the audio's window closes "+
					"by; states %v at %v", live, want, join.states, join.stamps)
			}
		})
	}
}

// TestATrackLaterThanAPollIsReleasedOnItsOwnPoll is the bound on the test above:
// the release it holds back is held for one poll and no longer. Audio a second
// and a half behind its video closes its window past the poll after the video's,
// so video is released on its own poll and the channel reads DEGRADED until the
// audio follows, as it did before dev-319. A hold without that bound would keep a
// released track reported on slate for as long as any sibling was still in its
// window.
func TestATrackLaterThanAPollIsReleasedOnItsOwnPoll(t *testing.T) {
	t.Parallel()
	join := joinWithLaggingAudio(t, 1500*time.Millisecond)

	if degraded, want := join.entered(monitor.ChannelDegraded), join.videoReleased; degraded != want {
		t.Errorf("the channel read DEGRADED at %s, want %s — the poll the video's window closes "+
			"by; states %v at %v", degraded, want, join.states, join.stamps)
	}
	if live, want := join.entered(monitor.ChannelLive), join.audioReleased; live != want {
		t.Errorf("the channel went LIVE at %s, want %s — the poll the audio's window closes by; "+
			"states %v at %v", live, want, join.states, join.stamps)
	}
	// And a track already released is not reported on slate again while its
	// sibling finishes: the hold is for a release, never for a track that has
	// none to make.
	if at := slices.Index(join.states, monitor.ChannelDegraded); at >= 0 {
		if after := join.states[at:]; !slices.Equal(after, []api.ChannelState{monitor.ChannelDegraded, monitor.ChannelLive}) {
			t.Errorf("after the video's release the channel read %v, want DEGRADED then LIVE; "+
				"states %v at %v", after, join.states, join.stamps)
		}
	}
}

// laggedJoin is what joinWithLaggingAudio measured: the channel's states and
// the instants it entered them, as offsets from the sink's epoch, beside the
// polls each track's hysteresis window closes by.
type laggedJoin struct {
	states                       []api.ChannelState
	stamps                       []time.Duration
	videoReleased, audioReleased time.Duration
}

// entered is the offset the channel first entered a state at, or -1.
func (j laggedJoin) entered(state api.ChannelState) time.Duration {
	if i := slices.Index(j.states, state); i >= 0 {
		return j.stamps[i]
	}
	return -1
}

// joinWithLaggingAudio cold-starts a declared channel, joins it with an encoder
// whose audio arrives lag behind its video, and runs it until both tracks' fills
// have been released.
//
// The feed is delivered as it arrives, a poll at a time, because the release is
// judged against arrival stamps: a feed handed over whole would move the
// detector's edge past both windows at once and measure nothing.
func joinWithLaggingAudio(t *testing.T, lag time.Duration) laggedJoin {
	t.Helper()

	const phase = 900 * time.Millisecond
	run := startDeclared(t)
	run.starve(fillTimeout + 2*sinkSegment)

	joined := run.clock.Now().Add(phase)
	feed := laggedJoinFeed(t, joined, lag, fillHysteresis+4*sinkSegment)
	// To two polls past the audio's window, and stopped inside the feed: a
	// fixture that ran out would be an outage with states of its own.
	until := joined.Add(lag + fillHysteresis + 2*pollStep)
	for run.clock.Now().Before(until) {
		next := run.clock.Now().Add(pollStep)
		arrived := 0
		for arrived < len(feed) && feed[arrived].ArrivalTS.Before(next) {
			arrived++
		}
		run.feedUnits(feed[:arrived])
		feed = feed[arrived:]
		run.starve(pollStep)
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if configs := configurations(t, run); len(configs) != 2 {
		t.Fatalf("the join opened %d Configurations, want 2: with one this is not the "+
			"cold-start join the live lane measured", len(configs))
	}
	join := laggedJoin{
		states:        run.states.states,
		videoReleased: pollBy(joined.Add(fillHysteresis)),
		audioReleased: pollBy(joined.Add(lag + fillHysteresis)),
	}
	for _, at := range run.states.stamps {
		join.stamps = append(join.stamps, at.Sub(sinkEpoch))
	}
	// The drain's STOPPED is the stop's, not the join's.
	if last := len(join.states) - 1; last >= 0 && join.states[last] == monitor.ChannelStopped {
		join.states, join.stamps = join.states[:last], join.stamps[:last]
	}
	if len(join.states) == 0 || join.states[len(join.states)-1] != monitor.ChannelLive {
		t.Fatalf("the channel was not LIVE when it was stopped, so the fill was never released "+
			"and this test measured nothing; states %v at %v", join.states, join.stamps)
	}
	return join
}

// pollBy is the first poll at or after an instant, as an offset from the sink's
// epoch: the sink polls every pollStep from the epoch it started at.
func pollBy(at time.Time) time.Duration {
	offset := at.Sub(sinkEpoch)
	return (offset + pollStep - 1) / pollStep * pollStep
}

// laggedJoinFeed is a joining encoder's first span: 1080p video at 25 fps, the
// 1080p SPS that makes the join open a Configuration of its own (as the live
// cold-start lane's does), and the declared audio format arriving lag behind the
// video it presents with.
func laggedJoinFeed(t *testing.T, at time.Time, lag, span time.Duration) []api.MediaUnit {
	t.Helper()

	video := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
	audio, err := slate.SynthesiseAAC(int(timing.AudioTimescale), 2)
	if err != nil {
		t.Fatalf("synthesising the declared audio format: %v", err)
	}

	var units []api.MediaUnit
	add := func(track api.TrackID, prefix []byte, step int64, arrival time.Time, sets *api.ParamSets,
		randomAccess func(int) bool) {

		for frame := 0; time.Duration(int64(frame)*step)*time.Second/90000 < span; frame++ {
			pts := int64(frame) * step
			unit := api.MediaUnit{
				TrackID:      track,
				Payload:      append(slices.Clone(prefix), byte(frame)),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    arrival.Add(time.Duration(pts) * time.Second / 90000),
				RandomAccess: randomAccess(frame),
			}
			if frame == 0 {
				unit.ParamSets = sets
			}
			units = append(units, unit)
		}
	}
	add("v720", []byte{0x00, 0x00, 0x00, 0x01}, reconfVideoStep, at, &video,
		func(frame int) bool { return frame%reconfGOP == 0 })
	add("a-main", []byte{0x21}, reconfAudioStep, at.Add(lag), &audio, func(int) bool { return true })
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}
