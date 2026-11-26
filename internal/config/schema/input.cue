// An input is one single-program transport stream and the tracks it carries
// (ADR-0012). A channel binds N of them, which is how a pre-encoded ABR ladder
// arrives: one SPTS per video rendition, audio on its own or muxed with one of
// them.
//
// Addresses are structured fields and never URL strings. A URL collapses
// everything into one opaque leaf CUE cannot constrain, so a typo'd query key
// validates fine and fails at runtime — exactly the failure mode a closed schema
// exists to prevent.
package schema

#Input: {
	address: #Address

	// role is which half of a hot/standby pair this input is (ING-13,
	// m3-contribution AD-5). An "active" input carries the channel; a "standby"
	// is connected, demuxed and metered continuously and its units are
	// discarded until the arbiter switches to it, so a failover is a decision
	// and not a connection setup.
	//
	// Hot/standby only. Two actives carrying one piece of content is hot/hot —
	// a per-unit arbitration between two live feeds, with the sequence-number
	// and timestamp reconciliation that implies — and that is ING-7, not this.
	// The pairing itself is not stateable here: "a standby's track names must
	// match exactly one active input's, and the whole video track set" is a
	// relation between two inputs, which CUE cannot compare at all, so the
	// loader refuses every other pairing in the operator's words
	// (checkTrackNames).
	//
	// The default is "active", which is what makes this field invisible to
	// every document that does not use it: a channel with no role anywhere is
	// N actives, which is the pre-existing meaning of N inputs.
	role: *"active" | "standby"

	// tracks are the elementary streams this input contributes to the channel's
	// one track set. Demuxed PIDs are matched to them by kind; an input carrying
	// two streams of one kind needs the pid selector to disambiguate.
	tracks: [...#Track] & [_, ...]
}

