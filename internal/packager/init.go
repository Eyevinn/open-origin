package packager

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This is where mp4ff's mux half lives, and the wrapping is deliberate: an mp4ff
// type never leaves this package (NFR-10). The floor is v0.61.0. What crosses in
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

	// InbandParamSets is PKG-1's carriage decision for this track, as the mux
	// half needs it: false — the zero value — is avc1/hvc1 with the parameter
	// sets in the decoder configuration, and true is avc3/hev1 with them
	// required nowhere in it and riding in every sync sample instead.
	//
	// It is a bool and not the channel document's word because this package
	// takes one decision from it and the decision is binary. internal/config
	// owns the vocabulary (config.CarriageOutOfBand, config.CarriageInband)
	// and api.ClassificationPolicy carries the same fact to the classifier, so
	// the word is translated once, where a Configuration's tracks are
	// described.
	InbandParamSets bool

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
	// reads the name: the relationship is stated, not parsed. The thumbnail
	// track iframe.ThumbnailSuffix names is the other derived kind, and is
	// never stated here: its sheets bypass the packager (ADR-0010).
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
		if err := describeVideo(trak, spec.ParamSets, spec.InbandParamSets); err != nil {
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

	// The brands are derived from the boxes rather than stated: the lowest
	// ISO/IEC 14496-12 Annex E brand that the moov and the fragments this
	// package writes need, and cmfc, whose CMAF header rules (one track,
	// default-base-is-moof, tfdt) GenerateFtyp checks rather than takes on trust.
	// The fragment features are mp4ff's defaults because the fragments are
	// mp4ff's CreateFragment: styp, tfdt, trun version 1, default-base-is-moof.
	ftyp, err := init.GenerateFtyp(mp4.FtypOptions{CMAF: mp4.BrandCmfc})
	if err != nil {
		return nil, fmt.Errorf("packager: the init segment for %s is not a CMAF header: %w", spec.ID, err)
	}
	init.SetFtyp(ftyp)

	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		return nil, fmt.Errorf("packager: encoding the init segment for %s: %w", spec.ID, err)
	}
	return out.Bytes(), nil
}

