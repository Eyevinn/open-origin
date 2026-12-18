package hub

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestEveryChannelIsClosedByItsOwner is NFR-4's rule observed rather than
// asserted: each stage's output channel is closed exactly once, by the stage
// that created it, and the closes cascade from the source down.
func TestEveryChannelIsClosedByItsOwner(t *testing.T) {
	var sourceClosed atomic.Bool

	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			defer func() {
				sourceClosed.Store(true)
				close(media)
				close(events)
			}()
			<-ctx.Done()
		}()
		return media, events, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	pipeline := buildPipeline(source, testSink("ch-a").Drain)

	done := make(chan error, 1)
	go func() { done <- pipeline.Run(ctx) }()

	<-pipeline.Started()
	cancel()

	if err := <-done; err != nil {
		t.Errorf("Run after cancellation = %v, want nil — a deliberate stop is not a failure", err)
	}
	if !sourceClosed.Load() {
		t.Error("the source did not close the channels it owns")
	}
}

// TestCancellationReachesEveryStage: the context the pipeline runs under is the
// one every stage received, so one cancel unwinds the whole chain.
func TestCancellationReachesEveryStage(t *testing.T) {
	observed := make(chan string, 2)

	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			<-ctx.Done()
			observed <- "source"
			close(media)
			close(events)
		}()
		return media, events, nil
	}
	sink := func(ctx context.Context, in <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
		<-ctx.Done()
		observed <- "sink"
		for range in {
			continue
		}
		return nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	pipeline := buildPipeline(source, sink)

	done := make(chan error, 1)
	go func() { done <- pipeline.Run(ctx) }()
	<-pipeline.Started()
	cancel()
	<-done

	seen := map[string]bool{}
	for range 2 {
		seen[<-observed] = true
	}
	for _, stage := range []string{"source", "sink"} {
		if !seen[stage] {
			t.Errorf("the %s never observed the cancellation", stage)
		}
	}
}

// TestRunReturnsTheFirstErrorAndUnwinds is the cancel-on-first-error contract:
// a failing sink brings the chain down rather than leaving the source producing
// into a channel nobody reads.
func TestRunReturnsTheFirstErrorAndUnwinds(t *testing.T) {
	failure := errors.New("the sink gave up")
	stopped := make(chan struct{})

	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			defer close(stopped)
			defer close(media)
			defer close(events)
			for {
				select {
				case <-ctx.Done():
					return
				case media <- api.MediaUnit{TrackID: "video"}:
				}
			}
		}()
		return media, events, nil
	}
	sink := func(_ context.Context, in <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
		<-in
		return failure
	}

	err := buildPipeline(source, sink).Run(t.Context())
	if !errors.Is(err, failure) {
		t.Fatalf("Run = %v, want %v", err, failure)
	}
	<-stopped
}

// TestAPanicBecomesAFailureRatherThanADeadProcess is the recover boundary at the
// sites the pipeline can see. A channel losing its packager must not take the
// other forty-nine down with it (NFR-4).
func TestAPanicBecomesAFailureRatherThanADeadProcess(t *testing.T) {
	cases := map[string]*Pipeline{
		"source": buildPipeline(
			func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
				panic("the source came apart")
			}, testSink("ch-a").Drain),
		"sink": buildPipeline(finiteSource(),
			func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
				panic("the sink came apart")
			}),
	}

	for stage, pipeline := range cases {
		t.Run(stage, func(t *testing.T) {
			err := pipeline.Run(t.Context())
			if !errors.Is(err, ErrStagePanic) {
				t.Fatalf("Run = %v, want an ErrStagePanic", err)
			}
			if !strings.Contains(err.Error(), "came apart") {
				t.Errorf("the error drops the panic value, so the cause is unrecoverable: %v", err)
			}
		})
	}
}

// TestStartedIsClosedEvenWhenWiringFails keeps a supervisor from hanging on a
// pipeline that will never come up.
func TestStartedIsClosedEvenWhenWiringFails(t *testing.T) {
	broken := errors.New("no transport")
	pipeline := buildPipeline(
		func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			return nil, nil, broken
		}, testSink("ch-a").Drain)

	if err := pipeline.Run(t.Context()); !errors.Is(err, broken) {
		t.Fatalf("Run = %v, want %v", err, broken)
	}
	select {
	case <-pipeline.Started():
	default:
		t.Error("Started was never closed, so a waiter would hang forever")
	}
}

