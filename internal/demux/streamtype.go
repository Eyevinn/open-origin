package demux

import "github.com/Eyevinn/open-origin/internal/demux/psi"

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

	// KindData is everything a channel carries and this package does not map to a
	// track. SCTE-35 sections ride on a mapped track's units (cue.go); teletext,
	// DVB subtitles and SMPTE-2038 VANC are named in the log once and otherwise
	// untouched.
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

	// descriptorRegistration is ISO 13818-1's registration_descriptor: four
	// bytes of SMPTE-RA format identifier, which is how a private PES stream
	// says what it carries. AV1's own TS carriage spec makes "AV01" mandatory
	// beside its video descriptor, and ETSI TS 103 190's TS annex uses "AC-4" —
	// both verified against ffmpeg's REGD table rather than assumed.
	descriptorRegistration = 0x05

	// descriptorDVBExtension is EN 300 468's extension_descriptor (0x7F): the
	// tag namespace ran out, so the first payload byte is a tag extension.
	// 0x15 is the AC-4 descriptor — the same pair ffmpeg's demuxer reads.
	descriptorDVBExtension = 0x7F
	extensionAC4           = 0x15
)

// registration-descriptor format identifiers, four ASCII bytes each.
const (
	formatAV1  = "AV01"
	formatAC4  = "AC-4"
	formatAC3  = "AC-3"
	formatEAC3 = "EAC3"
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
	codecAV1  = "av1"
	codecAAC  = "aac"
	codecAC3  = "ac3"
	codecEAC3 = "eac3"
	codecAC4  = "ac4"
	codecMP2  = "mp2"
)

// classify names a stream from its type and descriptor loop.
//
// AV1 and AC-4 are named from descriptor payloads rather than stream types,
// because that is where the formats put their identity — both ride stream type
// 0x06. The assignments were re-verified at coding time, as ADR-0014 asks: the
// AV1-in-TS spec (AOM, "Carriage of AV1 in MPEG-2 TS") makes a registration
// descriptor with "AV01" mandatory beside its own video descriptor, and AC-4
// (ETSI TS 103 190 annex on TS carriage, EN 300 468) arrives behind either an
// "AC-4" registration or the DVB extension descriptor's 0x15 tag extension —
// the same three signals ffmpeg's demuxer reads. Both resolve to a codec no
// parser is registered for, so a track mapped onto one alarms by name
// (DEMUX-2's detected-and-alarmed posture) instead of falling into the
// unrecognized bucket as "stream type 0x06". One caution the AOM spec forces:
// ffmpeg's own TS muxer writes AV1 as a bare 0x06 with no descriptors at all
// (measured on 9.0.1), and an undecorated private stream is genuinely
// unidentifiable from PSI — that one still lands unrecognized, which still
// alarms, just without the name.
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

// classifyPrivate refines a private stream by its descriptor loop, which is the
// only thing that distinguishes AC-3 from a teletext page in DVB — and, since
// both formats chose stream type 0x06, the only thing that names AV1 or AC-4 at
// all.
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
		case descriptorRegistration:
			if what, named := classifyRegistration(descriptor.Payload); named {
				return what, true
			}
		case descriptorDVBExtension:
			// The tag extension is the payload's first byte (EN 300 468). An
			// empty extension descriptor is malformed and names nothing.
			if len(descriptor.Payload) > 0 && descriptor.Payload[0] == extensionAC4 {
				return recognized{Name: "AC-4", Kind: KindAudio, Codec: codecAC4}, true
			}
		}
	}
	return recognized{}, false
}

// classifyRegistration names a private stream from a registration descriptor's
// four-byte format identifier. Unknown identifiers name nothing, so the loop
// above keeps looking — a feed may carry a vendor registration beside the
// descriptor that actually identifies the codec.
func classifyRegistration(payload []byte) (recognized, bool) {
	if len(payload) < 4 {
		return recognized{}, false
	}
	switch string(payload[:4]) {
	case formatAV1:
		return recognized{Name: "AV1", Kind: KindVideo, Codec: codecAV1}, true
	case formatAC4:
		return recognized{Name: "AC-4", Kind: KindAudio, Codec: codecAC4}, true
	case formatAC3:
		return recognized{Name: "AC-3", Kind: KindAudio, Codec: codecAC3}, true
	case formatEAC3:
		return recognized{Name: "E-AC-3", Kind: KindAudio, Codec: codecEAC3}, true
	default:
		return recognized{}, false
	}
}
