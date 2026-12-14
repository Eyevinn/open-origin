package paramsets

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/mp4ff/sei"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This is the parse half of the mp4ff wrap, and the wrapping is deliberate: an
// mp4ff type never leaves this package (NFR-10). The floor is v0.61.0. What
// crosses in is api.ParamSets — raw records plus a CodecID — and what crosses
// out is strings, integers and the records themselves, which is why the v0.52 to
// v0.55 rename of sei.CEA608 to sei.CTA608 could not have broken anything
// outside this file or internal/packager's init.go, the mux half.
//
// Colour and HDR are the same rule one codec generation later. The colour a
// stream declares reaches this package as a VUI mp4ff parsed and as SEI messages
// mp4ff decoded, and it leaves as two structs of this repository's own integers
// — so internal/packager writes the boxes from numbers, and neither
// internal/slate nor internal/preview ever holds a sei.MasteringDisplay-
// ColourVolumeSEI. It is also the one place in the wrap that reads a bitstream
// mp4ff would read unboundedly; see eachSEIMessage.
//
// The v0.56.0 bump is that rule seen from the other end. It bounded four
// allocations a malformed bitstream could ask for — one of them behind the
// avc.ParseSPSNALUnit call below, the other three in code paths this file never
// reaches — so it changed what a hostile record does inside the wrap and nothing
// about what a caller of this file sees. That is the property the wrap is for: a
// bump is checked in two files against a handful of returned values, rather than
// everywhere an mp4ff type could have spread to.

// TrackKind says which media a declared track carries. It decides the handler and
// the descriptor an init segment gets, and it comes from the operator's
// declaration rather than from a stream sniff: a TrackID is a storage-key
// component, so its mapping cannot be discovered (MEDIA-1).
type TrackKind string

const (
	// KindVideo is a video rendition.
	KindVideo TrackKind = "video"

	// KindAudio is an audio track.
	KindAudio TrackKind = "audio"
)

// KindOf is the kind a codec identity implies.
//
// It lives here rather than in a renderer because "AAC is audio" is a fact about
// the codec, and this is the package that owns codec identity. Both manifest
// renderers group tracks by it — internal/dash into AdaptationSets, internal/hls
// into a variant ladder and a rendition group — and two copies of the mapping
// would be two lists to keep equal by eye, which is exactly how one protocol ends
// up describing a track the other one does not.
//
// Anything that is not a known audio codec is video, which is deliberate rather
// than lazy: a codec this package cannot describe is refused by name when its
// codec string is asked for, and internal/packager refuses it again by name when
// its descriptor is built. Both refusals name the track and the codec. A third
// kind here would only move them somewhere they can say less.
func KindOf(sets api.ParamSets) TrackKind {
	switch sets.Codec {
	case api.CodecAAC, api.CodecAC3, api.CodecEAC3:
		return KindAudio
	default:
		return KindVideo
	}
}

// MaxRecord is the longest parameter-set record (a VPS, SPS or PPS) an init can
// carry: avcC and hvcC write each one's length in 16 bits (ISO/IEC 14496-15
// 5.3.3.1, 8.3.3.1), and mp4ff writes it as uint16(len), so a longer record
// would leave an init whose decoder configuration misstates it, silently. It is
// the one bound a parameter set is held to on every path that opens an epoch,
// whatever carried it (#2677).
const MaxRecord = 1<<16 - 1

// SplitAVC sorts the epoch's records into SPS and PPS by NAL unit type.
//
// The records arrive in the order the bitstream carried them and the order is
// preserved within each kind, so the avcC internal/packager produces from them is
// a function of the bitstream rather than of a map iteration (HA-4).
func SplitAVC(records [][]byte) (sps, pps [][]byte, err error) {
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		switch avc.GetNaluType(record[0]) {
		case avc.NALU_SPS:
			sps = append(sps, record)
		case avc.NALU_PPS:
			pps = append(pps, record)
		default:
			// Everything else is skipped here, which is not the same as being
			// ignored: an epoch's records also carry the mastering-display and
			// content-light-level SEI (DEMUX-13), and those describe the init
			// without belonging in the decoder configuration. HDRMetadata reads
			// them; this splitter feeds the avcC, and an avcC holds parameter
			// sets and nothing else (ISO/IEC 14496-15 5.3.3.1).
			continue
		}
	}

	if len(sps) == 0 {
		return nil, nil, errors.New("an avc track needs at least one SPS record")
	}
	if len(pps) == 0 {
		return nil, nil, errors.New("an avc track needs at least one PPS record")
	}
	return sps, pps, nil
}

// SplitHEVC sorts the epoch's records into VPS, SPS and PPS by NAL unit type,
// preserving bitstream order within each kind for SplitAVC's reason: the hvcC is
// a function of the bitstream, not of a map walk (HA-4).
//
// Not hevc.GetParameterSetsFromByteStream, which sounds like this and is not. It
// reads an annex-B byte stream rather than the records internal/demux has
// already framed, and it emits a set only when it reaches the *next* start code
// (hevc/annexb.go:9-31 at v0.56.0), so a byte stream that ends in a parameter
// set loses that set with no error. Sorting records that arrive already framed
// cannot lose one, which is part of why the split lives on this side of the wrap
// rather than being delegated across it.
func SplitHEVC(records [][]byte) (vps, sps, pps [][]byte, err error) {
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		switch hevc.GetNaluType(record[0]) {
		case hevc.NALU_VPS:
			vps = append(vps, record)
		case hevc.NALU_SPS:
			sps = append(sps, record)
		case hevc.NALU_PPS:
			pps = append(pps, record)
		default:
			// Everything else is skipped here, which is not the same as being
			// ignored: an epoch's records also carry the mastering-display and
			// content-light-level SEI (DEMUX-13), and those describe the init
			// without belonging in the decoder configuration. HDRMetadata reads
			// them; this splitter feeds the hvcC, and an hvcC holds parameter
			// sets and nothing else (ISO/IEC 14496-15 8.3.3.1).
			continue
		}
	}

	if len(vps) == 0 {
		return nil, nil, nil, errors.New("an hevc track needs at least one VPS record")
	}
	if len(sps) == 0 {
		return nil, nil, nil, errors.New("an hevc track needs at least one SPS record")
	}
	if len(pps) == 0 {
		return nil, nil, nil, errors.New("an hevc track needs at least one PPS record")
	}
	return vps, sps, pps, nil
}

// VideoDimensions reports the coded picture size an SPS declares. It is here
// rather than in internal/dash because this is the package that owns the codec
// parsers, and a renderer must not learn what an SPS is. It dispatches on the
// codec identity the way internal/packager's describeVideo does, and refuses
// anything it cannot describe by name — which is how an AV1 track is stopped at
// the manifest with a sentence rather than rendered with numbers nobody parsed.
//
// Every number it returns has been through boundedDimensions, and that is a
// contract of this function rather than a detail of it: the records it reads are
// the ones internal/demux captured off the wire, so the two integers below are
// attacker-influenced, and they reach the MPD's @width, @height and @bandwidth,
// the HLS RESOLUTION attribute, and internal/slate's macroblock grid.
func VideoDimensions(sets api.ParamSets) (width, height int, err error) {
	switch sets.Codec {
	case api.CodecHEVC:
		parsed, err := parsedHEVCSPS(sets)
		if err != nil {
			return 0, 0, err
		}
		w, h := parsed.ImageSize()
		return boundedDimensions(sets.Codec, uint64(w), uint64(h))
	case api.CodecAVC:
		sps, _, err := SplitAVC(sets.Records)
		if err != nil {
			return 0, 0, err
		}
		parsed, err := avc.ParseSPSNALUnit(sps[0], false)
		if err != nil {
			return 0, 0, fmt.Errorf("paramsets: parsing the SPS: %w", err)
		}
		return boundedDimensions(sets.Codec, uint64(parsed.Width), uint64(parsed.Height))
	default:
		return 0, 0, fmt.Errorf("paramsets: codec %q has no video dimension reader", sets.Codec)
	}
}

