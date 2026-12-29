package hub

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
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

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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

// TestAWindowEditIsAnUpdateAndTheChannelStaysUp is the rule "window is a knob
// and not a restart", observed the same way the test above observes isolation:
// as a trace with no lifecycle events in it.
//
// The trace is the assertion rather than a supplement to it. A restart of ch-b
// would show four lifecycle lines, and a golden with none of them is a claim a
// counter cannot make — a restart that happened and completed inside the
// reconcile would leave Restarts at zero and Since moved, and only one of those
// two is easy to notice.
func TestAWindowEditIsAnUpdateAndTheChannelStaysUp(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
channels: {
	"ch-a": {heartbeatInterval: "1h", window: "60s"}
	"ch-b": {heartbeatInterval: "1h", window: "60s"}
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

	before := channels.Snapshot()
	recorder.reset()
	clock.Advance(5 * time.Second)

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
channels: {
	"ch-a": {heartbeatInterval: "1h", window: "60s"}
	"ch-b": {heartbeatInterval: "1h", window: "30m"}
}
`))

	if got, want := len(plan), 2; got != want {
		t.Fatalf("the plan has %d steps, want %d: %+v", got, want, plan)
	}
	if plan[0].Action != ReconcileUnchanged || plan[1].Action != ReconcileUpdate {
		t.Fatalf("plan = %+v, want ch-a unchanged and ch-b updated", plan)
	}

	after := channels.Snapshot()
	// The evidence an operator checks by hand: the channel did not go off air.
	if before[1].Since != after[1].Since {
		t.Errorf("ch-b's since moved from %v to %v; a window change restarted the channel",
			before[1].Since, after[1].Since)
	}
	if after[1].Restarts != 0 {
		t.Errorf("ch-b's restart counter = %d, want 0", after[1].Restarts)
	}
	if after[1].Lifecycle != LifecycleRunning {
		t.Errorf("ch-b is %s, want it still running", after[1].Lifecycle)
	}
	// And the hash did move, or /api/streams would report the old depth
	// forever — which is the half an update could quietly skip while still
	// looking like a success in the trace.
	if before[1].ConfigHash == after[1].ConfigHash {
		t.Error("ch-b's config hash did not change, but its window did")
	}
	if before[1].RestartHash != after[1].RestartHash {
		t.Error("ch-b's restart hash moved on a window-only edit; that would have been a restart")
	}
	if before[0].ConfigHash != after[0].ConfigHash || before[0].Since != after[0].Since {
		t.Error("ch-a was touched by an edit to ch-b")
	}

	testgolden.Assert(t, "edit-window-only", recorder.rendered())
	stopHub(t, channels)
	assertNoGoroutineGrowth(t, baseline)
}

// TestAGridEditStillRestartsEvenAlongsideAWindowEdit is the other half of the
// split, and the one that decides whether RestartHash is worth having: an edit
// that changes both window and segmentDuration is a restart, because the grid is
// captured at construction. An implementation that compared only the live fields
// would call this an update and leave a channel running on the old grid while
// reporting the new hash.
func TestAGridEditStillRestartsEvenAlongsideAWindowEdit(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
channels: "ch-a": {heartbeatInterval: "1h", window: "60s", segmentDuration: "2s"}
`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 2)

	before := channels.Snapshot()
	clock.Advance(5 * time.Second)

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
channels: "ch-a": {heartbeatInterval: "1h", window: "30m", segmentDuration: "4s"}
`))

	if got, want := len(plan), 1; got != want {
		t.Fatalf("the plan has %d steps, want %d: %+v", got, want, plan)
	}
	if plan[0].Action != ReconcileRestart {
		t.Fatalf("plan = %+v, want a restart: segmentDuration is captured at construction", plan)
	}
	if after := channels.Snapshot(); before[0].Since.Equal(after[0].Since) {
		t.Error("the channel's since did not move, so the pipeline was not rebuilt")
	}
	stopHub(t, channels)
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

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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
	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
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

// TestAReapplyStopsAtOnceRatherThanAtAPositionBoundary is the line between the
// node's two stops.
//
// NFR-13's graceful stop belongs to the node drain: a process going away lets
// each channel finish the segment it is writing, because nobody else will. A
// reapply is not that. It removes a channel, which has no successor to finish
// the position for, or it rebuilds one, which is a reconfiguration one level up
// — and Sink.closeForReconfigure already answers that question the other way.
//
// The cost of getting it wrong is the reason this is a test rather than a
// comment: Reconcile stops its channels inside the one drain budget a reapply
// has (cmd/open-origin's serve loop), so a boundary wait here would hold every
// rebuilt channel back by up to a segment duration, and fail by deadline any
// channel whose segment is longer than that budget — a "channel did not finish
// draining" on a routine SIGHUP.
func TestAReapplyStopsAtOnceRatherThanAtAPositionBoundary(t *testing.T) {
	var asked atomic.Bool
	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			// Deaf to the boundary request, like every stage that has nothing
			// in flight to finish — and like the real sink when its input has
			// already gone. What it records is which request stopped it.
			for {
				select {
				case <-ctx.Done():
					select {
					case <-o.Graceful:
						asked.Store(true)
					default:
					}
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

	// Ample, so a reapply that waited for a boundary would be caught by the
	// assertions below rather than by this deadline.
	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `channels: {}`))

	if len(plan) != 1 || plan[0].Action != ReconcileStop {
		t.Fatalf("the plan is %+v, want one stop", plan)
	}
	if asked.Load() {
		t.Error("a reapply asked the channel to stop at its next position boundary. That request is " +
			"the node drain's (NFR-13): a reapply has nobody to finish the position for, and its stops " +
			"all run inside one drain budget")
	}
	if states := channels.Snapshot(); len(states) != 0 {
		t.Errorf("the removed channel is still in the snapshot: %+v", states)
	}
}

// TestReconcileConvergesOnALoweredBudget is the count gate's convergence in the
// other gate's units. node.maxUnits is not in any channel's hash, so a reapply
// that lowers it has to converge the running set rather than leave channels
// running behind a budget that no longer affords them — exactly what a lowered
// maxChannels already does.
//
// The three channels weigh three different amounts on purpose. Three equal ones
// cannot tell a sum from a count, which is the arithmetic under test.
//
// Which channel goes is the rule a cold start has always had, now that the plan
// accumulates forward from an empty node: each channel is weighed against what
// the channels *before it in channel order* took, so the node keeps the front of
// the order and sheds from the back. ch-a (4) and ch-b (14) take 18 of the 23,
// and ch-c (9) is what no longer fits. Which of the three happened to be running
// does not enter it, and that is the whole reason this document decides the same
// thing every time it is reapplied — the last block here asserts exactly that,
// and TestTwoRefusalsDoNotResurrectAChannelOnTheNextReapply asserts it at the
// shape a plan measured against current occupancy got wrong.
func TestReconcileConvergesOnALoweredBudget(t *testing.T) {
	const generation = `
node: maxUnits: %d
channels: {
	// 4 units: the floor, nothing else.
	"ch-a": heartbeatInterval: "1h"
	// 14 units: floor, one UDP input, a medium-bucket rendition, one audio track.
	"ch-b": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [
				{name: "v1080", kind: "video", bandwidth: 3_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000},
			]
		}
	}
	// 9 units: floor, one UDP input, a small-bucket rendition.
	"ch-c": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5001}
			tracks: [{name: "v540", kind: "video", bandwidth: 900_000}]
		}
	}
}
`

	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, fmt.Sprintf(generation, 27)),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	for _, state := range channels.Snapshot() {
		if state.Lifecycle != LifecycleRunning {
			t.Fatalf("%s is %s on a node whose budget is exactly its three channels", state.ID, state.Lifecycle)
		}
	}

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	// 23 units is four short of the three channels together, so exactly one has
	// to go: ch-c, weighed last, does not fit behind ch-a and ch-b.
	lowered := mustLoad(t, fmt.Sprintf(generation, 23))
	plan := channels.Reconcile(reconcile, lowered)

	want := map[api.ChannelID]ReconcileAction{
		"ch-a": ReconcileUnchanged,
		"ch-b": ReconcileUnchanged,
		"ch-c": ReconcileReject,
	}
	if len(plan) != len(want) {
		t.Fatalf("the plan has %d steps, want %d: %+v", len(plan), len(want), plan)
	}
	for _, step := range plan {
		if step.Action != want[step.Channel] {
			t.Errorf("%s: action = %s, want %s", step.Channel, step.Action, want[step.Channel])
		}
		if step.Action == ReconcileReject && step.Reason != ReasonOverBudget {
			t.Errorf("%s was rejected for %q, want %q — the count gate is untouched here",
				step.Channel, step.Reason, ReasonOverBudget)
		}
	}

	for _, state := range channels.Snapshot() {
		if state.ID != "ch-c" {
			continue
		}
		if state.Lifecycle != LifecycleRejected {
			t.Errorf("ch-c is %s, want %s — the channel the budget no longer affords stays visible",
				state.Lifecycle, LifecycleRejected)
		}
		if state.Budget == nil {
			t.Error("ch-c carries no budget arithmetic, so its refusal reaches nothing but the log")
		}
	}

	// Converged, and asserted rather than assumed: reapplying the same document
	// decides the same thing. A gate that shed a channel and then re-admitted it
	// on the next SIGHUP would be taking a channel off air and putting it back
	// for no edit the operator made.
	again, releaseAgain := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer releaseAgain()
	for _, step := range channels.Reconcile(again, lowered) {
		if step.Action != want[step.Channel] {
			t.Errorf("reapplying the same document made %s %s, want %s — the plan does not converge",
				step.Channel, step.Action, want[step.Channel])
		}
	}
	stopHub(t, channels)
}

// ladderGeneration is one channel whose ABR ladder is one rung per input, the
// shape examples/abr-ladder.cue ships. Two rungs weigh 18 units — the floor,
// two UDP inputs, one medium-bucket and one small-bucket rendition — and the
// third rung takes it to 23.
const ladderGeneration = `
node: maxUnits: %d
channels: "ch-a": {
	heartbeatInterval: "1h"
	inputs: {
		hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [{name: "v1080", kind: "video", bandwidth: 3_000_000}]
		}
		mid: {
			address: {transport: "udp", host: "127.0.0.1", port: 5001}
			tracks: [{name: "v720", kind: "video", bandwidth: 900_000}]
		}
		%s
	}
}
`

const thirdRung = `
		lo: {
			address: {transport: "udp", host: "127.0.0.1", port: 5002}
			tracks: [{name: "v540", kind: "video", bandwidth: 900_000}]
		}
