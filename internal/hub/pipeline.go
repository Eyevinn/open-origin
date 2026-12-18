package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// ErrStagePanic reports that a stage panicked and the pipeline converted it into
// a failure instead of taking the process down (NFR-4). It is a sentinel so the
// supervisor can tell a panic from an ordinary stage error without matching on a
// message.
var ErrStagePanic = errors.New("hub: pipeline stage panicked")

// A channel's pipeline is two function types composed by a builder, and the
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

	// Sink consumes the last media channel and the source's runtime events, and
	// owns neither. It returns when its input closes, when the context is
	// cancelled, or when it fails.
	//
	// It is handed the events and not only the media because the two are one
	// decision: what the sink serves when a track goes quiet depends on whether
	// the transport said it was gone (MEDIA-2, GEN-7). Handing them over as a
	// channel rather than as a callback is what keeps that decision on the
	// sink's own goroutine, which is where every other threshold it applies is
	// already evaluated. The events are a fork of the source's channel and not
	// the source's channel itself — the tap below is a second consumer, and a
	// receive is not a broadcast.
	Sink func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error
)

// Pipeline is one wiring of a source and a sink. It runs once: supervision
// rebuilds the whole chain rather than restarting a stage in place, because
// restarting the middle of a chain needs resumption semantics for every stage,
// and no milestone has media to resume yet.
type Pipeline struct {
	source Source
	sink   Sink

	onEvent   func(api.SourceEvent)
	discarded func(api.MediaUnit)

	startOnce sync.Once
	started   chan struct{}
	wired     atomic.Bool
}

// buildPipeline composes the stages. Nothing runs until Run.
func buildPipeline(src Source, sink Sink) *Pipeline {
	return &Pipeline{
		source:  src,
		sink:    sink,
		started: make(chan struct{}),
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

// WatchDiscards registers the count for what the shutdown discards: each unit
// still sent on the sink's input after the sink has returned, which drain reads
// so the sender can finish and nothing ever reaches the sink (#885). A unit the
// sink took and then dropped is the sink's own to count, so it never arrives
// here. Like the tap, fn runs on the pipeline's goroutine and must not block,
// and it must be called before Run.
func (p *Pipeline) WatchDiscards(fn func(api.MediaUnit)) *Pipeline {
	p.discarded = fn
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

	// The sink's fork of the events, and the signal that releases the tap from a
	// send to a sink that has already returned. Unbuffered: the sink is a select
	// away from taking an event, and the source already buffers and drops rather
	// than blocking when nothing reads, so a buffer here would only be a second
	// place for the same event to be dropped.
	forked := make(chan api.SourceEvent)
	sunk := make(chan struct{})

	// The tap starts before the transforms so that a source reporting a failure
	// during wiring is heard rather than blocked.
	tapped := make(chan struct{})
	go func() {
		defer close(tapped)
		p.tap(events, forked, sunk)
	}()

	drained := make(chan error, 1)
	go func() { drained <- p.runSink(ctx, media, forked) }()
	// wired before markStarted, so a waiter released by Started always reads the
	// finished answer rather than a half-set one.
	p.wired.Store(true)
	p.markStarted()

	cause := <-drained
	// The sink is gone, so its fork has no reader. Releasing the tap first is
	// what keeps the wait below from being a deadlock.
	close(sunk)
	// Whether the sink finished or failed, the upstream stages are now writing
	// into a channel nobody reads. Cancelling and draining is what lets them
	// finish their sends and close what they own.
	cancel()
	drain(media, p.discarded)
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

func (p *Pipeline) runSink(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w in the sink: %v", ErrStagePanic, recovered)
		}
	}()
	return p.sink(ctx, in, events)
}

// tap forwards source events to the channel-state watcher and to the sink,
// until the source closes the channel. It ranges rather than selecting on the
// context on purpose: the source owns the channel and closes it when it stops,
// so ranging is what turns that contract into a join point. A source that
// violates it hangs the stop visibly, which is a better failure than a goroutine
// quietly outliving its channel.
//
// The watcher runs first and the fork second, because the watcher only records
// what happened while the sink may act on it: an event that reaches the metric
// after the switchover it caused would be a dashboard reporting the cause after
// the effect.
func (p *Pipeline) tap(events <-chan api.SourceEvent, to chan<- api.SourceEvent, sunk <-chan struct{}) {
	defer close(to)
	for event := range events {
		if p.onEvent != nil {
			p.onEvent(event)
		}
		select {
		case to <- event:
		case <-sunk:
			// The sink has returned and nothing reads the fork. Ranging on is
			// still required: the source's close is the join point Run waits
			// for, and it never arrives if this stops reading.
		}
	}
}

func (p *Pipeline) markStarted() {
	p.startOnce.Do(func() { close(p.started) })
}

// drain empties a media channel until its owner closes it. The point is to
// unblock a sender, not to look at what it sent; each unit is only counted, so
// a discard is never silent (#885).
func drain(media <-chan api.MediaUnit, discarded func(api.MediaUnit)) {
	for unit := range media {
		if discarded != nil {
			discarded(unit)
		}
	}
}