// SampleAspectRatio is the shape of one sample the SPS's VUI declares, as
// width:height: aspect_ratio_idc looked up in Table E-1 of either codec, or the
// Extended_SAR pair beside it. A picture of VideoDimensions' width x height is
// displayed width·sarWidth/sarHeight wide, which is what a thumbnail tile
// follows (ADR-0010 O4, #1160).
//
// An SPS that states no aspect ratio, an aspect_ratio_idc of 0, or an
// Extended_SAR with a zero in it is "unspecified" (ISO 14496-10 E.2.1, ISO
// 23008-2 E.3.1), and reads as 1:1, so both numbers are always at least 1.
//
// The AVC arm passes parseVUIBeyondAspectRatio false, and here that is exact
// rather than the trap VideoSampling's comment names: the aspect ratio is the
// one VUI field mp4ff reads before it stops, and asking for more would reach the
// HRD loop VideoColour has to bound (#171).
func SampleAspectRatio(sets api.ParamSets) (sarWidth, sarHeight int, err error) {
	var w, h uint
	switch sets.Codec {
	case api.CodecHEVC:
		parsed, err := parsedHEVCSPS(sets)
		if err != nil {
			return 0, 0, err
		}
		if parsed.VUI != nil {
			w, h = parsed.VUI.SampleAspectRatioWidth, parsed.VUI.SampleAspectRatioHeight
		}
	case api.CodecAVC:
		sps, _, err := SplitAVC(sets.Records)
		if err != nil {
			return 0, 0, err
		}
		parsed, err := avc.ParseSPSNALUnit(sps[0], false)
		if err != nil {
			return 0, 0, fmt.Errorf("paramsets: parsing the SPS: %w", err)
		}
		if parsed.VUI != nil {
			w, h = parsed.VUI.SampleAspectRatioWidth, parsed.VUI.SampleAspectRatioHeight
		}
	default:
		return 0, 0, fmt.Errorf("paramsets: codec %q has no sample aspect ratio reader", sets.Codec)
	}
	if w == 0 || h == 0 {
		return 1, 1, nil
	}
	return int(w), int(h), nil
}

// maxCodedDimension bounds one side of the coded picture, and it is deliberately
// far above every level either codec defines. ISO 14496-10 A.3.1 and ISO 23008-2
// A.4.1 both cap a picture side at Sqrt(MaxLumaPs * 8), which at level 6.2 is
// 16888 samples for AVC and for HEVC alike; twice the next power of two above
// that refuses no bitstream any encoder produces, and keeps the product of two
// admitted sides below 2^30 so nothing downstream that multiplies them can wrap.
//
// A bound that refused a conforming stream would be worse than the defect it
// exists for, which is why the headroom is this generous: the job here is to
// separate "a picture" from "an underflowed uint", not to enforce a level.
const maxCodedDimension = 32768

// boundedDimensions is the check mp4ff's two sequence-parameter-set parsers do
// not have, applied once for both codecs on the way out of this package.
//
// mp4ff v0.56.0 subtracts the frame crop from the coded size without checking
// that it fits — avc/sps.go:241-242 on a uint, and hevc/sps.go:493-494, in
// SPS.ImageSize, on a uint32 — and all of the offsets involved are
// exponential-Golomb values read straight off the bitstream. A crop larger than
// the picture therefore underflows to something near 2^64 or 2^32, and neither
// parser returns an error for it (NFR-10: an upstream's sharp edge is blunted in
// the adapter that wraps it, not discovered in a manifest). HEVC has a second
// door to the same room: pic_width_in_luma_samples is itself unbounded and
// merely truncated to uint32 (hevc/sps.go:330), so it needs no crop at all to
// state four billion.
//
// All three were re-read at the v0.56.0 floor and all three were unchanged: the
// AVC subtraction only moved down the file, the HEVC pair did not move at all,
// and the release that bounded four other malformed-bitstream allocations left
// these alone. Re-read at v0.59.0: since v0.58.0 the AVC parser refuses a crop
// that leaves no sample (avc/sps.go:282-292), so for AVC this is the second
// check; the HEVC pair is unchanged at hevc/sps.go:596-597 and :387. Re-read at
// v0.61.0: avc/sps.go is unchanged, and the HEVC pair only moved, to
// hevc/sps.go:640-641 and :393. The check v0.61.0 added refuses a picture side
// of zero or one that is not a multiple of the minimum coding block, so it
// bounds neither a crop nor a side from above. The lines are named so the next
// bump is checked the same way.
//
// What makes this worth an error rather than a clamp is where the numbers land.
// int(underflowed uint) is negative on a 64-bit platform, and these two integers
// become the MPD's @width and @height, the HLS RESOLUTION attribute, the
// macroblock grid internal/slate allocates a background plane from, and — through
// timing.NominalVideoBandwidth — the MPD's @bandwidth, which is what every
// player's ABR selection reads. A garbage bandwidth is not a cosmetic manifest
// defect; it steers rendition choice. Refusing the track by name leaves an
// operator a sentence about the bitstream, which is the outcome every other
// refusal in this file was written for.
//
// It is not internal/preview's budget and does not replace it. That one is a
// configurable per-node ceiling in luma samples whose outcomes carry MON-12
// metric labels, and it has to run in front of the decoder's allocator rather
// than in front of an int conversion. See internal/preview/budget.go.
func boundedDimensions(codec api.CodecID, width, height uint64) (int, int, error) {
	switch {
	case width == 0 || height == 0:
		return 0, 0, fmt.Errorf("paramsets: the %s sequence parameter set declares a %dx%d picture",
			codec, width, height)
	case width > maxCodedDimension || height > maxCodedDimension:
		return 0, 0, fmt.Errorf(
			"paramsets: the %s sequence parameter set declares a %dx%d picture; "+
				"no level of either codec reaches %d samples in one dimension",
			codec, width, height, maxCodedDimension)
	}
	return int(width), int(height), nil
}

// VideoCodecString is the RFC 6381 codecs value for a video track: avc1 followed
// by the profile, constraint and level bytes an SPS declares, or hvc1 followed
// by ISO 14496-15 Annex E's profile/tier/level string for an HEVC track.
func VideoCodecString(sets api.ParamSets) (string, error) {
	switch sets.Codec {
	case api.CodecHEVC:
		parsed, err := parsedHEVCSPS(sets)
		if err != nil {
			return "", err
		}
		return hevc.CodecString("hvc1", parsed), nil
	case api.CodecAVC:
		sps, _, err := SplitAVC(sets.Records)
		if err != nil {
			return "", err
		}
		parsed, err := avc.ParseSPSNALUnit(sps[0], false)
		if err != nil {
			return "", fmt.Errorf("paramsets: parsing the SPS: %w", err)
		}
		return fmt.Sprintf("avc1.%02X%02X%02X",
			parsed.Profile, parsed.ProfileCompatibility, parsed.Level), nil
	default:
		return "", fmt.Errorf("paramsets: codec %q has no video codec string", sets.Codec)
	}
}