`

// TestARestartIsNotRefusedForTheUnitsItIsAboutToGiveBack: a channel's own units
// are released before the gate is asked about its next generation, exactly as
// its slot already was. Without that, growing a ladder would ask the node to
// afford the channel twice — 18 units running plus 23 units incoming — and an
// operator adding a rendition would get their channel refused instead of
// restarted.
func TestARestartIsNotRefusedForTheUnitsItIsAboutToGiveBack(t *testing.T) {
	// 24 leaves exactly one spare unit once the three-rung ladder is up, and is
	// nowhere near the 41 a node that failed to release would be asked for.
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, fmt.Sprintf(ladderGeneration, 24, "")),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, fmt.Sprintf(ladderGeneration, 24, thirdRung)))

	if len(plan) != 1 || plan[0].Action != ReconcileRestart {
		t.Fatalf("the plan is %+v, want one restart: the channel releases its own 18 units first", plan)
	}
	if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != LifecycleRunning {
		t.Fatalf("snapshot = %+v, want the rebuilt channel running", states)
	}
	if got := channels.Snapshot()[0].Weight; got != 23 {
		t.Errorf("the rebuilt channel weighs %d units, want 23 — its state is still pricing the old ladder", got)
	}
}

// TestALadderThatOutgrowsTheBudgetIsRefused is the same release from the other
// side, and it is the one that catches the trap: Reconcile installs the incoming
// generation before it plans, so a running channel's weight taken from the hub's
// configuration is the weight it is *about to* have. Releasing that instead of
// what it is running on would let a channel grow past the node's budget by
// exactly the amount it grew, which is the one channel the arithmetic exists
// for.
//
// 20 units affords the two-rung ladder (18) and not the three-rung one (23).
// Releasing the incoming 23 from a used of 18 would leave -5, and -5 + 23 = 18
// would fit — so this test fails if the release reads the wrong generation.
func TestALadderThatOutgrowsTheBudgetIsRefused(t *testing.T) {
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, fmt.Sprintf(ladderGeneration, 20, "")),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, fmt.Sprintf(ladderGeneration, 20, thirdRung)))

	if len(plan) != 1 || plan[0].Action != ReconcileReject {
		t.Fatalf("the plan is %+v, want one reject: 23 units do not fit in 20", plan)
	}
	if plan[0].Reason != ReasonOverBudget {
		t.Errorf("the reason is %q, want %q", plan[0].Reason, ReasonOverBudget)
	}
	states := channels.Snapshot()
	if len(states) != 1 || states[0].Lifecycle != LifecycleRejected {
		t.Fatalf("snapshot = %+v, want the channel visible and rejected", states)
	}
	if states[0].Budget == nil || *states[0].Budget != (Budget{Weight: 23, Used: 0, Budget: 20}) {
		t.Errorf("budget = %+v, want the incoming weight against an empty node's 20 units", states[0].Budget)
	}
}

// TestAHeavyChannelIsSwappedForTwoLightOnesInOneGeneration: a generation that
// drops one heavy channel and adds two light ones in its place fits, and with
// units that is a larger claim than with the count — 18 freed units against one
// freed slot.
//
// Nothing in the plan does the freeing: ch-a is not in the new document, so it
// never enters the walk, and the two light channels are weighed against each
// other and against nothing else. What the freeing is for is the node itself,
// and it is the execution's: Reconcile drains ch-a before it starts either of
// them, so the node's live occupancy never holds all three at once.
func TestAHeavyChannelIsSwappedForTwoLightOnesInOneGeneration(t *testing.T) {
	channels := New(Options{
		Stages: NullStages,
		// The two-rung ladder weighs 18 and the budget is exactly that.
		Config: mustLoad(t, fmt.Sprintf(ladderGeneration, 18, "")),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
node: maxUnits: 18
channels: {
	"ch-light-1": heartbeatInterval: "1h"
	"ch-light-2": heartbeatInterval: "1h"
}
`))

	want := map[api.ChannelID]ReconcileAction{
		"ch-a":       ReconcileStop,
		"ch-light-1": ReconcileStart,
		"ch-light-2": ReconcileStart,
	}
	for _, step := range plan {
		if step.Action != want[step.Channel] {
			t.Errorf("%s: action = %s, want %s — the heavy channel's units are freed first",
				step.Channel, step.Action, want[step.Channel])
		}
	}
	for _, state := range channels.Snapshot() {
		if state.Lifecycle != LifecycleRunning {
			t.Errorf("%s is %s, want %s", state.ID, state.Lifecycle, LifecycleRunning)
		}
	}
	stopHub(t, channels)
}

