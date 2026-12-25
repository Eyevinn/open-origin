// SEC-1 expressed as a type: a open-origin node has five listeners — a public
// delivery listener, a control listener, and the three optional contribution
// doors — and there is no way to write a configuration that gives any two of
// them one port on one interface. The loader refuses it (checkListenerPorts):
// the empty host is every interface and collides with any host on its port,
// the HTTP-01 solver of an ACME listener counts as a listener on its
// challengePort, and only the SRT door, which is UDP, may take a TCP
// listener's port number. /metrics and /api/* are mounted on control and only on
// control; the split is enforced in internal/output by binding a socket and an
// engine per listener and sharing no router between any two, and asserted from
// both sides: the two route-tree walks over the pair, the five pairwise-distinct
// addresses over a document that declares all five, and the negatives in each
// direction — no control or delivery route answerable on an ingest listener, and
// no ingest route answerable on the pair.
package schema

#Listeners: {
	// public is the delivery origin a CDN or player reaches. At M0 it binds with
	// no routes at all, so operators' probes, deployment manifests, and origin
	// configuration work unchanged from the first commit.
	public: #Listener

	// control carries /healthz, /readyz, /metrics and /api/*. It is the listener
	// an operator and a scrape target reach, and it is never public.
	control: #ControlListener

	// The three contribution doors (m3-contribution AD-4). Each is optional and
	// absent by default, which is what makes them additive: a document written
	// before they existed renders exactly as it did.
	//
	// They are node-level and not per-input because all three are *routed*: a
	// connection arrives at the node and says which channel and input it is for
	// — an SRT streamid, an RTMP app plus stream key, a URL path — so the
	// listener cannot belong to an input that does not exist until the
	// connection names it. What an input declares is the transport and the key
	// that routes to it (#Address); only SRT caller mode is outbound, and it
	// binds no listener at all.
	//
	// Each carries its own host and port, which is SEC-1 expressed the way this
	// file already expresses it: the bind address is a field of the door and not
	// a mode of another listener, and the loader refuses a door on the delivery
	// port or the control port, or on another door's, as it refuses the pair on
	// one (see the header).
	srt?:        #SRTListener
	rtmp?:       #RTMPListener
	cmafIngest?: #CMAFIngestListener

	// drainTimeout bounds graceful shutdown (NFR-13): on SIGTERM readiness fails
	// first, then the process has this long to finish in-flight responses. An
	// overrun is logged as its own outcome rather than as a silent exit.
	// The final seal of the open packs has a bound of its own (runbook section 13)
	// and can run past it.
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
	#Listener... // fields may follow (CUE v0.18); #ControlListener stays closed

	auth: #Auth
}

// #Auth is how the control listener is guarded.
//
// The cross-field rules — "bearer" needs a tokenRef, a tokenRef needs "bearer",
// and a non-loopback bind needs both — are not expressible here: the first two
// are relations between two fields of one struct, which CUE can only state as a
// hidden assertion that reports its own name instead of the operator's field,
// and the third is a rule over a parsed address. They live in the loader
// (checkListeners) and in the startup path (cmd/open-origin). What CUE holds is
// the part it holds well: the *shape* of the reference, which is what keeps a
// literal credential out of the document at all (OPS-5).
#Auth: {
	// mode is "none" or "bearer". "none" is only defensible on a loopback
	// address, and binding elsewhere without a token is a startup refusal
	// rather than a warning — see cmd/open-origin/serve.go.
	mode: *"none" | "bearer"

	// tokenRef points at the expected bearer token; it never carries it
	// (OPS-5). It is resolved once, at startup, so a request never reads an
	// environment variable or touches the filesystem.
	tokenRef?: #SecretRef
}

