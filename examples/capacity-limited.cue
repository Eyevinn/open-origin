// examples/capacity-limited.cue — more channels than the node is sized for.
//
//	open-origin serve -config examples/capacity-limited.cue
//
// Four channels are configured on a node whose maxChannels is 2. Two run; the
// other two are refused by the admission gate and stay visible with a reason:
//
//	curl -s localhost:8080/api/streams | jq '.channels[] | {id, lifecycle, reason, budget}'
//	curl -i localhost:8080/readyz
//
// Two things are worth checking here, because both are deliberate:
//
//   - the rejected channels appear as lifecycle "rejected" with reason
//     "at_capacity" rather than being silently absent, so "why isn't my channel
//     running?" is answered by the endpoint and not by the log;
//   - the two rejected channels do not appear in /readyz at all. Readiness reads
//     only admitted channels: a sizing error — or, later, a channel that belongs
//     to another shard — must not take a healthy node out of rotation. The
//     answer follows the two channels that did start, and follows what they are
//     putting on the grid rather than their lifecycle (MON-14).
//
// Raising maxChannels to 4 and sending SIGHUP admits the other two without
// touching the two already running.
//
// There are two sizing gates, and this example is about the first one. The
// second is maxUnits below: it prices a channel instead of counting it, because
// a four-rung ladder behind three inputs is not one channel in any sense that
// matters to the machine (OPS-1). Both gates answer, a node is refused by
// whichever it hits first, and the count answers first — so uncommenting the
// maxUnits line below *and raising maxChannels to 4*, which is what takes the
// count out of the way, changes which reason the refused channels carry:
//
//	"reason": "over_budget",
//	"budget": {"weight": 4, "used": 8, "budget": 8}
//
// weight is what the refused channel costs, used is what the admitted ones
// weigh, and budget is maxUnits. The channels here declare no inputs, so each
// weighs the per-channel floor of 4 units and nothing else; a real channel's
// weight is its floor plus a term per track and per input, and
// docs/runbook.md's capacity section carries the table.
//
// The two lines are a pair. With maxUnits at 8 and maxChannels still at 2 the
// budget never gets a word in: the count refuses the third channel first, and
// the reason stays at_capacity. Raise maxChannels to 4 and the gates swap
// places — the count now affords all four, and the budget refuses the last two
// with the numbers above.

listeners: {
	public: port: 8081
	control: {
		// Loopback, because this example ships with no credential. A control
		// listener on any other address needs one, and binding it without one is
		// a startup refusal rather than a warning (MON-10) — see ha-profile.cue
		// for the configuration a real deployment uses.
		host: "127.0.0.1"
		port: 8080
	}
	drainTimeout: "30s"
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: {
	role: "packager"

	// NFR-2: the honest answer to "this node is sized for two channels" is to
	// refuse the rest, not to run four of them badly. Channels are admitted in
	// channel-id order, so news and sports get the slots.
	maxChannels: 2

	// The second gate, commented out because this example is about the first
	// one. Eight units is a node sized for exactly two of these channels; see
	// the header for what uncommenting it — with maxChannels raised to 4 —
	// does. Left unset it defaults to fifty reference channels, far more than
	// four input-less channels weigh, so this document behaves exactly as it
	// did before the gate existed.
	// maxUnits: 8
}

channels: {
	news: heartbeatInterval:    "5s"
	sports: heartbeatInterval:  "5s"
	traffic: heartbeatInterval: "5s"
	weather: heartbeatInterval: "5s"
}