// TestTwoRefusalsDoNotResurrectAChannelOnTheNextReapply is the idempotence of
// the plan, pinned at the shape that broke it: a budget that refuses two
// channels rather than one.
//
// A plan that measured a channel against the node's *current* occupancy released
// each refusal's weight as the walk passed it, so the second reapply of the very
// same document started from a lower occupancy and admitted something the first
// one had just taken off air. Three channels weighing 4, 9 and 9 in a budget of
// 14 are the smallest fixture that shows it: the old walk refused ch-a and ch-b
// and kept ch-c, and then the next SIGHUP started ch-a again — a channel back on
// air for an edit nobody made.
//
// The assertion is therefore two-part and the second half is the point: the same
// document decides the same thing, and no reapply of it starts anything.
func TestTwoRefusalsDoNotResurrectAChannelOnTheNextReapply(t *testing.T) {
	const generation = `
node: maxUnits: %d
channels: {
	// 4 units: the floor, nothing else.
	"ch-a": heartbeatInterval: "1h"
	// 9 units apiece: floor, one UDP input, a small-bucket rendition.
	"ch-b": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [{name: "v540", kind: "video", bandwidth: 900_000}]
		}
	}
	"ch-c": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5001}
			tracks: [{name: "v540", kind: "video", bandwidth: 900_000}]
		}
	}
}
`

	// 22 units is exactly the three together, so the node starts full and whole.
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, fmt.Sprintf(generation, 22)),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	for _, state := range channels.Snapshot() {
		if state.Lifecycle != LifecycleRunning {
			t.Fatalf("%s is %s on a node whose budget is exactly its three channels", state.ID, state.Lifecycle)
		}
	}

	// 14 affords ch-a and ch-b (13) and not ch-c behind them.
	lowered := mustLoad(t, fmt.Sprintf(generation, 14))

	first, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	before := channels.Reconcile(first, lowered)

	want := map[api.ChannelID]ReconcileAction{
		"ch-a": ReconcileUnchanged,
		"ch-b": ReconcileUnchanged,
		"ch-c": ReconcileReject,
	}
	if len(before) != len(want) {
		t.Fatalf("the plan has %d steps, want %d: %+v", len(before), len(want), before)
	}
	for _, step := range before {
		if step.Action != want[step.Channel] {
			t.Errorf("%s: action = %s, want %s", step.Channel, step.Action, want[step.Channel])
		}
	}

	second, releaseSecond := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer releaseSecond()
	after := channels.Reconcile(second, lowered)

	if len(after) != len(before) {
		t.Fatalf("reapplying the same document produced %d steps, want the %d the first pass did:\n"+
			"first  %+v\nsecond %+v", len(after), len(before), before, after)
	}
	for i, step := range after {
		if step != before[i] {
			t.Errorf("reapplying the same document changed step %d from %+v to %+v; "+
				"the plan is not a function of the document", i, before[i], step)
		}
		if step.Action == ReconcileStart {
			t.Errorf("reapplying the same document started %s — a channel back on air for an edit "+
				"nobody made", step.Channel)
		}
	}
	stopHub(t, channels)
}