// #Listener is one bound socket. Every field here, and every field a door adds
// to it below, is read when the listener binds, which a node does once: a
// reload or a control transaction that changes one applies the rest of the
// document, logs a WARN naming the field as "takes effect on restart", and
// lists it under the answer's takes_effect_on_restart (#494). The same holds
// for #Auth's fields above. The exceptions are drainTimeout and
// #RTMPListener's streamKeyRef, which every applied generation reads again.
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

	// readTimeout bounds the whole request read. It is optional here only so
	// the SRT door can leave it unwritten (#2677): the public and control
	// listeners take it from defaults.cue, and the other doors default it.
	readTimeout?: #Duration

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
	// this file that prints a private key: the loader redacts every error at a
	// field this schema types #SecretRef (redactSecretRef in load.go), so a
	// field typed anything else reports a pasted PEM as CUE quotes it — which
	// is, by construction, the key the operator has just pasted (OPS-5, DRM-8).
	// A file-only restriction, if it is ever wanted, belongs in checkListeners
	// where it can name the path and never the value.
	keyRef?: #SecretRef
} | {
	// mode is ACME: the node obtains and renews its own certificate for a
	// directly-internet-facing origin (MON-8 (c)). The loader requires domains,
	// email and storage beside it (checkTLS), and internal/output obtains the
	// certificate at bind.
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


// #IngestDoor is what the three contribution doors share: where they bind, what
// they terminate, and what they bound. What differs between them is who they
// admit, which is the field each one adds below.
//
// It embeds #Listener, so a door takes the same host, port, timeouts and #TLS
// the delivery origin and the control plane take. Two consequences are worth
// stating rather than discovering:
//
//   - The timeouts are defaulted *here* and not in defaults.cue. A door
//     block is optional, and defaults.cue cannot default a field inside a block
//     that may be absent — so an operator who declares a door writes a port and
//     nothing else. The values are the delivery listener's, for the same
//     reasons stated there. readTimeout and idleTimeout are the exceptions, and
//     each door below defaults them rather than here: on the SRT and RTMP doors
//     idleTimeout is a clock on a peer that has stopped sending, and five
//     seconds is the right answer for that and the wrong one for an HTTP
//     connection between requests (#236); on the CMAF-Ingest door readTimeout
//     would cut a healthy chunked POST, so it defaults to "0s" there (#286), and
//     on the RTMP door it is "0s" for the reason the second bullet gives.
//     A default written here and narrowed there would be two defaults unifying
//     to none, which CUE reports as an incomplete value on a field the operator
//     never wrote.
//   - Two of the three doors are not HTTP, and they read the timeouts as
//     connection deadlines rather than as request ones. That is a deliberate
//     reuse of one vocabulary: an operator who has learnt what readTimeout
//     means on the origin has learnt what it means on a door. The mapping is
//     the closest knob each transport has, and a timeout with no such knob is
//     refused at load rather than carried (#285):
//
//	                     SRT                          RTMP
//	readHeaderTimeout    the wait for the first       connect, publish and the
//	                     payload after the handshake  routing decision
//	readTimeout          each payload after it        refused: idleTimeout is
//	                                                  already the read deadline
//	writeTimeout         refused: the door writes     each write once published
//	                     nothing to a peer
//	idleTimeout          the protocol's peer-idle     each read once published
//	                     timeout
#IngestDoor: {
	#Listener...

	// host defaults to every interface, as the delivery listener's does: a
	// contribution door exists to be reached from outside the node.
	host: string | *""

	readHeaderTimeout: #Duration | *"10s"
	writeTimeout:      #Duration | *"0s"

	// readTimeout and idleTimeout carry no default here; each door below sets
	// its own, or on SRT none. See the first bullet above.
	readTimeout?: #Duration
	idleTimeout: #Duration

	// limits are this door's own bounds (ING-12, m3-contribution AD-9). Per
	// door and not per node, because the three transports cost different
	// amounts per connection and a single number would have to be the smallest
	// of the three.
	limits: #DoorLimits
}

