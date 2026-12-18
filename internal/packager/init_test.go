package packager

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The HEVC and Dolby halves of the init surface, beside the AVC and AAC halves
// fragment_test.go carries. Same two-question split as there: the goldens catch
// a change nobody meant to make, and the box readings catch a change that is
// wrong — an hev1 where PKG-1 requires hvc1, an hvcC missing a parameter-set
// array, a channel count that contradicts the dac3 beside it.

// The HEVC parameter sets are internal/demux/testdata/capture-hevc.ts's own,
// extracted through the independent route the demux goldens use (ffmpeg remux,
// mp4ff readback) — so an init built here is built from records a real encoder
// emitted, and the expected codec string below is what mp4ff derives from the
// same SPS on that route rather than a value this package computed for itself.
var (
	testHEVCVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
	}
	testHEVCSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
		0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
		0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
	}
	testHEVCPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}
)

func hevcSpec() TrackSpec {
	return TrackSpec{
		ID: "v720h", Kind: paramsets.KindVideo, Timescale: timing.VideoTimescale,
		ParamSets: api.ParamSets{
			Codec:   api.CodecHEVC,
			Records: [][]byte{testHEVCVPS, testHEVCSPS, testHEVCPPS},
		},
	}
}

// ac3Spec and eac3Spec carry the records the demux derives from the two Dolby
// captures: an encoded dac3/dec3 box (ETSI TS 102 366 Annex F), built here
// through mp4ff directly so this package's tests do not depend on the framer
// they cross-check.
func ac3Spec(t *testing.T) TrackSpec {
	t.Helper()
	return TrackSpec{
		ID: "a-ac3", Kind: paramsets.KindAudio, Timescale: 48000,
		ParamSets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{encodeTestBox(t, &mp4.Dac3Box{
			FSCod: 0, BSID: 8, BSMod: 0, ACMod: 2, LFEOn: 0, BitRateCode: 10,
		})}},
	}
}

func eac3Spec(t *testing.T) TrackSpec {
	t.Helper()
	return TrackSpec{
		ID: "a-eac3", Kind: paramsets.KindAudio, Timescale: 48000,
		ParamSets: api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{encodeTestBox(t, &mp4.Dec3Box{
			DataRate: 384,
			EC3Subs:  []mp4.EC3Sub{{FSCod: 0, BSID: 16, ACMod: 7, LFEOn: 1}},
		})}},
	}
}

func encodeTestBox(t *testing.T, box mp4.Box) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := box.Encode(&out); err != nil {
		t.Fatalf("encoding the %s record: %v", box.Type(), err)
	}
	return out.Bytes()
}

func TestTheHEVCAndDolbyInitSegmentsAreGoldens(t *testing.T) {
	for name, spec := range map[string]TrackSpec{
		"hevc-init": hevcSpec(),
		"ac3-init":  ac3Spec(t),
		"eac3-init": eac3Spec(t),
	} {
		data, err := InitSegment(spec)
		if err != nil {
			t.Fatalf("the %s: %v", name, err)
		}
		testgolden.Assert(t, name, data)
	}
}

// TestTheHEVCInitCarriesItsParameterSetsOutOfBand reads the boxes back rather
// than trusting the golden: hvc1 and not hev1 is PKG-1's carriage decision, and
// an hvcC missing one of the three arrays is an init a decoder cannot start
// from even though it encodes fine.
func TestTheHEVCInitCarriesItsParameterSetsOutOfBand(t *testing.T) {
	video := mustInit(t, hevcSpec())

	trak := video.Moov.Traks[0]
	if got, want := trak.Mdia.Mdhd.Timescale, uint32(timing.VideoTimescale); got != want {
		t.Errorf("the video track's timescale is %d, want TIME-2's %d", got, want)
	}

	stsd := trak.Mdia.Minf.Stbl.Stsd
	if stsd.HvcX == nil {
		t.Fatal("the init carries no hvc1/hev1 sample entry")
	}
	if got := stsd.HvcX.Type(); got != "hvc1" {
		t.Fatalf("the sample entry is %q, want hvc1 — out-of-band carriage is PKG-1's decision", got)
	}
	if stsd.HvcX.HvcC == nil {
		t.Fatal("the hvc1 entry has no hvcC decoder configuration")
	}
	for naluType, want := range map[hevc.NaluType][]byte{
		hevc.NALU_VPS: testHEVCVPS,
		hevc.NALU_SPS: testHEVCSPS,
		hevc.NALU_PPS: testHEVCPPS,
	} {
		nalus := stsd.HvcX.HvcC.GetNalusForType(naluType)
		if len(nalus) != 1 || !bytes.Equal(nalus[0], want) {
			t.Errorf("the hvcC carries %d %s records; the out-of-band set must be the bitstream's, verbatim",
				len(nalus), naluType)
		}
	}
	if w, h := stsd.HvcX.Width, stsd.HvcX.Height; w != 1280 || h != 720 {
		t.Errorf("the sample entry says %dx%d, want the SPS's 1280x720", w, h)
	}
}