// TestTheNodeEndsWhereThePlanSaidItWouldOnACrowdedGeneration is the property the
// trace exists to have: what Reconcile emitted and what the node then is are the
// same decision.
//
// Reconcile emits the whole plan before it runs any of it, so nothing downstream
// of the plan may decide anything. It used to: the execution called startChannel,
// which ran the admission gate a second time against the node's *live*
// occupancy, and the plan reads the document. On this fixture the two disagreed
// exactly — ch-a was planned start and rejected, ch-b was planned reject and left
// running — so the audit record an operator reads was the inverse of the outcome.
//
// The fixture is the smallest one that separates them. The node is running ch-b
// alone; the new generation adds ch-a in front of it and both weigh 9 against a
// budget of 14, so the document's forward-from-zero walk keeps the front of
// channel order (ch-a) and sheds ch-b. A gate asked about ch-a while ch-b was
// still up would answer the other way round.
//
// The assertion walks the trace rather than the returned plan, because the trace
// is what an operator has.
func TestTheNodeEndsWhereThePlanSaidItWouldOnACrowdedGeneration(t *testing.T) {
	const channel = `
	"%s": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: %d}
			tracks: [{name: "v540", kind: "video", bandwidth: 900_000}]
		}
	}
`
	recorder := newTraceRecorder()
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, "node: maxUnits: 14\nchannels: {"+
			fmt.Sprintf(channel, "ch-b", 5001)+"}"),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != LifecycleRunning {
		t.Fatalf("snapshot = %+v, want ch-b running alone", states)
	}
	recorder.reset()

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, "node: maxUnits: 14\nchannels: {"+
		fmt.Sprintf(channel, "ch-a", 5000)+fmt.Sprintf(channel, "ch-b", 5001)+"}"))

	want := map[api.ChannelID]ReconcileAction{"ch-a": ReconcileStart, "ch-b": ReconcileReject}
	for _, step := range plan {
		if step.Action != want[step.Channel] {
			t.Fatalf("%s: action = %s, want %s — the fixture no longer separates "+
				"the document's walk from the node's occupancy", step.Channel, step.Action, want[step.Channel])
		}
	}
	assertTheNodeMatchesItsTrace(t, channels, recorder, plan)

	// And the rejection the node is carrying is the plan's own, arithmetic and
	// all: ch-b weighs 9 and was weighed behind ch-a's 9 against the document's
	// 14. A second rejection derived from the node's live occupancy would have
	// had a different used.
	for _, state := range channels.Snapshot() {
		if state.ID != "ch-b" {
			continue
		}
		if state.Budget == nil || *state.Budget != (Budget{Weight: 9, Used: 9, Budget: 14}) {
			t.Errorf("ch-b's budget = %+v, want the plan's {9 9 14}", state.Budget)
		}
	}
	stopHub(t, channels)
}

