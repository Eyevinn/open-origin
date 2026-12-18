package hub

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The hub never starts a channel's source while its previous run's context is
// live (#730 item 4), on supervised and reload restarts alike. The ingest doors'
// third route-takeover clause rests on it (internal/ingest's
// routetakeover_test.go).

// TestASourceNeverStartsBesideItsPredecessorsLiveRun holds the property the
// ingest doors' third route-takeover clause rests on (#730 item 4): every time
// a channel's source is started, the context its previous run was started with
// has already ended. A door refuses a routing entry whose owner is still live
// as two branches on one route (internal/ingest's
// TestTheRouteTakeoverClausesHoldOnEveryDoor), and that refusal is safe only
// while the hub never produces a live predecessor beside its successor.
//
// It drives both of the hub's restart paths: supervised restarts, where a sink
// that panics is rebuilt after a scripted second, and reload restarts, where
// Reconcile is handed a document that changes a field that is not live. The
// second is the one stopChannels in Reconcile guards.
func TestASourceNeverStartsBesideItsPredecessorsLiveRun(t *testing.T) {
	const supervised, reloads = 20, 20

	var (
		mu       sync.Mutex
		previous context.Context
		overlaps int
	)
	started := make(chan struct{}, 1+supervised+reloads)
	var builds atomic.Int32
	stages := func(o StageOptions) (Source, Sink) {
		source, sink := NullStages(o)
		watched := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			mu.Lock()
			if previous != nil && previous.Err() == nil {
				overlaps++
			}
			previous = ctx
			mu.Unlock()
			started <- struct{}{}
			return source(ctx)
		}
		if builds.Add(1) > supervised {
			return watched, sink
		}
		return watched, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			panic("the sink came apart")
		}
	}
	awaitStart := func(what string) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("the source was never started for %s", what)
		}
	}
	// restarting says a supervised backoff is armed. The supervisor arms its
	// wake-up before it traces the transition (backoff), so advancing the clock
	// after this cannot pass a ticker that does not exist yet.
	restarting := make(chan struct{}, supervised)
	trace := func(event TraceEvent) {
		if event.Kind == traceLifecycle && strings.HasPrefix(event.Detail, string(lifecycleRestarting)) {
			restarting <- struct{}{}
		}
	}

	clock := scriptedClock()
	document := func(heartbeat string) string {
		return fmt.Sprintf(`
node: restart: {base: "1s", factor: 1, cap: "1s", maxIn: 1000, window: "10m"}
channels: "ch-a": heartbeatInterval: %q
`, heartbeat)
	}
	channels := New(Options{
		Config: mustLoad(t, document("1h")),
		Clock:  clock,
		Logger: discardLogger(),
		Stages: stages,
		Trace:  trace,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	awaitStart("the first run")

	for attempt := 1; attempt <= supervised; attempt++ {
		select {
		case <-restarting:
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("the channel never armed supervised restart %d", attempt)
		}
		clock.Advance(time.Second)
		awaitStart(fmt.Sprintf("supervised restart %d", attempt))
	}
	for reload := 1; reload <= reloads; reload++ {
		channels.Reconcile(ctx, mustLoad(t, document(fmt.Sprintf("%dm", 60+reload))))
		awaitStart(fmt.Sprintf("reload restart %d", reload))
	}
	stopHub(t, channels)

	mu.Lock()
	defer mu.Unlock()
	if overlaps != 0 {
		t.Errorf("%d of %d restarts started the source while the previous run's context was live",
			overlaps, supervised+reloads)
	}
}
