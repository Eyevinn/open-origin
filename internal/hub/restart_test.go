package hub

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// failed is terminal, and that is the whole point of the storm limit: a
// permanently misconfigured channel and a transiently failing one must not look
// identical in every signal we expose. The tests below pin both halves — the
// giving up, and the operator act that undoes it.

// TestARestartStormEndsInATerminalFailed walks a channel past its limit and then
// keeps advancing the clock, because "it stopped retrying" is a claim about what
// does *not* happen next.
func TestARestartStormEndsInATerminalFailed(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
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
	// admitted, running, restarting.
	recorder.await(t, 3)

	// Two restarts are allowed; the third failure is the storm.
	clock.Advance(time.Second)
	recorder.await(t, 2) // running, restarting
	clock.Advance(time.Second)
	recorder.await(t, 2) // running, failed

	state := channels.Snapshot()[0]
	if state.Lifecycle != LifecycleFailed {
		t.Fatalf("lifecycle = %s after exceeding the storm limit, want %s",
			state.Lifecycle, LifecycleFailed)
	}
	for _, want := range []string{"restart storm", "10m0s", "the sink came apart"} {
		if !strings.Contains(state.Reason, want) {
			t.Errorf("reason %q does not mention %q", state.Reason, want)
		}
	}
	if got, want := state.Restarts, 2; got != want {
		t.Errorf("restarts = %d, want %d — the counter freezes where the retrying stopped", got, want)
	}

	// No further attempts, however long an operator waits.
	before := len(recorder.rendered())
	clock.Advance(time.Hour)
	if after := len(recorder.rendered()); after != before {
		t.Errorf("a failed channel produced more events:\n%s", recorder.rendered())
	}

	testgolden.Assert(t, "storm-to-failed", recorder.rendered())
	stopHub(t, channels)

	// A stop must not rewrite the terminal state: the reason an operator is
	// about to go looking for has to survive the shutdown.
	if got := channels.Snapshot()[0].Lifecycle; got != LifecycleFailed {
		t.Errorf("lifecycle = %s after stopping a failed channel, want %s", got, LifecycleFailed)
	}
	assertNoGoroutineGrowth(t, baseline)
}

// TestAReapplyReAdmitsAFailedChannelWithNoAttemptsSpent is the recovery path:
// SIGHUP is the operator act, and the channel that comes back is a new one, so
// its attempt count starts at zero rather than resuming a spent budget.
func TestAReapplyReAdmitsAFailedChannelWithNoAttemptsSpent(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()
	stages := stagesPanicking(3)

	document := `
node: restart: {base: "1s", factor: 1, maxIn: 2, window: "10m"}
channels: "ch-a": heartbeatInterval: "1h"
`
	channels := New(Options{
		Config: mustLoad(t, document),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stages.build,
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	channels.Start(ctx)
	recorder.await(t, 3)
	clock.Advance(time.Second)
	recorder.await(t, 2)
	clock.Advance(time.Second)
	recorder.await(t, 2)

	if got := channels.Snapshot()[0].Lifecycle; got != LifecycleFailed {
		t.Fatalf("the channel is %s, want %s before the reapply", got, LifecycleFailed)
	}

	// The same document: nothing about the channel changed, and it is restarted
	// anyway, because a terminal channel is exactly what a reapply exists to
	// reconsider.
	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, document))

	if len(plan) != 1 || plan[0].Action != ReconcileRestart {
		t.Fatalf("plan = %+v, want one restart", plan)
	}
	state := channels.Snapshot()[0]
	if state.Lifecycle != LifecycleRunning {
		t.Errorf("lifecycle = %s after the reapply, want %s", state.Lifecycle, LifecycleRunning)
	}
	if state.Restarts != 0 {
		t.Errorf("restarts = %d after a reapply, want 0 — the channel starts with a full budget",
			state.Restarts)
	}
	stopHub(t, channels)
}

// TestRunningLongEnoughResetsTheAttemptCount: an outage today must not make
// tomorrow's first restart wait a minute, so a channel that ran for StableFor
// starts again from the base delay.
func TestRunningLongEnoughResetsTheAttemptCount(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	policy := RestartPolicy{
		Base: time.Second, Factor: 2, Cap: time.Minute,
		StableFor: 5 * time.Minute, MaxIn: 5, Window: 10 * time.Minute,
	}
	tracker := newRestarts(policy, clock)

	// Two failures in quick succession grow the delay.
	if got, _ := tracker.failed(time.Time{}); got != time.Second {
		t.Fatalf("first delay = %v, want %v", got, time.Second)
	}
	ranBriefly := clock.Now()
	clock.Advance(time.Second)
	if got, _ := tracker.failed(ranBriefly); got != 2*time.Second {
		t.Fatalf("second delay = %v, want %v", got, 2*time.Second)
	}

	// A run longer than StableFor puts the next failure back at the base delay.
	ranLong := clock.Now()
	clock.Advance(6 * time.Minute)
	if got, _ := tracker.failed(ranLong); got != time.Second {
		t.Errorf("delay after a stable run = %v, want the base %v", got, time.Second)
	}
	if got := tracker.attempt(); got != 1 {
		t.Errorf("attempt = %d after a stable run, want 1", got)
	}
}

// TestFailuresOutsideTheWindowDoNotCount keeps the storm limit a rate rather
// than a lifetime total: a channel that fails once a day for a year is not in a
// storm.
func TestFailuresOutsideTheWindowDoNotCount(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	policy := RestartPolicy{
		Base: time.Second, Factor: 1, Cap: time.Minute,
		MaxIn: 2, Window: 10 * time.Minute,
	}
	tracker := newRestarts(policy, clock)

	for i := range 5 {
		if _, retry := tracker.failed(time.Time{}); !retry {
			t.Fatalf("failure %d ended the channel, but each one is a window apart", i+1)
		}
		clock.Advance(11 * time.Minute)
	}
}

// TestTheStormLimitCountsRestartsInsideTheWindow is the same tracker from the
// other side, with no pipeline in the way.
func TestTheStormLimitCountsRestartsInsideTheWindow(t *testing.T) {
	clock := timing.NewScriptedClock(traceEpoch)
	tracker := newRestarts(RestartPolicy{
		Base: time.Second, Factor: 1, Cap: time.Minute,
		MaxIn: 3, Window: 10 * time.Minute,
	}, clock)

	for i := range 3 {
		if _, retry := tracker.failed(time.Time{}); !retry {
			t.Fatalf("restart %d was refused, but the limit is 3", i+1)
		}
		clock.Advance(time.Second)
	}
	if _, retry := tracker.failed(time.Time{}); retry {
		t.Error("a fourth restart inside the window was allowed, but the limit is 3")
	}
}