// AudioCodecString is the RFC 6381 codecs value for an audio track, and the
// sampling rate and channel count a manifest states beside it: mp4a.40.x for
// AAC, and the sample-entry fourccs ac-3 and ec-3 for the Dolby pair, which is
// how both RFC 6381 and HLS's CODECS attribute spell them.
//
// It is also where a Dolby record is validated, once, for both halves of the
// wrap: internal/packager's describeDolby asks this function for the entry name
// and the two numbers before it decodes the record into the box it hands mp4ff.
func AudioCodecString(sets api.ParamSets) (codec string, samplingRate, channels int, err error) {
	switch sets.Codec {
	case api.CodecAC3, api.CodecEAC3:
		described, err := DolbyOf(sets)
		if err != nil {
			return "", 0, 0, fmt.Errorf("paramsets: %w", err)
		}
		return described.Entry, described.SampleRate, described.Channels, nil
	case api.CodecAAC:
		if len(sets.Records) == 0 {
			return "", 0, 0, errors.New("paramsets: an aac track needs an AudioSpecificConfig record")
		}
		// The leading fields are bounded before the whole config is decoded:
		// mp4ff decodes a channel_configuration 0's program config element and
		// an HE-AAC extension, and a refusal from there would not name why M1
		// cannot package the track.
		head, err := aac.DecodeAudioSpecificConfigHeader(bytes.NewReader(sets.Records[0]))
		if err != nil {
			return "", 0, 0, fmt.Errorf("paramsets: decoding the AudioSpecificConfig: %w", err)
		}
		if err := boundedAACConfig(int(head.ObjectType), head.SamplingFrequency,
			int(head.ChannelConfiguration)); err != nil {
			return "", 0, 0, err
		}
		config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(sets.Records[0]))
		if err != nil {
			return "", 0, 0, fmt.Errorf("paramsets: decoding the AudioSpecificConfig: %w", err)
		}
		return fmt.Sprintf("mp4a.40.%d", config.ObjectType),
			config.SamplingFrequency, int(config.ChannelConfiguration), nil
	default:
		return "", 0, 0, fmt.Errorf("paramsets: codec %q has no audio codec string", sets.Codec)
	}
}

// parsedHEVCSPS is the one HEVC SPS parse both manifest-facing readers share.
func parsedHEVCSPS(sets api.ParamSets) (*hevc.SPS, error) {
	_, sps, _, err := SplitHEVC(sets.Records)
	if err != nil {
		return nil, err
	}
	parsed, err := hevc.ParseSPSNALUnit(sps[0])
	if err != nil {
		return nil, fmt.Errorf("paramsets: parsing the HEVC SPS: %w", err)
	}
	return parsed, nil
}

// unspecifiedCICP is code point 2 in each of the three colour tables ISO/IEC
// 23091-2 defines — ColourPrimaries, TransferCharacteristics and
// MatrixCoefficients — and it means "unknown, or determined by the
// application". Both codecs say the same thing about an absent colour
// description: ISO/IEC 14496-10 E.2.1 and ISO/IEC 23008-2 E.3.1 each state that
// the three fields "shall be inferred to be equal to 2" when
// colour_description_present_flag is 0.
//
// The inference is applied here rather than left to a caller because mp4ff does
// not apply it: behind a clear flag it leaves all three fields at 0, which is
// "reserved" and not "unspecified". A caller keyed on "primaries != 2" would
// read a stream that described no colour as one that named its colour volume.
const unspecifiedCICP = 2

// Colour is what a video track's sequence parameter set says about its colour
// volume, restated in this repository's own vocabulary: three CICP code points,
// the sample range, and whether the bitstream stated any of it.
//
// The three code points are always answerable, and that is the point of the
// type. A colr box is written on every video init including an SDR one, because
// HLS's VIDEO-RANGE has to be answered for every rendition (PKG-13) and an
// absent box leaves a player to guess; so the reader has to have a value for a
// stream that named none, and 2 is the value the standard supplies.
//
// Present is what separates the two cases, and it is read off
// colour_description_present_flag rather than off the values. That distinction
// is measured rather than theoretical: internal/demux/testdata/capture-hevc.ts
// is an x265 encode with no colour flags, so its VUI sets
// video_signal_type_present_flag and leaves colour_description_present_flag
// clear, and mp4ff leaves the three fields at 0 behind it.
//
// It is not either mp4ff VUI type. AVC types matrix_coeffs as a uint and HEVC
// as a byte, in two unrelated Go structs, so a caller handed one of those could
// not be written once — and a decoded upstream type never leaves this package
// anyway (NFR-10).
type Colour struct {
	// Primaries, Transfer and Matrix are colour_primaries,
	// transfer_characteristics and matrix_coeffs, at the width the colr box
	// states them in (ISO/IEC 14496-12 12.1.5). When Present is false they
	// carry the standard's inference of 2 rather than mp4ff's leftover 0.
	Primaries uint16
	Transfer  uint16
	Matrix    uint16

	// FullRange is video_full_range_flag: false is the studio-swing range a
	// broadcast feed almost always carries. A VUI that states no video signal
	// type at all states no range either, and the inference there is 0.
	FullRange bool

	// Present is colour_description_present_flag — whether the three code
	// points above are the stream's word or this package's inference. A
	// manifest deciding VIDEO-RANGE needs to know which (PKG-13), and so does
	// anything picking a Y'CbCr conversion: unspecified is not a matrix.
	Present bool
}

// VideoColour reports the colour description a video track's sequence parameter
// set carries, for both codecs, so that the colr box internal/packager writes,
// the bars internal/slate draws and the JPEG internal/preview encodes are one
// reading of one field rather than three that can drift apart.
//
// A codec with no VUI reader is refused by name, the way VideoDimensions
// refuses one with no dimension reader: an AV1 track is detected, named and
// left unpackaged (ADR-0014), and an init stating a colour volume nobody parsed
// would be worse than a track refused with a sentence.
func VideoColour(sets api.ParamSets) (Colour, error) {
	switch sets.Codec {
	case api.CodecHEVC:
		parsed, err := parsedHEVCSPS(sets)
		if err != nil {
			return Colour{}, err
		}
		vui := parsed.VUI
		if vui == nil {
			return describedColour(false, 0, 0, 0, false), nil
		}
		return describedColour(vui.ColourDescriptionFlag,
			uint16(vui.ColourPrimaries), uint16(vui.TransferCharacteristics),
			uint16(vui.MatrixCoefficients),
			vui.VideoSignalTypePresentFlag && vui.VideoFullRangeFlag), nil
	case api.CodecAVC:
		sps, _, err := SplitAVC(sets.Records)
		if err != nil {
			return Colour{}, err
		}
		// true where VideoDimensions and VideoCodecString pass false, and the
		// argument is not cosmetic: mp4ff stops reading the VUI after the
		// aspect ratio unless it is asked for more, and the colour description
		// is four fields further in (avc/sps.go:298-315 at v0.56.0). Parsed
		// with false, every stream would read as having described no colour.
		//
		// And true is the argument that reaches the HRD parameters, which is an
		// unbounded loop over an attacker-controlled count in mp4ff v0.56.0
		// (#171). refuseUnboundedHRD bounds it inside the wrap before mp4ff is
		// asked, so this reader cannot be the door a malformed SPS costs 274 GB
		// through — see its own comment.
		if err := refuseUnboundedHRD(sps[0]); err != nil {
			return Colour{}, err
		}
		parsed, err := avc.ParseSPSNALUnit(sps[0], true)
		if err != nil {
			return Colour{}, fmt.Errorf("paramsets: parsing the SPS: %w", err)
		}
		vui := parsed.VUI
		if vui == nil {
			return describedColour(false, 0, 0, 0, false), nil
		}
		return describedColour(vui.ColourDescriptionFlag,
			uint16(vui.ColourPrimaries), uint16(vui.TransferCharacteristics),
			uint16(vui.MatrixCoefficients),
			vui.VideoSignalTypePresentFlag && vui.VideoFullRangeFlag), nil
	default:
		return Colour{}, fmt.Errorf("paramsets: codec %q has no colour reader", sets.Codec)
	}
}

