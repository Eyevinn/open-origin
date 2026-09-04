package paramsets

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The manifest-facing readers, tested against records a real encoder emitted or
// a real box encoder produced. Two questions: what a well-formed epoch says
// about its track, and what happens to a codec identity no reader here claims —
// which has to be a refusal naming the codec, because the alternative is a
// manifest stating numbers nobody parsed.

// The HEVC parameter sets are internal/demux/testdata/capture-hevc.ts's own,
// extracted through the independent route the demux goldens use (ffmpeg remux,
// mp4ff readback), so the expected codec string below is what mp4ff derives from
// the same SPS on that route rather than a value this package computed for
// itself. They are copied rather than imported for the reason every package in
// this tree keeps its own literal fixture bytes: a fixture shared between two
// packages is a fixture neither one can change.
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

// testSPS and testPPS are a real AVC High profile parameter set pair, carried as
// bytes because that is how they travel everywhere else in this system.
var (
	testSPS = []byte{
		0x67, 0x64, 0x00, 0x15, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x62,
		0xd9, 0x60,
	}
	testPPS = []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
)

// testASC is an AAC-LC AudioSpecificConfig for 48 kHz stereo, built rather than
// typed so a reader can see which three numbers it is.
var testASC = func() []byte {
	var out bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: 2,
		SamplingFrequency:    48000,
	}
	if err := config.Encode(&out); err != nil {
		panic("paramsets: the test's AudioSpecificConfig does not encode: " + err.Error())
	}
	return out.Bytes()
}()

func hevcSets() api.ParamSets {
	return api.ParamSets{
		Codec:   api.CodecHEVC,
		Records: [][]byte{testHEVCVPS, testHEVCSPS, testHEVCPPS},
	}
}

func avcSets() api.ParamSets {
	return api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{testSPS, testPPS}}
}

func aacSets() api.ParamSets {
	return api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{testASC}}
}

// ac3Sets and eac3Sets carry the records the demux derives from the two Dolby
// captures: an encoded dac3/dec3 box (ETSI TS 102 366 Annex F), built here
// through mp4ff directly so this package's tests do not depend on the framer
// they cross-check.
func ac3Sets(t *testing.T) api.ParamSets {
	t.Helper()
	return api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{encodeTestBox(t, &mp4.Dac3Box{
		FSCod: 0, BSID: 8, BSMod: 0, ACMod: 2, LFEOn: 0, BitRateCode: 10,
	})}}
}

func eac3Sets(t *testing.T) api.ParamSets {
	t.Helper()
	return api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{encodeTestBox(t, &mp4.Dec3Box{
		DataRate: 384,
		EC3Subs:  []mp4.EC3Sub{{FSCod: 0, BSID: 16, ACMod: 7, LFEOn: 1}},
	})}}
}

func encodeTestBox(t *testing.T, box mp4.Box) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := box.Encode(&out); err != nil {
		t.Fatalf("encoding the %s record: %v", box.Type(), err)
	}
	return out.Bytes()
}

func TestTheManifestFacingReadersDescribeHEVCAndDolby(t *testing.T) {
	// The expected string is what mp4ff derives from the same SPS on the
	// independent extraction route, and what ffprobe reads off the capture as
	// Main profile level 93.
	codec, err := VideoCodecString(hevcSets())
	if err != nil {
		t.Fatalf("the HEVC codec string: %v", err)
	}
	if codec != "hvc1.1.6.L93.90" {
		t.Errorf("the HEVC codec string is %q, want hvc1.1.6.L93.90", codec)
	}
	width, height, err := VideoDimensions(hevcSets())
	if err != nil {
		t.Fatalf("the HEVC dimensions: %v", err)
	}
	if width != 1280 || height != 720 {
		t.Errorf("the HEVC dimensions are %dx%d, want 1280x720", width, height)
	}

	for want, spec := range map[string]struct {
		sets     api.ParamSets
		rate     int
		channels int
	}{
		"ac-3": {ac3Sets(t), 48000, 2},
		"ec-3": {eac3Sets(t), 48000, 6},
	} {
		codec, rate, channels, err := AudioCodecString(spec.sets)
		if err != nil {
			t.Fatalf("the %s codec string: %v", want, err)
		}
		if codec != want || rate != spec.rate || channels != spec.channels {
			t.Errorf("the audio description is (%q, %d, %d), want (%q, %d, %d)",
				codec, rate, channels, want, spec.rate, spec.channels)
		}
	}
}

