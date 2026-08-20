package demux

import "github.com/Eyevinn/fluxpackr/internal/demux/psi"

// DEMUX-2's table: a stream type, refined by its descriptor loop where the stream
// type alone is not enough.
//
// Detection is deliberately broader than support. An operator has to be able to
// learn what a feed contains even when this build cannot package it, so every
// entry below produces a name — and a named stream with no elementary parser
// registered for it alarms by construction rather than by a separate check.

// Kind is what a recognized stream is, as far as track mapping is concerned.
type Kind string

const (
	// KindVideo and KindAudio are the two kinds a declared track can have. The
	// strings are the schema's, so an operator's "kind: video" and this table
	// meet without a translation.
	KindVideo Kind = "video"
	KindAudio Kind = "audio"

	// KindData is everything a channel carries and this milestone does not map:
	// SCTE-35, teletext, DVB subtitles, SMPTE-2038 VANC. They are named in the
	// log once and otherwise untouched.
	KindData Kind = "data"
)

// stream types, as ISO 13818-1 and its registrations number them.
const (
	typeMPEG2Video   = 0x02
	typeMPEG1Audio   = 0x03
	typeMPEG2Audio   = 0x04
	typePrivateSect  = 0x05
	typePrivatePES   = 0x06
	typeAACADTS      = 0x0F
	typeAACLATM      = 0x11
	typeAVC          = 0x1B
	typeHEVC         = 0x24
	typeSCTE35       = 0x86
	typeSMPTE2038    = 0xC4
	typeAC3ATSC      = 0x81
	typeEAC3ATSC     = 0x87
	descriptorAC3    = 0x6A
	descriptorEAC3   = 0x7A
	descriptorTTX    = 0x56
	descriptorDVBSub = 0x59
)

// recognized is what a stream type resolved to.
type recognized struct {
	// Name is the operator-facing name, which is what a log line and an alarm
	// both say.
	Name string

	// Kind is how the stream maps onto declared tracks.
	Kind Kind

	// Codec is the codec identity a track carries when this stream feeds it, or
	// empty for a stream that is not a media track.
	Codec string
}

// codecs a parser is registered for. It is a separate list from the table below
// on purpose: adding a codec to detection is a table row, and adding it to support
// is a parser — and DEMUX-2's posture is that the first happens without the
// second.
const (
	codecAVC  = "avc"
	codecHEVC = "hevc"
	codecAAC  = "aac"
	codecAC3  = "ac3"
	codecEAC3 = "eac3"
	codecMP2  = "mp2"
)

// classify names a stream from its type and descriptor loop.
//
// AV1 and AC-4 are absent, and that is a statement rather than an omission: both
// are announced as private PES behind a registration descriptor's format
// identifier, and internal/demux/psi carries descriptor tags without their
// payloads. They therefore land in the unrecognized bucket, which alarms — the
// same outcome a named-but-unsupported codec gets, reached by a different route.
// ADR-0014 says the AV1-over-TS descriptor layout must be re-verified at coding
// time anyway, so guessing it here would be a table row nobody had checked.
func classify(streamType uint8, descriptors []psi.Descriptor) (recognized, bool) {
	switch streamType {
	case typeAVC:
		return recognized{Name: "AVC", Kind: KindVideo, Codec: codecAVC}, true
	case typeHEVC:
		return recognized{Name: "HEVC", Kind: KindVideo, Codec: codecHEVC}, true
	case typeMPEG2Video:
		return recognized{Name: "MPEG-2 video", Kind: KindVideo}, true
	case typeAACADTS:
		return recognized{Name: "AAC (ADTS)", Kind: KindAudio, Codec: codecAAC}, true
	case typeAACLATM:
		return recognized{Name: "AAC (LATM)", Kind: KindAudio, Codec: codecAAC}, true
	case typeMPEG1Audio, typeMPEG2Audio:
		return recognized{Name: "MPEG audio", Kind: KindAudio, Codec: codecMP2}, true
	case typeAC3ATSC:
		return recognized{Name: "AC-3", Kind: KindAudio, Codec: codecAC3}, true
	case typeEAC3ATSC:
		return recognized{Name: "E-AC-3", Kind: KindAudio, Codec: codecEAC3}, true
	case typeSCTE35:
		return recognized{Name: "SCTE-35", Kind: KindData}, true
	case typeSMPTE2038:
		return recognized{Name: "SMPTE-2038 VANC", Kind: KindData}, true
	case typePrivatePES, typePrivateSect:
		return classifyPrivate(descriptors)
	default:
		return recognized{}, false
	}
}

// classifyPrivate refines a private stream by its descriptor tags, which is the
// only thing that distinguishes AC-3 from a teletext page in DVB.
func classifyPrivate(descriptors []psi.Descriptor) (recognized, bool) {
	for _, descriptor := range descriptors {
		switch descriptor.Tag {
		case descriptorAC3:
			return recognized{Name: "AC-3", Kind: KindAudio, Codec: codecAC3}, true
		case descriptorEAC3:
			return recognized{Name: "E-AC-3", Kind: KindAudio, Codec: codecEAC3}, true
		case descriptorTTX:
			return recognized{Name: "teletext", Kind: KindData}, true
		case descriptorDVBSub:
			return recognized{Name: "DVB subtitles", Kind: KindData}, true
		}
	}
	return recognized{}, false
}
