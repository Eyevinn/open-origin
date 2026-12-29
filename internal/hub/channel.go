package hub

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TraceKind says which of a channel's two observable histories a TraceEvent
// belongs to.
type TraceKind string

const (
	// traceLifecycle is a supervision transition: admitted, running, stopping.
	traceLifecycle TraceKind = "lifecycle"

	// traceSource is something the channel's source reported.
	traceSource TraceKind = "source"

	// traceReconcile is what a new configuration generation decided about a
	// channel: started, stopped, restarted, rejected, or left alone.
	traceReconcile TraceKind = "reconcile"
)

// TraceEvent is one line of a channel's observable history. It is the golden
// surface the null-pipeline test asserts on and the thing serve logs, so the two
// cannot drift: what a test pins is what an operator reads. Both read the
// fields; neither reads a rendering of the whole event, so the one-line form
// lives with the golden that wants it (trace_test.go) rather than here.
type TraceEvent struct {
	At      time.Time
	Channel api.ChannelID
	Kind    TraceKind
	Detail  string

	// Fatal marks the one transition an operator must not have to go looking
	// for: a channel that has entered a terminal failure and will not come back
	// on its own.
	//
	// It exists because every transition a channel makes is one of these
	// events, and a consumer that logs them all at one level says "this channel
	// died, permanently, and here is the number you have to change" in exactly
	// the voice it says "this channel started". Measured: a channel failed by a
	// misaligned GOP left a node log with **no ERROR line in it at all**, which
	// is how the same defect was closed unreproduced once already — the reason
	// was there, at INFO, between two heartbeats.
	//
	// It is not part of the golden line: that line is a rendering of a
	// channel's history, and the level a consumer picks is not part of it.
	Fatal bool
}

// StageOptions are what a channel hands its stage builder: its identity, its
// configuration, and its clock.
//
// It is a struct rather than a parameter list because a builder signature that
// keeps growing arguments is one every stage implementation and every test
// double has to be revisited for.
type StageOptions struct {
	// ID is the channel the stages belong to.
	ID api.ChannelID

	// Config is the ChannelConfig they run under.
	Config config.ChannelConfig

	// Clock drives every stage cadence. It is a Scheduler because the source
	// sleeps between heartbeats.
	Clock timing.Scheduler

	// Graceful is closed when the channel has been asked to stop at its next
	// natural boundary rather than at once (NFR-13). A stage with media in
	// flight finishes it and then returns; one with nothing to finish returns
	// straight away; one that cannot tell the difference ignores it and is
	// stopped by the cancellation that follows.
	//
	// It travels here rather than in the Sink signature because it is the
	// channel's request and not one edge's: the same closed channel reaches
	// every stage the builder makes, and no stage that does not care has to
	// grow a parameter for it.
	Graceful <-chan struct{}

	// discards is where OnDiscard leaves the builder's count for the pipeline
	// these stages are wired into. A pointer, because the options travel by
	// value; nil in options built outside a channel, which have no pipeline.
	discards *func(api.MediaUnit)
}

// OnDiscard registers fn to count each unit the pipeline discards from the
// sink's input once the sink has returned (Pipeline.WatchDiscards, dev-885). It is
// the builder's to call because the builder holds the channel's reporter and
// the hub cannot: monitor imports this package.
func (o StageOptions) OnDiscard(fn func(api.MediaUnit)) {
	if o.discards != nil {
		*o.discards = fn
	}
}

// Stages builds one channel's pipeline.
//
// It is a function rather than a hard-wired call so that this package supervises
// a topology it cannot name: internal/channel builds the real chain, and a
// supervision test substitutes a panicking or finite stage, and neither makes
// internal/hub learn what a demuxer is. Options.Stages is required for the same
// reason — there is no topology this package could sensibly default to.
type Stages func(o StageOptions) (Source, Sink)

// ChannelOptions are one channel's dependencies. They are a struct rather than a
// parameter list because a constructor that keeps growing arguments is one every
// call site has to be revisited for.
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

	// Inputs is what the channel's declared inputs say about themselves, from
	// the same package that builds the stages. A rejected channel has them: a
	// refusal is exactly when an operator wants to know which routing key the
	// channel would have been on.
	Inputs []InputDescription

	// Restart is the supervision policy for this channel.
	Restart RestartPolicy

	// Trace receives every lifecycle transition and source event.
	Trace func(TraceEvent)

	// onEnd is called once supervise has returned, so the channel is failed or
	// stopped and its pipeline has ended, before Stop's wait for it ends. The
	// hub sets it (Hub.channelEnded, dev-785).
	onEnd func(*Channel)
}

