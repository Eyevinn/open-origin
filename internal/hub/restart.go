package hub

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// Two properties of restart backoff matter more than the numbers.
//
// No jitter. Jitter exists to spread retries against a shared upstream, which a
// null pipeline does not have, and it would make a restart trace
// nondeterministic. Because every delay is a pure function of the attempt count
// and every instant comes from the injected clock, a scripted clock turns a
// whole restart sequence into a golden fixture. When M1 adds real upstreams,
// jitter arrives as a seeded, injected source so the traces stay reproducible.
//
// failed is terminal. A channel that exceeds the storm limit stops retrying and
// says so — metric, log, lifecycle "failed" in /api/streams, and a channel that
// publishes nothing, which under the strict and freshness readiness policies is
// a node that stays 503 (MON-14). Retry-forever was rejected because a
// permanently misconfigured channel
// and a transiently failing one would then look identical in every signal we
// expose.

// RestartPolicy is how a channel comes back after a stage failure, and when it
// stops coming back.
type RestartPolicy struct {
	// Base is the first delay; attempt n waits min(Base*Factor^(n-1), Cap).
	Base time.Duration

	// Factor is the exponential growth; 1 is a constant delay.
	Factor float64

	// Cap bounds the delay however long the failure lasts.
	Cap time.Duration

	// StableFor is how long a channel must run before its attempt count resets.
	StableFor time.Duration

	// MaxIn restarts inside Window is the storm limit; exceeding it is terminal.
	MaxIn  int
	Window time.Duration
}

// restartPolicyFrom reads the policy out of a validated node configuration.
func restartPolicyFrom(c config.RestartConfig) RestartPolicy {
	return RestartPolicy{
		Base:      c.Base.Duration(),
		Factor:    c.Factor,
		Cap:       c.Cap.Duration(),
		StableFor: c.StableFor.Duration(),
		MaxIn:     c.MaxIn,
		Window:    c.Window.Duration(),
	}
}

// Delay is how long attempt n waits: min(Base*Factor^(n-1), Cap), with attempt
// numbering starting at 1 so the first restart waits Base.
func (p RestartPolicy) Delay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	grown := float64(p.Base) * math.Pow(p.Factor, float64(attempt-1))
	// The comparison is in float64 on purpose: Base*Factor^n overflows an int64
	// after a few dozen attempts, and a delay that wrapped to negative would
	// turn a backoff into a spin.
	if math.IsNaN(grown) || grown >= float64(p.Cap) {
		return p.Cap
	}
	return time.Duration(grown)
}

// restarts is one channel's restart history, and the only place the storm limit
// is decided. It is not safe for concurrent use: exactly one supervisor
// goroutine per channel touches it.
type restarts struct {
	policy RestartPolicy
	clk    timing.Clock

	// history holds the instants of the restarts still inside the window. Its
	// length is the attempt count, so there is no second counter that could
	// disagree with it.
	history []time.Time
}

func newRestarts(policy RestartPolicy, clk timing.Clock) *restarts {
	return &restarts{policy: policy, clk: clk}
}

// failed records a failure of a pipeline that had been running since
// runningSince (zero if it never came up) and reports how long to wait before
// the next attempt.
//
// It reports false when the storm limit is spent: the channel is failed, and
// failed is terminal until an operator reapplies the configuration.
func (r *restarts) failed(runningSince time.Time) (delay time.Duration, retry bool) {
	now := r.clk.Now()

	// A channel that ran long enough starts again from the first delay:
	// yesterday's outage must not make today's first restart wait a minute.
	if r.stable(runningSince) {
		r.history = r.history[:0]
	}
	r.history = slices.DeleteFunc(r.history, func(at time.Time) bool {
		return now.Sub(at) >= r.policy.Window
	})
	r.history = append(r.history, now)

	if len(r.history) > r.policy.MaxIn {
		return 0, false
	}
	return r.policy.Delay(len(r.history)), true
}

// attempt is how many restarts the channel has taken inside the current window.
func (r *restarts) attempt() int { return len(r.history) }

// stable reports whether a run lasted long enough to reset the attempt count. It
// asks the clock for elapsed time rather than subtracting timestamps, because
// elapsed time is the notion that survives a wall-clock step (TIME-10).
func (r *restarts) stable(runningSince time.Time) bool {
	if runningSince.IsZero() || r.policy.StableFor <= 0 {
		return false
	}
	return r.clk.Since(runningSince) >= r.policy.StableFor
}

// stormReason is what /api/streams and the log say when a channel gives up. It
// names the limit as well as the last cause, because "it failed" without "and it
// will not try again" is the half an operator acts on wrongly.
func (r *restarts) stormReason(cause error) string {
	return fmt.Sprintf("restart storm: %d failures within %s, more than the limit of %d restarts; "+
		"giving up until the configuration is reapplied. last failure: %v",
		len(r.history), r.policy.Window, r.policy.MaxIn, cause)
}
