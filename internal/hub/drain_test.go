package hub

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// NFR-13's whole value is the distinction between "everything finished" and
// "time ran out". A process that exits the same way in both cases has told an
// operator nothing, so the two outcomes are tested apart.

// TestEveryAdmittedChannelReachesStopped is the good outcome.
func TestEveryAdmittedChannelReachesStopped(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
node: maxChannels: 2
channels: {"ch-a": {}, "ch-b": {}, "ch-c": {}}
`),
		Clock:  clock,
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	for _, state := range channels.Snapshot() {
		switch state.Lifecycle {
		case LifecycleStopped:
		case LifecycleRejected:
			// A rejected channel never ran, so there was nothing to drain. It
			// keeps its reason rather than being relabelled stopped, which would
			// erase the answer to "why was this channel not running?".
			if state.ID != "ch-c" {
				t.Errorf("%s is rejected, want it admitted", state.ID)
			}
		default:
			t.Errorf("%s is %s after a clean drain, want %s",
				state.ID, state.Lifecycle, LifecycleStopped)
		}
	}
	assertNoGoroutineGrowth(t, baseline)
}

// TestADrainOverrunIsItsOwnOutcome is the other one: a channel that does not
// finish inside the deadline is reported, by name, rather than swallowed.
func TestADrainOverrunIsItsOwnOutcome(t *testing.T) {
	stubborn := make(chan struct{})
	// However the test ends, the stage is released, so a failure here cannot
	// leak a goroutine into the tests that follow.
	t.Cleanup(func() { close(stubborn) })

	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			// Deliberately deaf to both of the ways a channel is stopped —
			// the request to finish at the next boundary and the cancellation
			// behind it. This is the stage NFR-13's deadline exists for.
			<-stubborn
			return nil
		}
	}

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Stages: stages,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	// A deadline already in the past: the overrun is scripted rather than waited
	// for, so this test costs nothing and cannot flake on a busy machine.
	expired, release := context.WithTimeout(t.Context(), 0)
	defer release()

	err := channels.Stop(expired)
	if err == nil {
		t.Fatal("Stop reported success while a stage was still running")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Stop = %v, want it to wrap context.DeadlineExceeded", err)
	}
	if !strings.Contains(err.Error(), "ch-a") {
		t.Errorf("Stop = %v, want it to name the channel that did not finish", err)
	}
	// And the channel says so too: stopping, not stopped.
	if got := channels.Snapshot()[0].Lifecycle; got != lifecycleStopping {
		t.Errorf("lifecycle = %s after an overrun, want %s", got, lifecycleStopping)
	}
}

// A channel is stopped by two requests and not one. The first asks it to finish
// the position it is writing (NFR-13's "complete in-flight LL chunks"); the
// second cancels it, which is what the drain deadline degrades the first into.
// The tests below are about the order between them, because the order is the
// whole of what a graceful stop is: a cancellation raised alongside the request
// would take away the very media the position is waiting for.

// TestAStopAsksForTheBoundaryBeforeItCancels is the good outcome for a channel
// that can finish what it holds: it is asked, it finishes, and Stop returns
// having never cancelled it.
func TestAStopAsksForTheBoundaryBeforeItCancels(t *testing.T) {
	baseline := goroutineBaseline(t)

	var cancelledFirst atomic.Bool
	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			for {
				select {
				case <-o.Graceful:
					// What a real sink does here is finish its open position.
					// What this one records is the fact the assertion is about:
					// whether the context was still live when it was asked.
					cancelledFirst.Store(ctx.Err() != nil)
					return nil
				case <-ctx.Done():
					cancelledFirst.Store(true)
					return nil
				case <-events:
				case <-in:
				}
			}
		}
		return source, sink
	}

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Stages: stages,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if cancelledFirst.Load() {
		t.Error("the channel was cancelled before it was asked to stop at its boundary; a cancellation " +
			"also stops the source, so the position the sink is waiting to finish can never arrive (NFR-13)")
	}
	if got := channels.Snapshot()[0].Lifecycle; got != LifecycleStopped {
		t.Errorf("lifecycle = %s after a channel finished at its boundary, want %s", got, LifecycleStopped)
	}
	assertNoGoroutineGrowth(t, baseline)
}

// TestAChannelThatFailedWhileStoppingIsNotRestarted is the supervisor's half of
// the same request.
//
// Supervision keys a deliberate stop on the context, and the context is no
// longer cancelled when a channel stops gracefully — so a chain that came apart
// on its way out would read as a fault and be rebuilt, in the middle of a drain,
// against a node that is going away. The stop is the fact, whatever the stages
// made of it.
func TestAChannelThatFailedWhileStoppingIsNotRestarted(t *testing.T) {
	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			for {
				select {
				case <-o.Graceful:
					return errors.New("the write session would not close")
				case <-ctx.Done():
					return nil
				case <-events:
				case <-in:
				}
			}
		}
		return source, sink
	}

	recorder := newTraceRecorder()
	channels := New(Options{
		// A backoff far beyond the test's span: a restart here does not flake,
		// it hangs the stop until its deadline, which fails by name below.
		Config: mustLoad(t, `
node: restart: {base: "1h", cap: "1h"}
channels: "ch-a": heartbeatInterval: "1h"
`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Stages: stages,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	state := channels.Snapshot()[0]
	if state.Lifecycle != LifecycleStopped {
		t.Errorf("lifecycle = %s (%s) after a channel failed while stopping, want %s",
			state.Lifecycle, state.Reason, LifecycleStopped)
	}
	if state.Restarts != 0 {
		t.Errorf("the channel was restarted %d times while it was being stopped", state.Restarts)
	}
	// And it never announced one either. The counter says whether a chain was
	// rebuilt; this says whether an operator watching the drain was told the
	// channel was failing — which is the same wrong answer one step earlier.
	if trace := string(recorder.rendered()); strings.Contains(trace, string(lifecycleRestarting)) {
		t.Errorf("a channel that failed on its way out was announced as restarting:\n%s", trace)
	}
}

// TestAReconcileAfterStopStartsNothing is dev-573's floor. Stop leaves every
// channel stopped, and stopped is terminal, so a plan made after it marked an
// unchanged channel restart and a new one start: the measurement was ch-a and
// ch-b both running after Stop and a Reconcile of the same document plus ch-b.
// Those are channels the drain has already passed, and nothing stops them
// before the process exits. So a hub Stop has closed installs nothing — asked
// after the Stop, or by a Reconcile that was already planning when the Stop
// landed.
func TestAReconcileAfterStopStartsNothing(t *testing.T) {
	next := `channels: {"ch-a": {heartbeatInterval: "1h"}, "ch-b": {heartbeatInterval: "1h"}}`

	for _, c := range []struct {
		name string
		// beside stops the hub from inside the reconcile's own trace, after
		// Reconcile has found the hub open and planned, before it installs.
		beside bool
	}{{name: "after"}, {name: "beside", beside: true}} {
		t.Run(c.name, func(t *testing.T) {
			var channels *Hub
			var stopped atomic.Bool
			channels = New(Options{
				Stages: NullStages,
				Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
				Clock:  scriptedClock(),
				Logger: discardLogger(),
				Trace: func(event TraceEvent) {
					if c.beside && event.Kind == traceReconcile && stopped.CompareAndSwap(false, true) {
						stopHub(t, channels)
					}
				},
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			channels.Start(ctx)
			if !c.beside {
				stopHub(t, channels)
			}

			reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
			defer release()
			channels.Reconcile(reconcile, mustLoad(t, next))

			for _, state := range channels.Snapshot() {
				if state.Lifecycle != LifecycleStopped {
					t.Errorf("after Stop and a Reconcile, %s is %s: the reconcile started a channel the "+
						"drain has passed, which nothing will stop before the process exits (dev-573)",
						state.ID, state.Lifecycle)
				}
			}
			if c.beside && !stopped.Load() {
				t.Fatal("the reconcile emitted no plan line, so the hub was never stopped beside it")
			}
		})
	}
}

// TestAStopBetweenInstallAndStartStartsNothing is dev-619. put and Channel.Start
// are not under one lock, so a Stop can land between them — reachable when
// Quiesce gave up waiting for the transaction lock and stop runs beside an
// install. That Stop finds the channel never started and marks it stopped, and
// Start used to run its supervisor anyway: the pipeline ran past the drain until
// serve's deferred stop. A channel is either in the set Stop drains or never
// started, so a Start after the channel's Stop starts nothing, and nothing logs
// it as started.
func TestAStopBetweenInstallAndStartStartsNothing(t *testing.T) {
	var built atomic.Int32
	var logged bytes.Buffer
	channels := New(Options{
		Stages: func(o StageOptions) (Source, Sink) {
			built.Add(1)
			return NullStages(o)
		},
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: slog.New(slog.NewTextHandler(&logged, nil)),
	})
	stopped := false
	channels.betweenPutAndStart = func() {
		stopHub(t, channels)
		stopped = true
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	if !stopped {
		t.Fatal("the hook between put and Start never ran, so nothing was stopped there")
	}
	if n := built.Load(); n != 0 {
		t.Errorf("the channel built its pipeline %d time(s) after Stop had drained it (dev-619)", n)
	}
	for _, state := range channels.Snapshot() {
		if state.Lifecycle != LifecycleStopped {
			t.Errorf("after a Stop between install and Start, %s is %s; want stopped (dev-619)",
				state.ID, state.Lifecycle)
		}
	}
	if strings.Contains(logged.String(), "channel started") {
		t.Errorf("a channel that never started was logged as started (dev-619):\n%s", logged.String())
	}
}

// TestWhatAStopDiscardsFromTheSinksInputIsCounted is dev-885's balance. Once the
// sink returns, the pipeline drains the sink's input so an upstream stage can
// finish its sends and close what it owns, and every unit it reads there is one
// the sink never took. Each is counted, with its own track, through the hook the
// stage builder registers, so for every track what the source sent is what the
// sink consumed plus what the drain counted.
//
// The source here finishes its sends after the sink has returned, which is the
// deterministic form of the race a real stage loses when its select picks the
// send over the cancellation.
func TestWhatAStopDiscardsFromTheSinksInputIsCounted(t *testing.T) {
	const before, after = 6, 5
	tracks := []api.TrackID{"video", "audio"}
	sent := map[api.TrackID]int{}
	consumed := map[api.TrackID]int{}
	counted := map[api.TrackID]int{}

	stages := func(o StageOptions) (Source, Sink) {
		returned := make(chan struct{})
		o.OnDiscard(func(unit api.MediaUnit) { counted[unit.TrackID]++ })
		source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			media := make(chan api.MediaUnit)
			events := make(chan api.SourceEvent)
			go func() {
				defer close(events)
				defer close(media)
				send := func(n int) {
					for i := range n {
						unit := api.MediaUnit{TrackID: tracks[i%len(tracks)]}
						media <- unit
						sent[unit.TrackID]++
					}
				}
				send(before)
				<-returned
				send(after)
				<-ctx.Done()
			}()
			return media, events, nil
		}
		sink := func(_ context.Context, in <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			defer close(returned)
			for range before {
				unit := <-in
				consumed[unit.TrackID]++
			}
			<-o.Graceful
			return nil
		}
		return source, sink
	}

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Stages: stages,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	for _, track := range tracks {
		if sent[track] != consumed[track]+counted[track] {
			t.Errorf("track %s: sent %d, the sink consumed %d and the drain counted %d; "+
				"%d units were discarded after the sink returned and never counted (dev-885)",
				track, sent[track], consumed[track], counted[track],
				sent[track]-consumed[track]-counted[track])
		}
	}
	if total := counted[tracks[0]] + counted[tracks[1]]; total != after {
		t.Errorf("the drain counted %d units, want the %d sent after the sink returned", total, after)
	}
}
