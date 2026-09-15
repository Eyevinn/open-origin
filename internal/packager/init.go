package packager

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This is where mp4ff's mux half lives, and the wrapping is deliberate: an mp4ff
// type never leaves this package (NFR-10). The floor is v0.56.0. What crosses in
// is api.ParamSets — raw records plus a CodecID — and what crosses out is bytes,
// which is why the v0.52 to v0.55 rename of sei.CEA608 to sei.CTA608 could not
// have broken anything outside this file.
//
// v0.56.0 is worth a second illustration, because it is the case the wrap
// localises but cannot make harmless. It reshaped the audio sample entry this
// file builds: mp4.AudioSampleEntryBox gained a QuickTime version, revision
// level and vendor, and a CompressionID, and the encoder now writes those four
// fields where v0.55.0 wrote eight and four reserved zero bytes. Those bytes are
// ours and they are a golden, so somebody has to check — and the answer is that
// mp4.CreateAudioSampleEntryBox, which is the only way an audio entry is made
// here, leaves all four at zero, so mp4a, ac-3 and ec-3 encode byte for byte
// as before. The companion change is decode-side and reaches nothing: .mp3, lpcm,
// twos and sowt now decode as an audio sample entry rather than an UnknownBox
// and re-encode with zeroed packet-size bytes rather than verbatim, and the one
// place anything in this repository decodes a sample entry is
// internal/channel/gen.go, behind a //go:build ignore, over an ffmpeg remux
// whose audio entry is mp4a. A wrap keeps that check to one file; it does not
// perform it.
//
// The parse half is internal/paramsets: it splits an epoch's records by NAL unit
// type and derives what a manifest states about a track, and it hands back plain
// slices, strings and integers so a renderer never learns what an SPS is. The
// two halves meet on records, never on a decoded box — which is why describeDolby
// below re-decodes a record paramsets has already vouched for rather than being
// handed the box paramsets decoded.
//
// M1 carries parameter sets out-of-band only: avc1 and hvc1, never avc3 or
// hev1 (PKG-1). Unified output means DASH and HLS share one set of bytes, so
// the carriage answer has to satisfy the pickiest consumer, and that is Safari
// and mediastreamvalidator. The consequence is recorded in ADR-0008's terms: a
// paramset change is always definitive, so the inband-absorbed class never
// fires in M1.

// aacLC is MPEG-4 audio object type 2 — AAC-LC. HE-AAC and its SBR signalling are
// out of the MVP (TIME-4), so an AudioSpecificConfig naming anything else is
// reported rather than approximated.
const aacLC byte = 2

