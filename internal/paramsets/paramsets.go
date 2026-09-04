package paramsets

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This is the parse half of the mp4ff wrap, and the wrapping is deliberate: an
// mp4ff type never leaves this package (NFR-10). What crosses in is
// api.ParamSets — raw records plus a CodecID — and what crosses out is strings,
// integers and the records themselves, which is why the v0.52 to v0.55 rename of
// sei.CEA608 to sei.CTA608 could not have broken anything outside this file or
// internal/packager's init.go, the mux half.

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
			// SEI and everything else are not init-defining and are carried in
			// the samples, where the bitstream put them.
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
			// SEI and everything else are not init-defining and are carried in
			// the samples, where the bitstream put them.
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
// mp4ff v0.55.0 subtracts the frame crop from the coded size without checking
// that it fits — avc/sps.go:234 on a uint, and hevc/sps.go's SPS.ImageSize on a
// uint32 — and all of the offsets involved are exponential-Golomb values read
// straight off the bitstream. A crop larger than the picture therefore underflows
// to something near 2^64 or 2^32, and neither parser returns an error for it
// (NFR-10: an upstream's sharp edge is blunted in the adapter that wraps it, not
// discovered in a manifest). HEVC has a second door to the same room:
// pic_width_in_luma_samples is itself unbounded and merely truncated to uint32,
// so it needs no crop at all to state four billion.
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
		described, err := dolbyOf(sets)
		if err != nil {
			return "", 0, 0, fmt.Errorf("paramsets: %w", err)
		}
		return described.entry, described.sampleRate, described.channels, nil
	case api.CodecAAC:
		if len(sets.Records) == 0 {
			return "", 0, 0, errors.New("paramsets: an aac track needs an AudioSpecificConfig record")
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

// dolbyDescription is what a dac3/dec3 record says about its track: the sample
// entry it belongs in, and the two numbers a manifest states beside the codec
// string.
//
// The decoded box is deliberately not a field here. It is an mp4ff type, and one
// of those never leaves this package (NFR-10), so the caller that actually needs
// a box — internal/packager, muxing an init — decodes the record itself, on the
// far side of the validation below.
type dolbyDescription struct {
	entry      string
	sampleRate int
	channels   int
}

// dolbyOf decodes the record back into the box the demux derived, and checks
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
func dolbyOf(sets api.ParamSets) (dolbyDescription, error) {
	if len(sets.Records) == 0 {
		return dolbyDescription{}, fmt.Errorf("a %s track needs a dac3 or dec3 record", sets.Codec)
	}
	decoded, err := mp4.DecodeBox(0, bytes.NewReader(sets.Records[0]))
	if err != nil {
		return dolbyDescription{}, fmt.Errorf("decoding the %s record: %w", sets.Codec, err)
	}

	switch box := decoded.(type) {
	case *mp4.Dac3Box:
		if sets.Codec != api.CodecAC3 {
			return dolbyDescription{}, fmt.Errorf("codec %q arrived with a dac3 record", sets.Codec)
		}
		if int(box.FSCod) >= len(mp4.AC3SampleRates) {
			return dolbyDescription{}, fmt.Errorf("the dac3 record's sample rate code %d is reserved", box.FSCod)
		}
		channels, _ := box.ChannelInfo()
		return dolbyDescription{
			entry:      "ac-3",
			sampleRate: box.SamplingFrequency(), channels: channels,
		}, nil
	case *mp4.Dec3Box:
		if sets.Codec != api.CodecEAC3 {
			return dolbyDescription{}, fmt.Errorf("codec %q arrived with a dec3 record", sets.Codec)
		}
		if len(box.EC3Subs) == 0 {
			return dolbyDescription{}, errors.New("the dec3 record carries no independent substream")
		}
		if int(box.EC3Subs[0].FSCod) >= len(mp4.AC3SampleRates) {
			return dolbyDescription{}, fmt.Errorf("the dec3 record's sample rate code %d is reserved",
				box.EC3Subs[0].FSCod)
		}
		channels, _ := box.ChannelInfo()
		return dolbyDescription{
			entry:      "ec-3",
			sampleRate: mp4.AC3SampleRates[box.EC3Subs[0].FSCod], channels: channels,
		}, nil
	default:
		return dolbyDescription{}, fmt.Errorf("a %s track's record decodes as %q, want dac3 or dec3",
			sets.Codec, decoded.Type())
	}
}
