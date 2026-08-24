package hub

import (
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Channel state has two orthogonal axes, because two different consumers ask two
// different questions. A load balancer steering off /api/streams (MON-14) needs
// to know whether the channel is running. An operator needs to know whether what
// it produces is real.
//
// Collapsing them into one enum would mean M1's filler switchover forcing the
// first reinterpretation of a value M0 froze — the exact NFR-11 failure mode, in
// a surface the PRD lists under its own acceptance criteria.

// Lifecycle is supervision's axis, and the only one /readyz reads.
type Lifecycle string

// The lifecycle values, in state-machine order.
const (
	// LifecycleRejected is a configured channel that admission refused — wrong
	// node role, another node's shard, or at capacity. It carries a reason and
	// stays visible rather than silently absent, so "why isn't my channel
	// running?" never requires reading logs. It is also the one lifecycle
	// /readyz ignores: a channel this node was never supposed to run must not
	// hold it out of rotation.
	LifecycleRejected Lifecycle = "rejected"

	// LifecycleAdmitted is a channel that passed admission and has not started
	// its stages.
	LifecycleAdmitted Lifecycle = "admitted"

	// LifecycleRunning is a channel whose stages are wired and consuming.
	LifecycleRunning Lifecycle = "running"

	// LifecycleRestarting is a channel between a stage failure and the rebuild
	// of its chain, waiting out the backoff.
	LifecycleRestarting Lifecycle = "restarting"

	// LifecycleStopping is a channel draining towards a deliberate stop.
	LifecycleStopping Lifecycle = "stopping"

	// LifecycleStopped is a channel that finished draining.
	LifecycleStopped Lifecycle = "stopped"

	// LifecycleFailed is terminal: the channel exceeded its restart-storm limit
	// or failed in a way retrying will not fix. Recovery is an operator act.
	LifecycleFailed Lifecycle = "failed"
)

// Lifecycles lists every value, in state-machine order. Exporting the list is
// what lets the per-channel gauge publish a series for each one, so a dashboard
// query does not have to know the taxonomy by heart.
func Lifecycles() []Lifecycle {
	return []Lifecycle{
		LifecycleRejected, LifecycleAdmitted, LifecycleRunning,
		LifecycleRestarting, LifecycleStopping, LifecycleStopped, LifecycleFailed,
	}
}

// Health is content's axis: whether what the channel produces is real.
type Health string

const (
	// HealthOK is the only value M0 produces — there is no media, so there is
	// nothing that could be degraded.
	HealthOK Health = "ok"

	// HealthDegraded is where ADR-0012's DEGRADED policy and input-loss
	// switchover attach, without redefining Lifecycle.
	HealthDegraded Health = "degraded"
)

// State is one channel's observable condition at one instant. It is a value, not
// a view onto live state: a consumer that holds one holds a consistent one, and
// two fields of the same snapshot cannot disagree about when they were read.
type State struct {
	// ID is the channel this describes.
	ID api.ChannelID

	// Lifecycle and Health are the two axes above.
	Lifecycle Lifecycle
	Health    Health

	// Reason says why, for the lifecycles that need it — the admission reason
	// for rejected, the cause for failed. It is empty otherwise.
	Reason string

	// Restarts counts supervised restarts since the channel was admitted.
	Restarts int

	// ConfigHash is the hash of the ChannelConfig this channel is running. It is
	// the whole *change* decision when a new generation arrives: equal means
	// untouched and unnotified.
	ConfigHash string

	// RestartHash is the same configuration with the fields the channel re-reads
	// live left out (config.LiveFields). It is what splits a changed ConfigHash
	// into a restart and an update: equal here with a different ConfigHash means
	// the edit is already in effect and the pipeline does not need rebuilding.
	//
	// It is carried beside ConfigHash rather than recomputed by reconcile from
	// the new snapshot, because the question is about the configuration the
	// channel is *running* — recomputing it from the incoming document would
	// compare the new config against itself and never see a difference.
	RestartHash string

	// Since is when the channel entered its current lifecycle.
	Since time.Time

	// LastHeartbeat is when the source last reported that it is alive, zero if
	// it never has.
	LastHeartbeat time.Time

	// HeartbeatAge is how long ago that was, measured on the hub's clock at the
	// instant the snapshot was taken. It is zero when LastHeartbeat is: the two
	// travel together so a reader never has to combine a timestamp from here
	// with a clock of its own.
	HeartbeatAge time.Duration
}

// Beating reports whether the channel has ever reported a heartbeat, which is
// what makes "no heartbeat yet" distinguishable from "a heartbeat zero
// milliseconds ago" in an API body.
func (s State) Beating() bool { return !s.LastHeartbeat.IsZero() }