func TestTheManifestFacingReadersRefuseUnsupportedCodecsByName(t *testing.T) {
	video := avcSets()
	video.Codec = api.CodecAV1
	if _, _, err := VideoDimensions(video); err == nil || !strings.Contains(err.Error(), "av1") {
		t.Errorf("the dimension reader treated AV1 records as AVC: %v", err)
	}
	if _, err := VideoCodecString(video); err == nil || !strings.Contains(err.Error(), "av1") {
		t.Errorf("the video codec reader treated AV1 records as AVC: %v", err)
	}

	audio := aacSets()
	audio.Codec = api.CodecID("ac4")
	if _, _, _, err := AudioCodecString(audio); err == nil || !strings.Contains(err.Error(), "ac4") {
		t.Errorf("the audio codec reader treated AC-4 records as AAC: %v", err)
	}
}

// TestADolbyRecordThatContradictsItsCodecIsRefusedByTheReader is the derivation
// side of the seam internal/packager's init test covers on the mux side:
// nothing between the demux and here has vouched for the bytes, so a dec3
// arriving under the ac3 identity — or a record that is no box at all — is
// refused by name rather than described as something it is not. It matters here
// because this is the only validation either half performs: the packager now
// asks this function first and decodes the record afterwards.
func TestADolbyRecordThatContradictsItsCodecIsRefusedByTheReader(t *testing.T) {
	swapped := ac3Sets(t)
	swapped.Records = eac3Sets(t).Records
	if _, _, _, err := AudioCodecString(swapped); err == nil ||
		!strings.Contains(err.Error(), "dec3") {
		t.Errorf("an ac3 track with a dec3 record was described anyway: %v", err)
	}

	garbage := eac3Sets(t)
	garbage.Records = [][]byte{{0x01, 0x02, 0x03}}
	if _, _, _, err := AudioCodecString(garbage); err == nil {
		t.Error("a record that is no box at all was described anyway")
	}
}

// TestKindOfMapsTheCodecIdentitiesBothRenderersGroupBy pins the mapping the two
// manifest renderers share. A codec that moved sides here would put a track in
// an AdaptationSet of the wrong kind and a rendition group it does not belong
// to, in both protocols at once.
func TestKindOfMapsTheCodecIdentitiesBothRenderersGroupBy(t *testing.T) {
	for codec, want := range map[api.CodecID]TrackKind{
		api.CodecAAC:  KindAudio,
		api.CodecAC3:  KindAudio,
		api.CodecEAC3: KindAudio,
		api.CodecAVC:  KindVideo,
		api.CodecHEVC: KindVideo,
		api.CodecAV1:  KindVideo,
	} {
		if got := KindOf(api.ParamSets{Codec: codec}); got != want {
			t.Errorf("KindOf(%s) is %q, want %q", codec, got, want)
		}
	}
}

// The hostile side of the same two readers.
//
// Both sequence parameter sets below are written with mp4ff's own EBSP writer
// rather than transcribed as bytes, for one reason worth stating: a
// hand-transcribed hostile fixture that mp4ff rejects for some unrelated reason
// produces a test that passes while asserting nothing, and there is no way to
// see that from the test. Building the bitstream field by field means the same
// builder produces the conforming case and the crafted one, differing only in
// the offsets under test — and every assertion below first checks that mp4ff
// *accepted* the crafted set and produced the out-of-range number, so a fixture
// that stopped being hostile fails loudly rather than quietly.

