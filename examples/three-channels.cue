// examples/three-channels.cue — reconfiguration in isolation.
//
//	open-origin serve -config examples/three-channels.cue
//
// This is the file the reconcile behaviour is easiest to watch on. Three
// supervised channels come up; then, with the process still running:
//
//  1. note what /api/streams reports:
//
//     curl -s localhost:8080/api/streams | jq '.channels[] | {id, since, config_hash, restarts}'
//
//  2. change *one* channel — give sports a heartbeatInterval of "3s" — and
//     reapply the file:
//
//     kill -HUP $(pgrep -f 'open-origin serve')
//
//  3. read the log lines tagged "reconcile" and then /api/streams again.
//
// Only sports should have moved: its since and config_hash change because it was
// rebuilt, and news and weather are not notified at all — their log carries no
// lifecycle line for the reapply. That is ADR-0011's per-channel diff and NFR-4's
// isolation, in the one place an operator can see them.
//
// The restart counters stay at zero throughout: a reconfiguration is not a
// supervised restart, and the counter that alerting watches must not move for
// planned work.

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

// ADR-0013: a node that runs channels, sized well above what this file asks for
// — see capacity-limited.cue for the other case.
node: {
	role:        "packager"
	maxChannels: 50
}

templates: {
	broadcast: heartbeatInterval: "5s"
}

channels: {
	news: template: "broadcast"

	sports: {
		template:          "broadcast"
		heartbeatInterval: "2s"
	}

	weather: template: "broadcast"
}
