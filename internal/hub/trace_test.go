package hub

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
		Stages: NullStages,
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

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// stopping, stopped.
	recorder.await(t, 2)

	testgolden.Assert(t, "one-channel", recorder.rendered())
	assertNoGoroutineGrowth(t, baseline)
}

// The write half of this trace — the Configuration, the Interval, the state
// change and the closes that match them — is internal/channel's golden now. It
// moved with the write chain: this package supervises a channel and no longer
// opens one, so a timeline fixture here would be pinning behaviour that lives
// somewhere else.

// TestTheHeartbeatCadenceIsTheConfiguredOne keeps the trace above from passing
// for the wrong reason: the beats have to follow the ChannelConfig's interval,
// not some interval the stage picked.
func TestTheHeartbeatCadenceIsTheConfiguredOne(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()

	channels := New(Options{
		Stages: NullStages,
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
	if beats := recorder.count(traceSource); beats != 0 {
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
		Stages: NullStages,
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
// something, and the swap to real media would then look like a no-op when it is
// not.
func TestTheNullPipelineCarriesNoMedia(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	sinks := map[api.ChannelID]*CountingSink{}
	var mu sync.Mutex

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1s"`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: func(o StageOptions) (Source, Sink) {
			source, _ := NullStages(o)
			sink := NewCountingSink(o.Graceful)
			mu.Lock()
			sinks[o.ID] = sink
			mu.Unlock()
			return source, sink.Drain
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	clock.Advance(3 * time.Second)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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
		Stages: NullStages,
		Config: mustLoad(t, `channels: {"ch-a": {}, "ch-b": {}, "ch-c": {}}`),
		Clock:  clock,
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	clock.Advance(10 * time.Second)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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
		Stages: NullStages,
		Config: mustLoad(t, `channels: {"zulu": {}, "alpha": {}, "mike": {}}`),
		Clock:  timing.NewScriptedClock(traceEpoch),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	t.Cleanup(func() {
		stop, release := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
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
	deadline := time.After(testsupport.WaitCap(t))
	for range n {
		select {
		case <-r.arrivals:
		case <-deadline:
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

// traceLine renders one event as the stable golden line this package's goldens
// are written in. Time is UTC because two nodes' logs have to be comparable
// (MON-1), and Fatal is deliberately not in it: the level a consumer picks is
// not part of the history the line renders.
//
// It lives here because nothing in production renders a whole event — serve
// logs the fields as attributes — so the only consumer of a one-line form is
// the golden below and the failure message that quotes one event.
func traceLine(e TraceEvent) string {
	return fmt.Sprintf("%s %s %s %s",
		e.At.UTC().Format(time.RFC3339), e.Channel, e.Kind, e.Detail)
}

func (r *traceRecorder) rendered() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()

	var out strings.Builder
	for _, event := range r.events {
		out.WriteString(traceLine(event))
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

// TestOnlyATerminalFailureIsMarkedFatal is what makes a channel's death
// findable.
//
// Every transition a channel makes is a TraceEvent, and a consumer that logs
// them all at one level announces "this channel died permanently, and here is
// the number you have to change" in the same voice it announces "this channel
// started". Measured on the hysteresis lane: a channel failed by a misaligned
// GOP left a node log with no ERROR line in it at all, the reason sitting at
// INFO between two heartbeats — which is how the same defect was closed
// unreproduced once already.
//
// The flag is on the event rather than in the consumer because the consumer
// would otherwise have to parse Detail, and Detail is prose.
func TestOnlyATerminalFailureIsMarkedFatal(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `
node: restart: {base: "1s", factor: 1, maxIn: 2, window: "10m", stableFor: "5m"}
channels: "ch-a": heartbeatInterval: "1h"
`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stagesPanicking(99).build,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 3) // admitted, running, restarting
	clock.Advance(time.Second)
	recorder.await(t, 2) // running, restarting
	clock.Advance(time.Second)
	recorder.await(t, 2) // running, failed

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	fatal := 0
	for _, event := range recorder.events {
		terminal := event.Kind == traceLifecycle && strings.HasPrefix(event.Detail, "failed")
		if event.Fatal != terminal {
			t.Errorf("event %q has Fatal=%t, want %t", traceLine(event), event.Fatal, terminal)
		}
		if event.Fatal {
			fatal++
		}
	}
	if fatal != 1 {
		t.Errorf("%d of %d events are marked fatal, want exactly the one terminal failure",
			fatal, len(recorder.events))
	}
}