// TestTheDolbyInitsCarryTheRecordTheDemuxDerived is the same reading for the
// two audio entries: the dac3/dec3 child must be the record verbatim, and the
// entry's own rate and channel fields must be read from it rather than assumed
// — the mono-AAC incident, one codec family later.
func TestTheDolbyInitsCarryTheRecordTheDemuxDerived(t *testing.T) {
	ac3 := mustInit(t, ac3Spec(t)).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if ac3.AC3 == nil || ac3.AC3.Dac3 == nil {
		t.Fatal("the AC-3 init has no ac-3 sample entry with a dac3 child")
	}
	if got := ac3.AC3.ChannelCount; got != 2 {
		t.Errorf("the ac-3 entry declares %d channels, want the dac3's 2", got)
	}
	if got := ac3.AC3.SampleRate; got != 48000 {
		t.Errorf("the ac-3 entry declares %d Hz, want the dac3's 48000", got)
	}
	if got := ac3.AC3.Dac3.ACMod; got != 2 {
		t.Errorf("the dac3 says acmod %d, want the record's 2", got)
	}

	eac3 := mustInit(t, eac3Spec(t)).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if eac3.EC3 == nil || eac3.EC3.Dec3 == nil {
		t.Fatal("the E-AC-3 init has no ec-3 sample entry with a dec3 child")
	}
	if got := eac3.EC3.ChannelCount; got != 6 {
		t.Errorf("the ec-3 entry declares %d channels, want the dec3's 5.1 = 6", got)
	}
	if got := eac3.EC3.Dec3.DataRate; got != 384 {
		t.Errorf("the dec3 says %d kbps, want the record's 384", got)
	}
}

// TestADolbyRecordThatContradictsItsCodecIsRefused covers the seam the records
// cross as bytes: nothing between the demux and here has vouched for them, so a
// dec3 arriving under the ac3 identity — or a record that is no box at all — is
// refused by name rather than described as something it is not.
func TestADolbyRecordThatContradictsItsCodecIsRefused(t *testing.T) {
	swapped := ac3Spec(t)
	swapped.ParamSets.Records = eac3Spec(t).ParamSets.Records
	if _, err := InitSegment(swapped); err == nil || !strings.Contains(err.Error(), "dec3") {
		t.Errorf("an ac3 track with a dec3 record was described anyway: %v", err)
	}

	garbage := eac3Spec(t)
	garbage.ParamSets.Records = [][]byte{{0x01, 0x02, 0x03}}
	if _, err := InitSegment(garbage); err == nil {
		t.Error("a record that is no box at all was described anyway")
	}
}

// TestAnHEVCTrackMissingAParameterSetKindIsRefusedByName: an hvc1 init needs
// all three kinds, and the failure has to say which one is missing rather than
// index past the end of an empty array.
func TestAnHEVCTrackMissingAParameterSetKindIsRefusedByName(t *testing.T) {
	spec := hevcSpec()
	spec.ParamSets.Records = [][]byte{testHEVCSPS, testHEVCPPS}

	_, err := InitSegment(spec)
	if err == nil || !strings.Contains(err.Error(), "VPS") {
		t.Errorf("an HEVC track with no VPS failed with %v, want an error naming the VPS", err)
	}
}

