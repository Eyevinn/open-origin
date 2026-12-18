package hub

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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

// ErrPermanentDefect reports that the stream cannot be packaged as configured.
// Retrying cannot help: the defect is in the input contract, not in this process.
//
// It lives here rather than in internal/channel for two reasons. The import would
// be a cycle — channel.Stages returns hub.Source and hub.Sink, so
// internal/channel already imports this package. And this is where it belongs: the
// supervisor is what owns which errors are retryable, exactly as it already does
// for api.ErrStaleTerm. What a defect *is* stays internal/channel's to decide; the
// two conditions M1 can discover are a GOP that does not divide d and, under
// startPolicy strict, a declared track whose input never arrived.
//
// Reject-at-start exists for the message. Without it a permanent defect still
// reaches a terminal lifecycle — through the restart storm counter, a minute later,
// with "restart storm: 6 failures within 10m" as its stated cause. That reads as a
// flapping multicast, which is the one thing it is not.
var ErrPermanentDefect = errors.New("hub: the input cannot be packaged as configured")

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
		case ctx.Err() != nil || c.stopRequested():
			// A stopped run is a deliberate stop, whatever the stages made of
			// it. Reporting it as a failure would make every drain look like a
			// fault in the log, the restart counter, and /api/streams.
			//
			// Both halves are needed since the stop grew a graceful phase
			// (NFR-13): a channel asked to finish its in-flight position returns
			// with its context still live, and rebuilding the chain for that
			// would restart a channel in the middle of the drain that is
			// stopping it — against a node that is going away.
			c.enter(LifecycleStopped, "")
			return
		case err == nil:
			// The chain ended on its own: the source closed and every stage
			// followed it down. Nothing failed, so there is nothing to restart.
			c.enter(LifecycleStopped, "")
			return
		case errors.Is(err, ErrPermanentDefect):
			// The stream cannot be packaged as configured, so the same chain
			// rebuilt against the same input would fail the same way. Failing at
			// once and carrying the stage's own words is the whole value: an
			// operator reads "GOP 1.92s does not divide segmentDuration 2s" and
			// knows which of two numbers to change. It goes in unprefixed,
			// unlike the demotion below: the detail is the two numbers or the
			// track and address that disagree, and a word naming the supervisor
			// in front of them pushes those past where an operator stops
			// reading.
			c.enter(LifecycleFailed, err.Error())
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
		// Asked again after the wait, and before the restart is counted: the
		// wake and a stop can be ready together, and a stop that lands as the
		// backoff ends would otherwise build a chain into the drain and count a
		// restart that never happened (#1721).
		if !c.backoff(ctx, delay, c.restarts.attempt(), err) || c.stopRequested() {
			c.enter(LifecycleStopped, "")
			return
		}
		c.countRestart()
	}
}

// runOnce builds the chain, runs it, and returns when it stops: the instant it
// came up (zero if it never did) and the cause.
func (c *Channel) runOnce(ctx context.Context, wired func()) (runningSince time.Time, err error) {
	// The configuration is copied under the mutex, because Update may replace
	// it while a rebuild is under way (#574).
	c.mu.Lock()
	cfg := c.cfg
	c.mu.Unlock()

	var discarded func(api.MediaUnit)
	source, sink := c.stages(StageOptions{
		ID:       c.id,
		Config:   cfg,
		Clock:    c.clk,
		Graceful: c.stopSignal(),
		discards: &discarded,
	})
	pipeline := buildPipeline(source, sink).WatchSourceEvents(c.observe).WatchDiscards(discarded)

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
		c.enter(lifecycleRestarting, restartReason(attempt, 0, cause))
		return ctx.Err() == nil && !c.stopRequested()
	}

	wake := c.clk.NewTicker(delay)
	defer wake.Stop()

	c.enter(lifecycleRestarting, restartReason(attempt, delay, cause))
	select {
	case <-ctx.Done():
		return false
	case <-c.stopSignal():
		// A channel waiting out a backoff has nothing in flight to finish, so
		// the graceful request is answered here rather than waited out: a stop
		// that sat through the delay would make the drain deadline a function of
		// how badly the channel had been failing.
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
