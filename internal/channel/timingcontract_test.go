package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the channel's side of the timing contract (epic #1254): the frames a
// channel judges, the reference video it picks, and the off-nominal rates it
// keeps on air. The stage's own rules are proved in internal/timing.

// TestTheChannelJudgesOneFrame is the DEMUX-10 note's and the user guide's
// "the frames judged are 1" (epic #1254, decisions 13 and 25): the value every
// arrival-time channel holds a suspect keyframe for, derived for the channel and
// not a setting. The stage honours whatever the policy says, and every other
// channel test builds its own policy, so only this row reads the derived one.
func TestTheChannelJudgesOneFrame(t *testing.T) {
	t.Parallel()
	for _, cfg := range []config.ChannelConfig{
		{},
		{SegmentDuration: config.Duration(6 * time.Second), Carriage: config.CarriageInband},
	} {
		if got := classificationPolicy(cfg).JudgeFrames; got != 1 {
			t.Errorf("segmentDuration %v: the channel judges %d frames, want 1", cfg.SegmentDuration.Duration(), got)
		}
	}
}

// TestTheReferenceVideoIsTheFirstVideoDeclaredInInputNameOrder is decision 31
// (TIME-8's note; the user guide's "reference video"): the channel's reference
// video is its first declared video track, its inputs taken in name order. The
// names here tell the readings apart: by track name the pick is v-0, input b's;
// with input b taken first it is v-0 too; with input a's tracks by name it is
// v-alpha; only input a first, its tracks in the order written, gives v-zeta.
// In every lane the orders agree, so a pick by any of them passed (#1478).
func TestTheReferenceVideoIsTheFirstVideoDeclaredInInputNameOrder(t *testing.T) {
	t.Parallel()
	cfg := config.ChannelConfig{Inputs: map[string]config.Input{
		"b": {Tracks: []config.Track{{Name: "v-0", Kind: "video"}}},
		"a": {Tracks: []config.Track{
			{Name: "aud", Kind: "audio"},
			{Name: "v-zeta", Kind: "video"},
			{Name: "v-alpha", Kind: "video"},
		}},
	}}

	video, audio := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Tracks: declaredTracks(cfg)}).referenceTracks()
	if video != "v-zeta" {
		t.Errorf("the reference video is %q, want v-zeta: input a's first declared video", video)
	}
	if audio != "aud" {
		t.Errorf("the reference audio is %q, want aud", audio)
	}
}

// TestASteadyOffNominalRateStaysOnAir is the TIME-5 note's channel half (epic
// #1254 decisions 22, 27 and 35; the PRD's camera row): a capture camera whose
// timestamps run steadily 570 ppm fast against the 25 fps the channel declares,
// as the cameras of the 2026-10-26 replay ran against their declared 30, every
// track on that one clock. Its keyframes are 2 s apart in frames and a little
// more in ticks, so a GOP measured in ticks does not divide d and fails the
// channel at once (TIME-9's refusal, #1392); counted in frames it divides, and
// the channel runs the whole feed and publishes every position the on-rate feed
// does.
func TestASteadyOffNominalRateStaysOnAir(t *testing.T) {
	t.Parallel()
	const ppm = 570
	drain := func(t *testing.T, units []fixtureUnit) []int64 {
		t.Helper()
		segments, events := store.NewMemory(store.Options{}), newTimeline(t)
		options := sinkOptions(segments, events, sinkEpoch)
		options.FrameRate = api.Rational{Num: 25, Den: 1}
		if err := drainInto(t, NewSink(options), units); err != nil {
			t.Fatalf("Drain returned %v, want the channel on air", err)
		}
		var published []int64
		for _, event := range channelEvents(t, events) {
			if opened, ok := event.(api.ConfigurationOpened); ok {
				published = append(published, segments.SegmentNumbers(api.TrackRef{
					Channel: "ch-a", ConfigID: opened.ConfigID, Track: "v720",
				})...)
			}
		}
		return published
	}

	onRate := drain(t, gopFeed(t, every(50)))
	units := gopFeed(t, every(50))
	first := units[0].pts
	for i := range units {
		units[i].pts += (units[i].pts - first) * ppm / 1_000_000
		units[i].dts += (units[i].dts - first) * ppm / 1_000_000
	}
	offRate := drain(t, units)

	if len(offRate) < len(onRate) {
		t.Errorf("the feed %d ppm off its declared rate published %d v720 positions, the on-rate feed %d",
			ppm, len(offRate), len(onRate))
	}
}
