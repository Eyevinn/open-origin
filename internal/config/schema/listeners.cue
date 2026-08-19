// SEC-1 expressed as a type: a fluxpackr node has a public delivery listener and
// a control listener, and there is no way to write a configuration that gives
// them one port. /metrics and /api/* are mounted on control and only on control;
// the split is enforced in internal/output by handing each server its own
// handler, and asserted by a negative test.
package schema

import "time"

#Listeners: {
	// public is the delivery origin a CDN or player reaches. At M0 it binds with
	// no routes at all, so operators' probes, deployment manifests, and origin
	// configuration work unchanged from the first commit.
	public: #Listener

	// control carries /healthz, /readyz, /metrics and /api/*. It is the listener
	// an operator and a scrape target reach, and it is never public.
	control: #Listener

	// drainTimeout bounds graceful shutdown (NFR-13): on SIGTERM readiness fails
	// first, then the process has this long to finish in-flight responses. An
	// overrun is logged as its own outcome rather than as a silent exit.
	drainTimeout: #Duration

	// Non-positive would hand context.WithTimeout a deadline that has already
	// passed, so every shutdown would report the overrun NFR-13 exists to make
	// exceptional.
	_drainTimeoutPositive: time.ParseDuration(drainTimeout) & >0
}

#Listener: {
	// host is the interface to bind. The empty string binds every interface,
	// which is the container default; a single-homed deployment names one.
	host: string

	port: int & >=1 & <=65535

	// readHeaderTimeout bounds how long a client may take to send its headers.
	// It is the one timeout that must be non-zero on a public listener: it is
	// what closes a Slowloris connection (SEC, abuse protection).
	readHeaderTimeout: #Duration

	// The comment above is a promise, so it is asserted rather than stated.
	// Zero inherits readTimeout and negative disables the header deadline
	// outright — net/http reads a negative value as "no timeout" even when
	// readTimeout is set, so the one field that closes a Slowloris connection
	// would be the one field able to switch its neighbour off.
	_readHeaderTimeoutPositive: time.ParseDuration(readHeaderTimeout) & >0

	// readTimeout bounds the whole request read.
	readTimeout: #Duration

	// writeTimeout bounds the whole response write. Zero means unbounded, which
	// is what a low-latency chunked segment response needs (OUT-3) — a delivery
	// listener that times out its writes cannot drip-feed an in-progress
	// segment.
	writeTimeout: #Duration

	// idleTimeout bounds a kept-alive connection between requests.
	idleTimeout: #Duration
}
