package hub

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// ErrStagePanic reports that a stage panicked and the pipeline converted it into
// a failure instead of taking the process down (NFR-4). It is a sentinel so the
// supervisor can tell a panic from an ordinary stage error without matching on a
// message.
var ErrStagePanic = errors.New("hub: pipeline stage panicked")

// A channel's pipeline is three function types composed by a builder, and the
// type of a stage *is* its channel-ownership contract: a stage creates and
// closes exactly the channel it returns, and can close nothing else because it
// received its input as a receive-only channel.
//
// That is NFR-4's "each chan MediaUnit has a single owner that closes it" turned
// from a convention into a compile-time fact. M1 swaps implementations by
// changing arguments; nothing in this file learns what a demuxer is.
type (
	// Source produces media and reports what happens to it. It owns both
	// channels it returns and closes both when it stops, for any reason —
	// including context cancellation. A consumer that ranges over the event
	// channel therefore terminates without needing the context, which is what
	// makes "no goroutine left after stop" checkable.
	Source func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error)

	// Transform consumes one media channel and produces another. It owns and
	// closes only the channel it returns, and closes it when its input closes or
	// the context is cancelled.
	Transform func(ctx context.Context, in <-chan api.MediaUnit) (<-chan api.MediaUnit, error)

	// Sink consumes the last media channel and owns nothing. It returns when its
	// input closes, when the context is cancelled, or when it fails.
	Sink func(ctx context.Context, in <-chan api.MediaUnit) error
)

// Pipeline is one wiring of a source, its transforms, and a sink. It runs once:
// supervision rebuilds the whole chain rather than restarting a stage in place,
// because restarting the middle of a chain needs resumption semantics for every
// stage, and no milestone has media to resume yet.
type Pipeline struct {
	source     Source
	transforms []Transform
	sink       Sink

	onEvent func(api.SourceEvent)

	startOnce sync.Once
	started   chan struct{}
	wired     atomic.Bool
}

// BuildPipeline composes the stages. Nothing runs until Run.
func BuildPipeline(src Source, ts []Transform, sink Sink) *Pipeline {
	return &Pipeline{
		source:     src,
		transforms: slices.Clone(ts),
		sink:       sink,
		started:    make(chan struct{}),
	}
}

// WatchSourceEvents registers the tap that feeds channel state and metrics. It
// returns the pipeline so a caller can build and subscribe in one expression,
// and it must be called before Run.
//
// The tap runs on the pipeline's own goroutine, so fn must not block: it is
// holding up the source's next event while it runs.
func (p *Pipeline) WatchSourceEvents(fn func(api.SourceEvent)) *Pipeline {
	p.onEvent = fn
	return p
}

// Started is closed once every stage is wired and the sink is consuming. A
// supervisor waits for it before calling the channel running, and a test waits
// for it before advancing a clock the source's ticker is registered on — without
// the handshake, a scripted advance could land before the source existed.
//
// It is also closed when Run fails to wire the chain, so a waiter never hangs on
// a pipeline that will never start.
func (p *Pipeline) Started() <-chan struct{} { return p.started }

// Wired reports whether the chain came up, and is meaningful once Started is
// closed. It exists because Started answers "stop waiting", not "it worked": a
// supervisor that inferred the difference by racing Started against Run's return
// would trace a running channel that never ran, and the restart goldens would
// flake on it.
func (p *Pipeline) Wired() bool { return p.wired.Load() }

// Run wires the stages and blocks until the pipeline stops, returning the cause.
//
// The shutdown discipline is: cancel on the first error, then drain the last
// edge so an upstream stage blocked on a send can observe the cancellation and
// close what it owns, then wait for the source's event channel to close. Only
// then does Run return — which is what makes "the goroutine count is back to
// baseline" true the instant Run returns, rather than eventually.
//
// A stage that panics becomes an ErrStagePanic rather than a dead process, for
// the panic sites Run can see: stage construction and the sink. A panic inside a
// stage's own goroutine is that stage's to recover, since nothing outside it can
// see the goroutine at all.
func (p *Pipeline) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// However Run leaves, nothing is left waiting to be told the chain is up.
	defer p.markStarted()

	media, events, err := p.startSource(ctx)
	if err != nil {
		return err
	}

	// The tap starts before the transforms so that a source reporting a failure
	// during wiring is heard rather than blocked.
	tapped := make(chan struct{})
	go func() {
		defer close(tapped)
		p.tap(events)
	}()

	for i, transform := range p.transforms {
		next, transformErr := p.startTransform(ctx, i, transform, media)
		if transformErr != nil {
			cancel()
			drain(media)
			<-tapped
			return transformErr
		}
		media = next
	}

	drained := make(chan error, 1)
	go func() { drained <- p.runSink(ctx, media) }()
	// wired before markStarted, so a waiter released by Started always reads the
	// finished answer rather than a half-set one.
	p.wired.Store(true)
	p.markStarted()

	cause := <-drained
	// Whether the sink finished or failed, the upstream stages are now writing
	// into a channel nobody reads. Cancelling and draining is what lets them
	// finish their sends and close what they own.
	cancel()
	drain(media)
	<-tapped
	return cause
}

func (p *Pipeline) startSource(ctx context.Context) (media <-chan api.MediaUnit, events <-chan api.SourceEvent, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			media, events, err = nil, nil, fmt.Errorf("%w while starting the source: %v", ErrStagePanic, recovered)
		}
	}()

	media, events, err = p.source(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("hub: starting the source: %w", err)
	}
	return media, events, nil
}

func (p *Pipeline) startTransform(
	ctx context.Context, index int, transform Transform, in <-chan api.MediaUnit,
) (out <-chan api.MediaUnit, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			out, err = nil, fmt.Errorf("%w while starting transform %d: %v", ErrStagePanic, index, recovered)
		}
	}()

	out, err = transform(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("hub: starting transform %d: %w", index, err)
	}
	return out, nil
}

func (p *Pipeline) runSink(ctx context.Context, in <-chan api.MediaUnit) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w in the sink: %v", ErrStagePanic, recovered)
		}
	}()
	return p.sink(ctx, in)
}

// tap forwards source events until the source closes the channel. It ranges
// rather than selecting on the context on purpose: the source owns the channel
// and closes it when it stops, so ranging is what turns that contract into a
// join point. A source that violates it hangs the stop visibly, which is a
// better failure than a goroutine quietly outliving its channel.
func (p *Pipeline) tap(events <-chan api.SourceEvent) {
	for event := range events {
		if p.onEvent != nil {
			p.onEvent(event)
		}
	}
}

func (p *Pipeline) markStarted() {
	p.startOnce.Do(func() { close(p.started) })
}

// drain empties a media channel until its owner closes it. Discarding is the
// whole body: the point is to unblock a sender, not to look at what it sent.
func drain(media <-chan api.MediaUnit) {
	for range media {
		continue
	}
}