// craftAVCSPS writes an AVC sequence parameter set for a picture of the given
// size in macroblocks, cropped by the given offsets. Baseline profile with
// pic_order_cnt_type 2 keeps the syntax to the fields that matter here; the crop
// units for 4:2:0 progressive are 2 horizontally and 2 vertically, which is what
// mp4ff multiplies these offsets by (avc/sps.go:216).
func craftAVCSPS(widthInMbs, heightInMbs uint, crop bool, left, right, top, bottom uint) []byte {
	var out bytes.Buffer
	w := bits.NewEBSPWriter(&out)
	w.Write(0x67, 8) // nal_ref_idc 3, nal_unit_type 7
	w.Write(66, 8)   // profile_idc, Baseline
	w.Write(0, 8)    // constraint flags and reserved bits
	w.Write(31, 8)   // level_idc
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0) // log2_max_frame_num_minus4
	w.WriteExpGolomb(2) // pic_order_cnt_type
	w.WriteExpGolomb(1) // max_num_ref_frames
	w.Write(0, 1)       // gaps_in_frame_num_value_allowed_flag
	w.WriteExpGolomb(widthInMbs - 1)
	w.WriteExpGolomb(heightInMbs - 1)
	w.Write(1, 1) // frame_mbs_only_flag
	w.Write(1, 1) // direct_8x8_inference_flag
	if crop {
		w.Write(1, 1)
		w.WriteExpGolomb(left)
		w.WriteExpGolomb(right)
		w.WriteExpGolomb(top)
		w.WriteExpGolomb(bottom)
	} else {
		w.Write(0, 1)
	}
	w.Write(0, 1) // vui_parameters_present_flag
	w.WriteRbspTrailingBits()
	if err := w.AccError(); err != nil {
		panic("paramsets: the test's AVC SPS does not encode: " + err.Error())
	}
	return out.Bytes()
}

// craftHEVCSPS writes an HEVC sequence parameter set for a picture of the given
// size in luma samples, with the given conformance window. Main profile, one
// temporal sub-layer, 4:2:0 — so mp4ff's SPS.ImageSize multiplies each offset
// pair by two (hevc/sps.go:493).
func craftHEVCSPS(picWidth, picHeight uint, window bool, left, right, top, bottom uint) []byte {
	var out bytes.Buffer
	w := bits.NewEBSPWriter(&out)
	w.Write(0x42, 8) // nal_unit_type 33
	w.Write(0x01, 8) // nuh_layer_id 0, nuh_temporal_id_plus1 1
	w.Write(0, 4)    // sps_video_parameter_set_id
	w.Write(0, 3)    // sps_max_sub_layers_minus1
	w.Write(1, 1)    // sps_temporal_id_nesting_flag

	// profile_tier_level, no sub-layers.
	w.Write(0, 2)           // general_profile_space
	w.Write(0, 1)           // general_tier_flag
	w.Write(1, 5)           // general_profile_idc, Main
	w.Write(0x60000000, 32) // general_profile_compatibility_flags
	w.Write(0, 24)          // general constraint indicator flags, first half
	w.Write(0, 24)          // and second
	w.Write(93, 8)          // general_level_idc

	w.WriteExpGolomb(0) // sps_seq_parameter_set_id
	w.WriteExpGolomb(1) // chroma_format_idc, 4:2:0
	w.WriteExpGolomb(picWidth)
	w.WriteExpGolomb(picHeight)
	if window {
		w.Write(1, 1)
		w.WriteExpGolomb(left)
		w.WriteExpGolomb(right)
		w.WriteExpGolomb(top)
		w.WriteExpGolomb(bottom)
	} else {
		w.Write(0, 1)
	}
	w.WriteExpGolomb(0) // bit_depth_luma_minus8
	w.WriteExpGolomb(0) // bit_depth_chroma_minus8
	w.WriteExpGolomb(4) // log2_max_pic_order_cnt_lsb_minus4
	w.Write(1, 1)       // sps_sub_layer_ordering_info_present_flag
	w.WriteExpGolomb(1) // sps_max_dec_pic_buffering_minus1
	w.WriteExpGolomb(0) // sps_max_num_reorder_pics
	w.WriteExpGolomb(0) // sps_max_latency_increase_plus1
	w.WriteExpGolomb(0) // log2_min_luma_coding_block_size_minus3
	w.WriteExpGolomb(3) // log2_diff_max_min_luma_coding_block_size
	w.WriteExpGolomb(0) // log2_min_luma_transform_block_size_minus2
	w.WriteExpGolomb(3) // log2_diff_max_min_luma_transform_block_size
	w.WriteExpGolomb(0) // max_transform_hierarchy_depth_inter
	w.WriteExpGolomb(0) // max_transform_hierarchy_depth_intra
	w.Write(0, 1)       // scaling_list_enabled_flag
	w.Write(1, 1)       // amp_enabled_flag
	w.Write(1, 1)       // sample_adaptive_offset_enabled_flag
	w.Write(0, 1)       // pcm_enabled_flag
	w.WriteExpGolomb(0) // num_short_term_ref_pic_sets
	w.Write(0, 1)       // long_term_ref_pics_present_flag
	w.Write(1, 1)       // sps_temporal_mvp_enabled_flag
	w.Write(1, 1)       // strong_intra_smoothing_enabled_flag
	w.Write(0, 1)       // vui_parameters_present_flag
	w.Write(0, 1)       // sps_extension_present_flag
	w.WriteRbspTrailingBits()
	if err := w.AccError(); err != nil {
		panic("paramsets: the test's HEVC SPS does not encode: " + err.Error())
	}
	return out.Bytes()
}

