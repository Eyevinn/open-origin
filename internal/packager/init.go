package packager

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This is where mp4ff lives, and the wrapping is deliberate: an mp4ff type never
// leaves this package (NFR-10). What crosses in is api.ParamSets — raw records
// plus a CodecID — and what crosses out is bytes, which is why the v0.52 to v0.55
// rename of sei.CEA608 to sei.CTA608 could not have broken anything outside this
// file.
//
// M1 carries parameter sets out-of-band only: avc1, not avc3 (PKG-1). Unified
// output means DASH and HLS share one set of bytes, so the carriage answer has to
// satisfy the pickiest consumer, and that is Safari and mediastreamvalidator. The
// consequence is recorded in ADR-0008's terms: a paramset change is always
// definitive, so the inband-absorbed class never fires in M1.

// aacLC is MPEG-4 audio object type 2 — AAC-LC. HE-AAC and its SBR signalling are
// out of the MVP (TIME-4), so an AudioSpecificConfig naming anything else is
// reported rather than approximated.
const aacLC byte = 2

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
// descriptor is built, and refusing it there names the track and the codec. A
// third kind here would only move that refusal somewhere it can say less.
func KindOf(sets api.ParamSets) TrackKind {
	switch sets.Codec {
	case api.CodecAAC, api.CodecAC3, api.CodecEAC3:
		return KindAudio
	default:
		return KindVideo
	}
}

// TrackSpec is everything the packager needs about one track: what it carries,
// what timescale its samples are counted in, and the parameter sets its init
// segment is built from.
type TrackSpec struct {
	// ID is the track's name, which is also a storage-key component.
	ID api.TrackID

	// Kind is what the track carries.
	Kind TrackKind

	// Timescale is the track's media timescale — the Configuration's 240000 for
	// video, 48000 for audio (TIME-2).
	Timescale int64

	// ParamSets are the codec identity and the raw records the init is built
	// from.
	ParamSets api.ParamSets
}

// InitSegment builds one track's CMAF init segment: ftyp plus a moov carrying one
// trak and the mvex the fragments need (PKG-1).
//
// It is a pure function of the spec. Two nodes handed the same parameter sets
// produce byte-identical inits, which is what lets an init be a golden and what
// HA-4 requires of every byte a follower serves.
func InitSegment(spec TrackSpec) ([]byte, error) {
	if spec.Timescale <= 0 {
		return nil, fmt.Errorf("packager: track %s needs a positive timescale, got %d",
			spec.ID, spec.Timescale)
	}

	init := mp4.CreateEmptyInit()

	switch spec.Kind {
	case KindVideo:
		trak := init.AddEmptyTrack(uint32(spec.Timescale), "video", "und")
		if err := describeVideo(trak, spec.ParamSets); err != nil {
			return nil, fmt.Errorf("packager: describing track %s: %w", spec.ID, err)
		}
	case KindAudio:
		trak := init.AddEmptyTrack(uint32(spec.Timescale), "audio", "und")
		if err := describeAudio(trak, spec.ParamSets); err != nil {
			return nil, fmt.Errorf("packager: describing track %s: %w", spec.ID, err)
		}
	default:
		return nil, fmt.Errorf("packager: track %s has kind %q, which has no init descriptor",
			spec.ID, spec.Kind)
	}

	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		return nil, fmt.Errorf("packager: encoding the init segment for %s: %w", spec.ID, err)
	}
	return out.Bytes(), nil
}

// describeVideo writes the avc1 sample entry with the parameter sets inside it.
//
// avc1 with the sets in the avcC *is* out-of-band carriage: out of band means out
// of the sample band, so the sets travel in the init and never between the access
// units. avc3 is the other half of PKG-1's policy split — sets inband, no sets in
// the avcC — and it is a DRM-era decision M1 does not take.
func describeVideo(trak *mp4.TrakBox, sets api.ParamSets) error {
	if sets.Codec != api.CodecAVC {
		return fmt.Errorf("codec %q is detected but not packaged in M1 (DEMUX-2)", sets.Codec)
	}

	sps, pps, err := splitAVCParamSets(sets.Records)
	if err != nil {
		return err
	}
	if err := trak.SetAVCDescriptor("avc1", sps, pps, true); err != nil {
		return fmt.Errorf("setting the avc1 descriptor: %w", err)
	}
	return nil
}

