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

	// tls is absent on a listener that speaks plaintext, which is what a
	// CDN-fronted delivery origin and a control listener behind a management
	// proxy both want (MON-8 (a)). It is optional rather than defaulted so that
	// a document nobody wrote a tls block in renders without one — see #TLS.
	tls?: #TLS
}

// #TLS is MON-8's per-deployment choice, written as a disjunction discriminated
// on mode rather than as one struct with a flag in it: mode is what says which
// of the two sets of fields a block is about, and domains, email, challenge,
// storage and directory exist only under acme, so a static document cannot
// half-configure an ACME one.
//
// It hangs off #Listener and not off #ControlListener, so the public origin and
// the control listener each take it independently — a CDN-fronted origin
// terminating TLS at the CDN (mode (a), which is simply no tls block at all)
// while the control listener terminates its own is a normal deployment, not an
// exception. m3-contribution's ingest listeners take the same definition.
//
// Absent is not a third mode. "TLS everywhere" is not what MON-8 asks for: the
// common and often correct answer for a delivery origin behind a CDN is
// plaintext, so a listener with no tls block binds exactly as it did before this
// definition existed.
//
// What is *not* here is the part CUE would state as a hidden assertion — that
// static needs a cert and a key, and that acme needs neither. Every field below
// is optional for that reason: a required `cert: string` fails concreteness
// validation as "incomplete value string" before the loader runs at all, which
// names the field and then explains nothing. checkListeners states those rules
// in the operator's words instead, which is also why the acme branch accepts
// cert and keyRef: a shape the loader is supposed to speak about has to reach
// it.
#TLS: {
	// mode is the static-certificate mode: a certificate and a key this node
	// loads once, at bind, from a path and a reference the deployment already
	// manages (MON-8 (b)).
	mode: "static"

	// cert is a path to the certificate chain in PEM, leaf first. It is a path
	// and not a #SecretRef because a certificate is not a secret — it is the
	// half of the pair that is handed to every client that connects.
	cert?: string

	// keyRef points at the private key, and it is the whole #SecretRef rather
	// than the {file: ...} branch alone even though a key on disk is what
	// almost every deployment has. Narrowing it here would be the one change in
	// this file that prints a private key: a pasted PEM fails a single-branch
	// {file: =~"^/"} as an ordinary conflict, and the loader's generic
	// "invalid value %s (must be one of: ...)" interpolates the value — which
	// is, by construction, the key the operator has just pasted (OPS-5, DRM-8).
	// Against both branches the failure is recognisable as a #SecretRef one and
	// the message drops the value (see isSecretRef in load.go). A file-only
	// restriction, if it is ever wanted, belongs in checkListeners where it can
	// name the path and never the value.
	keyRef?: #SecretRef
} | {
	// mode is ACME: the node obtains and renews its own certificate for a
	// directly-internet-facing origin (MON-8 (c)). The schema accepts it here
	// and the loader refuses it until task #140 implements it — a document that
	// asks for ACME must not start a node that silently serves plaintext.
	mode: "acme"

	// domains is the set of names to obtain a certificate for; an empty list is
	// an ACME order with nothing in it.
	domains?: [...string] & [_, ...]

	// email is the ACME account contact — where the CA sends expiry warnings —
	// and checkListeners requires it. It is optional here for the reason every
	// field in this definition is: a required field fails concreteness
	// validation before the loader runs, and names the field without explaining
	// it. See checkTLS for why an absent contact is a refusal and not a
	// recommendation.
	email?: =~"^[^@[:space:]]+@[^@[:space:]]+$"

	// challenge is HTTP-01 only. DNS-01 needs a provider credential and a
	// provider API, which is a second decision and not this field's.
	challenge?: "http-01"

	// storage is where the account key and the issued certificates persist. It
	// is absolute for #SecretRef's reason — a relative path resolves against
	// whatever directory the process was started in — and it is required in
	// spirit rather than optional: a certificate that does not survive a
	// restart is a rate-limited CA reissuing on every deploy.
	storage?: =~"^/"

	// directory is the ACME directory URL, so a deployment can point at a
	// staging endpoint while it is working out its rate-limit budget.
	directory?: =~"^https://"

	// challengePort is the port this node answers the HTTP-01 challenge on,
	// and it is not the port the CA dials. Which port the CA dials is the CA's
	// choice, and a public one dials 80 (RFC 8555 fixes it for http-01), so
	// this field exists for the deployments where something in front forwards
	// 80 to a port a process without CAP_NET_BIND_SERVICE can actually take: a
	// container, a node running as a non-root user, a NAT. Unset is 80, which
	// is what a node holding the privilege wants.
	//
	// A private CA can be told to dial elsewhere — pebble takes an httpPort,
	// and the live lane pairs it with this field — so "the CA dials 80" is a
	// fact about the CA rather than an invariant of the protocol.
	challengePort?: int & >0 & <65536

	// trustedRoots is a PEM bundle of roots trusted when talking to directory,
	// and only then: it is not a second trust store for the node, which
	// fetches nothing else over TLS. It is here because an internal ACME CA —
	// step-ca, Caddy's own, a corporate issuer — presents a certificate no
	// public root signs, and the alternative is installing that root into the
	// machine's trust store, which is a far larger grant for the same result.
	// Unset is the platform's trust store, which is what a public CA wants.
	trustedRoots?: =~"^/"

	// cert and keyRef are accepted under acme so that checkListeners can say
	// they are unused here, in the operator's words, rather than CUE saying
	// "field not allowed" from inside a failed disjunction. keyRef keeps its
	// #SecretRef shape for the same reason it has it above: a pasted key must
	// fail as a #SecretRef failure, whichever mode it was pasted under.
	cert?:   string
	keyRef?: #SecretRef
}
