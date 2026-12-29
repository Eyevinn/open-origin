package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-1285 is granular_test.go's dev-175 on a delivery that carries more than one of
// the channel's segments. An hls-pull source's segment is its EXTINF, and on a
// channel that pinned d below it, or left d at arrival-time's 2 s, one delivery
// is k = ceil(EXTINF / d) grid positions: a healthy pulled track is silent for
// k·d between two of them, against a threshold sized for one.

// TestASegmentGranularInputIsNotCalledSilentBetweenDeliveriesOfSeveralSegments
// is a 6 s source on the fixture's 2 s grid (k = 3), delivered muxed: every
// track's units of one source segment at the instant it is complete. The
// threshold sized for one segment per delivery is 5 s, below the 6 s gap, so a
// poll in every gap called the channel's tracks silent.
func TestASegmentGranularInputIsNotCalledSilentBetweenDeliveriesOfSeveralSegments(t *testing.T) {
	t.Parallel()
	const k = 3
	run := startLadderWith(t, func(o *SinkOptions) {
		o.SegmentGranular = true
		o.SourceSegment = k * sinkSegment
	})
	run.feedPaced(inDeliveriesOf(ladderFixture(readFixture(t)), k))
	if err := run.stop(); err != nil {
		t.Fatalf("a %d-segment-delivery ladder's run ended with %v", k, err)
	}
	for _, state := range run.states.states {
		if state == monitor.ChannelDegraded {
			t.Errorf("a channel whose source delivered every %s segment on time was called %s; "+
				"the whole sequence was %v and the fills were %v",
				k*sinkSegment, monitor.ChannelDegraded, run.states.states, run.states.filled)
			break
		}
	}
}

// TestTheSilenceThresholdWidensByTheSegmentsOnePulledDeliveryCarries pins the
// user's d/2 + 2·k·d (2026-10-22, on dev-1285) on the rows the decision named, and
// that k = 1, the CMAF-Ingest door and every input that is not segment-granular
// keep what they had.
func TestTheSilenceThresholdWidensByTheSegmentsOnePulledDeliveryCarries(t *testing.T) {
	t.Parallel()
	ms := func(n int) time.Duration { return time.Duration(n) * time.Millisecond }
	for _, row := range []struct {
		what      string
		d, source time.Duration
		granular  bool
		want      time.Duration
	}{
		{"a 4 s source at d = 1 s (k = 4)", time.Second, 4 * time.Second, true, ms(8500)},
		{"a 6 s source at arrival-time's 2 s (k = 3)", 2 * time.Second, 6 * time.Second, true, 13 * time.Second},
		{"SVT on arrival-time, 3.2 s at 2 s (k = 2)", 2 * time.Second, ms(3200), true, 9 * time.Second},
		{"SVT on the PDT anchor with d unset (k = 1)", ms(3200), ms(3200), true, 8 * time.Second},
		{"a CMAF-Ingest door, no source span", 2 * time.Second, 0, true, 5 * time.Second},
		{"an access-unit producer beside a source span", 2 * time.Second, 6 * time.Second, false, time.Second},
	} {
		if got := starvationThreshold(row.d, row.d/2, row.granular, row.source); got != row.want {
			t.Errorf("%s: the silence threshold is %s, want %s", row.what, got, row.want)
		}
	}
}

// TestTheSinksSilenceIsSizedByThePulledSourcesSegment is the k = 4 row on the
// sink's own threshold, the one presence and the detector read: a 4 s source
// at d = 1 s.
func TestTheSinksSilenceIsSizedByThePulledSourcesSegment(t *testing.T) {
	t.Parallel()
	sink := NewSink(SinkOptions{SegmentDuration: time.Second, SegmentGranular: true, SourceSegment: 4 * time.Second})
	if got, want := sink.starvationThreshold(), 8500*time.Millisecond; got != want {
		t.Errorf("the sink's silence threshold is %s, want %s (d/2 + 2·4·d)", got, want)
	}
}