// assertTheNodeMatchesItsTrace checks every line the reconcile emitted against
// the state the node is actually in. A start, restart, update or unchanged line
// means a running channel carrying the hash the line named; a reject line means
// a visible rejected channel carrying that line's reason; a stop line means the
// channel is gone from the snapshot.
//
// plan is passed only to be checked against the trace: the trace is the record
// under test, and a plan that reached the caller but not the trace, or the other
// way round, is its own failure.
func assertTheNodeMatchesItsTrace(
	t *testing.T, channels *Hub, recorder *traceRecorder, plan []ReconcileStep,
) {
	t.Helper()

	traced := make([]string, 0, len(plan))
	recorder.mu.Lock()
	for _, event := range recorder.events {
		if event.Kind == traceReconcile {
			traced = append(traced, string(event.Channel)+" "+event.Detail)
		}
	}
	recorder.mu.Unlock()

	if len(traced) != len(plan) {
		t.Fatalf("the trace carries %d reconcile lines and the plan has %d steps:\n%v\n%+v",
			len(traced), len(plan), traced, plan)
	}
	for i, step := range plan {
		if want := string(step.Channel) + " " + step.Detail(); traced[i] != want {
			t.Fatalf("trace line %d is %q, want %q", i, traced[i], want)
		}
	}

	states := make(map[api.ChannelID]State)
	for _, state := range channels.Snapshot() {
		states[state.ID] = state
	}
	for _, step := range plan {
		state, present := states[step.Channel]
		if step.Action == ReconcileStop {
			if present {
				t.Errorf("the trace says %s, and %s is still in the snapshot as %s",
					step.Detail(), step.Channel, state.Lifecycle)
			}
			continue
		}
		if !present {
			t.Errorf("the trace says %s %s, and the channel is not in the snapshot at all",
				step.Channel, step.Detail())
			continue
		}
		switch step.Action {
		case ReconcileReject:
			if state.Lifecycle != LifecycleRejected || state.Reason != step.Reason {
				t.Errorf("the trace says %s %s, and the node has it %s (%s)",
					step.Channel, step.Detail(), state.Lifecycle, state.Reason)
			}
		case ReconcileStart, ReconcileRestart, ReconcileUpdate, ReconcileUnchanged:
			if state.Lifecycle != LifecycleRunning {
				t.Errorf("the trace says %s %s, and the node has it %s (%s)",
					step.Channel, step.Detail(), state.Lifecycle, state.Reason)
			}
			if state.ConfigHash != step.To {
				t.Errorf("the trace says %s %s, and the node is running hash %s",
					step.Channel, step.Detail(), state.ConfigHash)
			}
		case ReconcileStop:
		}
	}
}

