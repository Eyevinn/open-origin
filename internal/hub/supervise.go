package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The recover boundary is per channel (NFR-4), and recovery rebuilds the entire
// stage chain rather than the stage that failed.
//
// Restarting a single stage in place was rejected: its input channel may already
// be closed and its downstream may hold a partially written segment, so
// "restart the middle" needs resumption semantics for every stage — designed in
// a milestone that has no media to resume. Rebuilding has one accepted cost, a
// flaky stage restarting the whole channel, and for a live packager that is the
// honest behavior: a channel missing its demuxer is not serving anyway.
//
// The loop below is the whole of supervision, and it is deliberately readable
// end to end: run, decide, wait, rebuild. Everything that could make it
// nondeterministic — the cadence, the backoff, the timestamps — comes from the
// injected clock, which is what lets the restart trace be a golden fixture with
// no sleep anywhere.

// supervise runs the channel until its context is cancelled or it gives up.
//
// up is closed once the first attempt has been wired, whether or not it came up:
// Start waits on it, and a waiter that could hang on a channel that never starts
// would turn a broken stage into a hung process.
func (c *Channel) supervise(ctx context.Context, up chan struct{}) {
	wired := sync.OnceFunc(func() { close(up) })
	defer wired()

	for {
		runningSince, err := c.runOnce(ctx, wired)

		switch {
		case ctx.Err() != nil:
			// A cancelled run is a deliberate stop, whatever the stages made of
			// it. Reporting it as a failure would make every drain look like a
			// fault in the log, the restart counter, and /api/streams.
			c.enter(LifecycleStopped, "")
			return
		case err == nil:
			// The chain ended on its own: the source closed and every stage
			// followed it down. Nothing failed, so there is nothing to restart.
			c.enter(LifecycleStopped, "")
			return
		case errors.Is(err, api.ErrStaleTerm):
			// A demotion, not a fault. Another writer holds this channel's
			// fence, so restarting would be this node arguing with it: the same
			// chain would reopen the same session and be refused again, once per
			// backoff, while the log filled with failures that are all one fact.
			// Recovery is leadership changing hands, which reaches this process
			// as a reapply rather than as a retry (HA-3).
			c.enter(LifecycleFailed, demotionReason(err))
			return
		}

		delay, retry := c.restarts.failed(runningSince)
		if !retry {
			c.enter(LifecycleFailed, c.restarts.stormReason(err))
			return
		}
		if !c.backoff(ctx, delay, c.restarts.attempt(), err) {
			c.enter(LifecycleStopped, "")
			return
		}
		c.countRestart()
	}
}

// runOnce builds the chain, runs it, and returns when it stops: the instant it
// came up (zero if it never did) and the cause.
func (c *Channel) runOnce(ctx context.Context, wired func()) (runningSince time.Time, err error) {
	source, transforms, sink := c.stages(StageOptions{
		ID:       c.id,
		Config:   c.cfg,
		Clock:    c.clk,
		Store:    c.store,
		Timeline: c.timeline,
	})
	pipeline := BuildPipeline(source, transforms, sink).WatchSourceEvents(c.observe)

	done := make(chan error, 1)
	go func() { done <- pipeline.Run(ctx) }()

	// Run closes Started however it leaves, so this cannot hang; Wired is then
	// what says whether the chain actually came up. Asking the pipeline rather
	// than racing Started against done is what keeps a failed wiring from
	// tracing a "running" line it never reached.
	<-pipeline.Started()
	if !pipeline.Wired() {
		wired()
		return time.Time{}, <-done
	}

	if ctx.Err() == nil {
		c.enter(LifecycleRunning, "")
		runningSince = c.clk.Now()
	}
	wired()
	return runningSince, <-done
}

// backoff traces the restarting transition and waits out the delay, reporting
// false when the channel was stopped while waiting.
//
// The wake-up is registered before the transition is traced, and the order
// matters: a test that waits for the "restarting" line and then advances the
// clock must not be able to advance past a ticker that does not exist yet. It is
// the same handshake Pipeline.Started provides for the heartbeat cadence.
func (c *Channel) backoff(ctx context.Context, delay time.Duration, attempt int, cause error) bool {
	if delay <= 0 {
		c.enter(LifecycleRestarting, restartReason(attempt, 0, cause))
		return ctx.Err() == nil
	}

	wake := c.clk.NewTicker(delay)
	defer wake.Stop()

	c.enter(LifecycleRestarting, restartReason(attempt, delay, cause))
	select {
	case <-ctx.Done():
		return false
	case <-wake.Ticks():
		return true
	}
}

// restartReason is what /api/streams shows and the trace records while a channel
// waits. It leads with the attempt number and the delay because those are the
// two facts an operator watching a flapping channel is reading for; the cause
// follows, unwrapped to the panic value the stage produced.
func restartReason(attempt int, delay time.Duration, cause error) string {
	return fmt.Sprintf("restart %d in %s after %s", attempt, delay, causeText(cause))
}

// demotionReason is what /api/streams shows for a channel another writer has
// fenced out. It leads with the word an operator is looking for, because the
// distinction between "this node lost the channel" and "this channel is broken"
// is the first thing they need and the last thing a stack of I/O errors says.
func demotionReason(cause error) string {
	return fmt.Sprintf("demoted: %v", cause)
}

// causeText renders a failure for a human. A panic is named as one, because "a
// stage panicked" and "a stage returned an error" call for different reading.
func causeText(cause error) string {
	if errors.Is(cause, ErrStagePanic) {
		return cause.Error()
	}
	return fmt.Sprintf("a stage failed: %v", cause)
}