// TransferPQ and TransferHLG are the two transfer_characteristics code points
// (ISO/IEC 23091-2 Table 3) that make a stream HDR: SMPTE ST 2084 and ARIB
// STD-B67. internal/hls names a variant's VIDEO-RANGE by them.
const (
	TransferPQ  = 16
	TransferHLG = 18
)

// HDRTransfer reports whether a video epoch's sequence parameter set names PQ
// or HLG in its VUI. It is the one definition of "this SPS is HDR" that every
// ingest path consults when a new SPS arrives with no SEI 137 or 144 beside it:
// an SPS that names any other transfer, or states none (Present false), has
// withdrawn the mastering display and content light level the previous epoch
// carried, and those records do not carry forward into an SDR init (#557). An
// SPS the colour reader refuses is not HDR either.
func HDRTransfer(sets api.ParamSets) bool {
	colour, err := VideoColour(sets)
	return err == nil && colour.Present && (colour.Transfer == TransferPQ || colour.Transfer == TransferHLG)
}

// Sampling is what a video track's sequence parameter set says about its sample
// grid: the chroma format and the luma and chroma bit depths.
//
// It is init-defining and it was read nowhere. The three fields decide which
// profile a decoder allocates for and how many bits a sample is, so two SPSs
// that differ in any of them are two inits — an 8-bit 4:2:0 stream and a 10-bit
// 4:2:2 one cannot share a decoder configuration whatever their profile string
// says. Before this reader existed they were read only inside internal/slate,
// as refusals (slate/avc.go's refusal list, slate/hevc.go's patternRefusal),
// and internal/demux/es walked past them unkept (es/sps.go). So a field
// comparison built on VideoCodecString and VideoDimensions alone would have
// declared two such streams identical.
//
// Why the profile string is not enough: chroma_format_idc and the bit depths
// are SPS fields, and profile_idc merely bounds what they may be. High 4:2:2
// admits 4:2:0, High 10 admits 8-bit, and every x264 High-profile encode in
// this tree is 4:2:0 8-bit under a profile that permits neither restriction to
// be assumed. Reading the fields is the only way to know.
//
// Chroma is chroma_format_idc as the standard numbers it — 0 monochrome, 1
// 4:2:0, 2 4:2:2, 3 4:4:4 (ISO/IEC 14496-10 Table 6-1, ISO/IEC 23008-2
// Table 6-1) — rather than a string, because nothing here renders it and a
// comparison is all it is for.
type Sampling struct {
	// Chroma is chroma_format_idc.
	Chroma uint8

	// LumaDepth and ChromaDepth are the bit depths themselves, 8 for a
	// bit_depth_minus8 of 0. The two are separate fields in both codecs and an
	// encoder may state them differently, so they are compared separately.
	LumaDepth   uint8
	ChromaDepth uint8
}

// VideoSampling reads the sample grid out of a video track's parameter sets.
//
// The AVC arm passes parseVUIBeyondAspectRatio **true**, and that is not
// cosmetic even though every field it returns sits before the VUI. It is the
// trap m3-codecs-hdr paid for: avc.ParseSPSNALUnit with false stops reading the
// VUI after the aspect ratio and reports every field it never read as absent
// rather than as an error (#104, docs/internal/archive/m3-codecs-hdr-verification.md).
// A reader in this file that passes false is a reader whose next field will be
// silently wrong, and there is no signal when it happens — so the two readers
// that still pass false are the two that predate the finding, and nothing new
// joins them.
func VideoSampling(sets api.ParamSets) (Sampling, error) {
	switch sets.Codec {
	case api.CodecHEVC:
		parsed, err := parsedHEVCSPS(sets)
		if err != nil {
			return Sampling{}, err
		}
		return Sampling{
			Chroma:      uint8(parsed.ChromaFormatIDC),
			LumaDepth:   8 + uint8(parsed.BitDepthLumaMinus8),
			ChromaDepth: 8 + uint8(parsed.BitDepthChromaMinus8),
		}, nil
	case api.CodecAVC:
		sps, _, err := SplitAVC(sets.Records)
		if err != nil {
			return Sampling{}, err
		}
		// false, not true, and it is a correctness point rather than a saving:
		// chroma_format_idc and the two bit depths are read before the VUI, so
		// asking for the VUI would read nothing this function returns — and it
		// is what reaches mp4ff's unbounded HRD loop (#171). VideoColour needs
		// the VUI for the colour description and carries the bound; this reader
		// needs none of it.
		parsed, err := avc.ParseSPSNALUnit(sps[0], false)
		if err != nil {
			return Sampling{}, fmt.Errorf("paramsets: parsing the SPS: %w", err)
		}
		return Sampling{
			Chroma:      uint8(parsed.ChromaFormatIDC),
			LumaDepth:   8 + uint8(parsed.BitDepthLumaMinus8),
			ChromaDepth: 8 + uint8(parsed.BitDepthChromaMinus8),
		}, nil
	default:
		return Sampling{}, fmt.Errorf("paramsets: codec %q has no sampling reader", sets.Codec)
	}
}

// describedColour applies the standard's inference once for both codecs, which
// is the whole reason it is a function: the two VUI structs are different types
// carrying the same four fields, and the rule about an absent description has to
// be one rule or it is two rules that will disagree.
func describedColour(present bool, primaries, transfer, matrix uint16, fullRange bool) Colour {
	if !present {
		return Colour{
			Primaries: unspecifiedCICP,
			Transfer:  unspecifiedCICP,
			Matrix:    unspecifiedCICP,
			FullRange: fullRange,
		}
	}
	return Colour{
		Primaries: primaries, Transfer: transfer, Matrix: matrix,
		FullRange: fullRange, Present: true,
	}
}

// MasteringDisplay is the mastering display colour volume SEI message, payload
// type 137, in this repository's own numbers rather than mp4ff's struct.
//
// Every field is an integer in the units the standard reads it in, and nothing
// is scaled on the way in. That is worth stating because the scalings are large
// enough to look like a bug: ISO/IEC 23008-2 D.3.28 reads the chromaticities in
// increments of 0.00002 and the luminances in increments of 0.0001 cd/m², so
// BT.2020 green is 13250/34500 and a 1000 cd/m² peak is 10000000. x265's
// master-display parameter string is already written in exactly these units, so
// a converting reader would be off by four orders of magnitude against the only
// encoder this repository has a fixture from.
//
// It is not a colour volume anyone here interprets. Nothing in this tree tone
// maps, and the values exist to be carried into an mdcv box verbatim so a
// display can.
type MasteringDisplay struct {
	// PrimariesX and PrimariesY are the display's three primaries in the
	// standard's own order: green at index 0, blue at 1, red at 2. The order is
	// the one thing a writer of an mdcv box has to get right, because a
	// transposed triple is still a well-formed box and still decodes.
	PrimariesX [3]uint16
	PrimariesY [3]uint16

	// WhitePointX and WhitePointY are in the same 0.00002 increments; D65 is
	// (15635, 16450).
	WhitePointX uint16
	WhitePointY uint16

	// MaxLuminance and MinLuminance are in increments of 0.0001 cd/m².
	MaxLuminance uint32
	MinLuminance uint32
}

// ContentLightLevel is the content light level information SEI message, payload
// type 144 (ISO/IEC 23008-2 D.3.35): the brightest single pixel in the content
// and the brightest frame average, both in cd/m².
//
// Two numbers of the same kind in a fixed order are how a transposition
// survives a review, which is why both are named after the fields HDR10's own
// documentation uses rather than after their positions.
type ContentLightLevel struct {
	MaxCLL  uint16
	MaxFALL uint16
}