// TestALightChannelBehindARefusedHeavyOneIsAdmitted pins the half of the
// forward-from-zero walk that the convergence tests cannot see: in both of them
// the refused channel is last in channel order, so nothing is ever weighed
// *after* a refusal and a refusal that wrongly occupied the node would change
// nothing they assert.
//
// Here ch-b is refused in the middle. ch-a (4) fits, ch-b (21) does not fit
// behind it in 14 units, and ch-c (9) does — 4 + 9 = 13 — precisely because a
// refusal adds nothing to the sum. Make the reject path occupy the node and ch-c
// is refused for units ch-b never took.
func TestALightChannelBehindARefusedHeavyOneIsAdmitted(t *testing.T) {
	const generation = `
node: maxUnits: 14
channels: {
	// 4 units: the floor, nothing else.
	"ch-a": heartbeatInterval: "1h"
	// 21 units: floor, one UDP input, a large-bucket rendition. Ten units more
	// than the room ch-a leaves.
	"ch-b": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [{name: "v2160", kind: "video", bandwidth: 12_000_000}]
		}
	}
	// 9 units: floor, one UDP input, a small-bucket rendition. It fits in the
	// room ch-b was refused for.
	"ch-c": {
		heartbeatInterval: "1h"
		inputs: hi: {
			address: {transport: "udp", host: "127.0.0.1", port: 5001}
			tracks: [{name: "v540", kind: "video", bandwidth: 900_000}]
		}
	}
}
`
	recorder := newTraceRecorder()
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, generation),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	// The cold start says it first, walking the same order through the same
	// arithmetic.
	lifecycles := map[api.ChannelID]Lifecycle{}
	for _, state := range channels.Snapshot() {
		lifecycles[state.ID] = state.Lifecycle
	}
	for id, want := range map[api.ChannelID]Lifecycle{
		"ch-a": LifecycleRunning, "ch-b": LifecycleRejected, "ch-c": LifecycleRunning,
	} {
		if lifecycles[id] != want {
			t.Fatalf("after the cold start %s is %s, want %s — a channel behind a refusal "+
				"is weighed against what actually fits", id, lifecycles[id], want)
		}
	}
	since := map[api.ChannelID]time.Time{}
	for _, state := range channels.Snapshot() {
		since[state.ID] = state.Since
	}
	recorder.reset()

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, generation))

	want := map[api.ChannelID]ReconcileAction{
		"ch-a": ReconcileUnchanged,
		"ch-b": ReconcileReject,
		"ch-c": ReconcileUnchanged,
	}
	if len(plan) != len(want) {
		t.Fatalf("the plan has %d steps, want %d: %+v", len(plan), len(want), plan)
	}
	for _, step := range plan {
		if step.Action != want[step.Channel] {
			t.Errorf("%s: action = %s, want %s — ch-c is weighed against ch-a's 4 units "+
				"and not against the 21 ch-b was refused for", step.Channel, step.Action, want[step.Channel])
		}
		if step.Channel == "ch-b" && step.Reason != ReasonOverBudget {
			t.Errorf("ch-b was refused for %q, want %q", step.Reason, ReasonOverBudget)
		}
	}
	assertTheNodeMatchesItsTrace(t, channels, recorder, plan)

	// Unchanged means untouched: ch-c entered its lifecycle at the cold start and
	// the reapply did not take it off air and put it back.
	for _, state := range channels.Snapshot() {
		if state.Lifecycle == LifecycleRejected {
			continue
		}
		if !state.Since.Equal(since[state.ID]) {
			t.Errorf("%s has been in %s since %s, and it was since %s before the reapply — "+
				"an unchanged channel was restarted", state.ID, state.Lifecycle, state.Since, since[state.ID])
		}
	}
	stopHub(t, channels)
}

