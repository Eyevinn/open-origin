// One binary, roles by config (NFR-7, ADR-0013) — and one binary for both
// deployment profiles (HA-1). The role is behavioral: it is the first check of
// the admission gate, so a view node runs no channels rather than carrying a
// field with no effect. The postgres block is accepted and inert at M0, so a
// configuration written for the eventual HA deployment validates and runs from
// the first commit, with the degradation visible as a startup warning and as a
// node fact in monitoring.
package schema

#Node: {
	// role selects which planes this node runs (ADR-0013). A view node serves
	// manifests and runs no channels; a packager node runs channels; worker
	// takes off-real-time jobs; all-in-one is the standalone profile.
	role: "all-in-one" | "packager" | "view" | "worker"

	// maxChannels is how many channels this node admits. Configuring more than
	// this is not an error — the excess are admitted-refused with the reason
	// at_capacity and stay visible in /api/streams — because an honest "this
	// node is sized for fifty" beats two hundred channels thrashing (NFR-2).
	maxChannels: int & >0

	// maxUnits is the second admission gate, and the one that knows a channel is
	// not uniform (OPS-1). maxChannels counts channels; this prices them — a
	// four-rung ladder behind three inputs costs several times a single-track
	// channel behind one, and a node sized only by the count admits either as
	// one of fifty. The unit is open-origin's own: internal/hub/cost.go holds the
	// whole vocabulary, and docs/runbook.md's capacity section carries the table
	// it renders.
	//
	// Both gates answer, and a node refuses by whichever it hits first — the
	// count first, so a node that is both full and over budget says the thing
	// its operator configured first. The excess is refused with the reason
	// over_budget and stays visible in /api/streams beside the at_capacity ones,
	// for the reason maxChannels gives above.
	//
	// The default is fifty of the reference channel the weights are written
	// around (one HD video rendition, one audio track, one UDP input), so a node
	// of that shape meets both gates at the same channel and a node of heavier
	// channels meets this one first.
	maxUnits: int & >0

	// restart is the supervised-restart policy every channel on this node runs
	// under (NFR-4). A channel takes it when it is installed, so a reload's edit
	// reaches each channel that reload starts or restarts, and not one it leaves
	// running unchanged.
	restart: #RestartPolicy

	// segdir turns on the disk spill tier (OPS-7): the directory its packs are
	// written under, one subdirectory per channel, Configuration and track. Absent
	// is RAM-only, which stays the default — a node that spills is a deliberate
	// statement about a volume, and inventing a path under /tmp for a node whose
	// operator never asked for one is how a container fills its own overlay.
	//
	// It does not change what an operator sizes. window is still the only depth
	// knob; segdir is where that depth lives once it is longer than a ring
	// (internal/store/partition.go, Decision 11).
	//
	// It takes effect on restart: the node opens the spill tier once, at start.
	segdir?: string & !=""

	// segdirQuota bounds what the spill tier holds across every channel on this
	// node. It is required alongside segdir rather than defaulted, and the loader
	// enforces the pair: a default would have to be either a fraction of a volume
	// this schema cannot measure, or a number small enough to be wrong on every
	// real deployment.
	//
	// Reaching it refuses the pack being written rather than evicting a resident
	// one — eviction order is window's, and a quota that evicted would be a second
	// retention policy competing with the first. The cost is seekable depth and
	// never liveness: open_origin_spill_packs_refused_total is the series that says
	// it is happening. It takes effect on restart, as segdir does.
	segdirQuota?: #Bytes

	// postgres switches the deployment profile from standalone to HA (HA-1).
	// M0 validates it and runs standalone anyway: leader election, write
	// fencing, and lock adoption land in Milestone HA. Its presence is reported
	// as ha_profile: "configured_inert" so an alert can fire on it.
	postgres?: #Postgres

	// timingInvariants judges the timing stage's state invariants after every
	// unit on every channel, as the unit runner does, and reports each that
	// breaks: open_origin_timing_invariant_violations_total{channel,invariant},
	// and one WARN per invariant, not logged again while this anchor is in
	// force, since a broken invariant is judged again on every unit and a WARN
	// per unit floods (#1467). Nothing
	// else changes: no unit is refused or moved (#1678).
	//
	// It is node-level because a lane or a trial turns it on for every channel
	// it runs; it is off by default, and so in release and in the demo, because
	// the check costs a judgement per unit that a release node has not been
	// shown to need. It takes effect on restart.
	timingInvariants: bool
}

// #RestartPolicy is how a channel comes back after a stage failure, and when it
// stops coming back.
//
// There is no jitter field and there will not be one at M0: jitter exists to
// spread retries against a shared upstream, which a null pipeline does not have,
// and it would make a restart trace nondeterministic. When M1 adds real
// upstreams, jitter arrives as a seeded, injected source so the traces stay
// reproducible.
#RestartPolicy: {
	// base is the first delay; attempt n waits min(base * factor^(n-1), cap).
	base: #Duration

	// factor is the exponential growth. 1 is a constant delay.
	factor: number & >=1

	// cap bounds the delay however long the failure lasts.
	cap: #Duration

	// stableFor is how long a channel must run before its attempt count resets,
	// so an outage today does not make tomorrow's first restart wait a minute.
	stableFor: #Duration

	// maxIn and window are the storm limit: more than maxIn restarts inside
	// window and the channel stops retrying and reports itself failed. A
	// permanently misconfigured channel and a transiently failing one have to
	// look different in every signal we expose, and retry-forever makes them
	// identical. Recovery is an operator act: a SIGHUP reapply re-admits it.
	maxIn:  int & >0
	window: #Duration

	// base, cap, stableFor and window all have to be positive, and none of the
	// four fails loudly on its own. A non-positive base or cap makes Delay
	// return zero or less for every attempt, so the channel rebuilds in a tight
	// loop with the backoff silently gone. A non-positive window prunes the whole restart
	// history on every failure, so the attempt count never passes maxIn: the
	// storm limit becomes unreachable and the channel retries forever, which is
	// the behaviour named above as rejected — reinstated by one line of
	// configuration, in the one shape an operator cannot see in any signal.
	// A non-positive stableFor is read as "no run is ever stable", so the
	// attempt count never resets however long the channel ran. The loader
	// bounds all four (see checkDurations).
}

#Postgres: {
	// dsn is a reference, never a literal (OPS-5).
	dsn: #SecretRef

	// leaseTTL is the leader lease's time to live; failover takes about this
	// long (HA-2). Accepted and unused at M0.
	//
	// This is the one field whose default is written in CUE rather than in
	// defaults.cue: the block is optional, and a built-in default for a field
	// inside it would make the block mandatory.
	//
	// A lease with no time to live is not a lease. The loader bounds it now,
	// while the field is inert, so Milestone HA inherits the bound rather than
	// meeting it (see checkDurations).
	leaseTTL: *"15s" | #Duration
}