// describeVideo writes the video sample entry PKG-1's carriage policy asks for,
// and it is the only place in this repository that decides between the two.
//
// avc1 with the sets in the avcC *is* out-of-band carriage: out of band means out
// of the sample band, so the sets travel in the init and never between the access
// units — and hvc1 with the sets in the hvcC is the same statement in HEVC's
// vocabulary. That is the default, and it is the encrypted/FairPlay/Safari path
// PKG-1 reserves it for.
//
// avc3 and hev1 with includePS false are the other half of the split, and the
// pairing is not a style choice: the entry name is a decoder's instruction about
// where to look. A decoder handed avc1 may read the avcC once and never inspect
// the samples for a parameter set, so an avc1 whose sets changed mid-stream is
// an init that lies; avc3 says the sets are in the band and that whatever the
// configuration record holds is not authoritative. Which is why the two arms
// move together, and why nothing here writes avc3 with the sets still inside —
// that combination is legal and means "look in both places", which is the one
// thing this build has no policy for. The samples' half of the inband promise is
// fragment.go's prepend, on every sync sample (m3-contribution AD-8, ADR-0004).
//
// mp4ff enforces one diagonal of that pairing and not the other, measured at
// the v0.56.0 floor by running it: SetHEVCDescriptor refuses "hvc1" with
// includePS false ("must include parameter sets for hvc1"), while
// SetAVCDescriptor accepts "avc3" with includePS true and writes the sets into
// the avcC anyway. So three of the four wrong combinations fail somewhere and
// one of them — an avc3 that also carries its sets — encodes cleanly. That is
// the combination carriage_test.go reads the avcC back for.
//
// Any other video codec is refused by name: detection is broader than support
// (DEMUX-2), and AV1 in particular is detected, named and alarmed upstream while
// staying unpackaged (ADR-0014). AV1 has no carriage choice at all and this
// argument does not reach it — av01 is the only sample entry, av1C is always
// present, and the sequence header repeated per key frame is already the
// resilience avc3/hev1 buys for the other two (PKG-1, ADR-0014).
func describeVideo(trak *mp4.TrakBox, sets api.ParamSets, inband bool) error {
	switch sets.Codec {
	case api.CodecAVC:
		sps, pps, err := paramsets.SplitAVC(sets.Records)
		if err != nil {
			return err
		}
		entry := "avc1"
		if inband {
			entry = "avc3"
		}
		if err := trak.SetAVCDescriptor(entry, sps, pps, !inband); err != nil {
			return fmt.Errorf("setting the %s descriptor: %w", entry, err)
		}
		return describeColour(trak.Mdia.Minf.Stbl.Stsd.AvcX, sets)
	case api.CodecHEVC:
		vps, sps, pps, err := paramsets.SplitHEVC(sets.Records)
		if err != nil {
			return err
		}
		entry := "hvc1"
		if inband {
			entry = "hev1"
		}
		if err := trak.SetHEVCDescriptor(entry, vps, sps, pps, nil, !inband); err != nil {
			return fmt.Errorf("setting the %s descriptor: %w", entry, err)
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

// inbandParamSetNALs is the samples' half of inband carriage: the
// Configuration's parameter sets, length-prefixed in the framing the payload
// already uses, ready to be written in front of a sync sample's own bytes.
//
// It is built once per fragmenter and never per sample, and that is the
// invariant rather than an optimisation. Under inband carriage the
// Configuration's records are frozen for its life — a change that altered an
// init-defining field opened a new Configuration, and one that altered nothing
// init-defining was absorbed and left these records alone — so what the samples
// carry is always what the Configuration was described from (m3-contribution
// AD-8). A prefix rebuilt per sample would be the same bytes computed a
// thousand times a minute and, worse, a place for a later change to make the
// wire disagree with the init.
//
// The framing is a byte concatenation and never a re-parse. internal/demux/es
// length-prefixes every NAL with the four-byte length an avcC or hvcC with
// lengthSizeMinusOne=3 declares (es/doc.go, es/avc.go's lengthPrefix), and the
// packager writes that framing verbatim, so a parameter-set record becomes a
// NAL unit in the sample by gaining its own four-byte length in front of it.
//
// The order within each kind is the bitstream's, because paramsets.SplitAVC and
// SplitHEVC preserve it (HA-4); the order *between* kinds is the configuration
// record's — SPS then PPS, and VPS then SPS then PPS for HEVC — which is the
// order a decoder needs them in, each one referring only backwards.
//
// An empty result means nothing is prepended: out-of-band carriage, an audio
// track, or a codec with no carriage choice.
func inbandParamSetNALs(spec TrackSpec) ([]byte, error) {
	if !spec.InbandParamSets || spec.Kind != paramsets.KindVideo {
		return nil, nil
	}

	var records [][]byte
	switch spec.ParamSets.Codec {
	case api.CodecAVC:
		sps, pps, err := paramsets.SplitAVC(spec.ParamSets.Records)
		if err != nil {
			return nil, fmt.Errorf("packager: the inband sets for track %s: %w", spec.ID, err)
		}
		records = append(append(records, sps...), pps...)
	case api.CodecHEVC:
		vps, sps, pps, err := paramsets.SplitHEVC(spec.ParamSets.Records)
		if err != nil {
			return nil, fmt.Errorf("packager: the inband sets for track %s: %w", spec.ID, err)
		}
		records = append(append(append(records, vps...), sps...), pps...)
	default:
		// Refused by name rather than silently carrying nothing, for
		// describeVideo's reason: a track this function cannot frame is a track
		// whose inband promise would be false, and an avc3-shaped init over
		// samples with no sets in them is undecodable from any point.
		return nil, fmt.Errorf(
			"packager: track %s asks for inband parameter sets and codec %q has no inband framing",
			spec.ID, spec.ParamSets.Codec)
	}

	size := 0
	for _, record := range records {
		size += nalLengthPrefix + len(record)
	}
	out := make([]byte, 0, size)
	for _, record := range records {
		out = binary.BigEndian.AppendUint32(out, uint32(len(record)))
		out = append(out, record...)
	}
	return out, nil
}

// nalLengthPrefix is the four-byte NAL length an avcC or hvcC with
// lengthSizeMinusOne=3 declares, which is the framing internal/demux/es hands
// this package and the only one it writes (es/avc.go's lengthPrefix, stated
// there for the same reason: the prefix size is declared once in the init and
// every sample in the Configuration uses it).
const nalLengthPrefix = 4