// #Address is where an input is read from, as a disjunction discriminated on
// transport rather than as one struct with every transport's fields in it.
//
// The discrimination is the point, and it is the same shape #TLS uses for the
// same reason: transport is what says which set of fields a block is about, and
// a field that belongs to another transport is then a validation error rather
// than a setting the node accepts and ignores. A multicast group with a stream
// key, an SRT caller with an allowSources list, an eRTMP publish with a port —
// each of those is a document somebody wrote in the belief that it did
// something.
//
// transport is declared and never sniffed. Guessing a framing from the first
// datagram is a decision made on adversarial input (ING-12), and the operator
// already knows which one they configured.
//
// **Every transport here has a reader in this build.** SRT, Enhanced RTMP,
// CMAF-Ingest and hls-pull were declarable before theirs existed and were
// refused at load, by name, until each registered one — the same rule the
// anchor-source hierarchy has followed since M1, and what made those tasks
// Go-only. All six register a constructor now (each transport's own file in
// internal/ingest); hls-pull's is #1248's.
#Address: {
	// A transport-stream feed over plain UDP or RTP, unicast or multicast
	// (ING-1, ING-2, ING-3). These two share every field, which is why they
	// share a branch: the difference between them is the framing on the wire
	// and nothing about how the input is addressed.
	transport: "udp" | "rtp"

	// host is the unicast listen address or the multicast group, as an IP
	// literal: the socket resolves no name, so the loader refuses one
	// (checkRouting).
	host: string

	port: int & >=1 & <=65535

	// interface names the interface the IGMP join happens on (ING-3). On a host
	// with more than one route the default is usually the wrong one, so this is
	// how an operator says which. It belongs to a multicast group alone, and
	// the loader refuses it on a unicast host (checkAddresses): a unicast input
	// joins nothing, and host already names the address it receives on.
	interface?: string

	// allowSources is an optional source allowlist.
	//
	// On every host it is a comparison the read makes (#826): a datagram from
	// an address the list does not name is dropped and counted as a drop on the
	// ts-ingest edge, never on ingest-demux (#827). The socket is IPv4, so each
	// entry is an exact IPv4 address; on a unicast host with or without a port the comparison
	// ignores, parsed as an SRT listener's are. The loader refuses an IPv6
	// address, a prefix or a host name (checkAddresses). Without it, anyone who can reach a unicast port feeds
	// the channel, and the node warns at startup and on a reload when that port
	// is off loopback.
	//
	// On a multicast group it is also the source-specific join (SSM): the
	// kernel filters senders on the group. Anyone on the segment can inject
	// into a group, so a source that can be named should be. Each entry is a
	// join, so it is an exact address with no port, and the loader refuses any
	// other (checkAddresses, #513). The read's comparison still applies there,
	// because the group's port is bound on every interface and a unicast
	// datagram to the host on that port arrives past the join.
	//
	// Either way it stops a mistaken or scanning sender, not a spoofing one: a
	// datagram's source address is whatever its sender wrote, so a sender who
	// knows the encoder's address passes. Nor does it stop a flood: the kernel
	// queues a datagram in the input's one receive buffer before the read
	// filters it, so a flooding sender can starve the encoder's datagrams.
	allowSources?: [...string]
} | {
	// SRT (ING-4). The only transport with two directions, which is why mode is
	// required and not defaulted: an operator who does not say is an operator
	// who has not decided which end dials, and the two are opposite deployments.
	transport: "srt"

	// mode is which end connects. "listener" waits on listeners.srt, which is
	// node-level, and routes by streamid; "caller" dials out from this node and
	// therefore needs a host and a port of its own.
	mode: "listener" | "caller"

	// host and port are the peer, and they are the caller's alone: a listener
	// input has no address until a connection arrives, and the socket it would
	// arrive on belongs to listeners.srt. They are optional here rather than in
	// a fourth branch because "a caller needs a peer" is a relation between two
	// fields, which CUE can only state as a hidden assertion that reports its
	// own name — so the loader states it in the operator's words.
	host?: string
	port?: int & >=1 & <=65535

	// latency is SRT's TSBPD delay: how long the receiver holds a packet
	// waiting for a retransmission before it gives up on it. It is the one
	// number an SRT deployment is actually tuned by, and 120 ms is the
	// protocol's own default — about four times a typical contribution RTT,
	// which is the rule of thumb the reference implementation documents.
	//
	// The loader bounds it positive (see checkDurations): gosrt reads a zero
	// as its own default, so "0s" would not mean what it says.
	//
	// It is a caller's alone, and defaulted only there. A listener-mode
	// connection negotiates listeners.srt.latency, because gosrt's accept path
	// has no per-connection setting, so the loader refuses one written on a
	// listener input (checkRouting) rather than carrying a delay nothing applies
	// — and a default here would put one in every listener input's effective
	// document.
	latency?: #Duration
	if mode == "caller" {
		latency: #Duration | *"120ms"
	}

	// streamid is the routing key a listener-mode connection presents, and the
	// one a caller sends. It is matched exactly: a prefix match would let one
	// input claim another's feed.
	//
	// On a listener input it must be this input's own <channel>/<input>, bare
	// or as the resource of SRT's access-control form ("#!::r=<channel>/<input>"),
	// because the door routes a connection by the route its streamid parses to
	// and the input registers its own. The loader refuses any other value and
	// names the one expected (checkRouting, #505). The door splits the route at
	// its one '/', so a listener input whose name, or whose channel's, holds a
	// '/' is refused for the name: no streamid reaches it (#616). A caller's
	// streamid is what the peer it dials expects, so it stays free text.
	streamid?: string

	// passphraseRef is this input's own pre-shared key, for a caller dialling a
	// peer that expects one, or a listener input that wants a key of its own
	// rather than the door's. It never carries the value (OPS-5).
	passphraseRef?: #SecretRef

	// allowSources is a peer-address allowlist, and it is the **same field
	// name** as the udp branch's above meaning a different mechanism — which
	// is deliberate reuse and not an accident, so it is worth stating here
	// rather than leaving to be discovered.
	//
	// On a multicast group it is a source-specific join and the *kernel*
	// filters senders; on a unicast udp or rtp host it is a comparison the
	// read makes per datagram. On an SRT listener there is no join to make —
	// the door is one UDP socket the node binds — so it is a comparison *this
	// process* makes in the accept path, before a connection is admitted and
	// before a payload byte is read.
	//
	// Its entries are exact addresses; no prefixes. Each is an IP address,
	// with or without a port and IPv6 bracketed or not, and the accept path
	// compares it parsed with the peer's, so two spellings of one address
	// match (#513). A CIDR prefix or a host name would match no peer at all,
	// so the loader refuses one by entry (checkRouting).
	//
	// It belongs to listener mode alone. A caller has one peer, the one it
	// dials, so an allowlist on a caller would be a list of addresses nothing
	// compares anything against; the loader refuses that in the operator's
	// words (checkRouting) rather than this file refusing it as "field not
	// allowed" from inside a failed disjunction — the same bargain host and
	// port above are on.
	allowSources?: [...string]
} | {
	// Enhanced RTMP v2 (ING-5). The publisher dials this node, so there is no
	// address here at all: what an input declares is the pair a publish is
	// routed by.
	transport: "ertmp"

	// app is the RTMP application name — the first half of the routing key, and
	// the half that is not a secret.
	app: string

	// streamKeyRef is the second half, and it is a #SecretRef and not a string
	// because a stream key is a bearer credential: whoever has it can publish
	// to this channel. A literal here is a validation error whose message drops
	// the value (OPS-5, and redactSecretRef in load.go).
	//
	// Absent takes listeners.rtmp.streamKeyRef, the door-wide key, and the
	// loader refuses an input with neither (checkChannels): a publish no key
	// could ever match is a channel nothing can feed.
	//
	// The pair, app and key, routes a publish to one input, so two inputs that
	// share an app need keys of their own (#733). The door sends a publish to
	// the first input holding its pair and never reaches the second, so two
	// such inputs are refused: at load when their keys are read from one
	// reference (both on the door-wide key, or one #SecretRef written twice).
	// Two references that hold one value are refused by a start, and by a
	// reload, a transaction or a dry run whose edit makes the pair; one that
	// comes from values rotated behind unchanged references is applied with a
	// warning that the next start will refuse it. Give each its own app or its
	// own streamKeyRef.
	streamKeyRef?: #SecretRef

	// republish is what happens when a second publisher arrives with the same
	// app and stream key while the first is live. "refuse" keeps the incumbent,
	// which is what a contribution feed with one encoder wants; "replace" hands
	// the channel over and emits a republish event, which is what an operator
	// switching encoders by hand wants. The default is the conservative one: a
	// stolen stream key must not be able to take a live channel off air.
	republish: *"refuse" | "replace"
} | {
	// DASH-IF CMAF-Ingest Interface 1 (ING-14). The encoder POSTs to a path on
	// listeners.cmafIngest, so the path is the whole of the address.
	transport: "cmaf-ingest"

	// path is the URL path prefix this input receives on. It is matched as a
	// prefix and not exactly, because Interface 1 appends the track and the
	// fragment to it — which is also why two inputs whose paths are prefixes of
	// one another is a load-time refusal rather than a race.
	path: string
} | {
	// HLS pull (ING-15, ADR-0015): the one input the node pulls rather than is
	// pushed. It reads an origin's master playlist, binds each declared track to
	// a rendition by its own rendition field (#Track), and fetches the media
	// playlists and CMAF segments behind them.
	transport: "hls-pull"

	// url is the master playlist, as an absolute http or https URL with no
	// user or password in it; the loader refuses any other (checkPull).
	url: string

	// maxBandwidth caps the video renditions pulled, in b/s against each
	// rendition's BANDWIDTH: a declared video track whose rendition is over it
	// is not pulled. Unset, every declared track is, and the ladder's disk cost
	// is segdirQuota's to bound.
	maxBandwidth?: int & >0

	// allowHosts are the hosts besides the master playlist's own that a
	// playlist may send a request to, each matched on the master's scheme at any
	// port. A request or a redirect hop to any other host is refused. Each entry
	// is a bare host name, a domain with one leading dot (".example.com"), which
	// admits its subdomains and not example.com itself, or an IPv6 literal in
	// brackets ("[::1]") matched against the URL's host without them: the loader
	// refuses one with a scheme, a port, a path or a wildcard, and an
	// unbracketed IPv6 literal (checkPull).
	allowHosts?: [...string]
}