// Channel is one supervised pipeline and the state it publishes.
type Channel struct {
	id       api.ChannelID
	clk      timing.Scheduler
	stages   Stages
	trace    func(TraceEvent)
	restarts *restarts
	onEnd    func(*Channel)

	// reapplied and pipelineEnded are the hub's, under Hub.mu: a reapply has
	// stopped this channel, and its pipeline has ended (Hub.channelEnded).
	reapplied     bool
	pipelineEnded bool

	// inputs is outside the mutex because it never changes: an edit to a
	// channel's inputs is restart-affecting (it is outside
	// config.LiveFields), so it arrives as a channel rebuilt through installChannel and
	// never through Update.
	inputs []InputDescription

	mu sync.Mutex
	// cfg is under the mutex because Update replaces it while State reads it,
	// and while runOnce reads it to build each chain, a supervised rebuild's
	// included (dev-574). A running stage does not read it: everything it needed
	// was resolved at construction, which is exactly why only the fields in
	// config.LiveFields may arrive through Update.
	cfg           config.ChannelConfig
	lifecycle     Lifecycle
	reason        string
	terminal      bool
	restartCount  int
	since         time.Time
	lastHeartbeat time.Time

	// budget is the units arithmetic of an over_budget refusal, and is nil for
	// every other channel. It is stored rather than re-derived because the
	// numbers are the ones that held at the instant of the refusal: the node has
	// moved on by the time anybody reads /api/streams, and a recomputed "used"
	// would answer a question nobody asked.
	budget *Budget

	cancel context.CancelCauseFunc
	done   chan struct{}

	// graceful is closed once, by Stop, to ask the running chain to finish what
	// it has in flight (NFR-13). stopping is the same fact as a flag, and it is
	// set in the same critical section so that supervise can never read a
	// channel that returned *because* it was asked to stop as one that failed:
	// the cancellation it used to key that on now comes later, or not at all.
	graceful chan struct{}
	stopping bool
}

// stopRequested reports whether this channel has been asked to stop. A channel
// that has been asked never comes back up, whatever its stages did on the way
// out — see supervise.
func (c *Channel) stopRequested() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopping
}

// stopSignal is the channel closed when the stop is requested, for the waits
// that have to answer it as promptly as the pipeline does — the restart backoff.
// A nil channel is never ready, which is exactly right for a channel that was
// never started.
func (c *Channel) stopSignal() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.graceful
}

// admittedChannel builds a channel in the admitted lifecycle. Nothing runs until
// Start: a constructor that started goroutines could not be used by an admission
// gate, which has to decide before any goroutine exists.
func admittedChannel(o ChannelOptions) *Channel {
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
	// Before enter, which is what publishes the channel's first state: a reader
	// that saw the rejection without its numbers would be reading a state this
	// channel was never in.
	c.budget = rejection.Budget
	c.enter(LifecycleRejected, rejection.Reason)
	return c
}

func newChannel(o ChannelOptions) *Channel {
	return &Channel{
		id:       o.ID,
		cfg:      o.Config,
		clk:      o.Clock,
		stages:   o.Stages,
		inputs:   o.Inputs,
		trace:    o.Trace,
		restarts: newRestarts(o.Restart, o.Clock),
		onEnd:    o.onEnd,
	}
}

