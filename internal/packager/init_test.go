package packager

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
