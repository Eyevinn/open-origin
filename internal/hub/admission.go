package hub

import (
	"fmt"
	"slices"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
	// RoleAllInOne is the standalone profile: every plane on one node.
	RoleAllInOne NodeRole = "all-in-one"

	// RolePackager runs channels — ingest through store and timeline.
	RolePackager NodeRole = "packager"

	// RoleView serves manifests from an externalized timeline and runs no
	// channels at all (ARC-4). Its `channels:` block is configuration for the
	// fleet, not for this node.
	RoleView NodeRole = "view"

	// RoleWorker takes off-real-time jobs and runs no channels.
	RoleWorker NodeRole = "worker"
)

// RunsChannels reports whether a node in this role admits channels.
func (r NodeRole) RunsChannels() bool {
	return r == RoleAllInOne || r == RolePackager
}

// Known reports whether the role is one this binary understands. An unknown role
// runs no channels: the schema refuses one long before it reaches here, and
// guessing would be worse than refusing.
func (r NodeRole) Known() bool {
	return slices.Contains(config.NodeRoles(), string(r))
}

// ShardPredicate answers whether this node owns a channel. ADR-0013's channel
// sharding attaches here: M0 owns everything, and the value of the seam is that
// M1+ finds it instead of having to cut one.
type ShardPredicate func(api.ChannelID) bool

// OwnsEverything is M0's placement rule: one node, every channel.
func OwnsEverything(api.ChannelID) bool { return true }

// Rejection reasons, as the stable tokens that appear in /api/streams, in the
// reconcile trace, and in whatever an operator alerts on. They are tokens rather
// than sentences because they are matched by machines and read by people, in
// that order.
const (
	ReasonRoleDoesNotRunChannels = "role_does_not_run_channels"
	ReasonNotThisShard           = "not_this_shard"
	ReasonAtCapacity             = "at_capacity"
)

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
}

func (r *Rejection) Error() string {
	if r.Detail == "" {
		return r.Reason
	}
	return r.Reason + ": " + r.Detail
}

// Is matches on the reason, so errors.Is(err, ErrAtCapacity) holds for a
// rejection carrying the numbers as well as for the bare sentinel.
func (r *Rejection) Is(target error) bool {
	other, ok := target.(*Rejection)
	return ok && other.Reason == r.Reason
}

// The sentinels callers match against.
var (
	// ErrRoleDoesNotRunChannels is a view or worker node reading a channels
	// block: valid configuration, not this node's job.
	ErrRoleDoesNotRunChannels = &Rejection{Reason: ReasonRoleDoesNotRunChannels}

	// ErrNotThisShard is another node's channel. Normal under HA; unreachable
	// at M0, where a node owns everything.
	ErrNotThisShard = &Rejection{Reason: ReasonNotThisShard}

	// ErrAtCapacity is an operator sizing error, answered honestly.
	ErrAtCapacity = &Rejection{Reason: ReasonAtCapacity}
)

// Admission is the gate. It is a value with no state of its own: the running
// count is a parameter, so nothing here can disagree with the hub about how many
// channels are up.
type Admission struct {
	// Role is this node's role (ADR-0013).
	Role NodeRole

	// Owns is the placement predicate. A nil predicate owns everything.
	Owns ShardPredicate

	// MaxChannels is this node's sizing.
	MaxChannels int
}

// AdmissionFrom reads the gate out of a validated node configuration.
func AdmissionFrom(node config.NodeConfig, owns ShardPredicate) Admission {
	if owns == nil {
		owns = OwnsEverything
	}
	return Admission{
		Role:        NodeRole(node.Role),
		Owns:        owns,
		MaxChannels: node.MaxChannels,
	}
}

// Admit reports whether this node runs the channel, given how many it is already
// running. A nil return admits; anything else is a *Rejection.
//
// cfg is unused at M0 and is in the signature deliberately: placement will be
// declared per channel (ADR-0013), and a gate that cannot see the ChannelConfig
// would have to grow the parameter later, in the same commit that first needs
// it.
func (a Admission) Admit(id api.ChannelID, _ config.ChannelConfig, running int) error {
	if !a.Role.RunsChannels() {
		return &Rejection{
			Reason: ReasonRoleDoesNotRunChannels,
			Detail: fmt.Sprintf("this node's role is %q", a.Role),
		}
	}
	owns := a.Owns
	if owns == nil {
		owns = OwnsEverything
	}
	if !owns(id) {
		return &Rejection{
			Reason: ReasonNotThisShard,
			Detail: fmt.Sprintf("channel %s is placed on another node", id),
		}
	}
	if running >= a.MaxChannels {
		return &Rejection{
			Reason: ReasonAtCapacity,
			Detail: fmt.Sprintf("%d channels are running and maxChannels is %d", running, a.MaxChannels),
		}
	}
	return nil
}