// #DoorLimits is the shared door limiter's bounds, and every one of them is
// zero by default, which means "no limit" rather than "refuse everything".
//
// That direction is chosen rather than inherited. A bound whose unset value
// refused every connection would make declaring a door a way to break it, and
// the door is the feature; a bound whose unset value admits everything makes
// the limiter something an operator turns on when they know their numbers. What
// keeps that honest is that the refusals are counted, so an operator can see
// what a bound would have refused before they set it.
//
// The bounds are read when the door binds, like the rest of #Listener's fields:
// a changed one takes effect on restart (#494).
#DoorLimits: {
	// connections is how many connections this door holds at once. It is the
	// bound that protects memory: each connection costs a demux session or a
	// parser and a buffer.
	connections: int & >=0 | *0

	// attemptsPerMinute is how often one source may try to connect. It is the
	// bound that protects the handshake, which is the expensive part of SRT and
	// of TLS — a source that reconnects in a loop costs far more than one that
	// stays connected.
	//
	// On the CMAF-Ingest door the loader refuses 1 (#514): that door takes one
	// request per track, and tracks whose first requests arrive together are
	// each charged, so a bound of 1 refuses the second track of every source.
	attemptsPerMinute: int & >=0 | *0

	// bytesPerSecond is how fast one source may deliver on average, measured
	// before the demux: a connection on SRT and RTMP, and on CMAF-Ingest every
	// request from one peer address to one publishing point with the accepted
	// credential, which share one budget (#492). It is the bound that protects
	// the parser: a source whose average exceeds it is either misconfigured or
	// hostile, and either way the cost lands on this node's CPU. On CMAF-Ingest
	// a source may deliver as much at once as the rate earns in the longest
	// segmentDuration any channel declares, and never less than one second's
	// worth, so an encoder that POSTs a whole segment at line rate is not
	// refused; the node sizes that from the document and re-sizes it on every
	// reload, and there is no field for it (#455). The streaming doors, SRT and
	// RTMP, allow one second's worth at once. The rate itself is read at bind
	// and takes effect on restart (#494); only that burst follows a reload.
	//
	// Size it per door against the encoder's peak rate (#794). A source over its
	// bucket is cut, not slowed, and a TCP door (RTMP, CMAF-Ingest) receives a
	// network pause's backlog at once. As a multiple k of the peak: on RTMP
	// k ≥ 1 + the longest pause to ride out, in seconds; on CMAF-Ingest
	// k ≥ the pause ÷ segmentDuration; on SRT, which never bursts, about 1.1.
	// A cut encoder usually exits rather than reconnecting.
	bytesPerSecond: int & >=0 | *0
}

// #SRTListener is the SRT door (ING-4): one UDP socket in listener mode, with
// every connection routed by its streamid.
//
// Its admission rule is a passphrase and not a token, because that is what the
// protocol has: SRT's encryption is AES with a pre-shared key, negotiated in the
// handshake, so refusing a connection and encrypting it are the same act. It is
// a #SecretRef or a schema error, exactly as tokenRef is above (OPS-5).
//
// A tls block on this door is a validation error and not a second layer. SRT
// carries its own encryption and terminates no TLS, so a tls block here would be
// a setting the node accepts and ignores — the failure mode this file's own
// #ControlListener comment refuses for auth on the public origin. The field
// reaches the loader rather than being removed from the shape, so the refusal is
// in the operator's words instead of CUE's "field not allowed".
#SRTListener: {
	#IngestDoor...

	// passphraseRef points at the pre-shared key every connection to this door
	// must present. Absent admits unencrypted connections, so the loader
	// accepts a door without one only where it binds loopback, or where every
	// listener-mode input routed through it declares a passphraseRef of its
	// own — #CMAFIngestListener's rule for auth "none", on the same Loopback
	// (#509, MON-10). A closed contribution VLAN wants the second: a key per
	// input, and none on the door.
	//
	// The door applies it once, at bind, so a changed reference takes effect on
	// restart (#494). It is also read for every generation a reload, a
	// transaction or a dry run brings. One that cannot be read or is outside
	// 10 to 79 bytes refuses a generation that adds or changes it, as it would
	// refuse a start (#608), and is a warning on one that leaves it as it was
	// (#648). The per-input keys are resolved again for every applied
	// generation (#450).
	passphraseRef?: #SecretRef

	// latency is the door's TSBPD delay: how long the receiver holds a packet
	// waiting for a retransmission before it gives up on it. It is the one
	// number an SRT deployment is actually tuned by, and it belongs here
	// because a connection arriving at this door has no #Address of its own to
	// read one off — the peer is learnt at connect.
	//
	// It is the **same field name and the same default** as #Address.latency
	// one file over, deliberately: the two are the same protocol knob on the
	// two directions a node can take a connection in, and an operator running
	// a listener door and a caller input should not have to learn that the
	// word means two things. Which one applies is which direction the
	// connection went — a caller-mode input dials with its address's value,
	// and everything arriving here takes this one, which is why the loader
	// refuses a latency written on a listener-mode input: gosrt negotiates a
	// connection's delay from the listener's own config, and its accept path
	// has no per-connection setting (#285). 120 ms is the protocol's own
	// default, and the loader bounds it positive for the reason
	// #Address.latency gives. It is the listener's config and is set at bind,
	// so a changed value takes effect on restart (#494).
	latency: #Duration | *"120ms"

	// readTimeout is how long an admitted connection may go without delivering
	// a payload, re-armed on every one. It is not idleTimeout's clock: the
	// peer-idle timeout is reset by *any* packet, and a live SRT peer sends
	// acknowledgements and keepalives whether or not it has media, so an
	// encoder whose capture has stalled keeps its connection alive through it
	// indefinitely. This is the clock that ends that one.
	//
	// It has no default, because the bound it wants is the channel's and not
	// the door's (#2677): absent, each connection takes the lossTimeout of the
	// channel its streamid routes it to, handed over at routing, so a stalled
	// capture is cut when its channel declares the input lost. Written, it
	// overrides that for every route on the door, and "0s" switches it off.
	readTimeout?: #Duration

	// idleTimeout is gosrt's peer-idle timeout: how long this door waits on a
	// peer that has sent nothing at all — not a payload, not a keepalive —
	// before it drops the connection. That is a peer whose process has frozen or
	// whose path has gone, and the default is gosrt's own five seconds, which is
	// the number the RTMP door's idleTimeout deliberately matches (#236). The
	// loader bounds it positive: gosrt arms it as a timer with no check, so
	// "0s" would drop every connection the instant it was made.
	idleTimeout: #Duration | *"5s"
}