func craftedAVCSets(sps []byte) api.ParamSets {
	return api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{sps, testPPS}}
}

func craftedHEVCSets(sps []byte) api.ParamSets {
	return api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{testHEVCVPS, sps, testHEVCPPS}}
}

// TestAConformingCropIsStillReadExactly is the half of the bound that would be
// easy to lose: 1920x1088 cropped to 1920x1080 is what every 1080p AVC encoder
// emits, and a bound that refused it would be worse than the underflow it exists
// for. The HEVC pair is the same picture through the conformance window.
func TestAConformingCropIsStillReadExactly(t *testing.T) {
	width, height, err := VideoDimensions(craftedAVCSets(craftAVCSPS(120, 68, true, 0, 0, 0, 4)))
	if err != nil {
		t.Fatalf("a conforming AVC crop was refused: %v", err)
	}
	if width != 1920 || height != 1080 {
		t.Errorf("the cropped AVC picture is %dx%d, want 1920x1080", width, height)
	}

	width, height, err = VideoDimensions(craftedHEVCSets(craftHEVCSPS(1920, 1088, true, 0, 0, 0, 4)))
	if err != nil {
		t.Fatalf("a conforming HEVC conformance window was refused: %v", err)
	}
	if width != 1920 || height != 1080 {
		t.Errorf("the windowed HEVC picture is %dx%d, want 1920x1080", width, height)
	}
}

