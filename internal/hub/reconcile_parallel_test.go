package hub

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestEveryRestartOfOneGenerationGetsTheWholeDrainDeadline is dev-493.
//
// A reapply has one drain deadline (cmd/open-origin's reconcileGeneration), and
// Reconcile used to spend it on its stops one after another: the first rebuilt
// channel had the whole of it, and each later one only what the ones before had
// left. Three channels that each need most of the deadline to drain are the
// smallest shape where that runs out — the second is cut short and the third
// gets nothing — so all three draining completely is the property, and the
// order check below is what the parallel stop must not give up for it: every
// old pipeline is stopped before its replacement is admitted (dev-452).
func TestEveryRestartOfOneGenerationGetsTheWholeDrainDeadline(t *testing.T) {
	const (
		deadline = time.Second
		need     = 600 * time.Millisecond // most of the deadline, and more than half of it
	)

	var drained atomic.Int32
	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			for {
				select {
				case <-ctx.Done():
					// A pipeline with something to finish: the stop waits for
					// this, and a stop that gave up on it returns before it.
					time.Sleep(need)
					drained.Add(1)
					return nil
				case <-o.Graceful:
					// The test's own teardown (stopHub), which is not a reapply.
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
		Stages: stages,
		Config: mustLoad(t, `
channels: {
	"ch-a": heartbeatInterval: "1h"
	"ch-b": heartbeatInterval: "1h"
	"ch-c": heartbeatInterval: "1h"
}
`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Trace:  recorder.record,
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 6) // admitted and running, three times
	recorder.reset()

	reconcile, release := context.WithTimeout(t.Context(), deadline)
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `
channels: {
	"ch-a": heartbeatInterval: "30m"
	"ch-b": heartbeatInterval: "30m"
	"ch-c": heartbeatInterval: "30m"
}
`))

	for _, step := range plan {
		if step.Action != ReconcileRestart {
			t.Fatalf("the plan is %+v, want three restarts", plan)
		}
	}
	if got := drained.Load(); got != 3 {
		t.Errorf("%d of the 3 restarted channels drained completely before Reconcile returned; "+
			"each needs %v of a %v deadline, and a channel stopped after another has spent it is cut short",
			got, need, deadline)
	}

	// Stop before install, per channel: the old pipeline's stopped line comes
	// before its replacement's admitted line, and there is exactly one of each.
	stopped, admitted := map[api.ChannelID]int{}, map[api.ChannelID]int{}
	recorder.mu.Lock()
	for i, event := range recorder.events {
		if event.Kind != traceLifecycle {
			continue
		}
		switch event.Detail {
		case string(LifecycleStopped):
			stopped[event.Channel]++
			if admitted[event.Channel] != 0 {
				t.Errorf("event %d: %s's old pipeline stopped after its replacement was admitted", i, event.Channel)
			}
		case string(LifecycleAdmitted):
			admitted[event.Channel]++
			if stopped[event.Channel] == 0 {
				t.Errorf("event %d: %s's replacement was admitted before its old pipeline stopped", i, event.Channel)
			}
		}
	}
	recorder.mu.Unlock()
	for _, id := range []api.ChannelID{"ch-a", "ch-b", "ch-c"} {
		if stopped[id] != 1 || admitted[id] != 1 {
			t.Errorf("%s: %d stopped and %d admitted lines, want one of each:\n%s",
				id, stopped[id], admitted[id], recorder.rendered())
		}
	}
	stopHub(t, channels)
}
