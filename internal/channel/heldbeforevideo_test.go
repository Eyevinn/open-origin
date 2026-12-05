package channel

import (
	"errors"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The anchoring stage's hold filled before any video (#2528, D-2528-2/3): what
// the channel says, and whether the hub retries it.

const (
	heldBeforeVideoStage = "timing: held 512 units, all 512 of them audio, before any video unit arrived, so no " +
		"interval can be anchored (ADR-0002)"
	heldPulledChannel = "the pulled feed's audio filled the anchoring stage's hold before its first video arrived, " +
		"which is the order its fetches completed in and not the feed's, so the channel joins its origin again: "
	heldPushedChannel = "the feed carries no video, so no interval can be anchored and nothing further can be " +
		"packaged: "
)

const (
	pulledInput = `origin: {
		address: {transport: "hls-pull", url: "https://origin.example/master.m3u8"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2, rendition: "audio"},
		]
	}`
	pushedInput = `backup: {
		role: "standby"
		address: {transport: "srt", mode: "caller", host: "127.0.0.1", port: 6000}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2},
		]
	}`
)

// heldOnStaged runs an arrival-time channel of inputs, staged as the
// composition root stages it, on an audio-only feed one unit past the hold, and
// returns what its sink returned.
func heldOnStaged(t *testing.T, inputs string) error {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
channels: news: {
	anchorSource:    "arrival-time"
	frameRate:       "25"
	segmentDuration: "2s"
	inputs: {
		`+inputs+`
	}
}
`)))
	if err != nil {
		t.Fatal(err)
	}
	clock := timing.NewScriptedClock(sinkEpoch)
	_, sink := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: newEvents(t)})(
		hub.StageOptions{ID: "news", Config: cfg.Channels["news"], Clock: clock})
	run := &starvedRun{clock: clock, in: make(chan api.MediaUnit), said: make(chan api.SourceEvent),
		drained: make(chan error, 1), t: t}
	go func() { run.drained <- sink(t.Context(), run.in, run.said) }()
	for _, unit := range audioOnlyFeed(t, clock.Now()) { // one past the bound: the stage reads no further
		run.in <- unit
	}
	return run.stop()
}

// TestAPulledChannelWhoseAudioFillsTheHoldIsRetried is C on a channel the
// composition root stages (D-2528-2): an hls-pull input's audio fills the hold
// before its first video, which is its followers' fetch order and not the feed's,
// so the sink returns no permanent defect and the hub's restart path joins the
// origin again; the stage's line says what was held.
func TestAPulledChannelWhoseAudioFillsTheHoldIsRetried(t *testing.T) {
	t.Parallel()
	err := heldOnStaged(t, pulledInput)

	if err == nil || errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want an error the hub retries (not hub.ErrPermanentDefect)", err)
	}
	if !errors.Is(err, timing.ErrHeldBeforeVideo) {
		t.Errorf("Drain returned %v, which is not timing.ErrHeldBeforeVideo", err)
	}
	if want := heldPulledChannel + heldBeforeVideoStage; !strings.Contains(err.Error(), want) {
		t.Errorf("the reason is %q, want it to say %q", err, want)
	}
}

// TestAMixedPairWhoseAudioFillsTheHoldFailsAtOnce is D-2528-2's "pushed inputs
// fail at once" for a channel whose pull input is paired with a pushed one
// (review r1 of #2531, B1): the held units carry no input, so they may be the
// pushed leg's, where audio alone really is no video. Only a channel whose every
// input is pulled is retried.
func TestAMixedPairWhoseAudioFillsTheHoldFailsAtOnce(t *testing.T) {
	t.Parallel()
	err := heldOnStaged(t, pulledInput+"\n\t\t"+pushedInput)

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want hub.ErrPermanentDefect", err)
	}
	if want := heldPushedChannel + heldBeforeVideoStage; err.Error() != want {
		t.Errorf("the reason is %q, want %q", err, want)
	}
}

// TestAPushedChannelWhoseAudioFillsTheHoldFailsAtOnce is the pushed half of
// D-2528-2: on a streaming input 512 interleaved units with no video really is
// no video, so the channel fails at once and keeps its sentence; only the
// stage's line names what was held.
func TestAPushedChannelWhoseAudioFillsTheHoldFailsAtOnce(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(*SinkOptions) {})
	run.feedUnits(audioOnlyFeed(t, sinkEpoch))
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want hub.ErrPermanentDefect", err)
	}
	if want := heldPushedChannel + heldBeforeVideoStage; err.Error() != want {
		t.Errorf("the reason is %q, want %q", err, want)
	}
}

// TestAHoldOfVideoWithNoKeyframeIsNotCalledNoVideo is P2 (D-2528-3): video
// arrived, with no GOP-start IDR among it, so "the feed carries no video" would
// be false; the channel says its video states no grid, and fails at once on a
// pulled input too, since a new join brings the same video.
func TestAHoldOfVideoWithNoKeyframeIsNotCalledNoVideo(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(o *SinkOptions) { o.Pulled = true })
	audio := audioOnlyFeed(t, sinkEpoch)
	units := make([]api.MediaUnit, 0, len(audio))
	for i, unit := range audio {
		if i%2 == 1 { // every other unit a video one, none of them an IDR
			unit = api.MediaUnit{TrackID: "v720", Payload: []byte{0x00, 0x00, 0x00, 0x01, byte(i)},
				PTS: unit.PTS, DTS: unit.DTS, ArrivalTS: unit.ArrivalTS}
		}
		units = append(units, unit)
	}
	run.feedUnits(units)
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) || errors.Is(err, timing.ErrHeldBeforeVideo) {
		t.Fatalf("Drain returned %v, want hub.ErrPermanentDefect and not timing.ErrHeldBeforeVideo", err)
	}
	want := "the feed's video states no grid, so no interval can be anchored and nothing further can be " +
		"packaged: timing: held 512 units, 256 of them audio, without the stream stating a grid — 256 video " +
		"units arrived and no GOP-start IDR and inter-frame step among them, so no interval can be anchored " +
		"(ADR-0002)"
	if err.Error() != want {
		t.Errorf("the reason is %q, want %q", err, want)
	}
}