// Start starts the channel's supervisor, returns once the first pipeline is
// wired, and reports true. It reports false and starts nothing for a rejected
// channel, and for one whose Stop has already run (dev-619).
//
// It waits for the wiring rather than returning immediately, for two reasons: a
// channel reported running before its stages exist is a lie /readyz would repeat
// to a load balancer, and a test that advanced a scripted clock before the
// source registered its ticker would miss the first heartbeat.
//
// ctx is the channel's lifetime. Cancelling it stops the channel exactly as Stop
// does, minus the wait.
func (c *Channel) Start(ctx context.Context) bool {
	if c.stages == nil {
		// A rejected channel: nothing was admitted, so nothing starts.
		return false
	}

	c.mu.Lock()
	if c.stopping {
		// Stopped before it started: a Stop that landed between the hub's put
		// and this call found the channel admitted and never started, and marked
		// it stopped with nothing to drain (dev-619). Checked under the lock stop
		// reads cancel under, so either stop sees this channel started and
		// drains it, or this sees the stop and starts nothing.
		c.mu.Unlock()
		return false
	}
	runCtx, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	up := make(chan struct{})
	c.cancel = cancel
	c.done = done
	// One graceful-stop channel for the channel's whole life, not one per
	// attempt: a stop raised while the chain is being rebuilt has to reach the
	// chain that comes up, and a restart is not a new lifetime.
	c.graceful = make(chan struct{})
	c.mu.Unlock()

	go func() {
		defer close(done)
		c.supervise(runCtx, up)
		if c.onEnd != nil {
			c.onEnd(c)
		}
	}()

	select {
	case <-up:
	case <-done:
	}
	return true
}

// Stop asks the channel to finish what it has in flight, waits for it, bounded
// by ctx, and cancels it either way. It is the node drain's stop (NFR-13).
//
// The two requests are in that order deliberately. Cancelling is what this used
// to do first, and it stops the source in the same breath as the sink — so the
// position the sink was writing could never be completed, whatever the drain
// spent its deadline on (dev-45 measured it: concealed 1 ms after the readiness
// flip). Asking first is what lets a channel finish its in-flight segment, which
// is NFR-13's own sentence; cancelling second is what bounds it, and is exactly
// the stop that was there before for a channel that cannot reach a boundary.
//
// A deadline overrun is returned as its own outcome rather than swallowed:
// NFR-13's whole value is the distinction between "everything finished" and
// "time ran out".
func (c *Channel) Stop(ctx context.Context) error { return c.stop(ctx, true, nil) }

// StopAtOnce cancels the channel and waits for it, bounded by ctx, without
// asking it to finish the position it is writing. It is reconcile's stop, and
// the difference from Stop is a deliberate one.
//
// A reconcile removes a channel or rebuilds it, and neither has anyone to finish
// the position for: a removed channel has no successor, and a rebuild is a
// reconfiguration one level up — the same argument Sink.closeForReconfigure
// makes, where holding the old position open would delay the new Configuration
// by up to a segment. Reconcile stops its channels in parallel inside the one
// drain budget a reapply has, so a boundary wait here would hold every rebuilt
// channel of a SIGHUP back by up to a segment duration, and fail by deadline any
// channel whose segment is longer than that budget.
func (c *Channel) StopAtOnce(ctx context.Context) error { return c.stop(ctx, false, nil) }

// stop is both, and the flag is which request it raises first. Either way the
// channel is marked stopping before anything else happens, so supervise can tell
// a chain that ended because it was asked from one that failed. cause is what a
// stop at once cancels with: ErrTakenOver for Hub.StopAtOnce, nil for the rest.
func (c *Channel) stop(ctx context.Context, atBoundary bool, cause error) error {
	c.mu.Lock()
	cancel, done, settled := c.cancel, c.done, c.terminal
	graceful, asked := c.graceful, c.stopping
	// Before the signal and in the same critical section as it: supervise reads
	// this to tell a chain that ended because it was asked from one that failed.
	c.stopping = true
	c.mu.Unlock()

	if settled {
		// Already rejected, failed, or stopped. Cancelling anyway is free and
		// releases the context; rewriting the lifecycle would erase the reason
		// an operator is about to go looking for.
		if cancel != nil {
			cancel(nil)
		}
		return nil
	}
	if cancel == nil {
		// Admitted and never started, so there is nothing to drain. stopping is
		// already set, so a Start that comes after this starts nothing (dev-619).
		c.enter(LifecycleStopped, "")
		return nil
	}

	c.enter(lifecycleStopping, "")
	if atBoundary && !asked && graceful != nil {
		close(graceful)
	} else if !atBoundary {
		cancel(cause)
	}

	select {
	case <-done:
		// Cancelled for hygiene rather than for effect: everything has already
		// stopped, and what is left is the context's own resources.
		cancel(nil)
		return nil
	case <-ctx.Done():
		// The deadline the graceful request is bounded by. Cancelling here is
		// the stop this method used to begin with, and it still ends every
		// stage — what the channel loses is the position it had not finished.
		cancel(nil)
		return fmt.Errorf("hub: channel %s did not finish draining: %w", c.id, ctx.Err())
	}
}