// TestAReconcileForgetsWhatItTakesDownAndNothingItRebuilds: Options.Forget is
// how the composition root drops the health store's series and the preview
// cell for a channel the node no longer runs (dev-572). A stop and a reject take a
// pipeline down for good; a restart builds another, which opens its own
// Configuration, and an unchanged channel was never touched — forgetting either
// would reset series a rebuild promises to continue.
func TestAReconcileForgetsWhatItTakesDownAndNothingItRebuilds(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := scriptedClock()
	recorder := newTraceRecorder()

	var channels *Hub
	forgotten := map[api.ChannelID]bool{}
	channels = New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
node: maxChannels: 4
channels: {
	"ch-drop": heartbeatInterval: "1h"
	"ch-edit": heartbeatInterval: "1h"
	"ch-keep": heartbeatInterval: "1h"
	"ch-over": heartbeatInterval: "1h"
}
`),
		Clock:  clock,
		Logger: discardLogger(),
		Trace:  recorder.record,
		Forget: func(id api.ChannelID) {
			for _, state := range channels.Snapshot() {
				if state.ID == id {
					t.Errorf("%s was forgotten while it was still %s", id, state.Lifecycle)
				}
			}
			forgotten[id] = true
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 8)

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
node: maxChannels: 2
channels: {
	"ch-edit": heartbeatInterval: "30m"
	"ch-keep": heartbeatInterval: "1h"
	"ch-over": heartbeatInterval: "1h"
}
`))

	want := map[api.ChannelID]ReconcileAction{
		"ch-drop": ReconcileStop,
		"ch-edit": ReconcileRestart,
		"ch-keep": ReconcileUnchanged,
		"ch-over": ReconcileReject,
	}
	for _, step := range plan {
		if step.Action != want[step.Channel] {
			t.Fatalf("%s: action = %s, want %s", step.Channel, step.Action, want[step.Channel])
		}
		if takenDown := step.Action == ReconcileStop || step.Action == ReconcileReject; forgotten[step.Channel] != takenDown {
			t.Errorf("%s (%s): forgotten = %t, want %t", step.Channel, step.Action, forgotten[step.Channel], takenDown)
		}
	}

	stopHub(t, channels)
	assertNoGoroutineGrowth(t, baseline)
}