// HDR is the static HDR metadata an epoch carries, and either half of it may be
// absent because an encoder may write either message without the other.
//
// Absent means absent. internal/packager writes an mdcv box only for a
// Mastering that is there and a clli only for a LightLevel that is there — a
// zero-filled mdcv would tell a display that the content was mastered on a
// monitor with no primaries and no peak, which is a claim, not a silence. The
// colr box is the opposite rule and for a stated reason: see Colour.
type HDR struct {
	Mastering  *MasteringDisplay
	LightLevel *ContentLightLevel
}

// HDRMetadata decodes the mastering-display and content-light-level records an
// epoch carries, and returns nil when it carries neither — which is every SDR
// stream, and every stream from an encoder that was not told to write them.
//
// The records it reads are the ones HDRSEIIn produced, so a well-formed epoch
// cannot fail here. The error return is the posture toward bytes all the same:
// api.ParamSets crosses seams as raw records precisely so that nothing between
// the demux and the muxer parses them, which also means nothing between the two
// ends has vouched for them (ING-12, one stage later), and a channel declared
// from a configuration document mints its records somewhere else entirely.
func HDRMetadata(sets api.ParamSets) (*HDR, error) {
	switch sets.Codec {
	case api.CodecAVC, api.CodecHEVC:
	default:
		return nil, fmt.Errorf("paramsets: codec %q has no HDR metadata reader", sets.Codec)
	}

	var (
		hdr HDR
		err error
	)
	for _, record := range sets.Records {
		headerLen, ok := seiHeaderLen(sets.Codec, record)
		if !ok {
			continue
		}
		eachSEIMessage(record, headerLen, func(payloadType uint, payload []byte) {
			if err != nil {
				return
			}
			switch payloadType {
			case sei.SEIMasteringDisplayColourVolumeType:
				decoded, decodeErr := sei.DecodeMasteringDisplayColourVolumeSEI(
					sei.NewSEIData(payloadType, payload))
				message, isMastering := decoded.(*sei.MasteringDisplayColourVolumeSEI)
				if decodeErr != nil || !isMastering {
					err = fmt.Errorf("paramsets: decoding the mastering display record: %w", decodeErr)
					return
				}
				hdr.Mastering = &MasteringDisplay{
					PrimariesX:   message.DisplayPrimariesX,
					PrimariesY:   message.DisplayPrimariesY,
					WhitePointX:  message.WhitePointX,
					WhitePointY:  message.WhitePointY,
					MaxLuminance: message.MaxDisplayMasteringLuminance,
					MinLuminance: message.MinDisplayMasteringLuminance,
				}
			case sei.SEIContentLightLevelInformationType:
				decoded, decodeErr := sei.DecodeContentLightLevelInformationSEI(
					sei.NewSEIData(payloadType, payload))
				message, isLightLevel := decoded.(*sei.ContentLightLevelInformationSEI)
				if decodeErr != nil || !isLightLevel {
					err = fmt.Errorf("paramsets: decoding the content light level record: %w", decodeErr)
					return
				}
				hdr.LightLevel = &ContentLightLevel{
					MaxCLL:  message.MaxContentLightLevel,
					MaxFALL: message.MaxPicAverageLightLevel,
				}
			}
		})
		if err != nil {
			return nil, err
		}
	}

	if hdr.Mastering == nil && hdr.LightLevel == nil {
		return nil, nil
	}
	return &hdr, nil
}

// HDRSEIIn re-wraps the mastering display colour volume (payload type 137) and
// content light level information (144) messages one NAL unit carries as
// single-message SEI NAL units, and returns nil for either the NAL does not
// carry. It is what internal/demux/es calls on each SEI NAL of an access unit
// so that the epoch's records can carry HDR the parameter sets do not describe
// (DEMUX-13).
//
// Re-wrapped rather than kept verbatim, for two reasons that are both about the
// records being what a Configuration is compared on (AD-5). A real encoder puts
// several messages in one SEI NAL — x265 writes 137, 144 and a 2472-byte
// unregistered build string together — so the NAL as it stands is neither small
// nor a function of the values alone. And re-encoding from the decoded message
// means a record this package writes is a record HDRMetadata can read back: a
// payload of the wrong length never becomes a record at all.
//
// It does not take the messages out of the access unit. The sample is carried
// through exactly as the encoder framed it; this lifts a copy of two payload
// types into the epoch, it does not reroute SEI.
func HDRSEIIn(codec api.CodecID, nalu []byte) (mastering, light []byte) {
	headerLen, ok := seiHeaderLen(codec, nalu)
	if !ok {
		return nil, nil
	}

	eachSEIMessage(nalu, headerLen, func(payloadType uint, payload []byte) {
		switch payloadType {
		case sei.SEIMasteringDisplayColourVolumeType:
			decoded, err := sei.DecodeMasteringDisplayColourVolumeSEI(
				sei.NewSEIData(payloadType, payload))
			if err == nil {
				mastering = wrapSEIMessage(codec, decoded)
			}
		case sei.SEIContentLightLevelInformationType:
			decoded, err := sei.DecodeContentLightLevelInformationSEI(
				sei.NewSEIData(payloadType, payload))
			if err == nil {
				light = wrapSEIMessage(codec, decoded)
			}
		}
	})
	return mastering, light
}

// The NAL unit headers a re-wrapped SEI record is minted with. They are minted
// rather than copied off the source NAL so that a record is a pure function of
// the message's values: two nodes fed the same bitstream produce the same
// records, and a temporal-id an encoder happened to stamp cannot open a
// Configuration (HA-4, AD-5).
//
// 0x06 is AVC's: forbidden_zero_bit 0, nal_ref_idc 0 — which ISO/IEC 14496-10
// 7.4.1 requires for nal_unit_type 6 — and the type itself. 0x4E 0x01 is
// HEVC's two-byte header (ISO/IEC 23008-2 7.3.1.2): type 39, PREFIX_SEI, in the
// high six bits of the first byte, nuh_layer_id 0, and nuh_temporal_id_plus1 1.
const (
	avcSEINALHeader        = "\x06"
	hevcPrefixSEINALHeader = "\x4E\x01"
)

// wrapSEIMessage writes one SEI message as a complete NAL unit: the header
// above, then the payload type and size in the standard's run-length form, then
// the payload, then the rbsp trailing bits — all of it emulation-prevented,
// which is what makes the bytes a NAL unit rather than an SEI message.
func wrapSEIMessage(codec api.CodecID, message sei.SEIMessage) []byte {
	var out bytes.Buffer
	switch codec {
	case api.CodecAVC:
		out.WriteString(avcSEINALHeader)
	case api.CodecHEVC:
		out.WriteString(hevcPrefixSEINALHeader)
	default:
		return nil
	}
	if err := sei.WriteSEIMessages(&out, []sei.SEIMessage{message}); err != nil {
		return nil
	}
	return out.Bytes()
}

// seiHeaderLen reports how many bytes of NAL unit header sit in front of an SEI
// message, and whether this NAL unit is one at all.
//
// AVC's header is one byte and its SEI type is 6 (ISO/IEC 14496-10 7.3.1);
// HEVC's is two and 39 is PREFIX_SEI (ISO/IEC 23008-2 7.3.1.2). Only the prefix
// form is read, because both 137 and 144 are prefix SEI messages: a suffix SEI
// carrying one would be describing a picture a decoder has already produced.
// Handing the header bytes to an SEI reader instead of skipping them is the
// mistake worth naming, because it does not fail — it reads the NAL type as a
// payload type and returns a message that decodes to something plausible.
func seiHeaderLen(codec api.CodecID, nalu []byte) (int, bool) {
	switch codec {
	case api.CodecAVC:
		if len(nalu) < 2 || avc.GetNaluType(nalu[0]) != avc.NALU_SEI {
			return 0, false
		}
		return 1, true
	case api.CodecHEVC:
		if len(nalu) < 3 || hevc.GetNaluType(nalu[0]) != hevc.NALU_SEI_PREFIX {
			return 0, false
		}
		return 2, true
	default:
		return 0, false
	}
}

