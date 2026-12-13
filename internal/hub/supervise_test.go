package hub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The restart traces below are golden fixtures for the same reason the heartbeat
// trace is: every delay in them comes from the injected clock, so a panic at
// t=0 and a rebuild one scripted second later are facts the test wrote, not
// facts it waited for. There is no time.Sleep in this file and there must never
// be one — a supervision test that slept would be a test of the machine's load.

// TestAPanicRestartsTheChannelOnADeterministicBackoff is the failure-isolation
// slice's load-bearing golden: a stage panic becomes a supervised restart, the
// delays double, and the whole sequence reads as an operator would need it to.
func TestAPanicRestartsTheChannelOnADeterministicBackoff(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	recorder := newTraceRecorder()
	stages := stagesPanicking(2)

	channels := New(Options{
		// A cadence far longer than the test's scripted span, so the trace is
		// about restarts and nothing else.
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stages.build,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	// admitted, running, restarting.
	recorder.await(t, 3)

	// The first backoff is Base: one second. Advancing it rebuilds the chain,
	// which panics again and asks for two.
	clock.Advance(time.Second)
	recorder.await(t, 2)

	clock.Advance(2 * time.Second)
	// The third attempt is the null pipeline, which stays up.
	recorder.await(t, 1)

	if got := channels.Snapshot()[0]; got.Lifecycle != LifecycleRunning {
		t.Fatalf("the channel is %s after its backoff, want %s", got.Lifecycle, LifecycleRunning)
	}
	if got, want := channels.Snapshot()[0].Restarts, 2; got != want {
		t.Errorf("restarts = %d, want %d", got, want)
	}

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// stopping, stopped.
	recorder.await(t, 2)

	testgolden.Assert(t, "panic-then-recover", recorder.rendered())

	// A restart that leaked a stage would show up here rather than in a soak
	// two days from now.
	assertNoGoroutineGrowth(t, baseline)
}

// TestTheBackoffFollowsThePolicy pins the arithmetic separately from the trace,
// because a golden that changed would otherwise not say whether the delays or
// the rendering moved.
func TestTheBackoffFollowsThePolicy(t *testing.T) {
	policy := RestartPolicy{Base: time.Second, Factor: 2, Cap: 8 * time.Second}

	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second,
		8 * time.Second, 8 * time.Second, 8 * time.Second,
	}
	for i, expected := range want {
		if got := policy.Delay(i + 1); got != expected {
			t.Errorf("Delay(%d) = %v, want %v", i+1, got, expected)
		}
	}

	// A hundredth attempt overflows int64 before it reaches the cap in float,
	// and a delay that wrapped negative would turn a backoff into a spin.
	if got := policy.Delay(100); got != policy.Cap {
		t.Errorf("Delay(100) = %v, want the cap %v", got, policy.Cap)
	}
	// A factor of 1 is a constant delay, which is a policy an operator may
	// legitimately want.
	flat := RestartPolicy{Base: 3 * time.Second, Factor: 1, Cap: time.Minute}
	if got := flat.Delay(7); got != 3*time.Second {
		t.Errorf("a factor of 1 grew: Delay(7) = %v, want %v", got, 3*time.Second)
	}
}

// TestTheRestartingChannelSaysWhyAndForHowLong: /api/streams carries this reason,
// and an operator watching a flapping channel reads the attempt and the delay
// before anything else.
func TestTheRestartingChannelSaysWhyAndForHowLong(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stagesPanicking(1).build,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 3)

	state := channels.Snapshot()[0]
	if state.Lifecycle != lifecycleRestarting {
		t.Fatalf("lifecycle = %s, want %s", state.Lifecycle, lifecycleRestarting)
	}
	for _, want := range []string{"restart 1", "in 1s", "panicked", "the sink came apart"} {
		if !strings.Contains(state.Reason, want) {
			t.Errorf("reason %q does not mention %q", state.Reason, want)
		}
	}

	stopHub(t, channels)
}

