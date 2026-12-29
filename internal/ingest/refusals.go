package ingest

// The reasons more than one door refuses under. MON-12 wants one label for one
// fact, wherever it happens, so each is declared once, here, and no door spells
// its own; what only one door refuses is in that door's file, and the limiter's
// three are in limits.go. The `transport` label says which door met the fact.
const (
	// RefusedRepublish is a second connection for a route that already has one,
	// queued for its input or bound by it.
	// SRT declares no republish policy of its own (#Address), so the answer is
	// the conservative one MEDIA-2 defaults to: the incumbent keeps the input,
	// because a stolen streamid must not be able to take a live channel off
	// air.
	RefusedRepublish = "republish"

	// RefusedDraining is a new session (an SRT connection, an eRTMP publish, a
	// CMAF-Ingest source not already publishing) that arrived while the node
	// drains (NFR-13, SM3). The sessions already live are kept until the
	// channels finish; a new one is work no viewer will see, so its encoder is
	// told to go elsewhere. Every door answers it.
	RefusedDraining = "draining"

	// RefusedIdle is a source a door let go because it delivered nothing for the
	// door's idle bound (the eRTMP door's is listeners.rtmp.idleTimeout): a
	// wedged encoder rather than a rejected one (dev-236). It is counted under the same series as every other refusal
	// because what it records is the same fact — a connection a door will
	// not go on holding — and an operator watching for sources that wedge has
	// no other number to watch: a source that freezes rather than disconnects
	// never reconnects, so the attempt bound never sees it.
	//
	// The word is no transport's, in spelling or in meaning: "the peer stopped
	// sending and this node let go" is one fact wherever it happens.
	RefusedIdle = "idle"

	// RefusedInitUnpackageable is a codec this build packages, arriving with a
	// decoder configuration this build cannot turn into an init segment: one
	// carrying no parameter set at all, or one whose values internal/paramsets
	// refuses — an AudioSpecificConfig outside the audio this build packages
	// (channel_configuration 0 or above stereo, HE-AAC, a sampling frequency that
	// does not fit an mp4a sample entry), or a codec string or coded size it will
	// not answer for.
	//
	// It is a separate reason from RefusedUnsupportedCodec because it is a
	// different fact about the peer and a different fix: that one is a codec
	// this build has no packager for at all, and this one is a codec it
	// packages whose parameters it cannot put in a manifest. An operator who
	// sees this one looks at what their encoder puts in the sequence header; an
	// operator who sees the other one changes codec.
	//
	// **Both reasons are the whole package's and not one door's** (dev-180). An
	// eRTMP sequence header internal/paramsets refuses is this reason too, and
	// was RefusedUnsupportedCodec until dev-180 — so an operator counting either
	// label across doors was adding two different failures together. Which door
	// met the fact is on the `transport` label; the reason is the fact. The
	// absent-parameter-set shapes are this reason rather than the other
	// one for the same rule: a codec this build packages, carrying nothing it
	// can describe, is not a codec it cannot package.
	//
	// Nothing here separates "no parameter set" from "a parameter set out of
	// bounds", because the label is the class of refusal and the log line is
	// where the detail goes — the reader's own words travel into it unwrapped.
	//
	// An avcC or hvcC declaring NAL unit lengths other than 4 bytes is this
	// reason too (dev-408, refuseNALLengthSize): a conformant decoder configuration
	// this build cannot package, fixed on the encoder with the codec left alone.
	// It was fragment-malformed until then, by way of mp4ff's decoder.
	RefusedInitUnpackageable = "init-unpackageable"

	// RefusedUnsupportedCodec is a codec this build does not package, at any
	// door: a CMAF header whose sample entry names one, or an Enhanced RTMP
	// publisher that declares or sends one. The eRTMP door spelled it "fourcc"
	// until dev-180, after the field it reads it off — a transport's word for the
	// fact rather than the fact.
	RefusedUnsupportedCodec = "unsupported-codec"
)
