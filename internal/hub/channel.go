package hub

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TraceKind says which of a channel's two observable histories a TraceEvent
// belongs to.
type TraceKind string

const (
	// TraceLifecycle is a supervision transition: admitted, running, stopping.
	TraceLifecycle TraceKind = "lifecycle"

	// TraceSource is something the channel's source reported.
	TraceSource TraceKind = "source"

	// TraceReconcile is what a new configuration generation decided about a
	// channel: started, stopped, restarted, rejected, or left alone.
	TraceReconcile TraceKind = "reconcile"
)

// TraceEvent is one line of a channel's observable history. It is the golden
// surface the null-pipeline test asserts on and the thing serve logs, so the two
// cannot drift: what a test pins is what an operator reads.
type TraceEvent struct {
	At      time.Time
	Channel api.ChannelID
	Kind    TraceKind
	Detail  string
}

// String renders the event as one stable line. Time is UTC because two nodes'
// logs have to be comparable (MON-1).
func (e TraceEvent) String() string {
	return fmt.Sprintf("%s %s %s %s",
		e.At.UTC().Format(time.RFC3339), e.Channel, e.Kind, e.Detail)
}

// StageOptions are what a channel hands its stage builder: its identity, its
// configuration, and the dependencies the stages write through.
//
// It is a struct rather than a parameter list for the same reason
// ChannelOptions is: the write chain added a store and a timeline in one
// milestone, and a builder signature that grows an argument each time is one
// every stage implementation and every test double has to be revisited for.
type StageOptions struct {
	// ID is the channel the stages belong to.
	ID api.ChannelID

	// Config is the ChannelConfig they run under.
	Config config.ChannelConfig

	// Clock drives every stage cadence. It is a Scheduler because the source
	// sleeps between heartbeats.
	Clock timing.Scheduler

	// Store and Timeline are where the sink's write chain lands.
	Store    api.SegmentStore
	Timeline api.Timeline
}

// Stages builds one channel's pipeline.
//
// It is a function rather than a hard-wired call so that a supervision test can
// substitute a stage — a panicking one, a finite one — without internal/hub
// learning what a demuxer is, and so M1's swap is a change to NullStages rather
// than to a channel's start path.
type Stages func(o StageOptions) (Source, []Transform, Sink)

// NullStages is the supervision topology: the real stage shape with a null
// implementation in every slot, and no write chain behind it.
//
// It is what this package's own tests run on, and that is now its whole purpose.
// The write chain moved to internal/channel when the media stages became real,
// because holding a generation — one ConfigID, one store session, one appender,
// one writer, torn down and rebuilt together — means owning stage
// implementations, which this package's charter forbids. What is left here is
// exactly what supervision needs: a source that reports liveness, two transforms
// that hold their slots, and a sink that consumes.
//
// A channel wired this way records nothing on the timeline, which is the honest
// answer: nothing has told it what a Configuration is.
func NullStages(o StageOptions) (Source, []Transform, Sink) {
	source := ingest.Null(ingest.NullOptions{
		Clock:    o.Clock,
		Interval: o.Config.HeartbeatInterval.Duration(),
		Info: api.SourceInfo{
			Transport: "null",
			Endpoint:  string(o.ID),
		},
	})
	return source, []Transform{demux.Null(), packager.Null()}, NewCountingSink().Drain
}

// CountingSink is the null topology's sink: it consumes its input and counts what
// it consumed, and owns nothing.
//
// The count is the assertion. A null pipeline that carried units would mean a
// stage forwarding something it was built not to forward, and the swap to real
// media would then look like a no-op when it is not.
type CountingSink struct{ units atomic.Int64 }

// NewCountingSink returns a sink that drains and counts.
func NewCountingSink() *CountingSink { return &CountingSink{} }

// Units reports how many media units the sink has consumed.
func (s *CountingSink) Units() int64 { return s.units.Load() }