// #RTMPListener is the Enhanced RTMP door (ING-5): a TCP socket this node
// accepts on, with each publish routed by its app and stream key.
//
// RTMPS is the same #TLS wrap every other listener takes — the accept loop is
// ours either way, and a tls block turns the socket into a TLS one before the
// RTMP handshake begins.
#RTMPListener: {
	#IngestDoor...

	// streamKeyRef is a door-level stream key: one key for every publish to
	// this node, for a deployment that would rather rotate one secret than one
	// per input. Absent leaves admission entirely to the per-input
	// #Address.streamKeyRef, which is the finer-grained answer and the one a
	// multi-tenant node wants. Unlike the rest of this door it is resolved
	// again for every applied generation, so a reload applies a changed one
	// (#456).
	//
	// Every input that takes this key holds the routing pair (its app, this
	// key), and the door routes a publish to the first input holding it. So
	// two inputs on it need an app each: two that share one, across channels
	// or as a channel's active and standby, are refused (#733). Give each its
	// own app or its own streamKeyRef.
	streamKeyRef?: #SecretRef

	// readTimeout is "0s" and the loader refuses any other value (#285). A TCP
	// connection has one read deadline, and idleTimeout below is it — re-armed
	// on every read — so a second value would either never fire or silently
	// replace the one an operator tunes.
	readTimeout: #Duration | *"0s"

	// idleTimeout is how long an admitted publisher may deliver nothing before
	// this door closes its connection (#236). It is the clock the other two
	// doors get from somewhere else — SRT from its own protocol, CMAF-Ingest
	// from the request this door has no equivalent of — and until it existed
	// this one had none at all: a publisher frozen on a full disk or a stalled
	// capture card was indistinguishable from a slow one for as long as its
	// process lived, and it held a connection slot the whole time. `connections`
	// is the only bound in front of that, and a source that wedges rather than
	// disconnects never reconnects, so `attemptsPerMinute` never sees it.
	//
	// It is an *idle* bound and not a bound on the publish: it is re-armed on
	// every read, so a publisher that keeps sending never approaches it however
	// long it stays connected.
	//
	// **Five seconds, which is deliberately the number SRT's library already
	// chose.** An Enhanced RTMP publisher sends continuously — a frame, an
	// audio packet, at worst an acknowledgement — so five seconds of nothing is
	// not a slow encoder, it is a stopped one; and the two doors that hold a
	// connection open for hours should not disagree about how long silence is
	// allowed to last. It is well inside any `filler.lossTimeout` an operator
	// would write, which is what makes the outage shorter rather than merely
	// the slot free: the loss is *reported* at this deadline instead of starved
	// into at the channel's.
	//
	// Raise it on a contribution path whose uplink stalls for seconds at a time
	// — the cost of reaping a publisher that was only slow is a reconnect and a
	// re-anchor. "0s" switches the clock off entirely and restores the
	// behaviour this door had before the field existed, which is the same
	// direction every bound under `limits` takes: zero is no bound, not no
	// patience. A reaping is logged and counted under
	// `open_origin_ingest_refusals_total{transport="ertmp",reason="idle"}`.
	idleTimeout: #Duration | *"5s"
}