// describeAudio writes the mp4a sample entry from the AudioSpecificConfig the
// demux captured.
func describeAudio(trak *mp4.TrakBox, sets api.ParamSets) error {
	if sets.Codec != api.CodecAAC {
		return fmt.Errorf("codec %q is detected but not packaged in M1 (DEMUX-2)", sets.Codec)
	}
	if len(sets.Records) == 0 {
		return errors.New("an aac track needs an AudioSpecificConfig record")
	}

	config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(sets.Records[0]))
	if err != nil {
		return fmt.Errorf("decoding the AudioSpecificConfig: %w", err)
	}
	if config.ObjectType != aacLC {
		return fmt.Errorf("aac object type %d is not AAC-LC; HE-AAC and SBR are out of the MVP (TIME-4)",
			config.ObjectType)
	}
	// The sample entry's rate field is 16 bits, so a rate it cannot hold has to be
	// refused rather than truncated into a different stream's description. The ADTS
	// table reaches 96 kHz, so this is reachable from a real feed.
	if config.SamplingFrequency > maxSampleRate {
		return fmt.Errorf("a sampling frequency of %d Hz does not fit an mp4a sample entry",
			config.SamplingFrequency)
	}

	// Not mp4ff's SetAACDescriptor: it hardcodes ChannelConfiguration: 2 and
	// re-encodes the AudioSpecificConfig from an object type and a rate, so a mono
	// track ships an init segment claiming stereo — the playlist's CHANNELS, read
	// from the record below, would then contradict the bytes it describes. The
	// captured record *is* the out-of-band paramset (PKG-1), so it is carried
	// verbatim and the channel count is read from it rather than assumed.
	esds := mp4.CreateEsdsBox(sets.Records[0])
	trak.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateAudioSampleEntryBox(
		"mp4a", uint16(config.ChannelConfiguration), audioSampleSize,
		uint16(config.SamplingFrequency), esds))
	return nil
}

const (
	// audioSampleSize is the mp4a sample entry's bit depth. It describes the box
	// and not the coded audio — AAC is not PCM — and 16 is what every packager
	// writes there, mp4ff included.
	audioSampleSize = 16

	// maxSampleRate is what the sample entry's 16-bit rate field can hold.
	maxSampleRate = 1<<16 - 1
)

// splitAVCParamSets sorts the epoch's records into SPS and PPS by NAL unit type.
//
// The records arrive in the order the bitstream carried them and the order is
// preserved within each kind, so the avcC this produces is a function of the
// bitstream rather than of a map iteration (HA-4).
func splitAVCParamSets(records [][]byte) (sps, pps [][]byte, err error) {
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

// VideoDimensions reports the coded picture size an SPS declares. It is here
// rather than in internal/dash because this is the package that owns the codec
// parsers, and a renderer must not learn what an SPS is.
func VideoDimensions(sets api.ParamSets) (width, height int, err error) {
	sps, _, err := splitAVCParamSets(sets.Records)
	if err != nil {
		return 0, 0, err
	}
	parsed, err := avc.ParseSPSNALUnit(sps[0], false)
	if err != nil {
		return 0, 0, fmt.Errorf("packager: parsing the SPS: %w", err)
	}
	return int(parsed.Width), int(parsed.Height), nil
}

// AVCCodecString is the RFC 6381 codecs value for an AVC track — avc1 followed by
// the profile, constraint and level bytes an SPS declares.
func AVCCodecString(sets api.ParamSets) (string, error) {
	sps, _, err := splitAVCParamSets(sets.Records)
	if err != nil {
		return "", err
	}
	parsed, err := avc.ParseSPSNALUnit(sps[0], false)
	if err != nil {
		return "", fmt.Errorf("packager: parsing the SPS: %w", err)
	}
	return fmt.Sprintf("avc1.%02X%02X%02X",
		parsed.Profile, parsed.ProfileCompatibility, parsed.Level), nil
}

// AACCodecString is the RFC 6381 codecs value for an AAC track, and the sampling
// rate and channel count a manifest states beside it.
func AACCodecString(sets api.ParamSets) (codec string, samplingRate, channels int, err error) {
	if len(sets.Records) == 0 {
		return "", 0, 0, errors.New("packager: an aac track needs an AudioSpecificConfig record")
	}
	config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(sets.Records[0]))
	if err != nil {
		return "", 0, 0, fmt.Errorf("packager: decoding the AudioSpecificConfig: %w", err)
	}
	return fmt.Sprintf("mp4a.40.%d", config.ObjectType),
		config.SamplingFrequency, int(config.ChannelConfiguration), nil
}
