package hub

import (
	"fmt"

	"github.com/Eyevinn/open-origin/internal/config"
)

// Every channel passes the admission gate before any goroutine starts, and a
// refusal is a typed reason that reaches /api/streams and the reconcile trace.
// That is the whole point of the gate at M0: "why isn't my channel running?"
// must never require reading logs, and a configured-but-not-admitted channel has
// to stay visible rather than being silently absent.
//
// Admitting everything the configuration validated was rejected — there is
// nothing to reject on in a null pipeline, but it leaves ADR-0013's role split
// inert, which is the same criticism the PRD made of a paper shell. So was a
// pluggable []AdmissionCheck list, which abstracts three checks in anticipation
// of a fourth we have not met.

// NodeRole is ADR-0013's role split as behavior rather than as a field with no
// effect. The values are the ones the schema permits; config.NodeRoles is the
// list, and a test in this package fails when the two drift.
type NodeRole string

// The roles a node can run.
const (
	// roleAllInOne is the standalone profile: every plane on one node.
	roleAllInOne NodeRole = "all-in-one"

	// rolePackager runs channels — ingest through store and timeline.
	rolePackager NodeRole = "packager"

	// roleView serves manifests from an externalized timeline and runs no
	// channels at all (ARC-4). Its `channels:` block is configuration for the
	// fleet, not for this node.
	roleView NodeRole = "view"

	// roleWorker takes off-real-time jobs and runs no channels.
	roleWorker NodeRole = "worker"
)

// RunsChannels reports whether a node in this role admits channels.
func (r NodeRole) RunsChannels() bool {
	return r == roleAllInOne || r == rolePackager
}

// Rejection reasons, as the stable tokens that appear in /api/streams, in the
// reconcile trace, and in whatever an operator alerts on. They are tokens rather
// than sentences because they are matched by machines and read by people, in
// that order.
const (
	ReasonRoleDoesNotRunChannels = "role_does_not_run_channels"
	ReasonAtCapacity             = "at_capacity"

	// ReasonOverBudget is the node's other sizing gate: the channel count fits
	// and the cost model does not (OPS-1, cost.go). It is a token of its own
	// rather than a second sentence under at_capacity, because the two are
	// different operator acts — one raises maxChannels, the other raises
	// maxUnits or moves a heavy channel elsewhere — and a dashboard that could
	// not tell them apart would be back to counting channels.
	ReasonOverBudget = "over_budget"

	// ReasonAwaitingFirstRead is a channel with an hls-pull input before the
	// first read of its playlists has been applied (ADR-0015, #1248): its
	// segment duration may still be its source's to state, and its tracks are
	// the declared ones and not yet those the cap selects. It is held out before anything weighs or digests it,
	// because its digest would change at the read (config.ChannelConfig.Hash
	// refuses to take one), and it is a rejection rather than a lifecycle of
	// its own because "why isn't my channel running?" already has this
	// surface, and /readyz already ignores it.
	ReasonAwaitingFirstRead = "awaiting_first_read"
)

// awaitingFirstRead is the hold-out a channel with an hls-pull input earns
// until the first read of it has been applied, or nil: its d may be unresolved
// and its track set is not yet the one it will package
// (config.ChannelConfig.AwaitingFirstRead). Both admission paths, Start's and
// Reconcile's, ask it before they hash or weigh the channel.
func awaitingFirstRead(chCfg config.ChannelConfig) *Rejection {
	if !chCfg.AwaitingFirstRead() {
		return nil
	}
	return &Rejection{
		Reason: ReasonAwaitingFirstRead,
		Detail: "it pulls an hls-pull input, and the first read of its playlists has not resolved its segment " +
			"duration and its tracks yet",
	}
}

// Rejection is why admission refused a channel.
//
// It is one type with a reason token rather than a family of error types
// because every consumer wants the same two things: the token, to render and to
// alert on, and a sentence saying what the numbers were.
type Rejection struct {
	// Reason is the stable token.
	Reason string

	// Detail is the sentence, with the values that produced the refusal. It is
	// empty on the sentinels below, which exist to be matched rather than
	// rendered.
	Detail string

	// Budget is the same refusal as three numbers, and is set only for
	// over_budget. Detail's sentence is what an operator reads in a log line and
	// is the wrong shape for everything else: a renderer cannot put a sentence
	// in a field, and a dashboard cannot subtract one. Both are kept — see
	// Budget's own doc comment.
	Budget *Budget
}

// Budget is the arithmetic behind an over_budget refusal: what the channel
// weighs, what the node was already using, and what it is allowed.
//
// All three, and not just the shortfall, because each answers a different
// question an operator asks in the same minute: the weight says whether this
// channel is unusually expensive, the used says whether the node is full of
// ordinary channels, and the budget says what the document permits. A single
// "over by N" number answers none of them.
type Budget struct {
	// Weight is what the refused channel costs (Weigh).
	Weight int

	// Used is what the channels already admitted weigh, at the instant of the
	// refusal.
	Used int

	// Budget is node.maxUnits.
	Budget int
}

func (r *Rejection) Error() string {
	if r.Detail == "" {
		return r.Reason
	}
	return r.Reason + ": " + r.Detail
}

// Admission is the gate. It is a value with no state of its own: the running
// count is a parameter, so nothing here can disagree with the hub about how many
// channels are up.
type Admission struct {
	// Role is this node's role (ADR-0013).
	Role NodeRole

	// MaxChannels is this node's sizing, counted.
	MaxChannels int

	// MaxUnits is the same sizing priced (node.maxUnits, cost.go). The schema
	// requires it positive and defaults it, so every gate the node builds comes
	// through AdmissionFrom with a real budget; a zero here is a hand-built
	// value, and it admits nothing, because every channel weighs at least the
	// per-channel floor.
	MaxUnits int
}

// AdmissionFrom reads the gate out of a validated node configuration.
func AdmissionFrom(node config.NodeConfig) Admission {
	return Admission{
		Role:        NodeRole(node.Role),
		MaxChannels: node.MaxChannels,
		MaxUnits:    node.MaxUnits,
	}
}

// Admit reports whether this node runs a channel, given how many channels it is
// already running, how many units those weigh, and what this one would weigh. A
// nil return admits; anything else is a *Rejection.
//
// The three checks answer in a fixed order — role, then the count, then the
// budget — and that order is a contract rather than an implementation detail. A
// view node that is also full says what it is and not what it is full of, and a
// node that is both at maxChannels and over maxUnits says the gate its operator
// configured first, which is what keeps every at_capacity assertion written
// before the cost model existed true.
func (a Admission) Admit(running, used, weight int) error {
	if !a.Role.RunsChannels() {
		return &Rejection{
			Reason: ReasonRoleDoesNotRunChannels,
			Detail: fmt.Sprintf("this node's role is %q", a.Role),
		}
	}
	if running >= a.MaxChannels {
		return &Rejection{
			Reason: ReasonAtCapacity,
			Detail: fmt.Sprintf("%d channels are running and maxChannels is %d", running, a.MaxChannels),
		}
	}
	if used+weight > a.MaxUnits {
		return &Rejection{
			Reason: ReasonOverBudget,
			Detail: fmt.Sprintf("this channel weighs %d units, %d of maxUnits %d are in use",
				weight, used, a.MaxUnits),
			Budget: &Budget{Weight: weight, Used: used, Budget: a.MaxUnits},
		}
	}
	return nil
}
