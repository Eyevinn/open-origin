// examples/minimal.cue — the standalone profile.
//
//	open-origin serve -config examples/minimal.cue
//
// Every field below is also a built-in default, so `open-origin serve` with no
// -config runs exactly this. The file exists so the shape of the document is
// visible, and so the manual verification steps have something to point at.
//
// Once it is running, on the control listener:
//
//	curl localhost:8080/healthz
//	curl localhost:8080/readyz
//	curl localhost:8080/metrics
//	curl localhost:8080/api/config
//
// and on the public delivery listener — which binds with no routes at M0, so
// every one of these is a 404 (SEC-1):
//
//	curl -i localhost:8081/metrics
//	curl -i localhost:8081/api/config

listeners: {
	// The delivery origin a CDN or player reaches.
	public: port: 8081

	// /healthz, /readyz, /metrics, /api/* — never on the public port.
	control: {
		// Loopback, because this example ships with no credential. A control
		// listener on any other address needs one, and binding it without one is
		// a startup refusal rather than a warning (MON-10) — see ha-profile.cue
		// for the configuration a real deployment uses.
		host: "127.0.0.1"
		port: 8080
	}

	// SIGTERM fails readiness immediately, then the process has this long to
	// finish what it is serving (NFR-13).
	drainTimeout: "30s"
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: role: "all-in-one"