// Drain is the Sink stage: it consumes until its input closes or the context is
// cancelled.
//
// A cancelled stop is not a failure: the supervisor cancels the pipeline context
// to stop a channel, and reporting that as an error would make every deliberate
// stop look like a fault in the logs, the restart counter, and /api/streams.
func (s *CountingSink) Drain(ctx context.Context, in <-chan api.MediaUnit) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-in:
			if !ok {
				return nil
			}
			s.units.Add(1)
		}
	}
}

// ChannelOptions are one channel's dependencies. They are a struct rather than a
// parameter list because the write chain adds a store and a timeline to every
// channel in the next slice, and a constructor that grows an argument every
// milestone is one every call site has to be revisited for.
type ChannelOptions struct {
	// ID is the channel this is, as the operator named it.
	ID api.ChannelID

	// Config is the ChannelConfig the channel runs, and the hash reconcile
	// compares.
	Config config.ChannelConfig

	// Clock drives the stages' cadence, the restart backoff, and every
	// timestamp the channel publishes.
	Clock timing.Scheduler

	// Stages builds the pipeline. A rejected channel has none.
	Stages Stages

	// Store and Timeline are handed to the stages: the sink opens one fenced
	// session on each per pipeline run.
	Store    api.SegmentStore
	Timeline api.Timeline

	// Restart is the supervision policy for this channel.
	Restart RestartPolicy

	// Trace receives every lifecycle transition and source event.
	Trace func(TraceEvent)
}

// Channel is one supervised pipeline and the state it publishes.
type Channel struct {
	id       api.ChannelID
	cfg      config.ChannelConfig
	clk      timing.Scheduler
	stages   Stages
	store    api.SegmentStore
	timeline api.Timeline
	trace    func(TraceEvent)
	restarts *restarts

	mu            sync.Mutex
	lifecycle     Lifecycle
	health        Health
	reason        string
	terminal      bool
	restartCount  int
	since         time.Time
	lastHeartbeat time.Time

	cancel context.CancelFunc
	done   chan struct{}
}

// NewChannel builds a channel in the admitted lifecycle. Nothing runs until
// Start: a constructor that started goroutines could not be used by an admission
// gate, which has to decide before any goroutine exists.
func NewChannel(o ChannelOptions) *Channel {
	c := newChannel(o)
	c.enter(LifecycleAdmitted, "")
	return c
}

// NewRejectedChannel builds the visible record of a channel admission refused.
//
// It is a Channel with no stages, and that is the honest shape: the rejection
// happened before anything could run, so there is nothing to start, nothing to
// stop, and nothing to restart. What it has is a place in the snapshot, so
// /api/streams shows the channel with its reason instead of omitting it.
func NewRejectedChannel(o ChannelOptions, rejection *Rejection) *Channel {
	o.Stages = nil
	c := newChannel(o)
	c.enter(LifecycleRejected, rejection.Reason)
	return c
}

func newChannel(o ChannelOptions) *Channel {
	return &Channel{
		id:       o.ID,
		cfg:      o.Config,
		clk:      o.Clock,
		stages:   o.Stages,
		store:    o.Store,
		timeline: o.Timeline,
		trace:    o.Trace,
		restarts: newRestarts(o.Restart, o.Clock),
		health:   HealthOK,
	}
}

// Start starts the channel's supervisor and returns once the first pipeline is
// wired.
//
// It waits for the wiring rather than returning immediately, for two reasons: a
// channel reported running before its stages exist is a lie /readyz would repeat
// to a load balancer, and a test that advanced a scripted clock before the
// source registered its ticker would miss the first heartbeat.
//
// ctx is the channel's lifetime. Cancelling it stops the channel exactly as Stop
// does, minus the wait.
func (c *Channel) Start(ctx context.Context) {
	if c.stages == nil {
		// A rejected channel: nothing was admitted, so nothing starts.
		return
	}

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	up := make(chan struct{})

	c.mu.Lock()
	c.cancel = cancel
	c.done = done
	c.mu.Unlock()

	go func() {
		defer close(done)
		c.supervise(runCtx, up)
	}()

	select {
	case <-up:
	case <-done:
	}
}

