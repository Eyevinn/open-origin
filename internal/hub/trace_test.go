package hub

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This is M0's load-bearing golden surface. The heartbeat trace below is
// deterministic because the stage constructors took a scripted clock — which is
// what proves the clock seam reaches *through* the stage chain, and that is the
// property every later frozen-time gate rests on. There is no time.Sleep here
// and there must never be one: each beat exists because the test advanced time,
// not because it waited.

var traceEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

func TestNullPipelineEventTrace(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "5s"`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	// admitted, running.
	recorder.await(t, 2)

	for range 3 {
		clock.Advance(5 * time.Second)
		recorder.await(t, 1)
	}

	// A partial interval produces no beat, which is what keeps the fixture a
	// function of the advances rather than of goroutine scheduling.
	clock.Advance(2 * time.Second)

	stop, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// stopping, stopped.
	recorder.await(t, 2)

	testgolden.Assert(t, "one-channel", recorder.rendered())
	assertNoGoroutineGrowth(t, baseline)
}

// TestTheTimelineTraceAChannelLifetimeProduces is the write half of the trace
// above: the same scripted run, read back off the timeline instead of off the
// lifecycle tap.
//
// It is a golden for two reasons. It pins the event sequence a channel lifetime
// produces — a Configuration, an Interval, a state change, and the closes that
// match them — so a writer that stopped closing a span would show up as a diff
// rather than as a log nobody reads. And it pins the wire payloads, which is
// what an external timeline adapter stores.
func TestTheTimelineTraceAChannelLifetimeProduces(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()
	events := timeline.New()

	channels := New(Options{
		Config:   mustLoad(t, `channels: "ch-a": heartbeatInterval: "5s"`),
		Clock:    clock,
		Logger:   discardLogger(),
		Timeline: events,
		Trace:    recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// The write chain opens on the sink's goroutine, so the test waits for the
	// events themselves rather than for the lifecycle line that precedes them.
	// Watching before Start is what makes that possible without a poll.
	stream, err := events.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	channels.Start(ctx)
	recorder.await(t, 2)
	// configuration.opened, interval.opened, state.change.
	awaitEvents(t, stream, 3)

	// Heartbeats are not timeline events: a channel that is merely alive has
	// recorded nothing a manifest would be regenerated from.
	clock.Advance(10 * time.Second)
	recorder.await(t, 2)

	stop, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	recorder.await(t, 2)
	// interval.closed, state.change.
	awaitEvents(t, stream, 2)

	testgolden.Assert(t, "one-channel", renderTimeline(t, events.All()))
}

// TestTheTimelineIsSharedAndTheFenceIsPerChannel: two channels write into one
// timeline, each under its own scope, and neither fences the other out.
func TestTheTimelineIsSharedAndTheFenceIsPerChannel(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()
	events := timeline.New()

	channels := New(Options{
		Config:   mustLoad(t, `channels: {"ch-a": {}, "ch-b": {}}`),
		Clock:    clock,
		Logger:   discardLogger(),
		Timeline: events,
		Trace:    recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// As above: the write chain opens on each sink's goroutine, so "running" on
	// the lifecycle tap is not yet "the writer has appended". Waiting on the
	// events themselves is what keeps this test free of both a sleep and a race
	// — a stop that arrived first would find nothing written and prove nothing.
	stream, err := events.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	channels.Start(ctx)
	recorder.await(t, 4)
	// Per channel: configuration.opened, interval.opened, state.change.
	awaitEvents(t, stream, 6)

	stopHub(t, channels)
	// Per channel: interval.closed, state.change.
	awaitEvents(t, stream, 4)

	opened := map[api.ChannelID]int{}
	for _, event := range events.All() {
		if change, isChange := event.(api.StateChange); isChange {
			opened[change.ChannelID]++
		}
	}
	if got, want := opened["ch-a"], 2; got != want {
		t.Errorf("ch-a recorded %d state changes, want %d (running, stopped)", got, want)
	}
	if got, want := opened["ch-b"], 2; got != want {
		t.Errorf("ch-b recorded %d state changes, want %d (running, stopped)", got, want)
	}
}

// awaitEvents waits for exactly as many timeline events as the step just taken
// should have produced. Waiting on the count rather than on time is what keeps
// every trace test in this file free of a sleep.
func awaitEvents(t *testing.T, stream <-chan api.TimelineEvent, n int) {
	t.Helper()

	for range n {
		select {
		case _, open := <-stream:
			if !open {
				t.Fatal("the timeline watcher was disconnected before the events arrived")
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("waited for %d timeline events that never arrived", n)
		}
	}
}

// renderTimeline turns the log into the readable text the golden pins. It goes
// through the package's own codec rather than through %+v, so a change to the
// wire format an adapter depends on breaks this fixture too.
func renderTimeline(t *testing.T, events []api.TimelineEvent) []byte {
	t.Helper()

	var out strings.Builder
	for _, event := range events {
		eventType, payload, err := api.MarshalEvent(event)
		if err != nil {
			t.Fatalf("MarshalEvent(%T): %v", event, err)
		}
		out.WriteString(event.At().UTC().Format(time.RFC3339))
		out.WriteString(" ")
		out.WriteString(string(api.KindOf(eventType)))
		out.WriteString(" ")
		out.WriteString(string(eventType))
		out.WriteString(" ")
		out.Write(payload)
		out.WriteString("\n")
	}
	return []byte(out.String())
}

// TestTheHeartbeatCadenceIsTheConfiguredOne keeps the trace above from passing
// for the wrong reason: the beats have to follow the ChannelConfig's interval,
// not some interval the stage picked.
func TestTheHeartbeatCadenceIsTheConfiguredOne(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "500ms"`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 2)

	clock.Advance(499 * time.Millisecond)
	if beats := recorder.count(TraceSource); beats != 0 {
		t.Fatalf("%d heartbeats after 499ms of a 500ms cadence, want 0", beats)
	}

	clock.Advance(time.Millisecond)
	recorder.await(t, 1)

	state := channels.Snapshot()[0]
	if !state.Beating() {
		t.Fatal("the channel reports no heartbeat after one cadence")
	}
	if got, want := state.LastHeartbeat, traceEpoch.Add(500*time.Millisecond); !got.Equal(want) {
		t.Errorf("last heartbeat = %v, want %v — the stage is not reading the injected clock", got, want)
	}
}

