package hub

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A graceful stop does not cancel the channel's context, so the supervisor
// keeps running while the channel drains. These tests land the stop in each
// window where the supervisor used to overwrite "stopping" (dev-1721): once a stop
// is asked, the lifecycle goes only to stopped, and no new chain is built. The
// one exception is a verdict of failed already on its way (SM1.L12): it lands,
// and its reason is kept.
//
// Each window is opened by a hook on the goroutine that reaches it (Pipeline.Run's
// for the first test, the supervisor's for the others), which raises the stop
// and waits until it is traced, so the stop lands exactly there on every run
// rather than by luck of scheduling.

// raceDelay is the restart backoff. It is a value no stage cadence uses, so the
// hooked clock can tell the backoff's ticker from a heartbeat's.
const raceDelay = 7 * time.Minute

// TestAStopWhileTheChainWiresIsNotTracedRunning: a stop that lands while the
// source is being built leaves the chain to finish at its boundary, and the
// trace never says running after stopping.
func TestAStopWhileTheChainWiresIsNotTracedRunning(t *testing.T) {
	race := newStopRace(t, scriptedClock(), 100)
	race.source = race.stop
	race.start()

	race.awaitStopped()
	race.assertTrace("admitted", "stopping", "stopped")
}

// TestAStopAsTheBackoffBeginsIsNotTracedRestarting: a stop that lands after the
// supervisor decided to restart and before it says so leaves the trace at
// stopping, never restarting.
func TestAStopAsTheBackoffBeginsIsNotTracedRestarting(t *testing.T) {
	clock := &hookedClock{ScriptedClock: scriptedClock()}
	race := newStopRace(t, clock, 100)
	race.failFirst = true
	clock.onNewTicker = race.stop
	race.start()

	race.awaitStopped()
	race.assertTrace("admitted", "running", "stopping", "stopped")
	race.assertBuilt(1)
}

// TestAStopAsTheBackoffEndsBuildsNoChain: a stop that lands after the backoff
// woke and before the chain is rebuilt builds no chain and counts no restart.
func TestAStopAsTheBackoffEndsBuildsNoChain(t *testing.T) {
	clock := &hookedClock{ScriptedClock: scriptedClock()}
	race := newStopRace(t, clock, 100)
	race.failFirst = true
	clock.onTickerStop = race.stop
	race.start()

	race.recorder.await(t, 3) // admitted, running, restarting
	clock.Advance(raceDelay)

	race.awaitStopped()
	race.assertTrace("admitted", "running", "restarting", "stopping", "stopped")
	race.assertBuilt(1)
	if got := race.channel.State().Restarts; got != 0 {
		t.Errorf("restarts = %d after a stop that landed as the backoff ended, want 0", got)
	}
}

// TestAStopBeforeTheStormVerdictLeavesTheChannelFailedWithItsReason: SM1.L12. A
// stop that lands after supervise read stopRequested and before it enters failed
// does not turn the verdict into stopped: enter lets the terminal value through,
// so the channel is not left at stopping with nothing to write again, and the
// reason an operator reads survives.
func TestAStopBeforeTheStormVerdictLeavesTheChannelFailedWithItsReason(t *testing.T) {
	clock := &hookedClock{ScriptedClock: scriptedClock()}
	race := newStopRace(t, clock, 0) // the first failure is over the storm limit
	race.failFirst = true
	clock.onSince = race.stop // the restart counter reads Since after supervise read stopRequested
	race.start()

	race.awaitStopped()
	race.assertTrace("admitted", "running", "stopping", "failed")
	race.assertBuilt(1)
	state := race.channel.State()
	if state.Lifecycle != LifecycleFailed || !strings.HasPrefix(state.Reason, "restart storm") {
		t.Errorf("state = %s (%q), want failed with the storm reason", state.Lifecycle, state.Reason)
	}
}

// TestAStopBeforeADefectOrDemotionVerdictLeavesTheChannelFailedWithItsReason is
// the same for the other two verdicts (SM1.L12): the sink returns an error whose
// Is raises the stop, and supervise asks Is only after it read stopRequested.
func TestAStopBeforeADefectOrDemotionVerdictLeavesTheChannelFailedWithItsReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target error
		reason string
	}{
		{"defect", ErrPermanentDefect, "hooked:"},
		{"demotion", api.ErrStaleTerm, "demoted:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			race := newStopRace(t, scriptedClock(), 100)
			race.failWith = stopOnIs{target: tc.target, stop: race.stop}
			race.start()

			race.awaitStopped()
			race.assertTrace("admitted", "running", "stopping", "failed")
			race.assertBuilt(1)
			state := race.channel.State()
			if state.Lifecycle != LifecycleFailed || !strings.HasPrefix(state.Reason, tc.reason) {
				t.Errorf("state = %s (%q), want failed with a reason starting %q",
					state.Lifecycle, state.Reason, tc.reason)
			}
		})
	}
}

// stopOnIs is an error that raises the stop when asked whether it is target.
type stopOnIs struct {
	target error
	stop   func()
}

func (e stopOnIs) Error() string { return "hooked: " + e.target.Error() }

func (e stopOnIs) Is(t error) bool {
	if t != e.target {
		return false
	}
	e.stop()
	return true
}

