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

	// tracks are the elementary streams this input contributes to the channel's
	// one track set. Demuxed PIDs are matched to them by kind; an input carrying
	// two streams of one kind needs the pid selector to disambiguate.
	tracks: [...#Track] & [_, ...]
}

#Address: {
	// transport is declared, never sniffed. Guessing a framing from the first
	// datagram is a decision made on adversarial input (ING-12), and the operator
	// already knows which one they configured.
	transport: "udp" | "rtp"

	// host is the unicast listen address or the multicast group.
	host: string

	port: int & >=1 & <=65535

	// interface names the interface the IGMP join happens on (ING-3). On a host
	// with more than one route the default is usually the wrong one, so this is
	// how an operator says which.
	interface?: string

	// allowSources is an optional SSM or ACL allowlist. Anyone on the segment can
	// inject into a multicast group, so a source that can be named should be.
	allowSources?: [...string]
}

#Track: {
	// name is a storage-key component: it appears in every segment URL and every
	// store key for this track, so it is operator-chosen and stable and is never
	// derived from stream contents.
	//
	// One spelling is unavailable: a name ending in `-iframe` is refused, because
	// that is how the packager names the I-frame track it derives from every video
	// rendition (PKG-12), and two writers on one storage key is not a diagnosable
	// failure. The refusal lives in Go rather than here so the message can say
	// which track and why.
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
	// for a value to be used.
	//
	// The one exception is a channel that has never been fed, which has no stream
	// to discover anything from: the two fields below, with the channel's
	// frameRate, are what it synthesises a Configuration from until media arrives
	// (GEN-5). A declared codec is read there too, because slate is coded and
	// this build codes avc and aac.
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
}
