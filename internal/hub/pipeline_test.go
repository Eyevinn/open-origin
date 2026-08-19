package hub

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestEveryChannelIsClosedByItsOwner is NFR-4's rule observed rather than
// asserted: each stage's output channel is closed exactly once, by the stage
// that created it, and the closes cascade from the source down.
func TestEveryChannelIsClosedByItsOwner(t *testing.T) {
	var sourceClosed, transformClosed atomic.Bool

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
	transform := func(_ context.Context, in <-chan api.MediaUnit) (<-chan api.MediaUnit, error) {
		out := make(chan api.MediaUnit)
		go func() {
			defer func() {
				transformClosed.Store(true)
				close(out)
			}()
			for range in {
				continue
			}
		}()
		return out, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	pipeline := BuildPipeline(source, []Transform{transform}, testSink("ch-a").Drain)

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
	if !transformClosed.Load() {
		t.Error("the transform did not close the channel it owns")
	}
}

// TestCancellationReachesEveryStage: the context the pipeline runs under is the
// one every stage received, so one cancel unwinds the whole chain.
func TestCancellationReachesEveryStage(t *testing.T) {
	observed := make(chan int, 3)

	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			<-ctx.Done()
			observed <- 0
			close(media)
			close(events)
		}()
		return media, events, nil
	}
	watcher := func(index int) Transform {
		return func(ctx context.Context, in <-chan api.MediaUnit) (<-chan api.MediaUnit, error) {
			out := make(chan api.MediaUnit)
			go func() {
				defer close(out)
				<-ctx.Done()
				observed <- index
				// Still drain, so the stage upstream can finish and close.
				for range in {
					continue
				}
			}()
			return out, nil
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	pipeline := BuildPipeline(source, []Transform{watcher(1), watcher(2)}, testSink("ch-a").Drain)

	done := make(chan error, 1)
	go func() { done <- pipeline.Run(ctx) }()
	<-pipeline.Started()
	cancel()
	<-done

	seen := map[int]bool{}
	for range 3 {
		seen[<-observed] = true
	}
	for stage := range 3 {
		if !seen[stage] {
			t.Errorf("stage %d never observed the cancellation", stage)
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
	sink := func(_ context.Context, in <-chan api.MediaUnit) error {
		<-in
		return failure
	}

	err := BuildPipeline(source, nil, sink).Run(t.Context())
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
		"source": BuildPipeline(
			func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
				panic("the source came apart")
			}, nil, testSink("ch-a").Drain),
		"transform": BuildPipeline(finiteSource(), []Transform{
			func(context.Context, <-chan api.MediaUnit) (<-chan api.MediaUnit, error) {
				panic("the transform came apart")
			},
		}, testSink("ch-a").Drain),
		"sink": BuildPipeline(finiteSource(), nil,
			func(context.Context, <-chan api.MediaUnit) error { panic("the sink came apart") }),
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
	pipeline := BuildPipeline(
		func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			return nil, nil, broken
		}, nil, testSink("ch-a").Drain)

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
	if err := BuildPipeline(source, nil, sink.Drain).Run(t.Context()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got, want := sink.Units(), int64(3); got != want {
		t.Errorf("the sink drained %d units, want %d", got, want)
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
