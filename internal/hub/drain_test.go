package hub

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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

	stop, release := context.WithTimeout(t.Context(), 5*time.Second)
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

	stages := func(o StageOptions) (Source, []Transform, Sink) {
		source, transforms, _ := NullStages(o)
		return source, transforms, func(context.Context, <-chan api.MediaUnit) error {
			// Deliberately deaf to cancellation: this is the stage NFR-13's
			// deadline exists for.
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
	if got := channels.Snapshot()[0].Lifecycle; got != LifecycleStopping {
		t.Errorf("lifecycle = %s after an overrun, want %s", got, LifecycleStopping)
	}
}