// The HDR parameter sets and records are internal/demux/testdata/capture-hevc-hdr10.ts's
// own, arriving here the way they arrive from the demux: three parameter sets
// and then two single-message SEI NAL units, 137 before 144. The SEI bytes are
// literals rather than something mp4ff encoded in this file, so that what the
// boxes below say is checked against x265's command line and not against the
// writer that produced the records.
var (
	testHEVCHDRVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
	}
	testHEVCHDRSPS = []byte{
		0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
		0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
		0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
	}
	testHEVCHDRPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}

	// A prefix SEI NAL unit (type 39, so 0x4E 0x01) carrying payload type 137
	// of 24 bytes:
	// G(13250,34500) B(7500,3000) R(34000,16000) WP(15635,16450) L(10000000,1).
	// The 00 00 03 near the end is the emulation prevention byte a minimum
	// luminance of 1 forces.
	testMasteringRecord = []byte{
		0x4E, 0x01, 0x89, 0x18,
		0x33, 0xC2, 0x86, 0xC4,
		0x1D, 0x4C, 0x0B, 0xB8,
		0x84, 0xD0, 0x3E, 0x80,
		0x3D, 0x13, 0x40, 0x42,
		0x00, 0x98, 0x96, 0x80,
		0x00, 0x00, 0x03, 0x00, 0x01,
		0x80,
	}

	// The same, for payload type 144 of 4 bytes: MaxCLL 1000, MaxFALL 400.
	testLightLevelRecord = []byte{0x4E, 0x01, 0x90, 0x04, 0x03, 0xE8, 0x01, 0x90, 0x80}
)

func hevcHDRSpec() TrackSpec {
	return TrackSpec{
		ID: "v720hdr", Kind: paramsets.KindVideo, Timescale: timing.VideoTimescale,
		ParamSets: api.ParamSets{
			Codec: api.CodecHEVC,
			Records: [][]byte{testHEVCHDRVPS, testHEVCHDRSPS, testHEVCHDRPPS,
				testMasteringRecord, testLightLevelRecord},
		},
	}
}

// colourBoxesOf returns the three colour boxes a visual sample entry carries,
// and asserts the one structural rule about where they sit: after the codec
// configuration box, which is where ISO/IEC 14496-12 12.1.5 to 12.1.7 put the
// optional descriptors of a visual sample entry and where a player looking past
// the avcC expects to find them.
//
// colr has no named field on mp4ff's sample entry the way Mdcv and Clli do, so
// it is found by walking the children — which is also the only way to see the
// order.
func colourBoxesOf(t *testing.T, entry *mp4.VisualSampleEntryBox) (
	*mp4.ColrBox, *mp4.MdcvBox, *mp4.ClliBox,
) {
	t.Helper()
	if entry == nil {
		t.Fatal("the init carries no visual sample entry")
	}

	var (
		colr   *mp4.ColrBox
		config = -1
		colrAt = -1
		mdcvAt = -1
		clliAt = -1
	)
	for i, child := range entry.Children {
		switch box := child.(type) {
		case *mp4.AvcCBox, *mp4.HvcCBox:
			config = i
		case *mp4.ColrBox:
			colr, colrAt = box, i
		case *mp4.MdcvBox:
			mdcvAt = i
		case *mp4.ClliBox:
			clliAt = i
		}
	}
	if config < 0 {
		t.Fatal("the sample entry carries no decoder configuration box")
	}
	for name, at := range map[string]int{"colr": colrAt, "mdcv": mdcvAt, "clli": clliAt} {
		if at >= 0 && at < config {
			t.Errorf("the %s box is child %d and the codec configuration is child %d; "+
				"the colour boxes follow the configuration", name, at, config)
		}
	}
	return colr, entry.Mdcv, entry.Clli
}

// TestEveryVideoInitStatesItsColourAndAnSDROneStatesNothingElse is the rule
// PKG-13 turns on, over both codecs' SDR captures.
//
// colr is there even though neither capture described a colour, and it says so
// in the CICP's own vocabulary — 2, "unspecified", three times — because HLS's
// VIDEO-RANGE has to be answered for every rendition and an absent box leaves a
// player to infer a colour volume from the resolution. mdcv and clli are absent
// rather than zero-filled, because a mastering display with no primaries and no
// peak is a claim about the content rather than a silence about it.
func TestEveryVideoInitStatesItsColourAndAnSDROneStatesNothingElse(t *testing.T) {
	for name, spec := range map[string]TrackSpec{
		"avc1": videoSpec(),
		"hvc1": hevcSpec(),
	} {
		stsd := mustInit(t, spec).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
		entry := stsd.AvcX
		if entry == nil {
			entry = stsd.HvcX
		}

		colr, mdcv, clli := colourBoxesOf(t, entry)
		if colr == nil {
			t.Fatalf("the %s init carries no colr box; every video init states its colour", name)
		}
		if colr.ColorType != "nclx" {
			t.Errorf("the %s colr is of type %q, want nclx — on-screen colours, not an ICC profile",
				name, colr.ColorType)
		}
		if colr.ColorPrimaries != 2 || colr.TransferCharacteristics != 2 || colr.MatrixCoefficients != 2 {
			t.Errorf("the %s colr says %d/%d/%d, want the standard's 2/2/2 for a stream that described nothing",
				name, colr.ColorPrimaries, colr.TransferCharacteristics, colr.MatrixCoefficients)
		}
		if colr.FullRangeFlag {
			t.Errorf("the %s colr claims full range for a capture with no video signal type", name)
		}
		if mdcv != nil || clli != nil {
			t.Errorf("the %s init carries mdcv %v and clli %v for a stream with no HDR SEI",
				name, mdcv, clli)
		}
	}
}