func TestTheSinkSeesEveryUnitTheChainForwards(t *testing.T) {
	source := func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit, 3)
		events := make(chan api.SourceEvent)
		for range 3 {
			media <- api.MediaUnit{TrackID: "video"}
		}
		close(media)
		close(events)
		return media, events, nil
	}

	sink := testSink("ch-a")
	if err := buildPipeline(source, sink.Drain).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := sink.Units(), int64(3); got != want {
		t.Errorf("the sink drained %d units, want %d", got, want)
	}
}

// TestTheSinkAndTheWatcherBothSeeEverySourceEvent is the fork, and the reason
// there is one: a receive is not a broadcast, so a single event channel handed
// to two consumers would give each of them half the events and neither of them
// a reason to suspect it.
//
// Every kind, in order, to both. The sink's copy is what GEN-7's detector folds
// in — a dropped SourceLost there is a channel that waits out its loss timeout
// for an outage it was told about — and the watcher's is what channel state and
// the trace are built from.
func TestTheSinkAndTheWatcherBothSeeEverySourceEvent(t *testing.T) {
	sent := []api.SourceEventKind{
		api.SourceConnected, api.SourceHeartbeat, api.SourceLost, api.SourceReconnected,
	}

	source := func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent, len(sent))
		for _, kind := range sent {
			events <- api.SourceEvent{Kind: kind}
		}
		close(media)
		close(events)
		return media, events, nil
	}

	var sunk []api.SourceEventKind
	sink := func(_ context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
		for event := range events {
			sunk = append(sunk, event.Kind)
		}
		for range in {
			continue
		}
		return nil
	}

	var watched []api.SourceEventKind
	pipeline := buildPipeline(source, sink).WatchSourceEvents(func(event api.SourceEvent) {
		watched = append(watched, event.Kind)
	})
	if err := pipeline.Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if !slices.Equal(sunk, sent) {
		t.Errorf("the sink saw %v, want %v", sunk, sent)
	}
	if !slices.Equal(watched, sent) {
		t.Errorf("the channel-state watcher saw %v, want %v", watched, sent)
	}
}

// TestTheTapOutlivesASinkThatHasAlreadyReturned is the fork's other half. The
// sink may stop before the source does — it fails, or its media closes first —
// and the tap is then holding an event no one will ever take. It has to be
// released and keep draining the source anyway, because the source's close is
// the join point Run waits for, and a Run that never returns is a channel a
// supervisor never restarts.
//
// The handshake is what makes that deterministic rather than a race the test
// wins most of the time: the watcher runs before the fork send, so a sink that
// returns only after the watcher has fired is a sink that returns with the tap
// on its way into a send nothing reads.
func TestTheTapOutlivesASinkThatHasAlreadyReturned(t *testing.T) {
	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		close(media)
		go func() {
			defer close(events)
			for {
				select {
				case <-ctx.Done():
					return
				case events <- api.SourceEvent{Kind: api.SourceHeartbeat}:
				}
			}
		}()
		return media, events, nil
	}

	// Buffered, and sent into without blocking: the tap must not wait for the
	// sink here, and the sink must not miss the signal by not yet being at its
	// receive when the tap fires.
	watched := make(chan struct{}, 1)
	// A sink that never reads a single event, and returns once one is in the
	// tap's hands.
	sink := func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
		<-watched
		return nil
	}

	pipeline := buildPipeline(source, sink).WatchSourceEvents(func(api.SourceEvent) {
		select {
		case watched <- struct{}{}:
		default:
		}
	})

	done := make(chan error, 1)
	go func() { done <- pipeline.Run(t.Context()) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("Run never returned: the tap is wedged sending to a sink that is gone")
	}
}

// finiteSource is a source that produces nothing and closes immediately, for the
// tests whose subject is a later stage.
func finiteSource() Source {
	return func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		close(media)
		close(events)
		return media, events, nil
	}
}