// TestAStopDuringTheBackoffIsAStop: a channel waiting out a backoff has to
// answer SIGTERM at once. Waiting for the delay to elapse would make the drain
// deadline a function of how badly the channel was failing.
func TestAStopDuringTheBackoffIsAStop(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		// A cap far beyond the test's span: if the stop waited for the backoff,
		// this test would hang rather than fail vaguely.
		Config: mustLoad(t, `
node: restart: {base: "1h", cap: "1h"}
channels: "ch-a": heartbeatInterval: "1h"
`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stagesPanicking(1).build,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 3)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop while backing off: %v", err)
	}
	if got := channels.Snapshot()[0].Lifecycle; got != LifecycleStopped {
		t.Errorf("lifecycle = %s after a stop during backoff, want %s", got, LifecycleStopped)
	}
	assertNoGoroutineGrowth(t, baseline)
}

// TestAChannelThatNeverCameUpIsNotReportedRunning: a source that fails to wire
// produces no running line, so the restart trace cannot claim a state the
// channel never reached.
func TestAChannelThatNeverCameUpIsNotReportedRunning(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()

	broken := func(StageOptions) (Source, Sink) {
		source := func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			return nil, nil, errors.New("no transport")
		}
		return source, testSink("ch-a").Drain
	}

	channels := New(Options{
		Config: mustLoad(t, `
node: restart: {base: "1h", cap: "1h"}
channels: "ch-a": {}
`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: broken,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	// admitted, restarting — and nothing in between.
	recorder.await(t, 2)

	if got := strings.Count(string(recorder.rendered()), "lifecycle running"); got != 0 {
		t.Errorf("a channel that never wired was traced as running:\n%s", recorder.rendered())
	}
	stopHub(t, channels)
}

// TestADemotionIsTerminalRatherThanARestart: a stale term says another writer
// holds this channel, so retrying is this node arguing with the fence. The
// channel fails, keeps its reason, and stops attempting (HA-3).
func TestADemotionIsTerminalRatherThanARestart(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `
node: restart: {base: "1s", maxIn: 5, window: "10m"}
channels: "ch-a": heartbeatInterval: "1h"
`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: demotedStages,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	// admitted, running, failed.
	recorder.await(t, 3)

	state := channels.Snapshot()[0]
	if state.Lifecycle != LifecycleFailed {
		t.Errorf("lifecycle = %s, want %s:\n%s", state.Lifecycle, LifecycleFailed, recorder.rendered())
	}
	if !strings.Contains(state.Reason, "demoted") {
		t.Errorf("reason = %q, want it to name the demotion", state.Reason)
	}
	if state.Restarts != 0 {
		t.Errorf("restarts = %d, want 0 — a fenced writer must not be retried", state.Restarts)
	}

	// Time passing changes nothing: there is no backoff waiting to fire.
	clock.Advance(time.Hour)
	if got := channels.Snapshot()[0].Restarts; got != 0 {
		t.Errorf("restarts after an hour = %d, want 0", got)
	}
	if strings.Count(string(recorder.rendered()), "lifecycle restarting") != 0 {
		t.Errorf("a demoted channel traced a restart:\n%s", recorder.rendered())
	}
	stopHub(t, channels)
}

// TestAPermanentDefectFailsByNameWithNoRestarts: a GOP that does not divide d
// cannot be packaged however many times the chain is rebuilt, so the storm
// counter must never be spent on it. What the counter would cost is not the six
// wasted attempts but the reason: an operator would read "restart storm: 6
// failures within 10m" a minute later, which is what a flapping multicast reads
// like, for a channel whose input has one number wrong.
func TestAPermanentDefectFailsByNameWithNoRestarts(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Config: mustLoad(t, `
node: restart: {base: "1s", maxIn: 5, window: "10m"}
channels: "ch-a": heartbeatInterval: "1h"
`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: defectiveStages,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	// admitted, running, failed.
	recorder.await(t, 3)

	state := channels.Snapshot()[0]
	if state.Lifecycle != LifecycleFailed {
		t.Errorf("lifecycle = %s, want %s:\n%s", state.Lifecycle, LifecycleFailed, recorder.rendered())
	}
	if want := "GOP 1.92s does not divide segmentDuration 2s"; state.Reason != want {
		t.Errorf("reason = %q, want exactly the stage's own sentence %q", state.Reason, want)
	}
	if state.Restarts != 0 {
		t.Errorf("restarts = %d, want 0 — a defect in the input contract is not retryable", state.Restarts)
	}

	// Time passing changes nothing: there is no backoff waiting to fire.
	clock.Advance(time.Hour)
	if got := channels.Snapshot()[0].Restarts; got != 0 {
		t.Errorf("restarts after an hour = %d, want 0", got)
	}
	if strings.Count(string(recorder.rendered()), "lifecycle restarting") != 0 {
		t.Errorf("a permanently defective channel traced a restart:\n%s", recorder.rendered())
	}
	stopHub(t, channels)
}

// --- fixtures -------------------------------------------------------------

// demotedStages is the topology a demoted node runs: the null chain with a sink
// that reports the fence.
//
// The error is supplied by the stage rather than produced by a store double,
// because what this test is about is the supervisor's response to
// api.ErrStaleTerm — whoever raised it. The write chain that raises it in
// production is internal/channel's, and internal/channel tests that it does.
func demotedStages(o StageOptions) (Source, Sink) {
	source, _ := NullStages(o)
	return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
		return fmt.Errorf("store: channel is held at term 9: %w", api.ErrStaleTerm)
	}
}

// panickyStages is a Stages that panics in the sink for its first n builds and
// is the null topology afterwards. The sink is the panic site because it is one
// the pipeline can see — a panic inside a stage's own goroutine is that stage's
// to recover — and because it panics after the chain is wired, which is what
// makes the restart trace pass through running.
type panickyStages struct {
	failures int32
	built    atomic.Int32
}

func stagesPanicking(failures int) *panickyStages {
	return &panickyStages{failures: int32(failures)}
}

func (p *panickyStages) build(o StageOptions) (Source, Sink) {
	source, sink := NullStages(o)
	if p.built.Add(1) > p.failures {
		return source, sink
	}
	return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
		panic("the sink came apart")
	}
}

// stopHub drains a hub inside a bounded context and fails the test if it does
// not finish.
func stopHub(t *testing.T, channels *Hub) {
	t.Helper()

	stop, release := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

// defectiveStages is the null chain with a sink that reports a defect in the
// input contract, wrapped the way internal/channel wraps one: the sentinel is
// reachable through errors.Is and the message is the operator's own two numbers,
// with nothing of the seam's phrasing appended.
//
// The error is supplied by the stage rather than derived from a real misaligned
// GOP, because what this test is about is the supervisor's response to
// ErrPermanentDefect — whoever raised it. internal/channel tests that it raises
// one, and internal/timing tests that the two numbers are the right two.
func defectiveStages(o StageOptions) (Source, Sink) {
	source, _ := NullStages(o)
	return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
		return permanentDefect{"GOP 1.92s does not divide segmentDuration 2s"}
	}
}

type permanentDefect struct{ msg string }

func (e permanentDefect) Error() string { return e.msg }
func (e permanentDefect) Unwrap() error { return ErrPermanentDefect }

// TestAChannelWhoseContextEndsIsStoppedNotRestarted: a channel's context can
// end with no stop asked, and a sink may answer that with the context's own
// error rather than nil. That is still a stop: the run leaves through
// supervise's first case, with no restarting line in front of the stopped one
// (SM1.L10, the context half).
func TestAChannelWhoseContextEndsIsStoppedNotRestarted(t *testing.T) {
	recorder := newTraceRecorder()
	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		return source, func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			<-ctx.Done()
			return ctx.Err()
		}
	}
	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Stages: stages,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	// admitted, running.
	recorder.await(t, 2)
	cancel()

	deadline := time.After(testsupport.WaitCap(t))
	for stopped := false; !stopped; {
		select {
		case event := <-recorder.arrivals:
			stopped = event.Kind == traceLifecycle && event.Detail == string(LifecycleStopped)
		case <-deadline:
			t.Fatalf("the channel never stopped after its context ended:\n%s", recorder.rendered())
		}
	}
	if got := strings.Count(string(recorder.rendered()), "lifecycle restarting"); got != 0 {
		t.Errorf("a channel whose context ended was traced restarting:\n%s", recorder.rendered())
	}
}