// #CMAFIngestListener is the DASH-IF CMAF-Ingest Interface 1 door (ING-14): an
// HTTP door with one handler, routed by URL path.
//
// It is HTTP, so it takes #TLS and the four timeouts mean exactly what they mean
// on the delivery origin — with the one exception writeTimeout already
// documents: a long-running POST is read over the length of the stream, so
// readTimeout on this door bounds a connection an encoder intends to hold open
// for hours, and on this door it defaults to "0s" (#286).
//
// **Three of this door's timeouts sound alike and none of them is the other,
// so they are set out together once.** The first two are http.Server's and are
// about a *connection*; the third is this door's own and is about the *source*.
//
//	readTimeout        one request, measured from the instant it starts. On
//	                   this door a healthy chunked POST lasts as long as the
//	                   programme, so a positive value cuts a healthy encoder on
//	                   a timer (#237). It defaults to "0s"; a positive value
//	                   beside sourceIdleTimeout is refused (#1152).
//	idleTimeout        the gap between two requests on a kept-alive connection,
//	                   which is what a per-fragment encoder has between its
//	                   objects. It closes a connection nobody is using; it says
//	                   nothing about whether the input is delivering.
//	sourceIdleTimeout  the gap between two *fragments* of one track, wherever
//	                   it falls — inside an open POST or between two of them.
//	                   This is the one that reports an input gone, once every
//	                   track is past it, and it is what an operator reaching
//	                   for readTimeout on this door actually wanted.
#CMAFIngestListener: {
	#IngestDoor...

	// readTimeout is "0s" for the reason set out above: any positive value
	// cuts a healthy chunked POST on a timer (#237, #286).
	readTimeout: #Duration | *"0s"

	// sourceIdleTimeout is how long a track of a bound input may deliver
	// nothing before this door counts it idle; the input is reported gone when
	// every track is, and one idle track under a live one is left to the
	// channel's filler.lossTimeout alone (#1271). "0s" leaves the door with no
	// clock of its own, and the channel's filler.lossTimeout is then the only
	// one.
	//
	// It bounds the gap between *complete fragments*, per track, which is what
	// makes it the one clock both POST shapes are under: a chunked encoder goes
	// quiet inside an open request, and a per-fragment encoder — Interface 1
	// §6.2 item 3's own shape, and what ffmpeg's dash muxer sends — goes quiet
	// between two of them, with no open request to time out. Until #235 only
	// the first of those was ever noticed, so the normative shape's outage ran
	// the whole written-down lossTimeout out: measured 10.5 s against a 10 s
	// timeout, which is what connectionless UDP does.
	//
	// **Eight seconds, and the derivation matters more than the number.** The
	// floor is what a *healthy* encoder legitimately leaves between fragments:
	// §6.3 item 3 puts a CMAF fragment between about one and six seconds, so
	// anything at or below six would cut a conforming encoder on its own
	// cadence. Eight is that maximum plus a third of it, for jitter and for the
	// fragment this receiver has not finished reading. The ceiling is the
	// channel's own filler.lossTimeout, which defaults to 2·d — so on an
	// ordinary 2 s grid the channel still decides first and this bound changes
	// nothing, and it is the deployments that write down a long lossTimeout
	// that get a door-side clock out of it. Raise it above the longest fragment
	// your encoder produces; never set it below one.
	//
	// The door reads it at bind, so a changed value takes effect on restart
	// (#494).
	sourceIdleTimeout: #Duration | *"8s"

	auth: #IngestAuth

	// idleTimeout is net/http's bound on a kept-alive connection between
	// requests, which is what it means on the delivery origin and on the
	// control listener. It is defaulted here rather than on #IngestDoor only
	// because the RTMP door needed a different number for a different fact
	// (#236); the value is unchanged.
	idleTimeout: #Duration | *"120s"
}

// #IngestAuth is how the CMAF-Ingest door is guarded.
//
// Interface 1 names bearer and basic, and this declares both rather than
// picking: an encoder that can only do basic is common enough that refusing it
// would mean refusing the feature. "none" is here for the same reason it is on
// the control listener — a door on a closed network — and it is admitted on the
// same condition: the loader refuses it unless this door's host is a loopback
// address or "localhost". The empty host binds every interface, and any other
// name is not resolved, so neither proves a closed network (#364, MON-10).
//
// The credential is door-wide, so the door is single-tenant: any encoder that
// holds it may post to every channel's publishing point on the door (#558).
#IngestAuth: {
	// mode is "none", "bearer" or "basic".
	mode: *"none" | "bearer" | "basic"

	// credentialRef points at the expected bearer token, or at the
	// "user:password" a basic credential is compared against. It never carries
	// the value (OPS-5), and it is one field rather than two because the two
	// modes are exclusive and a second field would be a second thing to leave
	// half-set. It is resolved once, at bind, and mode is read there too, so a
	// change to either takes effect on restart (#494).
	credentialRef?: #SecretRef
}
