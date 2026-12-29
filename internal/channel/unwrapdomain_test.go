package channel

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAChannelWithNoTSInputReanchorsOnAnEpochTfdtRestart is DS2's domain carried
// from the channel's inputs to its stage (dev-1954): a CMAF-Ingest or hls-pull
// encoder whose epoch-based tfdt restarts at 0 mid-run, about 18,500 wraps of
// 2^33 back, re-anchors on the restart's own timestamps. Unwrapped as a TS
// clock, the restart moves the wrap counter and the new Interval is anchored a
// whole 2^33 off the PTS the encoder sent; at the stage alone it can stall
// placement outright (internal/timing's unwrapdomain_test.go).
func TestAChannelWithNoTSInputReanchorsOnAnEpochTfdtRestart(t *testing.T) {
	t.Parallel()
	const epoch = 1_763_000_000 * timing.MPEG2TSTimescale
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)

	run := startTrunkOn(t, sinkEpoch, segments, events, func(o *SinkOptions) { o.NoTSFraming = true })
	run.feed(ptsBy(units, epoch))
	run.feed(restartedAfter(units, lastArrival+40*time.Millisecond)) // no outage between
	run.starve(3 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}

	var opened []api.IntervalOpened
	for _, event := range channelEvents(t, events) {
		if o, ok := event.(api.IntervalOpened); ok && o.ConfigID == 1 {
			opened = append(opened, o)
		}
	}
	ids := make([]api.IntervalID, 0, len(opened))
	for _, o := range opened {
		ids = append(ids, o.IntervalID)
	}
	if want := []api.IntervalID{1, 2}; !slices.Equal(ids, want) {
		t.Fatalf("IntervalOpened IDs under ConfigID 1 = %v, want %v: the restart re-anchors", ids, want)
	}
	// The fixture's first unit is at PTS 0, so the restart anchors at 0.
	if got := opened[1].Anchor.PTS; got != 0 {
		t.Errorf("the restart's Interval is anchored at PTS %d, want 0: a wrap of 2^33 was added", got)
	}
}

// TestAChannelsInputsDecideWhetherItsStageUnwraps is DS2 at the composition
// root: Stages reads a channel's inputs and tells its stage whether any is a TS
// framing. Two channels identical but for the transport are built the way a
// node builds them. The CMAF-Ingest one is fed an epoch tfdt that restarts at 0
// and re-anchors on the restart's own PTS; the UDP one is fed a 33-bit rollover
// and keeps its one Interval (DEMUX-4).
func TestAChannelsInputsDecideWhetherItsStageUnwraps(t *testing.T) {
	t.Parallel()
	const epoch = 1_763_000_000 * timing.MPEG2TSTimescale
	channel := func(address string) string {
		return fmt.Sprintf(`{
	frameRate:       "25"
	segmentDuration: "2s"
	inputs: main: {
		address: %s
		tracks: [
			{name: "v720", kind: "video", bandwidth: 4_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2},
		]
	}
}`, address)
	}
	cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil,
		"listeners: cmafIngest: {host: \"127.0.0.1\", port: 9000}\nchannels: {\n\"cmaf\": %s\n\"udp\": %s\n}\n",
		channel(`{transport: "cmaf-ingest", path: "/live/cmaf"}`),
		channel(`{transport: "udp", host: "127.0.0.1", port: 5000}`))))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}

	units := readFixture(t)
	// The fixture is six seconds; started three short of 2^33 and restated
	// modulo 2^33, it rolls over halfway, as a TS encoder's clock does.
	var rolled []fixtureUnit
	for _, unit := range ptsBy(units, tsWrap-3*timing.MPEG2TSTimescale) {
		unit.pts, unit.dts = unit.pts%tsWrap, unit.dts%tsWrap
		rolled = append(rolled, unit)
	}

	events := newEvents(t)
	stages := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: events})
	for _, tc := range []struct {
		id        api.ChannelID
		feed      []fixtureUnit
		intervals []api.IntervalID
	}{
		{"cmaf", append(ptsBy(units, epoch), restartedAfter(units, lastArrival+40*time.Millisecond)...),
			[]api.IntervalID{1, 2}},
		{"udp", rolled, []api.IntervalID{1}},
	} {
		t.Run(string(tc.id), func(t *testing.T) {
			clock := timing.NewScriptedClock(sinkEpoch)
			_, sink := stages(hub.StageOptions{ID: tc.id, Config: cfg.Channels[tc.id], Clock: clock})
			run := &starvedRun{
				clock:   clock,
				in:      make(chan api.MediaUnit),
				said:    make(chan api.SourceEvent),
				drained: make(chan error, 1),
				t:       t,
			}
			go func() { run.drained <- sink(t.Context(), run.in, run.said) }()
			for _, unit := range tc.feed {
				run.in <- unit.mediaUnit(sinkEpoch)
			}
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			rows, err := events.QueryChannel(tc.id, time.Time{}, time.Time{})
			if err != nil {
				t.Fatalf("QueryChannel: %v", err)
			}
			var opened []api.IntervalOpened
			for _, row := range rows {
				if o, ok := row.(api.IntervalOpened); ok && o.ConfigID == 1 {
					opened = append(opened, o)
				}
			}
			ids := make([]api.IntervalID, 0, len(opened))
			for _, o := range opened {
				ids = append(ids, o.IntervalID)
			}
			if !slices.Equal(ids, tc.intervals) {
				t.Fatalf("IntervalOpened IDs under ConfigID 1 = %v, want %v", ids, tc.intervals)
			}
			// The fixture's first unit is at PTS 0, so the restart anchors at 0.
			if len(opened) == 2 && opened[1].Anchor.PTS != 0 {
				t.Errorf("the restart's Interval is anchored at PTS %d, want 0: a wrap of 2^33 was added",
					opened[1].Anchor.PTS)
			}
		})
	}
}