// TestHeartbeatAgeIsMeasuredOnTheHubsClock: the age in a snapshot is derived at
// snapshot time, so /api/streams and the per-channel gauge cannot disagree about
// how stale a channel is.
func TestHeartbeatAgeIsMeasuredOnTheHubsClock(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1s"`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 2)

	clock.Advance(time.Second)
	recorder.await(t, 1)

	if got := channels.Snapshot()[0].HeartbeatAge; got != 0 {
		t.Errorf("heartbeat age immediately after a beat = %v, want 0", got)
	}
	clock.Advance(750 * time.Millisecond)
	if got, want := channels.Snapshot()[0].HeartbeatAge, 750*time.Millisecond; got != want {
		t.Errorf("heartbeat age = %v, want %v", got, want)
	}
}

// TestTheNullPipelineCarriesNoMedia: the null stages hold the slot, they do not
// simulate a feed. A unit arriving at the sink would mean a stage forwarding
// something, and M1's swap would then look like a no-op when it is not.
func TestTheNullPipelineCarriesNoMedia(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	sinks := map[api.ChannelID]*ChannelSink{}
	var mu sync.Mutex

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1s"`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: func(o StageOptions) (Source, []Transform, Sink) {
			source, transforms, _ := NullStages(o)
			sink := NewSink(SinkOptions{
				Channel:  o.ID,
				ConfigID: channelConfigID,
				Store:    o.Store,
				Timeline: o.Timeline,
				Clock:    o.Clock,
			})
			mu.Lock()
			sinks[o.ID] = sink
			mu.Unlock()
			return source, transforms, sink.Drain
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	clock.Advance(3 * time.Second)

	stop, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := sinks["ch-a"].Units(); got != 0 {
		t.Errorf("the null pipeline delivered %d media units, want 0", got)
	}
}

func TestStoppingAChannelLeavesNoGoroutineBehind(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(traceEpoch)
	channels := New(Options{
		Config: mustLoad(t, `channels: {"ch-a": {}, "ch-b": {}, "ch-c": {}}`),
		Clock:  clock,
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	clock.Advance(10 * time.Second)

	stop, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	for _, state := range channels.Snapshot() {
		if state.Lifecycle != LifecycleStopped {
			t.Errorf("channel %s is %s after a clean stop, want %s",
				state.ID, state.Lifecycle, LifecycleStopped)
		}
	}
	assertNoGoroutineGrowth(t, baseline)
}

func TestChannelsStartInAStableOrder(t *testing.T) {
	channels := New(Options{
		Config: mustLoad(t, `channels: {"zulu": {}, "alpha": {}, "mike": {}}`),
		Clock:  timing.NewScriptedClock(traceEpoch),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	t.Cleanup(func() {
		stop, release := context.WithTimeout(context.Background(), 5*time.Second)
		defer release()
		_ = channels.Stop(stop)
	})

	var ids []string
	for _, state := range channels.Snapshot() {
		ids = append(ids, string(state.ID))
	}
	if got, want := strings.Join(ids, ","), "alpha,mike,zulu"; got != want {
		t.Errorf("snapshot order = %q, want %q", got, want)
	}
}

// --- fixtures -------------------------------------------------------------

// traceRecorder collects the trace and lets a test wait for exactly as many
// events as the step it just took should have produced. Waiting on a count
// rather than on time is what removes every sleep from these tests: the
// assertion is "three advances produced three beats", not "three beats turned up
// eventually".
type traceRecorder struct {
	mu       sync.Mutex
	events   []TraceEvent
	arrivals chan TraceEvent
}

func newTraceRecorder() *traceRecorder {
	return &traceRecorder{arrivals: make(chan TraceEvent, 64)}
}

func (r *traceRecorder) record(event TraceEvent) {
	r.mu.Lock()
	r.events = append(r.events, event)
	r.mu.Unlock()
	r.arrivals <- event
}

func (r *traceRecorder) await(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-r.arrivals:
		case <-time.After(10 * time.Second):
			t.Fatalf("waited for %d trace events; got:\n%s", n, r.rendered())
		}
	}
}

func (r *traceRecorder) count(kind TraceKind) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	seen := 0
	for _, event := range r.events {
		if event.Kind == kind {
			seen++
		}
	}
	return seen
}

func (r *traceRecorder) rendered() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out strings.Builder
	for _, event := range r.events {
		out.WriteString(event.String())
		out.WriteString("\n")
	}
	return []byte(out.String())
}

// reset drops everything recorded so far, so a test can golden one phase of a
// channel's life — a reapply, a restart — without the startup in front of it.
func (r *traceRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()

	r.events = nil
	for {
		select {
		case <-r.arrivals:
		default:
			return
		}
	}
}
