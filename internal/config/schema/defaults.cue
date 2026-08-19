// The built-in layer of ADR-0011's precedence chain (built-in < file < flag).
//
// This is a data document, not a definition: it carries no `package` clause and
// no constraints, and the loader merges it underneath the operator's sources
// before validating the result against #Config. Keeping the defaults out of the
// definitions is what lets a constraint violation report itself plainly —
// "invalid value 70000 (out of bound <=65535)" rather than as a failed
// disjunction against the default the operator was replacing.
//
// Every field #Config requires appears here, so `fluxpackr serve` with no
// configuration file at all is a valid run.

listeners: {
	public: {
		host: ""
		port: 8081

		readHeaderTimeout: "10s"
		readTimeout:       "30s"
		// Unbounded on purpose: a low-latency segment response is written over
		// the length of the segment (OUT-3).
		writeTimeout: "0s"
		idleTimeout:  "120s"
	}
	control: {
		host: ""
		port: 8080

		readHeaderTimeout: "10s"
		readTimeout:       "30s"
		writeTimeout:      "30s"
		idleTimeout:       "120s"
	}
	drainTimeout: "30s"
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: {
	role: "all-in-one"

	// Tens of HD channels per node is NFR-2's target, so fifty is the honest
	// default sizing. An operator with more capacity raises it deliberately;
	// one who configures two hundred channels here learns so from
	// /api/streams instead of from the load average.
	maxChannels: 50

	// The numbers matter less than the two properties: the delay is a pure
	// function of the attempt count (no jitter), and the storm limit is
	// terminal.
	restart: {
		base:      "1s"
		factor:    2.0
		cap:       "60s"
		stableFor: "5m"
		maxIn:     5
		window:    "10m"
	}
}

// A node with no channels is a valid node: it binds both listeners, reports
// itself ready (there is nothing that could fail to run), and waits for a
// configuration that gives it work. Per-channel defaults cannot live here —
// see #ChannelConfig for why.
templates: {}
channels: {}