// ended is closed when the channel's supervisor has returned, so no stage of it
// is running any more. It is nil, and so never ready, for a channel that never
// started. The hub waits on it only for one whose stop timed out, which had
// started; Snapshot asks it of every channel, and reads nil as never started.
func (c *Channel) ended() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.done
}

// State is the channel's condition now.
func (c *Channel) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()

	state := State{
		ID:        c.id,
		Lifecycle: c.lifecycle,
		Reason:    c.reason,
		Restarts:  c.restartCount,
		// Weighed from the channel's own configuration, beside the two hashes
		// and for the same reason they are: this is what the channel is running,
		// not what the hub's current snapshot says it should be.
		Weight:        Weigh(c.cfg),
		Budget:        c.budget,
		Since:         c.since,
		LastHeartbeat: c.lastHeartbeat,
		Inputs:        c.inputs,
	}
	// A channel awaiting its first read has no digest yet
	// (ReasonAwaitingFirstRead), so it reports none rather than one that would
	// change at the read.
	if !c.cfg.AwaitingFirstRead() {
		state.ConfigHash, state.RestartHash = c.cfg.Hash(), c.cfg.RestartHash()
	}
	if !c.lastHeartbeat.IsZero() {
		state.HeartbeatAge = c.clk.Since(c.lastHeartbeat)
	}
	return state
}

// Update replaces the channel's configuration in place. It is only ever called
// with a configuration whose RestartHash matches the running one (reconcile's
// update branch), so there is nothing to rebuild — the edit is already in effect
// through the live snapshot every consumer reads, and what moves here is the
// hash /api/streams reports.
//
// It deliberately does not touch since, restartCount, or the lifecycle. Those
// are what an operator checks to confirm the channel was *not* restarted, so an
// update that moved any of them would destroy the evidence it exists to
// produce.
func (c *Channel) Update(cfg config.ChannelConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if cfg.RestartHash() != c.cfg.RestartHash() {
		// Reconcile is the only caller and its update branch has already
		// compared these, so reaching here means the plan and the execution
		// disagree about what the channel is running. Ignoring the new config is
		// the safe half of that: a pipeline built for one grid must not start
		// reporting a hash for another.
		return
	}
	c.cfg = cfg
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
	c.emit(TraceEvent{At: event.At, Channel: c.id, Kind: traceSource, Detail: string(event.Kind)})
}

// enter moves the channel to a lifecycle, stamps when, and traces it.
//
// Three lifecycles are terminal — rejected, failed, stopped — and a channel that
// has reached one stays there. That is not a nicety: the supervisor and a
// concurrent Stop both write this state, and without the guard a stop racing a
// restart storm could overwrite "failed" with "stopping" and lose the reason an
// operator is about to go looking for. A channel comes back from a terminal
// lifecycle only through reconcile, which builds a new one.
//
// A stop that has been asked holds the channel the same way short of a terminal
// lifecycle: a graceful stop leaves the context live, so the supervisor can
// still be wiring a chain or entering a backoff, and its "running" or
// "restarting" would overwrite "stopping" for the length of the drain (dev-1721).
func (c *Channel) enter(lifecycle Lifecycle, reason string) {
	c.mu.Lock()
	if c.terminal || (c.stopping && !isTerminal(lifecycle) && lifecycle != lifecycleStopping) {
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
	c.emit(TraceEvent{At: at, Channel: c.id, Kind: traceLifecycle, Detail: detail,
		Fatal: lifecycle == LifecycleFailed})
}

// isTerminal reports whether a lifecycle is one the channel will not leave. The
// other four — admitted, running, restarting, stopping — are each a state
// something is still expected to happen from, which is why reconcile.go reads
// this as "leave it alone".
func isTerminal(lifecycle Lifecycle) bool {
	return lifecycle == LifecycleRejected ||
		lifecycle == LifecycleFailed ||
		lifecycle == LifecycleStopped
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