// eachSEIMessage calls yield for every SEI message in one NAL unit, and is the
// bounded reading that mp4ff's own sei.ExtractSEIData is not.
//
// The bound is the whole reason this walk is written out rather than delegated
// across the wrap. ExtractSEIData accumulates payload_size from a run of 0xFF
// bytes into a uint32 and hands it to bits.EBSPReader.ReadBytes, which does
// make([]byte, n) before it reads a single byte (sei/sei.go:555-583 and
// bits/ebspreader.go:104-117 at v0.56.0) — so a NAL unit that is nothing but
// 0xFF asks for 255 times its own length, which is a gigabyte and a half out of
// the six-megabyte access unit a multicast group anyone on the segment can
// reach is allowed to send. A payload cannot be longer than the NAL unit
// carrying it, because emulation prevention only ever adds bytes, and that is
// the bound applied below (NFR-10: an upstream's sharp edge is blunted in the
// adapter that wraps it, not discovered in a heap profile).
//
// It is not a validator, and a caller must not read it as one. A NAL unit that
// runs out in the middle of a message simply stops yielding: these bytes are
// already in the sample and already accepted by a decoder, so refusing the
// picture over a message this package merely wanted would be the wrong trade.
func eachSEIMessage(nalu []byte, headerLen int, yield func(payloadType uint, payload []byte)) {
	reader := bits.NewEBSPReader(bytes.NewReader(nalu[headerLen:]))
	for {
		payloadType, ok := readSEIValue(reader)
		if !ok {
			return
		}
		payloadSize, ok := readSEIValue(reader)
		if !ok || payloadSize > uint(len(nalu)) {
			return
		}
		payload := reader.ReadBytes(int(payloadSize))
		if reader.AccError() != nil {
			return
		}
		yield(payloadType, payload)

		more, err := reader.MoreRbspData()
		if err != nil || !more {
			return
		}
	}
}

// readSEIValue reads one of the two run-length-coded values in front of an SEI
// payload: bytes of 0xFF each add 255, and the first byte below that ends the
// value (ISO/IEC 14496-10 7.3.2.3.1, and identically ISO/IEC 23008-2). No bound
// is needed on the accumulation itself — every iteration consumes a byte, so a
// NAL unit of n bytes cannot make it past 255n before the reader runs dry — and
// the bound that matters is the one eachSEIMessage puts on the size.
func readSEIValue(reader *bits.EBSPReader) (uint, bool) {
	value := uint(0)
	for {
		next := reader.Read(8)
		if reader.AccError() != nil {
			return 0, false
		}
		value += next
		if next != 0xFF {
			return value, true
		}
	}
}

// DolbyRecord is what a dac3 or dec3 record says about its track, restated in
// this repository's own vocabulary: the sample entry it belongs in, the two
// numbers a manifest states beside the codec string, and the bit stream
// information the record carries verbatim from the syncframe it was derived
// from.
//
// The decoded box is deliberately not a field here, and that is the whole reason
// this type exists rather than the box being returned. A box is an mp4ff type,
// and one of those never leaves this package (NFR-10) — so the caller that needs
// a box, internal/packager muxing an init, decodes the record itself on the far
// side of the validation below, and the caller that needs the *values*,
// internal/slate deciding whether it has a silence frame that fits, gets them as
// bytes and ints and nothing to keep in step with an upstream field rename.
//
// The rate is two fields rather than one number of kilobits per second, because
// the two syntaxes genuinely state it differently and a caller matching on it
// must not average over the difference. AC-3 states bit_rate_code, an index into
// A/52 Table 5.18, and at a given fscod that index *is* the syncframe's byte
// length. E-AC-3 states data_rate, a kilobit-per-second figure a muxer computes
// from the frame it saw. Comparing 192 against 192 across the two would be
// comparing an index with a rate.
type DolbyRecord struct {
	// Entry is the sample entry fourcc: "ac-3" or "ec-3".
	Entry string

	// SampleRate and Channels are what a manifest states beside the codec
	// string. Channels counts the LFE, as ChannelInfo does.
	SampleRate int
	Channels   int

	// FSCod, ACMod, LFEOn and BSID keep the specification's own spellings,
	// because they are the specification's own fields and renaming them here
	// would break the only link a reader has back to A/52's tables.
	FSCod byte
	ACMod byte
	LFEOn byte
	BSID  byte

	// BitRateCode is dac3's own field — frmsizecod >> 1 — and is meaningful for
	// api.CodecAC3 only. Note what it does not carry: frmsizecod's low bit,
	// which selects the padded row of the frame-size table at 44.1 kHz. At
	// 48 kHz and 32 kHz the length is exactly two or three words per kilobit,
	// so the code pins the byte length; at 44.1 kHz the record alone does not,
	// and a caller that needs the length there needs the syncframe, not this.
	BitRateCode byte

	// DataRate is dec3's own field in kilobits per second, and is meaningful for
	// api.CodecEAC3 only. It does not pin a byte length either: dec3 states no
	// block count, so a one-block frame and a six-block frame at the same rate
	// share a record and differ sixfold in length.
	DataRate uint16
}

// DolbyOf decodes the record back into the box the demux derived, and checks
// every field either half of the wrap will index a table with. The checks are not
// paranoia about our own demux: a record crosses the seam as bytes precisely so
// nothing between the two ends parses it, which also means nothing between the
// two ends has vouched for it (ING-12's posture, one stage later).
//
// Records[0] is this reader's contract and not an implementation detail. A Dolby
// epoch carries exactly one record, and internal/packager's describeDolby
// re-decodes that same index to get the box it muxes — it relies on this
// function having validated precisely the record it is about to hand mp4ff.
// Making this a search over Records rather than a read of Records[0] is
// therefore a change to both call sites, and the one over there has no way to
// notice it was left behind.
//
// It is exported for the third caller, internal/slate, which reads the bit
// stream information to decide whether it holds a committed silence frame the
// live stream's decoder would accept (GEN-1). That caller wants none of the box
// and all of the numbers, which is exactly the shape of the wrap.
func DolbyOf(sets api.ParamSets) (DolbyRecord, error) {
	if len(sets.Records) == 0 {
		return DolbyRecord{}, fmt.Errorf("a %s track needs a dac3 or dec3 record", sets.Codec)
	}
	decoded, err := mp4.DecodeBox(0, bytes.NewReader(sets.Records[0]))
	if err != nil {
		return DolbyRecord{}, fmt.Errorf("decoding the %s record: %w", sets.Codec, err)
	}

	switch box := decoded.(type) {
	case *mp4.Dac3Box:
		if sets.Codec != api.CodecAC3 {
			return DolbyRecord{}, fmt.Errorf("codec %q arrived with a dac3 record", sets.Codec)
		}
		if int(box.FSCod) >= len(mp4.AC3SampleRates) {
			return DolbyRecord{}, fmt.Errorf("the dac3 record's sample rate code %d is reserved", box.FSCod)
		}
		channels, _ := box.ChannelInfo()
		return DolbyRecord{
			Entry:      "ac-3",
			SampleRate: box.SamplingFrequency(), Channels: channels,
			FSCod: box.FSCod, ACMod: box.ACMod, LFEOn: box.LFEOn, BSID: box.BSID,
			BitRateCode: box.BitRateCode,
		}, nil
	case *mp4.Dec3Box:
		if sets.Codec != api.CodecEAC3 {
			return DolbyRecord{}, fmt.Errorf("codec %q arrived with a dec3 record", sets.Codec)
		}
		if len(box.EC3Subs) == 0 {
			return DolbyRecord{}, errors.New("the dec3 record carries no independent substream")
		}
		if int(box.EC3Subs[0].FSCod) >= len(mp4.AC3SampleRates) {
			return DolbyRecord{}, fmt.Errorf("the dec3 record's sample rate code %d is reserved",
				box.EC3Subs[0].FSCod)
		}
		channels, _ := box.ChannelInfo()
		sub := box.EC3Subs[0]
		return DolbyRecord{
			Entry:      "ec-3",
			SampleRate: mp4.AC3SampleRates[sub.FSCod], Channels: channels,
			FSCod: sub.FSCod, ACMod: sub.ACMod, LFEOn: sub.LFEOn, BSID: sub.BSID,
			DataRate: box.DataRate,
		}, nil
	default:
		return DolbyRecord{}, fmt.Errorf("a %s track's record decodes as %q, want dac3 or dec3",
			sets.Codec, decoded.Type())
	}
}

