// SEC-1 expressed as a type: a fluxpackr node has a public delivery listener and
// a control listener, and there is no way to write a configuration that gives
// them one port. /metrics and /api/* are mounted on control and only on control;
// the split is enforced in internal/output by handing each server its own
// handler, and asserted by a negative test.
package schema

#Listeners: {
	// public is the delivery origin a CDN or player reaches. At M0 it binds with
	// no routes at all, so operators' probes, deployment manifests, and origin
	// configuration work unchanged from the first commit.
	public: #Listener

	// control carries /healthz, /readyz, /metrics and /api/*. It is the listener
	// an operator and a scrape target reach, and it is never public.
	control: #ControlListener

	// drainTimeout bounds graceful shutdown (NFR-13): on SIGTERM readiness fails
	// first, then the process has this long to finish in-flight responses. An
	// overrun is logged as its own outcome rather than as a silent exit.
	//
	// Non-positive would hand context.WithTimeout a deadline that has already
	// passed, so every shutdown would report the overrun NFR-13 exists to make
	// exceptional; the loader bounds it (see checkDurations).
	drainTimeout: #Duration
}

// #ControlListener is the control listener: an ordinary listener plus the
// credential that guards it (MON-10). auth is declared here and not on
// #Listener so that the split SEC-1 draws is also a type distinction — a
// document that puts an auth block on the public origin is a validation error
// ("field not allowed") rather than a setting the node accepts and ignores.
//
// Separation is not authentication. SEC-1 keeps /metrics and the effective
// configuration off the public port; it says nothing about who may reach the
// control port, and the effective configuration is the most sensitive document
// the node holds.
#ControlListener: {
	#Listener

	auth: #Auth
}

// #Auth is how the control listener is guarded.
//
// The cross-field rules — "bearer" needs a tokenRef, a tokenRef needs "bearer",
// and a non-loopback bind needs both — are not expressible here: the first two
// are relations between two fields of one struct, which CUE can only state as a
// hidden assertion that reports its own name instead of the operator's field,
// and the third is a rule over a parsed address. They live in the loader
// (checkListeners) and in the startup path (cmd/fluxpackr). What CUE holds is
// the part it holds well: the *shape* of the reference, which is what keeps a
// literal credential out of the document at all (OPS-5).
#Auth: {
	// mode is "none" or "bearer". "none" is only defensible on a loopback
	// address, and binding elsewhere without a token is a startup refusal
	// rather than a warning — see cmd/fluxpackr/serve.go.
	mode: *"none" | "bearer"

	// tokenRef points at the expected bearer token; it never carries it
	// (OPS-5). It is resolved once, at startup, so a request never reads an
	// environment variable or touches the filesystem.
	tokenRef?: #SecretRef
}

#Listener: {
	// host is the interface to bind. The empty string binds every interface,
	// which is the container default; a single-homed deployment names one.
	host: string

	port: int & >=1 & <=65535

	// readHeaderTimeout bounds how long a client may take to send its headers.
	// It is the one timeout that must be non-zero on a public listener: it is
	// what closes a Slowloris connection (SEC, abuse protection).
	//
	// That is a promise, so the loader asserts it rather than stating it (see
	// checkDurations). Zero inherits readTimeout and negative disables the
	// header deadline outright — net/http reads a negative value as "no
	// timeout" even when readTimeout is set, so the one field that closes a
	// Slowloris connection would be the one field able to switch its
	// neighbour off.
	readHeaderTimeout: #Duration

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
