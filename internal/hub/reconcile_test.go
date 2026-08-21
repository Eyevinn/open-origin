package hub

import (
	"context"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The golden in this file is the isolation claim, observed. An edit to channel B
// produces a restart line for B and an unchanged line for A — and, more to the
// point, no lifecycle events for A at all. A test that asserted "A was not
// restarted" would be checking a counter; this one shows that A's code path was
// never entered.

// TestReconcileTouchesOnlyTheChannelThatChanged is that trace.
func TestReconcileTouchesOnlyTheChannelThatChanged(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
channels: {
	"ch-a": heartbeatInterval: "1h"
	"ch-b": heartbeatInterval: "1h"
}
`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 4) // admitted and running, twice

	before := channels.Snapshot()
	// Everything from the startup is history; the golden is about the reapply.
	recorder.reset()
	clock.Advance(5 * time.Second)

	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
channels: {
	"ch-a": heartbeatInterval: "1h"
	"ch-b": heartbeatInterval: "30m"
}
`))

	if got, want := len(plan), 2; got != want {
		t.Fatalf("the plan has %d steps, want %d: %+v", got, want, plan)
	}
	if plan[0].Action != ReconcileUnchanged || plan[1].Action != ReconcileRestart {
		t.Fatalf("plan = %+v, want ch-a unchanged and ch-b restarted", plan)
	}

	after := channels.Snapshot()
	if before[0].Since != after[0].Since {
		t.Errorf("ch-a's since moved from %v to %v; the untouched channel was touched",
			before[0].Since, after[0].Since)
	}
	if before[0].ConfigHash != after[0].ConfigHash {
		t.Error("ch-a's config hash changed, but its ChannelConfig did not")
	}
	if before[1].ConfigHash == after[1].ConfigHash {
		t.Error("ch-b's config hash did not change, but its ChannelConfig did")
	}
	if after[1].Restarts != 0 {
		t.Errorf("ch-b's restart counter = %d; a reconfiguration is not a supervised restart",
			after[1].Restarts)
	}

	testgolden.Assert(t, "edit-one-of-two", recorder.rendered())
	stopHub(t, channels)
	assertNoGoroutineGrowth(t, baseline)
}

// TestReconcileStartsStopsAndRejects is the rest of the diff in one generation,
// including the two entries that make an operator's question answerable from
// /api/streams alone.
func TestReconcileStartsStopsAndRejects(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
node: maxChannels: 3
channels: {
	"ch-keep": heartbeatInterval: "1h"
	"ch-drop": heartbeatInterval: "1h"
}
`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 4)
	recorder.reset()
	clock.Advance(time.Second)

	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
node: maxChannels: 2
channels: {
	"ch-keep": heartbeatInterval: "1h"
	"ch-new":  heartbeatInterval: "1h"
	"ch-over": heartbeatInterval: "1h"
}
`))

	want := map[api.ChannelID]ReconcileAction{
		"ch-drop": ReconcileStop,
		"ch-keep": ReconcileUnchanged,
		"ch-new":  ReconcileStart,
		"ch-over": ReconcileReject,
	}
	for _, step := range plan {
		if step.Action != want[step.Channel] {
			t.Errorf("%s: action = %s, want %s", step.Channel, step.Action, want[step.Channel])
		}
	}

	lifecycles := map[api.ChannelID]Lifecycle{}
	for _, state := range channels.Snapshot() {
		lifecycles[state.ID] = state.Lifecycle
	}
	if _, present := lifecycles["ch-drop"]; present {
		t.Error("a channel the new generation dropped is still in the snapshot")
	}
	if got := lifecycles["ch-new"]; got != LifecycleRunning {
		t.Errorf("ch-new is %s, want %s", got, LifecycleRunning)
	}
	if got := lifecycles["ch-over"]; got != LifecycleRejected {
		t.Errorf("ch-over is %s, want %s — the excess channel stays visible", got, LifecycleRejected)
	}

	testgolden.Assert(t, "add-drop-reject", recorder.rendered())
	stopHub(t, channels)
	assertNoGoroutineGrowth(t, baseline)
}

// TestARemovalFreesCapacityForTheAdditionInTheSameGeneration: the plan and the
// execution have to agree about capacity, or the trace is a lie. Removals are
// decided first in both.
func TestARemovalFreesCapacityForTheAdditionInTheSameGeneration(t *testing.T) {
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
node: maxChannels: 1
channels: "ch-old": heartbeatInterval: "1h"
`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
node: maxChannels: 1
channels: "ch-new": heartbeatInterval: "1h"
`))

	for _, step := range plan {
		if step.Channel == "ch-new" && step.Action != ReconcileStart {
			t.Errorf("ch-new was %s on a node whose only slot was just freed, want %s",
				step.Action, ReconcileStart)
		}
	}
	if got := channels.Snapshot(); len(got) != 1 || got[0].Lifecycle != LifecycleRunning {
		t.Errorf("snapshot = %+v, want ch-new running alone", got)
	}
	stopHub(t, channels)
}

// TestARoleChangeStopsTheRunningChannels: node facts are not in the channel
// hash, so a reapply that turns a packager into a view node has to converge the
// running set rather than leave channels running behind a role that does not
// admit them.
func TestARoleChangeStopsTheRunningChannels(t *testing.T) {
	baseline := goroutineBaseline(t)

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
node: role: "packager"
channels: "ch-a": heartbeatInterval: "1h"
`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	channels.Reconcile(reconcile, mustLoad(t, `
node: role: "view"
channels: "ch-a": heartbeatInterval: "1h"
`))

	state := channels.Snapshot()[0]
	if state.Lifecycle != LifecycleRejected {
		t.Errorf("ch-a is %s on a view node, want %s", state.Lifecycle, LifecycleRejected)
	}
	if state.Reason != ReasonRoleDoesNotRunChannels {
		t.Errorf("reason = %q, want %q", state.Reason, ReasonRoleDoesNotRunChannels)
	}
	stopHub(t, channels)
	assertNoGoroutineGrowth(t, baseline)
}

// TestAnUnchangedGenerationIsEntirelyUnchanged: reapplying the same document is
// the most common SIGHUP there is, and it must be free.
func TestAnUnchangedGenerationIsEntirelyUnchanged(t *testing.T) {
	document := `channels: {"ch-a": {}, "ch-b": {}, "ch-c": {}}`

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, document),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	before := channels.Snapshot()

	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	for _, step := range channels.Reconcile(reconcile, mustLoad(t, document)) {
		if step.Action != ReconcileUnchanged {
			t.Errorf("%s: action = %s on an identical document, want %s",
				step.Channel, step.Action, ReconcileUnchanged)
		}
	}

	after := channels.Snapshot()
	for i := range before {
		if before[i].Since != after[i].Since {
			t.Errorf("%s was restarted by a reapply that changed nothing", before[i].ID)
		}
	}
	stopHub(t, channels)
}

// TestTheHubReportsTheGenerationItIsRunning: what reconcile converged on is what
// the hub answers admission questions with afterwards.
func TestTheHubReportsTheGenerationItIsRunning(t *testing.T) {
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `channels: "ch-a": {}`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	next := mustLoad(t, `node: maxChannels: 9`+"\n"+`channels: "ch-a": {}`)
	reconcile, release := context.WithTimeout(t.Context(), 5*time.Second)
	defer release()
	channels.Reconcile(reconcile, next)

	channels.mu.RLock()
	running := channels.cfg
	channels.mu.RUnlock()
	if running != next {
		t.Error("the hub is still reading the previous generation after a reconcile")
	}
	stopHub(t, channels)
}