#Track: {
	// name is a storage-key component: it appears in every segment URL and every
	// store key for this track, so it is operator-chosen and stable and is never
	// derived from stream contents.
	//
	// Two spellings are unavailable: a name ending in `-iframe` is refused, because
	// that is how the packager names the I-frame track it derives from every video
	// rendition (PKG-12), and two writers on one storage key is not a diagnosable
	// failure; a name ending in `-thumbs`, the thumbnail track's (ADR-0010), is
	// refused for the same reason. The refusal lives in Go rather than here so the
	// message can say which track and why.
	name: string & !=""

	// kind is how demuxed PIDs map onto declared tracks.
	kind: "video" | "audio"

	// bandwidth is the one manifest-required value the stream does not state
	// deterministically. A PCR-derived measurement differs run to run and node to
	// node, which fights byte-identical manifests — and whoever built the ladder
	// knows its bitrates.
	bandwidth: int & >0

	// language is the RFC 5646 tag for what this track carries — LANGUAGE on an
	// HLS EXT-X-MEDIA, @lang on a DASH AdaptationSet. It is optional in both
	// protocols and optional here, and an unset one is rendered by being absent:
	// no manifest carries a placeholder for it. That is not a style choice. This
	// field exists because "und" was written into every audio rendition as a
	// stand-in for a fact nobody had, and Apple's mediastreamvalidator refuses it
	// as an unrecognized primary subtag — so the placeholder failed conformance
	// where saying nothing would have passed.
	//
	// The constraint is syntax and not vocabulary. A well-formed tag is a 2- or
	// 3-letter primary subtag with any number of alphanumeric subtags after it,
	// which admits "sv", "en-US", "es-419" and "zh-Hant-CN" and refuses "en_US",
	// "e" and "english". It deliberately does not check the tag against the IANA
	// registry, which this build does not carry: "zz" passes. Refusing a value a
	// client would have accepted is its own failure, and the client is the one
	// with the registry — so the rule is to catch what is provably not a tag and
	// pass on everything else.
	language?: string & =~"^[A-Za-z]{2,3}(-[A-Za-z0-9]{1,8})*$"

	// pid disambiguates two streams of one kind within one input. Without it, an
	// input carrying two video streams is a mismatch that is alarmed rather than
	// guessed at: PIDs are encoder-assigned plumbing, and a PMT remap is a stream
	// event the demux must tolerate rather than a config error.
	pid?: int & >=0 & <=8191

	// codec is an optional expectation, validated and never required. Codec,
	// resolution and framerate are always discovered — a Configuration is what the
	// stream said it was — so declaring one asks for a mismatch to be alarmed, not
	// for a value to be used (eRTMP excepted: it takes the declared codec at its
	// word and raises no alarm, #1887).
	//
	// The one exception is a channel that has never been fed, which has no stream
	// to discover anything from: the two fields below, with the channel's
	// frameRate, are what it synthesises a Configuration from until media arrives
	// (GEN-5). A declared codec is read there too, because slate is coded and
	// this build codes avc and aac. It is also read at load, where a track
	// declared ac3 is counted at AC-3's frame by the rate-naming bound on a
	// millisecond clock (rate-naming-past-held, #1873). eRTMP raises no
	// codec-mismatch alarm: it takes the declared codec at its word (accepted
	// limit, #1887), so a track declared ac3 that carries AAC is counted low.
	codec?: "avc" | "hevc" | "aac" | "ac3" | "eac3"

	// resolution is a video track's coded size, as "WIDTHxHEIGHT". It is the
	// per-rendition half of the channel's frameRate: declared together, the two
	// are what a cold start synthesises this rendition's parameter sets from, and
	// declared apart they are a validation error rather than a channel that goes
	// on air knowing half a format.
	resolution?: string & =~"^[1-9][0-9]*x[1-9][0-9]*$"

	// channels is an audio track's channel count, and is the audio half of the
	// same declaration. One and two are the layouts this build fills: a
	// multichannel layout is a different element sequence in the silence frame
	// rather than a longer one (GEN-3), so it is a committed asset and a case in
	// internal/slate rather than a wider bound here.
	channels?: int & >=1 & <=2

	// rendition binds a track of an hls-pull input to the rendition whose URI
	// contains this substring (ADR-0015). The loader requires it there and
	// refuses it on any other transport, which binds its tracks otherwise. A
	// substring that matches no rendition, or two, is refused at the first
	// playlist read.
	rendition?: string & !=""

	// reference marks the video track whose IDR alone opens an Interval and moves
	// the channel's timing anchor (TIME-8). Unset on every track, the reference is
	// the first video track the channel declares, its inputs in name order, which
	// a rename can move. The loader refuses it on more than one track and on an
	// audio track. Setting or moving it is a new Configuration.
	reference?: bool
}