// maxHRDCpbCount is cpb_cnt_minus1's ceiling: ISO/IEC 14496-10 E.2.2 bounds
// cpb_cnt_minus1 to the range [0, 31]. A conforming SPS never declares more,
// and a decoder never needs to read more than 32 CPB entries.
const maxHRDCpbCount = 31

// refuseUnboundedHRD is the wrap's bound on the one unbounded loop mp4ff
// v0.56.0 still has on this package's read path (#171, m3-contribution AD-9).
// Since v0.58.0 mp4ff refuses a count above 31 itself (avc/sps.go:413-417 at
// v0.59.0), so this walk is now the second refusal rather than the only one.
//
// The defect: avc.parseHrdParameters loops `for schedSelIdx <= CpbCountMinus1`,
// appending a struct each turn, and CpbCountMinus1 is an Exp-Golomb value read
// straight off the bitstream — so an eight-byte field can declare 2^28 entries.
// Worse, the loop does not check the reader's error, so it keeps spinning after
// the record's bits are exhausted: a 15-byte SPS declaring cpb_cnt_minus1 = 2^24
// costs 2 GB and 2^28 costs 274 GB, and the parse then returns a non-nil SPS
// with err = EOF, so the caller sees an ordinary refusal after the cost is paid.
// It is reached only with parseVUIBeyondAspectRatio = true, which in this tree
// is VideoColour alone — a malformed SPS from any door (SRT, eRTMP,
// CMAF-Ingest, UDP, RTP) reaches it through internal/packager, internal/dash,
// internal/hls, internal/channel, internal/slate and internal/preview.
//
// The bound is the shape eachSEIMessage already uses for the one other place
// this file reads a bitstream mp4ff would read unboundedly: walk the bits here,
// in the wrap, and refuse by name before mp4ff is asked. This function reads the
// exact fields avc.ParseSPSNALUnit reads, in the same order and at the same
// widths, on mp4ff's own bits.EBSPReader, through the whole of the NAL HRD and
// into the VCL one — so it reaches each cpb_cnt_minus1 at the same bit offset
// mp4ff would, or it does not reach it at all. FuzzParamSets holds the half
// that matters for #171: every AVC SPS this walk lets through, mp4ff parses
// with both counts inside the bound. Two consequences make it safe:
//
//   - It refuses nothing but an out-of-spec count. If the walk hits a read
//     error before an HRD count, so does mp4ff, at the same offset, and the
//     ordinary EOF refusal stands — cheaply, because mp4ff's cheap fields are
//     the ones before the HRD loop. It returns nil (proceed) on every path that
//     does not positively read a count above 31, which no conforming encoder
//     writes; TestTheHRDBoundRefusesNothingAValidStreamCarries holds it over
//     x264's --nal-hrd shapes, including a bit_rate_scale of 8 whose top bit an
//     earlier walk read as the VCL flag (#552).
//
//   - Its own loops are bounded. The scaling lists are 8 or 12 fixed-size
//     lists; the poc-cycle count mp4ff itself bounds at 255 (and returns an
//     error past it, before the VUI), so a record with a larger one errors in
//     the real parse before the HRD is reached and this walk need not out-guard
//     it. The only Exp-Golomb values this function reads into a loop bound are
//     the two cpb_cnt_minus1, and each is refused above 31 before its loop.
func refuseUnboundedHRD(sps []byte) error {
	r := bits.NewEBSPReader(bytes.NewReader(sps))

	if r.Read(8); avc.GetNaluType(byte(sps[0])) != avc.NALU_SPS {
		return nil // not an SPS; the real parser owns the refusal
	}
	profile := r.Read(8)
	r.Read(8) // constraint flags + reserved
	r.Read(8) // level_idc
	r.ReadExpGolomb()

	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		// byte(), as mp4ff stores it: compared as the raw value, a
		// chroma_format_idc of 259 is 3 to mp4ff and not to this walk, and the
		// one bit and four lists between them put the two readers at different
		// offsets by the time they reach the HRD.
		chromaFormatIDC := byte(r.ReadExpGolomb())
		if chromaFormatIDC == 3 {
			r.ReadFlag() // separate_colour_plane_flag
		}
		r.ReadExpGolomb() // bit_depth_luma_minus8
		r.ReadExpGolomb() // bit_depth_chroma_minus8
		r.ReadFlag()      // qpprime_y_zero_transform_bypass_flag
		if r.ReadFlag() { // seq_scaling_matrix_present_flag
			lists := 8
			if chromaFormatIDC == 3 {
				lists = 12
			}
			for i := 0; i < lists; i++ {
				if !r.ReadFlag() {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				skipScalingList(r, size)
			}
		}
	}

	r.ReadExpGolomb()          // log2_max_frame_num_minus4
	switch r.ReadExpGolomb() { // pic_order_cnt_type
	case 0:
		r.ReadExpGolomb() // log2_max_pic_order_cnt_lsb_minus4
	case 1:
		r.ReadFlag()      // delta_pic_order_always_zero_flag
		r.ReadExpGolomb() // offset_for_non_ref_pic
		r.ReadExpGolomb() // offset_for_top_to_bottom_field
		cycle := r.ReadExpGolomb()
		if cycle > 255 {
			// Out of spec, and mp4ff refuses it before the VUI — so the real
			// parse errors before the HRD loop and nothing is unbounded. Defer.
			return nil
		}
		for i := uint(0); i < cycle; i++ {
			r.ReadExpGolomb()
		}
	}

	r.ReadExpGolomb()  // max_num_ref_frames
	r.ReadFlag()       // gaps_in_frame_num_value_allowed_flag
	r.ReadExpGolomb()  // pic_width_in_mbs_minus1
	r.ReadExpGolomb()  // pic_height_in_map_units_minus1
	if !r.ReadFlag() { // frame_mbs_only_flag
		r.ReadFlag() // mb_adaptive_frame_field_flag
	}
	r.ReadFlag()      // direct_8x8_inference_flag
	if r.ReadFlag() { // frame_cropping_flag
		r.ReadExpGolomb()
		r.ReadExpGolomb()
		r.ReadExpGolomb()
		r.ReadExpGolomb()
	}

	if !r.ReadFlag() { // vui_parameters_present_flag
		return nil // no VUI, no HRD
	}
	if r.ReadFlag() { // aspect_ratio_info_present_flag
		if r.Read(8) == 255 { // Extended_SAR
			r.Read(16)
			r.Read(16)
		}
	}
	if r.ReadFlag() { // overscan_info_present_flag
		r.ReadFlag()
	}
	if r.ReadFlag() { // video_signal_type_present_flag
		r.Read(3)
		r.ReadFlag()
		if r.ReadFlag() { // colour_description_present_flag
			r.Read(24)
		}
	}
	if r.ReadFlag() { // chroma_loc_info_present_flag
		r.ReadExpGolomb()
		r.ReadExpGolomb()
	}
	if r.ReadFlag() { // timing_info_present_flag
		r.Read(32)
		r.Read(32)
		r.ReadFlag()
	}

	// nal_hrd_parameters_present_flag, then vcl_hrd — either carries the loop.
	// The NAL block is walked to its end before the VCL flag is read, because
	// the flag is the bit after the whole of hrd_parameters, not after its
	// count (#552).
	if r.ReadFlag() {
		if err := walkHRD(r); err != nil {
			return err
		}
	}
	if r.ReadFlag() {
		if err := walkHRD(r); err != nil {
			return err
		}
	}
	return nil
}