// TestAnHDRInitCarriesTheColourVolumeItsEncoderWasGiven reads back every number
// x265 was told to put in the bitstream.
//
// The primary order is the one thing here that a well-formed box cannot catch:
// index 0 is green, 1 is blue, 2 is red (ISO/IEC 23008-2 D.3.28), and a
// transposed triple encodes and decodes exactly as cleanly as a correct one. So
// all six coordinates are pinned rather than a checksum of them.
func TestAnHDRInitCarriesTheColourVolumeItsEncoderWasGiven(t *testing.T) {
	stsd := mustInit(t, hevcHDRSpec()).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	colr, mdcv, clli := colourBoxesOf(t, stsd.HvcX)

	// colorprim=bt2020, transfer=smpte2084, colormatrix=bt2020nc, and no
	// full-range flag: 9, 16, 9, limited.
	if colr == nil {
		t.Fatal("the HDR init carries no colr box")
	}
	if colr.ColorPrimaries != 9 || colr.TransferCharacteristics != 16 || colr.MatrixCoefficients != 9 {
		t.Errorf("the colr says %d/%d/%d, want BT.2020 / PQ / BT.2020 non-constant as 9/16/9",
			colr.ColorPrimaries, colr.TransferCharacteristics, colr.MatrixCoefficients)
	}
	if colr.FullRangeFlag {
		t.Error("the colr claims full range; x265 wrote no full-range flag")
	}

	// master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1),
	// verbatim: the string is already written in SEI 137's own units, so nothing
	// is scaled on the way in and a mismatch here is a real disagreement rather
	// than a rounding argument.
	if mdcv == nil {
		t.Fatal("the HDR init carries no mdcv box")
	}
	if mdcv.DisplayPrimariesX != [3]uint16{13250, 7500, 34000} ||
		mdcv.DisplayPrimariesY != [3]uint16{34500, 3000, 16000} {
		t.Errorf("the mdcv primaries are X=%v Y=%v, want G(13250,34500) B(7500,3000) R(34000,16000)",
			mdcv.DisplayPrimariesX, mdcv.DisplayPrimariesY)
	}
	if mdcv.WhitePointX != 15635 || mdcv.WhitePointY != 16450 {
		t.Errorf("the mdcv white point is (%d, %d), want D65 at (15635, 16450)",
			mdcv.WhitePointX, mdcv.WhitePointY)
	}
	if mdcv.MaxDisplayMasteringLuminance != 10000000 || mdcv.MinDisplayMasteringLuminance != 1 {
		t.Errorf("the mdcv luminance is %d over %d, want L(10000000,1) — a 1000 cd/m² peak "+
			"in increments of 0.0001",
			mdcv.MaxDisplayMasteringLuminance, mdcv.MinDisplayMasteringLuminance)
	}

	// max-cll=1000,400 is MaxCLL and then MaxFALL. Two numbers of the same kind
	// in a fixed order, so both are pinned rather than one.
	if clli == nil {
		t.Fatal("the HDR init carries no clli box")
	}
	if clli.MaxContentLightLevel != 1000 || clli.MaxPicAverageLightLevel != 400 {
		t.Errorf("the clli says MaxCLL %d and MaxFALL %d, want 1000 and 400",
			clli.MaxContentLightLevel, clli.MaxPicAverageLightLevel)
	}
}

// TestOneHDRMessageWithoutTheOtherWritesOneBox: an encoder may write a
// mastering display and no content light level, and the box with no message
// behind it must simply not appear. Zero-filling it would tell a display the
// brightest pixel in the content is black.
func TestOneHDRMessageWithoutTheOtherWritesOneBox(t *testing.T) {
	spec := hevcHDRSpec()
	spec.ParamSets.Records = spec.ParamSets.Records[:4]

	stsd := mustInit(t, spec).Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	_, mdcv, clli := colourBoxesOf(t, stsd.HvcX)
	if mdcv == nil {
		t.Error("the mastering display record wrote no mdcv box")
	}
	if clli != nil {
		t.Errorf("a clli box of %+v was written for a stream that stated no content light level", clli)
	}
}
