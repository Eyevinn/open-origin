package hub

import (
	"fmt"

	"github.com/Eyevinn/fluxpackr/internal/config"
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

// Rejection reasons, as the stable tokens that appear in /api/streams, in the
// reconcile trace, and in whatever an operator alerts on. They are tokens rather
// than sentences because they are matched by machines and read by people, in
// that order.
const (
	ReasonRoleDoesNotRunChannels = "role_does_not_run_channels"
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

	// ErrAtCapacity is an operator sizing error, answered honestly.
	ErrAtCapacity = &Rejection{Reason: ReasonAtCapacity}
)

// Admission is the gate. It is a value with no state of its own: the running
// count is a parameter, so nothing here can disagree with the hub about how many
// channels are up.
type Admission struct {
	// Role is this node's role (ADR-0013).
	Role NodeRole

	// MaxChannels is this node's sizing.
	MaxChannels int
}

// AdmissionFrom reads the gate out of a validated node configuration.
func AdmissionFrom(node config.NodeConfig) Admission {
	return Admission{
		Role:        NodeRole(node.Role),
		MaxChannels: node.MaxChannels,
	}
}

// Admit reports whether this node runs a channel, given how many it is already
// running. A nil return admits; anything else is a *Rejection.
func (a Admission) Admit(running int) error {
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
	return nil
}