// TestACropLargerThanThePictureIsRefusedByName is the defect itself. mp4ff
// subtracts the crop from the coded size on an unsigned type and returns no
// error, so the reader has to be the one that notices — before the number
// reaches an MPD's @width, an HLS RESOLUTION, or the @bandwidth that
// timing.NominalVideoBandwidth derives from it.
func TestACropLargerThanThePictureIsRefusedByName(t *testing.T) {
	// Proven hostile before it is used: mp4ff accepts this set and reports a
	// height that has wrapped past the largest picture there is. If mp4ff ever
	// starts refusing it, this fails here rather than passing on downstream.
	crafted := craftAVCSPS(120, 68, true, 0, 0, 0, 1000)
	parsed, err := avc.ParseSPSNALUnit(crafted, false)
	if err != nil {
		t.Fatalf("mp4ff refused the crafted AVC SPS, so the fixture proves nothing: %v", err)
	}
	if parsed.Height <= maxCodedDimension {
		t.Fatalf("the crafted AVC SPS reports a %d-sample height, which has not underflowed",
			parsed.Height)
	}
	if int(parsed.Height) >= 0 {
		t.Errorf("mp4ff's underflowed height converts to %d, expected a negative int",
			int(parsed.Height))
	}

	if _, _, err := VideoDimensions(craftedAVCSets(crafted)); err == nil {
		t.Error("an AVC picture cropped past its own size was described anyway")
	} else if !strings.Contains(err.Error(), "avc") {
		t.Errorf("the refusal does not name the codec: %v", err)
	}

	// The codec string reads the profile, constraint and level bytes and never
	// touches a dimension, so the same hostile set still describes its own codec.
	// That is asserted rather than assumed: it is the reason VideoCodecString
	// needs no bound of its own.
	codec, err := VideoCodecString(craftedAVCSets(crafted))
	if err != nil {
		t.Fatalf("the AVC codec string: %v", err)
	}
	if codec != "avc1.42001F" {
		t.Errorf("the AVC codec string is %q, want avc1.42001F", codec)
	}
}

// TestTheHEVCReaderIsBoundedInBothOfItsDirections. HEVC's arithmetic is uint32
// rather than uint, so its underflow is a large positive int rather than a
// negative one — and it has a second door the AVC path does not: mp4ff truncates
// pic_width_in_luma_samples to uint32 without bounding it, so an HEVC set can
// state four billion samples with no conformance window at all.
func TestTheHEVCReaderIsBoundedInBothOfItsDirections(t *testing.T) {
	for name, crafted := range map[string][]byte{
		"a conformance window larger than the picture": craftHEVCSPS(1920, 1088, true, 0, 0, 0, 1000),
		"an unbounded pic_width_in_luma_samples":       craftHEVCSPS(4000000000, 720, false, 0, 0, 0, 0),
	} {
		parsed, err := hevc.ParseSPSNALUnit(crafted)
		if err != nil {
			t.Fatalf("mp4ff refused %s, so the fixture proves nothing: %v", name, err)
		}
		width, height := parsed.ImageSize()
		if width <= maxCodedDimension && height <= maxCodedDimension {
			t.Fatalf("%s reports %dx%d, which is in range", name, width, height)
		}

		if _, _, err := VideoDimensions(craftedHEVCSets(crafted)); err == nil {
			t.Errorf("%s was described anyway", name)
		} else if !strings.Contains(err.Error(), "hevc") {
			t.Errorf("the refusal for %s does not name the codec: %v", name, err)
		}

		// hevc.CodecString reads only the profile/tier/level structure, so it is
		// unaffected for the AVC path's reason.
		if _, err := VideoCodecString(craftedHEVCSets(crafted)); err != nil {
			t.Errorf("the HEVC codec string for %s: %v", name, err)
		}
	}
}

// TestADegenerateSPSIsRefusedRatherThanRendered. Zero is the other end of the
// same bound: a 0x0 picture is not a resolution, and it reaches
// timing.NominalVideoBandwidth as a zero-pixel rendition.
func TestADegenerateSPSIsRefusedRatherThanRendered(t *testing.T) {
	// 120 macroblocks wide cropped by exactly 120*16/2 units is nothing left.
	crafted := craftAVCSPS(120, 68, true, 0, 960, 0, 0)
	parsed, err := avc.ParseSPSNALUnit(crafted, false)
	if err != nil {
		t.Fatalf("mp4ff refused the crafted AVC SPS, so the fixture proves nothing: %v", err)
	}
	if parsed.Width != 0 {
		t.Fatalf("the crafted AVC SPS reports a %d-sample width, want 0", parsed.Width)
	}
	if _, _, err := VideoDimensions(craftedAVCSets(crafted)); err == nil {
		t.Error("a 0-sample-wide picture was described anyway")
	}
}