// TrackSpec is everything the packager needs about one track: what it carries,
// what timescale its samples are counted in, and the parameter sets its init
// segment is built from.
type TrackSpec struct {
	// ID is the track's name, which is also a storage-key component.
	ID api.TrackID

	// Kind is what the track carries.
	Kind paramsets.TrackKind

	// Timescale is the track's media timescale — the Configuration's 240000 for
	// video, 48000 for audio (TIME-2).
	Timescale int64

	// ParamSets are the codec identity and the raw records the init is built
	// from.
	ParamSets api.ParamSets

	// DerivedFrom names the video track this one carries the first sample of,
	// or is empty for a track the stream actually delivers.
	//
	// It is what makes PKG-12's second mechanism a *track* rather than a byte
	// range (AD-3). A derived track is packaged from the same units as its
	// parent, one per grid position — the IDR every position opens on (PKG-6) —
	// so its segment at position n is an I-frame and its playlist is an ordinary
	// media playlist plus EXT-X-I-FRAMES-ONLY. Nothing about the bytes is
	// special; what is special is which samples reach it, and that is Push's
	// answer rather than this file's.
	//
	// It is also what keeps the derived track out of MON-11. A sibling that
	// stalls must not decide readiness for a channel whose real tracks are fine,
	// so the per-track SLI, the refusal counter, the missed-deadline counter and
	// the missing-span rows are all withheld for one — see fragmenter.reporter
	// and fragmenter.recorder. The name is the parent's plus iframe.Suffix, and
	// internal/config refuses a declared track spelt that way, but nothing here
	// reads the name: the relationship is stated, not parsed.
	DerivedFrom api.TrackID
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
	case paramsets.KindVideo:
		trak := init.AddEmptyTrack(uint32(spec.Timescale), "video", "und")
		if err := describeVideo(trak, spec.ParamSets); err != nil {
			return nil, fmt.Errorf("packager: describing track %s: %w", spec.ID, err)
		}
	case paramsets.KindAudio:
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

// describeVideo writes the avc1 or hvc1 sample entry with the parameter sets
// inside it.
//
// avc1 with the sets in the avcC *is* out-of-band carriage: out of band means out
// of the sample band, so the sets travel in the init and never between the access
// units — and hvc1 with the sets in the hvcC is the same statement in HEVC's
// vocabulary. avc3/hev1 are the other half of PKG-1's policy split — sets inband,
// none required in the decoder configuration — and that is a DRM-era decision M1
// does not take. Any other video codec is refused by name: detection is broader
// than support (DEMUX-2), and AV1 in particular is detected, named and alarmed
// upstream while staying unpackaged (ADR-0014).
func describeVideo(trak *mp4.TrakBox, sets api.ParamSets) error {
	switch sets.Codec {
	case api.CodecAVC:
		sps, pps, err := paramsets.SplitAVC(sets.Records)
		if err != nil {
			return err
		}
		if err := trak.SetAVCDescriptor("avc1", sps, pps, true); err != nil {
			return fmt.Errorf("setting the avc1 descriptor: %w", err)
		}
		return describeColour(trak.Mdia.Minf.Stbl.Stsd.AvcX, sets)
	case api.CodecHEVC:
		vps, sps, pps, err := paramsets.SplitHEVC(sets.Records)
		if err != nil {
			return err
		}
		// includePS true and "hvc1" together are the out-of-band promise: the
		// hvcC carries complete parameter-set arrays, so nothing has to ride in
		// the samples (PKG-1).
		if err := trak.SetHEVCDescriptor("hvc1", vps, sps, pps, nil, true); err != nil {
			return fmt.Errorf("setting the hvc1 descriptor: %w", err)
		}
		return describeColour(trak.Mdia.Minf.Stbl.Stsd.HvcX, sets)
	default:
		return fmt.Errorf("codec %q is detected but not packaged in M1 (DEMUX-2)", sets.Codec)
	}
}

// describeColour writes the colour boxes that sit beside the codec
// configuration in a video sample entry: colr on every init, and mdcv and clli
// only when the stream carried the SEI messages behind them (DEMUX-13, PKG-13).
//
// The two rules are deliberately different, and the difference is the whole
// content of this function.
//
// colr is written always, SDR included, and when the bitstream described no
// colour it says so in the CICP's own vocabulary: 2, "unspecified", in each of
// the three fields. HLS's VIDEO-RANGE has to be answered for every rendition
// and a DASH client picking between two representations has to compare
// something, so "the stream stated nothing" is an answer worth 19 bytes;
// omitting the box would leave a player to infer a colour volume from the
// resolution, which is how a BT.709 ladder ends up rendered as BT.601. What is
// never written is a guess: internal/paramsets consults
// colour_description_present_flag rather than the three values behind it,
// because mp4ff leaves an absent description at 0 rather than at 2 and a rule
// keyed on the values would describe an SDR capture as having named BT.709.
//
// mdcv and clli are written only when the messages are there, and are never
// zero-filled. A colour volume of no primaries and a peak of nothing is not
// silence, it is a mastering display claim, and a display that trusted it would
// tone map a picture that needed no tone mapping. An encoder may write either
// message without the other, so each box is decided on its own.
//
// The boxes are built here and nowhere else, which is NFR-10's line rather than
// a preference: mp4.ColrBox, mp4.MdcvBox and mp4.ClliBox are mp4ff types and
// this file is the mux half of the wrap. What crosses the seam from
// internal/paramsets is integers.
func describeColour(entry *mp4.VisualSampleEntryBox, sets api.ParamSets) error {
	if entry == nil {
		return fmt.Errorf("the %s descriptor left no visual sample entry to describe", sets.Codec)
	}

	colour, err := paramsets.VideoColour(sets)
	if err != nil {
		return err
	}
	entry.AddChild(&mp4.ColrBox{
		ColorType:               mp4.ColorTypeOnScreenColors,
		ColorPrimaries:          colour.Primaries,
		TransferCharacteristics: colour.Transfer,
		MatrixCoefficients:      colour.Matrix,
		FullRangeFlag:           colour.FullRange,
	})

	hdr, err := paramsets.HDRMetadata(sets)
	if err != nil {
		return err
	}
	if hdr == nil {
		return nil
	}
	if mastering := hdr.Mastering; mastering != nil {
		entry.AddChild(mp4.CreateMdcvBox(
			mastering.PrimariesX, mastering.PrimariesY,
			mastering.WhitePointX, mastering.WhitePointY,
			mastering.MaxLuminance, mastering.MinLuminance))
	}
	if light := hdr.LightLevel; light != nil {
		entry.AddChild(mp4.CreateClliBox(light.MaxCLL, light.MaxFALL))
	}
	return nil
}

// describeAudio writes the audio sample entry from the record the demux
// captured: mp4a plus esds for AAC, ac-3 plus dac3 or ec-3 plus dec3 for the
// Dolby pair. Anything else is refused by name — AC-4 and MP2 are detected and
// alarmed upstream, never approximated here (DEMUX-2).
func describeAudio(trak *mp4.TrakBox, sets api.ParamSets) error {
	switch sets.Codec {
	case api.CodecAAC:
		return describeAAC(trak, sets)
	case api.CodecAC3, api.CodecEAC3:
		return describeDolby(trak, sets)
	default:
		return fmt.Errorf("codec %q is detected but not packaged in M1 (DEMUX-2)", sets.Codec)
	}
}

// describeAAC writes the mp4a sample entry from the AudioSpecificConfig the
// demux captured.
func describeAAC(trak *mp4.TrakBox, sets api.ParamSets) error {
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

// describeDolby writes the ac-3 or ec-3 sample entry with its dac3 or dec3
// child. The captured record *is* the box (ETSI TS 102 366 Annex F), carried
// verbatim for the reason the AAC path carries its AudioSpecificConfig
// verbatim: the out-of-band paramset is the demux's observation, and the rate
// and channel count beside it are read from it rather than assumed.
func describeDolby(trak *mp4.TrakBox, sets api.ParamSets) error {
	entry, sampleRate, channels, err := paramsets.AudioCodecString(sets)
	if err != nil {
		return err
	}
	// The captured record *is* the box (ETSI TS 102 366 Annex F), so the box
	// this muxes has to be the box the call above vouched for — and the only
	// thing making it so is that both sites name index 0. paramsets' DolbyOf
	// validates Records[0] and nothing else; a DolbyOf that ever selects a
	// different record — searching for the one that decodes as dac3, skipping a
	// leading record, tolerating a second — must carry this line with it, or
	// this package silently muxes bytes nobody checked and no test fails.
	//
	// Given that index, the decode cannot fail on a record AudioCodecString
	// accepted. The error return is the honest posture toward bytes all the
	// same.
	decoded, err := mp4.DecodeBox(0, bytes.NewReader(sets.Records[0]))
	if err != nil {
		return fmt.Errorf("decoding the %s record: %w", sets.Codec, err)
	}
	trak.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateAudioSampleEntryBox(
		entry, uint16(channels), audioSampleSize, uint16(sampleRate), decoded))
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