// Stop cancels the channel and waits for it to drain, bounded by ctx. A deadline
// overrun is returned as its own outcome rather than swallowed: NFR-13's whole
// value is the distinction between "everything finished" and "time ran out".
func (c *Channel) Stop(ctx context.Context) error {
	c.mu.Lock()
	cancel, done, settled := c.cancel, c.done, c.terminal
	c.mu.Unlock()

	if settled {
		// Already rejected, failed, or stopped. Cancelling anyway is free and
		// releases the context; rewriting the lifecycle would erase the reason
		// an operator is about to go looking for.
		if cancel != nil {
			cancel()
		}
		return nil
	}
	if cancel == nil {
		// Admitted and never started, so nothing is draining.
		c.enter(LifecycleStopped, "")
		return nil
	}

	c.enter(LifecycleStopping, "")
	cancel()

	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("hub: channel %s did not finish draining: %w", c.id, ctx.Err())
	}
}

// State is the channel's condition now.
func (c *Channel) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()

	state := State{
		ID:            c.id,
		Lifecycle:     c.lifecycle,
		Health:        c.health,
		Reason:        c.reason,
		Restarts:      c.restartCount,
		ConfigHash:    c.cfg.Hash(),
		Since:         c.since,
		LastHeartbeat: c.lastHeartbeat,
	}
	if !c.lastHeartbeat.IsZero() {
		state.HeartbeatAge = c.clk.Since(c.lastHeartbeat)
	}
	return state
}

// observe is the source-event tap. It is the one place channel state learns
// anything from the media plane, which is why it is a method on the channel
// rather than a callback the hub installs.
func (c *Channel) observe(event api.SourceEvent) {
	if event.Kind == api.SourceHeartbeat {
		c.mu.Lock()
		c.lastHeartbeat = event.At
		c.mu.Unlock()
	}
	c.emit(TraceEvent{At: event.At, Channel: c.id, Kind: TraceSource, Detail: string(event.Kind)})
}

// enter moves the channel to a lifecycle, stamps when, and traces it.
//
// Three lifecycles are terminal — rejected, failed, stopped — and a channel that
// has reached one stays there. That is not a nicety: the supervisor and a
// concurrent Stop both write this state, and without the guard a stop racing a
// restart storm could overwrite "failed" with "stopping" and lose the reason an
// operator is about to go looking for. A channel comes back from a terminal
// lifecycle only through reconcile, which builds a new one.
func (c *Channel) enter(lifecycle Lifecycle, reason string) {
	c.mu.Lock()
	if c.terminal {
		c.mu.Unlock()
		return
	}
	c.lifecycle = lifecycle
	c.reason = reason
	c.since = c.clk.Now()
	c.terminal = isTerminal(lifecycle)
	at := c.since
	c.mu.Unlock()

	detail := string(lifecycle)
	if reason != "" {
		detail += " (" + reason + ")"
	}
	c.emit(TraceEvent{At: at, Channel: c.id, Kind: TraceLifecycle, Detail: detail})
}

func isTerminal(lifecycle Lifecycle) bool {
	switch lifecycle {
	case LifecycleRejected, LifecycleFailed, LifecycleStopped:
		return true
	case LifecycleAdmitted, LifecycleRunning, LifecycleRestarting, LifecycleStopping:
		return false
	}
	return false
}

// countRestart records that the channel is being rebuilt. It is separate from
// the lifecycle transition because the counter is what channel_restarts_total
// exports, and a counter that moved on a state change would also move on a stop.
func (c *Channel) countRestart() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.restartCount++
}

func (c *Channel) emit(event TraceEvent) {
	if c.trace != nil {
		c.trace(event)
	}
}
