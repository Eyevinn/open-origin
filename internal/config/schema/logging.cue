// MON-1's logging posture as configuration: stdlib slog, structured, injected,
// UTC. Secrets never reach a log site as values because they never reach the
// configuration as values (#SecretRef) — the redaction happens at the config
// boundary, not at each call (OPS-5).
package schema

#Logging: {
	// handler selects the slog handler. Text is the MON-1 default because it is
	// what an operator reads at a terminal; json is what a shipper parses. It
	// takes effect on restart: the node builds its logger once.
	handler: "text" | "json"

	// level is the logger's threshold. A reload applies it (dev-532).
	level: "debug" | "info" | "warn" | "error"

	// utc keeps every timestamp in UTC. It is configurable rather than fixed
	// only so a local development run can read in local time; a deployment that
	// turns it off makes two nodes' logs uncorrelatable. It takes effect on
	// restart, as handler does.
	utc: bool
}
