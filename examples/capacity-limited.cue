// examples/capacity-limited.cue — more channels than the node is sized for.
//
//	fluxpackr serve -config examples/capacity-limited.cue
//
// Four channels are configured on a node whose maxChannels is 2. Two run; the
// other two are refused by the admission gate and stay visible with a reason:
//
//	curl -s localhost:8080/api/streams | jq '.channels[] | {id, lifecycle, reason}'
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
}

channels: {
	news: heartbeatInterval:    "5s"
	sports: heartbeatInterval:  "5s"
	traffic: heartbeatInterval: "5s"
	weather: heartbeatInterval: "5s"
}
