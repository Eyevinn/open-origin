package hub

import (
	"bytes"
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAWindowOnlyUpdateDoesNotRaceARebuild is dev-574, and it is only a test
// under -race (make race): a supervised rebuild read the channel's cfg without
// the mutex that Update writes it under.
//
// The race needs Update to land between the rebuild's read of cfg and its next
// use of the mutex, which is a few instructions wide, so 30 -race runs of a
// test that merely ran the two together never hit it. This one holds the
// rebuild in its stage builder, which runOnce calls with the configuration it
// read, and runs the Update while it is held.
//
// How the test learns the rebuild is held is the part that matters. Anything
// the rebuild sends, closes or stores atomically after reading cfg would order
// that read before Update's write, and the detector would rightly see no race.
// So the test reads the rebuild's stack instead, which orders nothing: the read
// and the write are then concurrent exactly when the read is unlocked.
func TestAWindowOnlyUpdateDoesNotRaceARebuild(t *testing.T) {
	clock := scriptedClock()
	recorder := newTraceRecorder()
	stages := &heldRebuild{release: make(chan struct{})}

	channels := New(Options{
		Config: mustLoad(t, `channels: "ch-a": {heartbeatInterval: "1h", window: "60s"}`),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stages.build,
		Trace:  recorder.record,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 3) // admitted, running, restarting

	clock.Advance(time.Second)
	if !awaitStack(heldRebuildFrame, 10*time.Second) {
		close(stages.release)
		t.Fatal("the rebuild never reached its stage builder")
	}

	reconcile, release := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, mustLoad(t, `channels: "ch-a": {heartbeatInterval: "1h", window: "30m"}`))
	close(stages.release)
	if len(plan) != 1 || plan[0].Action != ReconcileUpdate {
		t.Fatalf("plan = %+v, want one update", plan)
	}
	recorder.await(t, 1) // running
	stopHub(t, channels)
}

// heldRebuild panics its first chain and holds the second in the builder until
// release is closed.
type heldRebuild struct {
	// built is touched only by the channel's supervisor goroutine, which is the
	// one that calls build: the test must not read it, or the read would order
	// the rebuild before the test's Update.
	built   int
	release chan struct{}
}

func (h *heldRebuild) build(o StageOptions) (Source, Sink) {
	h.built++
	source, sink := NullStages(o)
	if h.built == 1 {
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			panic("the sink came apart")
		}
	}
	<-h.release
	return source, sink
}

// heldRebuildFrame is how a held build appears in a goroutine dump.
var heldRebuildFrame = []byte("hub.(*heldRebuild).build(")

// awaitStack polls every goroutine's stack until one contains frame. It yields
// rather than sleeps: the wait is for a goroutine to reach a point, not for time
// to pass.
func awaitStack(frame []byte, bound time.Duration) bool {
	buffer := make([]byte, 1<<20)
	for deadline := time.Now().Add(bound); time.Now().Before(deadline); runtime.Gosched() {
		if bytes.Contains(buffer[:runtime.Stack(buffer, true)], frame) {
			return true
		}
	}
	return false
}