// walkHRD reads one hrd_parameters() (ISO/IEC 14496-10 E.1.2), in
// avc.parseHrdParameters' order: cpb_cnt_minus1, bit_rate_scale and
// cpb_size_scale, one bit_rate_value_minus1, cpb_size_value_minus1 and
// cbr_flag per CPB, then the four 5-bit delay lengths. It refuses an
// out-of-spec cpb_cnt_minus1 before the per-CPB loop, so that loop is bounded
// by maxHRDCpbCount rather than by the bitstream.
//
// A read that errored before the count leaves AccError set and the count zero,
// which is the "defer to the real parse" path: mp4ff hits the same EOF at the
// same offset and its loop runs once.
func walkHRD(r *bits.EBSPReader) error {
	count := r.ReadExpGolomb()
	if r.AccError() != nil {
		return nil
	}
	if count > maxHRDCpbCount {
		return fmt.Errorf(
			"paramsets: the SPS declares cpb_cnt_minus1 = %d, above the %d that ISO/IEC 14496-10 "+
				"E.2.2 permits; refusing before the HRD parse it would make unbounded", count, maxHRDCpbCount)
	}
	r.Read(4) // bit_rate_scale
	r.Read(4) // cpb_size_scale
	for i := uint(0); i <= count; i++ {
		r.ReadExpGolomb() // bit_rate_value_minus1
		r.ReadExpGolomb() // cpb_size_value_minus1
		r.ReadFlag()      // cbr_flag
	}
	r.Read(5) // initial_cpb_removal_delay_length_minus1
	r.Read(5) // cpb_removal_delay_length_minus1
	r.Read(5) // dpb_output_delay_length_minus1
	r.Read(5) // time_offset_length
	return nil
}

// skipScalingList consumes one scaling list's delta_scale values, mirroring
// avc.readScalingList's bit consumption without keeping the list. It is bounded
// by size (16 or 64), never by a bitstream value.
func skipScalingList(r *bits.EBSPReader, size int) {
	lastScale, nextScale := 8, 8
	for j := 0; j < size; j++ {
		if nextScale != 0 {
			delta := r.ReadSignedGolomb()
			nextScale = (lastScale + delta + 256) % 256
		}
		if nextScale != 0 {
			lastScale = nextScale
		}
	}
}

// The three bounds an AudioSpecificConfig has to pass to become an mp4a sample
// entry. `internal/demux/es`'s validateADTSForM1 holds an ADTS header to these
// same constants, imported from here.
//
// Why they are applied twice: validateADTSForM1 guards the *transport-stream*
// path, where an ADTS header becomes an epoch. Every other door builds the
// epoch without ever crossing the demux — an eRTMP sequence header is a parsed
// AudioSpecificConfig gortmplib hands over (internal/ingest's ertmpAACEpoch),
// and a CMAF-Ingest init carries the record inside an esds mp4ff already
// decoded (readInitSegment) — so the demux's bound is not on their path at all.
// This reader is, because it is the one every init crosses:
// internal/packager's describeAudio asks it for the entry name and the two
// numbers before it builds the box (#177, ING-12).
const (
	// AACLCObjectType is AAC-LC, the only AAC object type M1 packages. mp4ff's
	// aac.AAClc, spelt as this package's own integer for NFR-10's reason: an
	// mp4ff type never leaves here, and a constant is not worth an exception.
	// internal/packager, internal/slate and internal/demux/es recognise AAC-LC
	// by it.
	AACLCObjectType = 2

	// MaxAACSampleEntryRate is the largest sample rate M1's mp4a sample entry
	// can state, because internal/packager writes it as a uint16 and refuses
	// a rate past it by this constant.
	MaxAACSampleEntryRate = 1<<16 - 1

	// MinAACChannelConfiguration and MaxAACChannelConfiguration are mono and
	// stereo, the only two M1 packages and the only two internal/slate can fill.
	MinAACChannelConfiguration = 1
	MaxAACChannelConfiguration = 2
)

// boundedAACConfig is the check mp4ff's AudioSpecificConfig decoder does not
// have, applied once on the way out of this package — boundedDimensions'
// counterpart for the audio half, and it was missing.
//
// All three values reach an mp4a sample entry as fixed-width fields
// (internal/packager's describeAudio) and an HLS CHANNELS attribute and a DASH
// AudioChannelConfiguration beside it, so all three are attacker-influenced
// numbers a player reads. What each one does unbounded, measured on this
// package before the bound existed:
//
//   - channel_configuration 0 is **legal** per ISO/IEC 14496-3 — it means the
//     layout is carried in a program_config_element in the payload — and mp4ff
//     reports it faithfully. The two-byte record "\x11\x80" therefore produced
//     an mp4a entry declaring **zero channels**, which is not a sample entry a
//     player can start a decoder from. 6 and 14 passed too: a Configuration for
//     a 5.1 track nobody fed and the slate cannot fill, which is #148's defect
//     arriving by a door that does not cross the demux.
//
//   - an object type of 5 (HE-AAC) passed as "mp4a.40.5". Packaging one as if
//     it were AAC-LC produces an init a player trusts and a decoder rejects.
//     An AudioSpecificConfig states 5 or 29 explicitly, so it is refused here;
//     ADTS cannot state either, so HE-AAC over SRT, UDP or RTP reaches
//     validateADTSForM1 as LC and is packaged as LC at its core rate.
//
//   - a sampling frequency stated through the escape index — samplingFrequency-
//     Index 15 plus an explicit 24-bit value — reached 1 000 000 Hz, and
//     uint16(1000000) is **16 960**. An entry that says 17 kHz over a decoder
//     configuration that says 1 MHz.
//
// Refused by name rather than clamped, for boundedDimensions' reason: a clamp
// invents a fact about the bitstream, and an operator handed a sentence about
// the record can do something about it.
func boundedAACConfig(objectType, samplingFrequency, channels int) error {
	switch {
	case objectType != AACLCObjectType:
		return fmt.Errorf(
			"paramsets: AAC object type %d is not AAC-LC, which is the only one M1 packages",
			objectType)
	case samplingFrequency <= 0 || samplingFrequency > MaxAACSampleEntryRate:
		return fmt.Errorf(
			"paramsets: an AAC sampling frequency of %d Hz does not fit M1's mp4a sample entry",
			samplingFrequency)
	case channels < MinAACChannelConfiguration || channels > MaxAACChannelConfiguration:
		return fmt.Errorf(
			"paramsets: an AAC channel_configuration of %d is neither mono nor stereo, which are "+
				"the only two M1 packages and the only two its slate can fill", channels)
	}
	return nil
}