// stopRace is one channel run directly, with a stop raised from inside the
// supervisor's goroutine.
type stopRace struct {
	t        *testing.T
	recorder *traceRecorder
	channel  *Channel
	built    atomic.Int32

	// failFirst makes the first chain's sink fail once it is wired, so the
	// supervisor goes through a backoff, or, over the storm limit, to failed.
	failFirst bool
	// failWith makes the first chain's sink return this error once it is wired.
	failWith error
	// source runs inside the first chain's source, before it is wired.
	source func()

	once     sync.Once
	stopping chan struct{}
	stopped  chan error
}

// maxIn is the restart storm limit: 0 makes the first failure terminal.
func newStopRace(t *testing.T, clock timing.Scheduler, maxIn int) *stopRace {
	r := &stopRace{
		t:        t,
		recorder: newTraceRecorder(),
		stopping: make(chan struct{}),
		stopped:  make(chan error, 1),
	}
	cfg := mustLoad(t, `channels: "ch-a": {}`)
	r.channel = admittedChannel(ChannelOptions{
		ID:      "ch-a",
		Config:  cfg.Channels["ch-a"],
		Clock:   clock,
		Stages:  r.stages,
		Restart: RestartPolicy{Base: raceDelay, Factor: 1, Cap: raceDelay, MaxIn: maxIn, StableFor: time.Hour, Window: time.Hour},
		Trace:   r.trace,
	})
	return r
}

func (r *stopRace) start() {
	ctx, cancel := context.WithCancel(r.t.Context())
	r.t.Cleanup(cancel)
	if !r.channel.Start(ctx) {
		r.t.Fatal("Start reported the channel not started")
	}
}

func (r *stopRace) trace(event TraceEvent) {
	r.recorder.record(event)
	if event.Kind == traceLifecycle && event.Detail == string(lifecycleStopping) {
		close(r.stopping)
	}
}

func (r *stopRace) stages(o StageOptions) (Source, Sink) {
	first := r.built.Add(1) == 1
	source, sink := NullStages(o)
	if first && r.source != nil {
		inner := source
		source = func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			r.source()
			return inner(ctx)
		}
	}
	if first && r.failFirst {
		sink = func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			panic("the sink came apart")
		}
	}
	if first && r.failWith != nil {
		sink = func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			return r.failWith
		}
	}
	return source, sink
}

// stop raises a graceful stop once, from whichever goroutine calls it, and
// returns only when the channel has traced stopping.
func (r *stopRace) stop() {
	r.once.Do(func() {
		go func() {
			ctx, release := context.WithTimeout(context.Background(), testsupport.WaitCap(r.t))
			defer release()
			r.stopped <- r.channel.Stop(ctx)
		}()
		<-r.stopping
	})
}

func (r *stopRace) awaitStopped() {
	r.t.Helper()
	select {
	case err := <-r.stopped:
		if err != nil {
			r.t.Fatalf("Stop: %v", err)
		}
	case <-time.After(testsupport.WaitCap(r.t)):
		r.t.Fatalf("the stop never finished; trace:\n%s", r.recorder.rendered())
	}
}

// assertTrace compares the lifecycle lines, by lifecycle alone.
func (r *stopRace) assertTrace(want ...string) {
	r.t.Helper()
	r.recorder.mu.Lock()
	var got []string
	for _, event := range r.recorder.events {
		if event.Kind == traceLifecycle {
			got = append(got, strings.SplitN(event.Detail, " ", 2)[0])
		}
	}
	r.recorder.mu.Unlock()
	if strings.Join(got, " -> ") != strings.Join(want, " -> ") {
		r.t.Errorf("lifecycle trace = %s, want %s",
			strings.Join(got, " -> "), strings.Join(want, " -> "))
	}
}

func (r *stopRace) assertBuilt(want int32) {
	r.t.Helper()
	if got := r.built.Load(); got != want {
		r.t.Errorf("%d chains built, want %d: a chain was built after the stop", got, want)
	}
}

// hookedClock is the scripted clock with a hook on the backoff's ticker: one as
// it is made, before the supervisor traces restarting, and one as it is
// stopped, after the backoff has woken and before the chain is rebuilt. A third
// is on Since, which only the restart counter asks of the clock while a chain
// fails: after supervise read stopRequested and before it enters failed.
type hookedClock struct {
	*timing.ScriptedClock
	onNewTicker  func()
	onTickerStop func()
	onSince      func()
}

func (c *hookedClock) Since(t time.Time) time.Duration {
	if c.onSince != nil {
		c.onSince()
	}
	return c.ScriptedClock.Since(t)
}

func (c *hookedClock) NewTicker(d time.Duration) timing.Ticker {
	ticker := c.ScriptedClock.NewTicker(d)
	if d != raceDelay {
		return ticker
	}
	if c.onNewTicker != nil {
		c.onNewTicker()
	}
	return hookedTicker{Ticker: ticker, onStop: c.onTickerStop}
}

type hookedTicker struct {
	timing.Ticker
	onStop func()
}

func (t hookedTicker) Stop() {
	t.Ticker.Stop()
	if t.onStop != nil {
		t.onStop()
	}
}
