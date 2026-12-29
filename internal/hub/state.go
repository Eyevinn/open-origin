package hub

import (
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Lifecycle is supervision's axis. Content health (LIVE/FILLER/DEGRADED, ADR-0012)
// is monitor.ChannelState's, published by internal/channel's presence tracking —
// deliberately not a second enum here.
//
// Readiness reads the content axis and not this one (MON-14): a channel
// generating slate for a dead input is running, and a node of those is not a node
// to send viewers to. The one thing /readyz still takes from here is which
// channels are this node's to answer for — see LifecycleRejected.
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

	// lifecycleRestarting is a channel between a stage failure and the rebuild
	// of its chain, waiting out the backoff.
	lifecycleRestarting Lifecycle = "restarting"

	// lifecycleStopping is a channel draining towards a deliberate stop.
	lifecycleStopping Lifecycle = "stopping"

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
		lifecycleRestarting, lifecycleStopping, LifecycleStopped, LifecycleFailed,
	}
}

// State is one channel's observable condition at one instant. It is a value, not
// a view onto live state: a consumer that holds one holds a consistent one, and
// two fields of the same snapshot cannot disagree about when they were read.
type State struct {
	// ID is the channel this describes.
	ID api.ChannelID

	// Lifecycle is the supervision axis above.
	Lifecycle Lifecycle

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

	// Weight is what this channel's ChannelConfig costs, in the units of the
	// cost model (Weigh). It is carried on the state rather than recomputed by a
	// reader from the hub's configuration, and that is load-bearing rather than
	// convenient: Reconcile installs the incoming generation in h.cfg before it
	// executes its steps, so for the length of a reapply h.cfg describes channels
	// that are not running yet. A reader that weighed the running channels out of
	// h.cfg would price them at what they are *about to* cost rather than at what
	// they are running on — wrong for exactly the channel whose ladder changed.
	// internal/monitor's node gauge is that reader (Occupancy): it reports what the
	// node is carrying now, not what a pending reapply will make of it. The cold
	// start's gate (startChannel, via occupancyLocked) reads the same sum but runs
	// before any reapply, where h.cfg and the running set agree. A reapply runs no
	// gate against this field (dev-141): its only admission is plan's
	// forward-from-zero sum, which weighs the incoming document's ChannelConfigs.
	//
	// It is set for every lifecycle, rejected included: it is what the channel
	// would cost, which is a fact about its configuration rather than about
	// whether it was admitted.
	Weight int

	// Budget is the units arithmetic behind an over_budget refusal, and is nil
	// for every other lifecycle and every other rejection reason. It is a
	// structured field rather than a sentence inside Reason because the three
	// numbers are what a machine renders — /api/streams carries them as an
	// object — while Rejection.Detail's sentence reaches only the log.
	Budget *Budget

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

	// Inputs is what each of the channel's declared inputs says about itself, in
	// declared order, and nil for a channel whose node was wired without a
	// describer (Options.Describe).
	//
	// It rides on the supervision axis rather than on the content one because it
	// is a fact about what the channel *is* rather than about what is arriving:
	// it is known before the first byte, it does not move while the channel
	// runs, and it is as true for a channel that never started as for a live
	// one — which is the case that earns it, because "which routing key was that
	// channel on" is asked most often about the channel that is not running.
	Inputs []InputDescription
}

// InputDescription is one declared input as its own source describes it: the
// operator's name for the input, beside what api.IngestSource.Describe answers
// about it.
//
// The name is a field of its own and the rest is embedded because the two are
// answered by different things. The name is the operator's key — the same string
// the arrival-rate reading carries, which is what lets a renderer join one to
// the other — while api.SourceInfo is the source's own answer, asked of a source
// this package cannot name rather than re-derived from the document, so what
// /api/streams says a channel ingests cannot drift from what the channel built.
type InputDescription struct {
	Name string
	api.SourceInfo
}

// Beating reports whether the channel has ever reported a heartbeat, which is
// what makes "no heartbeat yet" distinguishable from "a heartbeat zero
// milliseconds ago" in an API body.
func (s State) Beating() bool { return !s.LastHeartbeat.IsZero() }