// TestTheArbitersSilenceIsSizedByThePulledSourcesSegment is the same number on
// its second consumer, from the field the first read writes: an hls-pull
// channel on arrival-time, d written as 2 s (unwritten it would be the
// source's, dev-2362), whose source lists 6 s segments.
func TestTheArbitersSilenceIsSizedByThePulledSourcesSegment(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
channels: news: {
	anchorSource:    "arrival-time"
	frameRate:       "25"
	segmentDuration: "2s"
	inputs: contribution: {
		address: {transport: "hls-pull", url: "https://origin.example/master.m3u8"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"}]
	}
}
`)))
	if err != nil {
		t.Fatal(err)
	}
	ch := cfg.Channels["news"]
	if ch.SegmentDuration.Duration() != 2*time.Second {
		t.Fatalf("the channel's d is %s, want the written 2s: the case under test is not the one declared",
			ch.SegmentDuration)
	}
	ch.SourceSegmentDuration = config.Duration(6 * time.Second)
	if got, want := redundancyFor(ch, InputSpecs(ch)).Loss.Silence, 13*time.Second; got != want {
		t.Errorf("the arbiter's silence threshold is %s, want %s (d/2 + 2·3·d)", got, want)
	}
}

// TestAStagedPulledChannelIsSizedByItsSourcesSegment is the same run through
// the Stages a node builds, so the value the composition root hands the sink
// is what is asserted, not only that it hands one: an hls-pull channel on
// arrival-time, d written as 2 s, whose first read found 6 s segments (k = 3).
// Only the sink runs; no source is started, so no origin is needed.
func TestAStagedPulledChannelIsSizedByItsSourcesSegment(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
channels: news: {
	anchorSource:    "arrival-time"
	frameRate:       "25"
	segmentDuration: "2s"
	// Past the reshaped fixture's first delivery, which lands a whole source
	// segment (6 s) after the run starts: a real pulled channel's first unit
	// comes with its first read. At 4 s the cold start slates the channel first.
	filler: lossTimeout: "8s"
	inputs: origin: {
		address: {transport: "hls-pull", url: "https://origin.example/master.m3u8"}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 6_000_000, resolution: "1920x1080", rendition: "1080"},
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"},
			{name: "v540", kind: "video", bandwidth: 1_200_000, resolution: "960x540", rendition: "540"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2, rendition: "audio"},
		]
	}
}
`)))
	if err != nil {
		t.Fatal(err)
	}
	ch := cfg.Channels["news"]
	ch.FirstRead, ch.SourceSegmentDuration = true, config.Duration(3*sinkSegment)

	events := newEvents(t)
	stages := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: events})
	clock := timing.NewScriptedClock(sinkEpoch)
	_, sink := stages(hub.StageOptions{ID: "news", Config: ch, Clock: clock})
	run := &starvedRun{
		clock:   clock,
		in:      make(chan api.MediaUnit),
		said:    make(chan api.SourceEvent),
		drained: make(chan error, 1),
		t:       t,
	}
	go func() { run.drained <- sink(t.Context(), run.in, run.said) }()
	run.feedPaced(inDeliveriesOf(ladderFixture(readFixture(t)), 3))
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	rows, err := events.QueryChannel("news", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	var states []api.ChannelState
	for _, row := range rows {
		if change, ok := row.(api.StateChange); ok {
			states = append(states, change.State)
		}
	}
	if !slices.Contains(states, monitor.ChannelLive) {
		t.Fatalf("the channel never went LIVE (%v), so this asserts nothing", states)
	}
	if slices.Contains(states, monitor.ChannelDegraded) {
		t.Errorf("a staged pulled channel whose source delivered every 6s segment on time went %s: %v",
			monitor.ChannelDegraded, states)
	}
}

// TestAFillAfterMissingSegmentsEndsAtSeveralSegmentsPerDelivery is dev-1248's
// missing-segment finding at k = 3 (dev-1290; dev-1299): a filled track is always
// starved, so its recovering run was broken by the 4 s loss timeout, every healthy
// 6 s gap broke it and the fill never ended. The run now breaks at Silence (13 s),
// the threshold the fill was entered at. Two deliveries are dropped, because one (a
// 12 s gap) is inside that threshold and fills nothing.
func TestAFillAfterMissingSegmentsEndsAtSeveralSegmentsPerDelivery(t *testing.T) {
	t.Parallel()
	const k, deliveries = 3, 9
	span := k * sinkSegment
	units := inDeliveriesOf(repeated(ladderFixture(readFixture(t)), deliveries), k)
	kept := units[:0:0]
	for _, unit := range units {
		if at := unit.arrivalOffset / span; at == 3 || at == 4 {
			continue
		}
		kept = append(kept, unit)
	}

	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.SegmentGranular = true
		o.SourceSegment = span
	})
	run.feedPaced(kept)
	if err := run.stop(); err != nil {
		t.Fatalf("the run ended with %v", err)
	}

	states := run.states.states
	last := slices.Index(states, monitor.ChannelFiller)
	if last < 0 {
		t.Fatalf("two missing %s deliveries never filled the channel (%v), so this asserts nothing",
			span, states)
	}
	for i, state := range states {
		if state == monitor.ChannelFiller {
			last = i
		}
	}
	if !slices.Contains(states[last:], monitor.ChannelLive) {
		t.Errorf("the fill after two missing deliveries never ended with every later %s delivery "+
			"on time: the states were %v", span, states)
	}
}

// inDeliveriesOf reshapes an access-unit fixture into a source whose segments
// are k grid positions long: every track's units of one source segment arrive
// at the instant it is complete, in their own order.
func inDeliveriesOf(units []fixtureUnit, k int) []fixtureUnit {
	span := time.Duration(k) * sinkSegment
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		unit.arrivalOffset = (unit.arrivalOffset/span + 1) * span
		out = append(out, unit)
	}
	return out
}
