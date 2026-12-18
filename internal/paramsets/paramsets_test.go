package paramsets

import (
	"bytes"
	"runtime"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/mp4ff/sei"

	"github.com/Eyevinn/open-origin/pkg/api"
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
// v0.56.0 subtracted the crop from the coded size on an unsigned type and
// returned no error; since v0.58.0 it refuses the set by naming the crop, so
// the number never reaches an MPD's @width, an HLS RESOLUTION, or the
// @bandwidth that timing.NominalVideoBandwidth derives from it. HEVC still
// needs this package's bound (TestTheHEVCReaderIsBoundedInBothOfItsDirections).
func TestACropLargerThanThePictureIsRefusedByName(t *testing.T) {
	crafted := craftAVCSPS(120, 68, true, 0, 0, 0, 1000)
	if _, err := avc.ParseSPSNALUnit(crafted, false); err == nil || !strings.Contains(err.Error(), "cropping") {
		t.Fatalf("mp4ff parsed the crafted AVC SPS with %s, want its crop refused by name", errString(err))
	}

	if _, _, err := VideoDimensions(craftedAVCSets(crafted)); err == nil {
		t.Error("an AVC picture cropped past its own size was described anyway")
	} else if !strings.Contains(err.Error(), "cropping") {
		t.Errorf("the refusal does not name the crop: %v", err)
	}

	// The codec string reads only the profile, constraint and level bytes, but
	// of a parsed SPS, so a set mp4ff refuses has no codec string either.
	if codec, err := VideoCodecString(craftedAVCSets(crafted)); err == nil {
		t.Errorf("the AVC codec string of a set mp4ff refuses is %q", codec)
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
// timing.NominalVideoBandwidth as a zero-pixel rendition. mp4ff refuses an AVC
// crop that leaves nothing since v0.58.0, so the bound's own zero check is
// HEVC's, whose conformance window mp4ff still subtracts unchecked.
func TestADegenerateSPSIsRefusedRatherThanRendered(t *testing.T) {
	// 120 macroblocks wide cropped by exactly 120*16/2 units is nothing left.
	avcCrafted := craftAVCSPS(120, 68, true, 0, 960, 0, 0)
	if _, _, err := VideoDimensions(craftedAVCSets(avcCrafted)); err == nil {
		t.Error("a 0-sample-wide AVC picture was described anyway")
	}

	// The same through HEVC's conformance window, in 4:2:0 chroma units.
	crafted := craftHEVCSPS(1920, 1088, true, 0, 960, 0, 0)
	parsed, err := hevc.ParseSPSNALUnit(crafted)
	if err != nil {
		t.Fatalf("mp4ff refused the crafted HEVC SPS, so the fixture proves nothing: %v", err)
	}
	if width, _ := parsed.ImageSize(); width != 0 {
		t.Fatalf("the crafted HEVC SPS reports a %d-sample width, want 0", width)
	}
	if _, _, err := VideoDimensions(craftedHEVCSets(crafted)); err == nil {
		t.Error("a 0-sample-wide HEVC picture was described anyway")
	}
}

// The colour half of the same surface, and it has a fixture on each side of its
// own rule: a capture that named its colour volume and a capture that did not.
//
// The parameter sets below are real encoders' own bytes for the reason every
// fixture in this file is: a set this package synthesised would only prove that
// its writer and its reader agree.
//
// testHEVCHDRSPS and its VPS and PPS are internal/demux/testdata/capture-hevc-
// hdr10.ts's, from libx265 4.3 under the command docs/internal/ffmpeg-references.md
// records — Main 10 with colorprim=bt2020, transfer=smpte2084 and
// colormatrix=bt2020nc.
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
)

// testBT709SPS and testBT709PPS are x264's, and they are here because no AVC
// capture in this tree describes its colour: every one of them is an ffmpeg
// encode with no colour flags, so all of them read as "the stream said nothing"
// and none of them can tell a reader that consulted the flag from one that did
// not. Produced by ffmpeg 9.0.1 / libx264, in docs/internal/ffmpeg-references.md's
// discipline:
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=320x240:rate=25:duration=0.2" \
//	  -c:v libx264 -preset ultrafast -pix_fmt yuv420p \
//	  -x264-params "colorprim=bt709:transfer=bt709:colormatrix=bt709:fullrange=on" \
//	  -f h264 bt709.264
//
// Full range as well as BT.709, deliberately: video_full_range_flag lives one
// bit in front of colour_description_present_flag, so a reader that lost its
// place in the VUI would get the range wrong too, and a fixture where the range
// is the common studio-swing default could not show it.
var (
	testBT709SPS = []byte{
		0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x05, 0xB8, 0x08, 0x08,
		0x0A, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x64, 0x1E,
		0x28, 0x55, 0x40,
	}
	testBT709PPS = []byte{0x68, 0xCE, 0x0F, 0xC8}
)

// The two sets above share an accident with every other colour this tree had
// described: primaries equal to matrix (9/16/9, 1/1/1). A reader that put
// matrix_coeffs where colour_primaries belongs returns the same Colour for both,
// and a mutation probe that did exactly that on the HEVC arm passed every test
// (C3, #366). The HDR set is limited range as well, so the HEVC arm's range was
// never read true either (C2).
//
// These two are the committed captures #366 added to break both accidents,
// copied out of the demuxed epochs of internal/demux/testdata's
// capture-avc-bt601-matrix.ts and capture-hevc-full-range.ts (the commands are
// in docs/internal/ffmpeg-references.md, "The two colour captures"):
//
//	testAVCBT601MatrixSPS  x264  1 / 1 / 6   limited
//	testHEVCFullRangeSPS   x265  1 / 13 / 6  full
//
// The HEVC one names three different numbers, so a transposition of any two of
// them is a different Colour; the AVC one gives that reader's arm its first
// primaries that are not its matrix.
var (
	testAVCBT601MatrixSPS = []byte{
		0x67, 0x64, 0x00, 0x1E, 0xAC, 0xB4, 0x05, 0x01, 0x7F, 0xCB, 0x80, 0xB5,
		0x01, 0x01, 0x06, 0x40, 0x00, 0x00, 0x03, 0x00, 0x40, 0x00, 0x00, 0x0C,
		0x83, 0xC5, 0x8B, 0xA8,
	}
	testAVCBT601MatrixPPS = []byte{0x68, 0xEF, 0x3C, 0xB0}

	testHEVCFullRangeVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x3F, 0x95, 0x94, 0x09,
	}
	testHEVCFullRangeSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x3F, 0xA0, 0x05, 0x02, 0x01, 0x71, 0xF2,
		0xE5, 0x95, 0x95, 0x29, 0x30, 0xBC, 0x05, 0xB8, 0x08, 0x68, 0x30, 0x20,
		0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
	}
	testHEVCFullRangePPS = []byte{0x44, 0x01, 0xC0, 0x73, 0xC1, 0x89}
)

func hevcHDRSets() api.ParamSets {
	return api.ParamSets{
		Codec:   api.CodecHEVC,
		Records: [][]byte{testHEVCHDRVPS, testHEVCHDRSPS, testHEVCHDRPPS},
	}
}

func bt709Sets() api.ParamSets {
	return api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{testBT709SPS, testBT709PPS}}
}

// TestTheColourReaderConsultsTheFlagAndNotTheValues is the regression for the
// trap #103 measured on the way to this task.
//
// capture-hevc.ts is an x265 encode with no colour flags, so its VUI sets
// video_signal_type_present_flag and leaves colour_description_present_flag
// clear — and behind that clear flag mp4ff leaves colour_primaries,
// transfer_characteristics and matrix_coeffs at 0 rather than at the 2 ISO/IEC
// 23008-2 E.3.1 says to infer. The first half of this test pins mp4ff's
// behaviour, because it is the thing that makes the second half necessary: a
// reader keyed on "primaries != 2" would read this SDR capture as having named
// its colour volume and write a colr box describing a colour the stream never
// stated.
func TestTheColourReaderConsultsTheFlagAndNotTheValues(t *testing.T) {
	parsed, err := hevc.ParseSPSNALUnit(testHEVCSPS)
	if err != nil {
		t.Fatalf("parsing the SDR SPS: %v", err)
	}
	vui := parsed.VUI
	if vui == nil || !vui.VideoSignalTypePresentFlag || vui.ColourDescriptionFlag {
		t.Fatalf("the SDR VUI is %+v; this fixture exists to have a video signal type and no colour description", vui)
	}
	if vui.ColourPrimaries != 0 || vui.TransferCharacteristics != 0 || vui.MatrixCoefficients != 0 {
		t.Errorf("mp4ff now leaves an absent colour description at %d/%d/%d rather than at 0; "+
			"the inference below may be its job again",
			vui.ColourPrimaries, vui.TransferCharacteristics, vui.MatrixCoefficients)
	}

	colour, err := VideoColour(hevcSets())
	if err != nil {
		t.Fatalf("reading the SDR colour: %v", err)
	}
	if colour.Present {
		t.Error("a stream with colour_description_present_flag clear was read as having described its colour")
	}
	if colour.Primaries != 2 || colour.Transfer != 2 || colour.Matrix != 2 {
		t.Errorf("the inferred description is %d/%d/%d, want the standard's 2/2/2 unspecified",
			colour.Primaries, colour.Transfer, colour.Matrix)
	}
	if colour.FullRange {
		t.Error("a VUI with video_full_range_flag clear was read as full range")
	}
}

// TestTheColourReaderReadsWhatTwoRealEncodersDescribed is the other side of the
// rule, once per codec, against values that were on the encoders' command lines
// rather than copied out of what they happened to write.
func TestTheColourReaderReadsWhatTwoRealEncodersDescribed(t *testing.T) {
	// colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc reaches the
	// bitstream as 9, 16 and 9 (ISO/IEC 23008-2 Tables E.3, E.4 and E.5), and
	// x265 writes no full-range flag, so a 10-bit HDR feed is still studio
	// swing.
	hdr, err := VideoColour(hevcHDRSets())
	if err != nil {
		t.Fatalf("reading the HDR colour: %v", err)
	}
	if want := (Colour{Primaries: 9, Transfer: 16, Matrix: 9, Present: true}); hdr != want {
		t.Errorf("the HDR capture reads as %+v, want %+v", hdr, want)
	}

	// fullrange=on with BT.709 everywhere: 1, 1, 1 and the range flag set.
	rec709, err := VideoColour(bt709Sets())
	if err != nil {
		t.Fatalf("reading the BT.709 colour: %v", err)
	}
	if want := (Colour{Primaries: 1, Transfer: 1, Matrix: 1, FullRange: true, Present: true}); rec709 != want {
		t.Errorf("the BT.709 set reads as %+v, want %+v", rec709, want)
	}
}

// TestOnlyPQAndHLGAreAnHDRTransfer is #557's one definition: the ingest paths
// withdraw a carried mdcv and clli on a new SPS this answers false for, so a
// false here on an HDR stream would strip an HDR10 init, and a true on an SDR
// one would leave an SDR init tone-mapped as HDR10.
func TestOnlyPQAndHLGAreAnHDRTransfer(t *testing.T) {
	// testHEVCHDRSPS with its colour description rewritten from 9/16/9 to
	// 9/18/9, the three bytes at bit 253 and nothing else.
	hlg := append([]byte{}, testHEVCHDRSPS...)
	copy(hlg[32:35], []byte{0x48, 0x90, 0x48})
	for name, tc := range map[string]struct {
		sets api.ParamSets
		want bool
	}{
		"x265 PQ (transfer 16)":                  {hevcHDRSets(), true},
		"the same SPS at HLG (transfer 18)":      {api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{testHEVCHDRVPS, hlg, testHEVCHDRPPS}}, true},
		"x264 BT.709 (transfer 1)":               {bt709Sets(), false},
		"x265 sRGB (transfer 13)":                {api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{testHEVCFullRangeVPS, testHEVCFullRangeSPS, testHEVCFullRangePPS}}, false},
		"an SPS that states no colour":           {api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{testSPS, testPPS}}, false},
		"a record the colour reader cannot read": {api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{testASC}}, false},
	} {
		if got := HDRTransfer(tc.sets); got != tc.want {
			t.Errorf("HDRTransfer(%s) = %t, want %t", name, got, tc.want)
		}
	}
}

// TestTheColourReaderKeepsEachCodePointInItsOwnFieldOnBothCodecs is #366's
// unit half: each arm of VideoColour against a stream whose primaries are not
// its matrix, and the HEVC arm against a stream that is full range. Probes C2
// and C3 survived every test until these two sets existed, because no stream
// before them could tell the right field from its neighbour.
func TestTheColourReaderKeepsEachCodePointInItsOwnFieldOnBothCodecs(t *testing.T) {
	for name, tc := range map[string]struct {
		sets api.ParamSets
		want Colour
	}{
		// colorprim=bt709:transfer=bt709:colormatrix=smpte170m, no range asked.
		"x264 1/1/6 limited": {
			sets: api.ParamSets{Codec: api.CodecAVC,
				Records: [][]byte{testAVCBT601MatrixSPS, testAVCBT601MatrixPPS}},
			want: Colour{Primaries: 1, Transfer: 1, Matrix: 6, Present: true},
		},
		// colorprim=bt709:transfer=iec61966-2-1:colormatrix=smpte170m:range=full.
		"x265 1/13/6 full": {
			sets: api.ParamSets{Codec: api.CodecHEVC,
				Records: [][]byte{testHEVCFullRangeVPS, testHEVCFullRangeSPS, testHEVCFullRangePPS}},
			want: Colour{Primaries: 1, Transfer: 13, Matrix: 6, FullRange: true, Present: true},
		},
	} {
		got, err := VideoColour(tc.sets)
		if err != nil {
			t.Fatalf("%s: reading the colour: %v", name, err)
		}
		if got != tc.want {
			t.Errorf("%s reads as %+v, want %+v", name, got, tc.want)
		}
	}
}

// TestTheAVCColourReaderAsksForTheWholeVUI pins the one argument that separates
// this reader from the two beside it.
//
// mp4ff stops reading an AVC VUI after the aspect ratio unless its second
// parameter says otherwise, and it reports the fields it never read as absent
// rather than as an error — so a colour reader that copied VideoDimensions'
// call would describe every AVC stream in the world as having stated nothing,
// and every test written against a capture with no colour flags would pass.
func TestTheAVCColourReaderAsksForTheWholeVUI(t *testing.T) {
	stopped, err := avc.ParseSPSNALUnit(testBT709SPS, false)
	if err != nil {
		t.Fatalf("parsing the BT.709 SPS: %v", err)
	}
	if stopped.VUI == nil || stopped.VUI.ColourDescriptionFlag {
		t.Fatalf("mp4ff now reads the colour description without being asked (%+v); "+
			"the argument this test is about may have changed meaning", stopped.VUI)
	}

	colour, err := VideoColour(bt709Sets())
	if err != nil {
		t.Fatalf("reading the BT.709 colour: %v", err)
	}
	if !colour.Present {
		t.Error("a stream that named BT.709 was read as having described no colour")
	}
}

// TestTheColourAndHDRReadersRefuseACodecTheyCannotDescribe: an epoch that is not
// video has no VUI and no SEI, and answering 2/2/2 for it would be inventing a
// colour for a sound. Refused by name, like every other reader here.
func TestTheColourAndHDRReadersRefuseACodecTheyCannotDescribe(t *testing.T) {
	if _, err := VideoColour(aacSets()); err == nil || !strings.Contains(err.Error(), "aac") {
		t.Errorf("VideoColour described an aac track: %v", err)
	}
	if _, err := HDRMetadata(aacSets()); err == nil || !strings.Contains(err.Error(), "aac") {
		t.Errorf("HDRMetadata described an aac track: %v", err)
	}
}

// x265's own HDR values, from the command line that produced
// internal/demux/testdata/capture-hevc-hdr10.ts:
// master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1)
// and max-cll=1000,400. Index 0 is green (ISO/IEC 23008-2 D.3.28), which is the
// one thing a writer of an mdcv box has to get right.
var (
	testMastering = &sei.MasteringDisplayColourVolumeSEI{
		DisplayPrimariesX:            [3]uint16{13250, 7500, 34000},
		DisplayPrimariesY:            [3]uint16{34500, 3000, 16000},
		WhitePointX:                  15635,
		WhitePointY:                  16450,
		MaxDisplayMasteringLuminance: 10000000,
		MinDisplayMasteringLuminance: 1,
	}
	testLightLevel = &sei.ContentLightLevelInformationSEI{
		MaxContentLightLevel:    1000,
		MaxPicAverageLightLevel: 400,
	}
)

// seiNALU frames a run of SEI messages as one NAL unit of the given codec, the
// way an encoder does: several messages in one NAL, emulation-prevented, with
// the rbsp trailing bits at the end.
func seiNALU(t *testing.T, codec api.CodecID, messages ...sei.SEIMessage) []byte {
	t.Helper()
	var out bytes.Buffer
	switch codec {
	case api.CodecAVC:
		out.WriteString("\x06")
	case api.CodecHEVC:
		out.WriteString("\x4E\x01")
	default:
		t.Fatalf("no SEI NAL unit header for codec %q", codec)
	}
	if err := sei.WriteSEIMessages(&out, messages); err != nil {
		t.Fatalf("writing the SEI messages: %v", err)
	}
	return out.Bytes()
}

// TestTheHDRRecordsSurviveTheTripFromAnAccessUnitToTheBoxValues walks the whole
// path this package owns, for both codecs: the SEI NAL an encoder wrote, the
// single-message records the demux appends to the epoch, and the numbers
// internal/packager puts in an mdcv and a clli.
//
// The NAL carries a third message the packager wants nothing to do with, which
// is the realistic shape — x265 writes 137, 144 and a 2472-byte unregistered
// build string in one NAL — and the point of it here is that the records that
// come out are two, small, and a function of the two messages alone.
func TestTheHDRRecordsSurviveTheTripFromAnAccessUnitToTheBoxValues(t *testing.T) {
	for _, codec := range []api.CodecID{api.CodecAVC, api.CodecHEVC} {
		t.Run(string(codec), func(t *testing.T) {
			nalu := seiNALU(t, codec,
				sei.NewSEIData(sei.SEIUserDataUnregisteredType, bytes.Repeat([]byte{0x2A}, 64)),
				testMastering, testLightLevel)

			mastering, light := HDRSEIIn(codec, nalu)
			if mastering == nil || light == nil {
				t.Fatalf("the NAL yielded mastering %v and light level %v; both messages are in it",
					mastering, light)
			}
			// A record is one message and nothing else: 24 or 4 payload bytes,
			// their type and size bytes, the trailing bits and the NAL header.
			// If the unregistered message rode along, the epoch's records would
			// change whenever an encoder's build string did.
			if len(mastering) > 32 || len(light) > 12 {
				t.Errorf("the records are %d and %d bytes; a single-message SEI NAL is smaller than that",
					len(mastering), len(light))
			}

			sets := bt709Sets()
			if codec == api.CodecHEVC {
				sets = hevcHDRSets()
			}
			sets.Records = append(sets.Records, mastering, light)

			hdr, err := HDRMetadata(sets)
			if err != nil {
				t.Fatalf("reading the HDR metadata back: %v", err)
			}
			if hdr == nil || hdr.Mastering == nil || hdr.LightLevel == nil {
				t.Fatalf("the epoch read back as %+v, want both messages", hdr)
			}
			want := MasteringDisplay{
				PrimariesX:  [3]uint16{13250, 7500, 34000},
				PrimariesY:  [3]uint16{34500, 3000, 16000},
				WhitePointX: 15635, WhitePointY: 16450,
				MaxLuminance: 10000000, MinLuminance: 1,
			}
			if *hdr.Mastering != want {
				t.Errorf("the mastering display reads as %+v, want x265's %+v", *hdr.Mastering, want)
			}
			if got := *hdr.LightLevel; got != (ContentLightLevel{MaxCLL: 1000, MaxFALL: 400}) {
				t.Errorf("the content light level reads as %+v, want MaxCLL 1000 and MaxFALL 400", got)
			}
		})
	}
}

// TestAnEpochThatDescribesNoHDRHasNone: the absent case is a nil and not a
// zero-filled struct, because internal/packager decides whether to write an
// mdcv box by asking this, and an mdcv full of zeros would tell a display the
// content was mastered on a monitor with no primaries and no peak.
func TestAnEpochThatDescribesNoHDRHasNone(t *testing.T) {
	for name, sets := range map[string]api.ParamSets{
		"hevc": hevcSets(),
		"avc":  avcSets(),
	} {
		hdr, err := HDRMetadata(sets)
		if err != nil {
			t.Fatalf("reading the %s epoch: %v", name, err)
		}
		if hdr != nil {
			t.Errorf("the %s epoch carries no SEI records and read as %+v, want nil", name, hdr)
		}
	}
}

// TestOnlyOneOfTheTwoMessagesIsStillAnAnswer: an encoder may write a mastering
// display without a content light level, and the box that has no message behind
// it must simply not be written. A reader that returned nil unless both were
// present would drop a real mdcv; one that filled the other in with zeros would
// invent a clli.
func TestOnlyOneOfTheTwoMessagesIsStillAnAnswer(t *testing.T) {
	sets := hevcHDRSets()
	mastering, light := HDRSEIIn(api.CodecHEVC, seiNALU(t, api.CodecHEVC, testMastering))
	if mastering == nil || light != nil {
		t.Fatalf("a NAL with only message 137 yielded mastering %v and light level %v", mastering, light)
	}
	sets.Records = append(sets.Records, mastering)

	hdr, err := HDRMetadata(sets)
	if err != nil {
		t.Fatalf("reading the epoch: %v", err)
	}
	if hdr == nil || hdr.Mastering == nil {
		t.Fatalf("the epoch read as %+v, want its mastering display", hdr)
	}
	if hdr.LightLevel != nil {
		t.Errorf("a content light level of %+v was invented for a stream that stated none", hdr.LightLevel)
	}
}

// TestAMalformedHDRMessageBecomesNoRecordAtAll: the extraction decodes before it
// re-encodes, so a payload of the wrong length never reaches the epoch — which
// is what keeps HDRMetadata's error return unreachable from a stream this
// package extracted, and keeps a broken SEI from failing an init for a picture
// that decodes fine.
func TestAMalformedHDRMessageBecomesNoRecordAtAll(t *testing.T) {
	for name, nalu := range map[string][]byte{
		"a mastering display two bytes short": seiNALU(t, api.CodecHEVC,
			sei.NewSEIData(sei.SEIMasteringDisplayColourVolumeType, make([]byte, 22))),
		"a content light level of one byte": seiNALU(t, api.CodecHEVC,
			sei.NewSEIData(sei.SEIContentLightLevelInformationType, make([]byte, 1))),
		"a NAL unit that is only a header":     {0x4E, 0x01},
		"a NAL unit that is not SEI at all":    testHEVCSPS,
		"a message that ends before its bytes": {0x4E, 0x01, 0x89, 0x18, 0x00, 0x01},
	} {
		mastering, light := HDRSEIIn(api.CodecHEVC, nalu)
		if mastering != nil || light != nil {
			t.Errorf("%s produced records (%v, %v)", name, mastering, light)
		}
	}
}

// TestAnSEIMessageCannotAskForMoreMemoryThanItsNALUnitHolds is the bound the
// fuzz targets in internal/demux/es rest on, measured here where the arithmetic
// is visible.
//
// mp4ff's own sei.ExtractSEIData accumulates payload_size from a run of 0xFF
// bytes and hands it to bits.EBSPReader.ReadBytes, which allocates that many
// bytes before reading one — so a NAL unit of nothing but 0xFF asks for 255
// times its own length. At internal/demux's default 8 MiB bound on a NAL unit
// that is two gigabytes, from a multicast group anyone on the segment can send
// to. eachSEIMessage refuses a payload longer than the NAL unit carrying it,
// which is sound because emulation prevention only ever adds bytes.
func TestAnSEIMessageCannotAskForMoreMemoryThanItsNALUnitHolds(t *testing.T) {
	// Payload type 137, then a size written as a run of 0xFF bytes: 1000 of them
	// declare 255,000 bytes of payload inside a 1005-byte NAL unit. That ratio
	// is the most this attack can ask for, because each byte spent on the size
	// field buys 255 bytes of declared payload.
	nalu := append([]byte{0x4E, 0x01, 0x89}, bytes.Repeat([]byte{0xFF}, 1000)...)
	nalu = append(nalu, 0x00, 0x80)

	// The ceiling has to sit between two measured numbers rather than near
	// zero, because the walk itself allocates: mp4ff's EBSP reader takes every
	// byte through encoding/binary.Read, which asks for one byte on the heap
	// each time. Measured at 1.0 times the NAL unit per reading, and at 16.0
	// under the race detector, which turns the runtime's tiny allocator off and
	// rounds each of those to a size class. Honouring the declared size would
	// be 255 times the NAL unit, so 64 leaves a factor of four on both sides.
	const (
		runs       = 50
		perNALUnit = 64
	)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for range runs {
		if mastering, light := HDRSEIIn(api.CodecHEVC, nalu); mastering != nil || light != nil {
			t.Fatal("a message declaring more payload than the NAL unit holds produced a record")
		}
	}
	runtime.ReadMemStats(&after)

	grew := after.TotalAlloc - before.TotalAlloc
	if ceiling := uint64(runs * perNALUnit * len(nalu)); grew > ceiling {
		t.Errorf("%d readings of a %d-byte NAL unit declaring 255000 bytes of payload allocated "+
			"%d bytes, %.1f per reading against a ceiling of %d",
			runs, len(nalu), grew, float64(grew)/runs, ceiling)
	}
}

// TestTheSamplingReaderReadsTheGridAndNotTheProfile is the reader's own test,
// and it exists because profile_idc only *bounds* the sample grid.
//
// High 4:2:2 admits 4:2:0, High 10 admits 8-bit, and every x264 High-profile
// encode in this tree is 4:2:0 8-bit under a profile that permits neither
// restriction to be assumed. So a comparison that read the codec string and
// called it the sample grid would be right about this tree's fixtures and wrong
// about the bitstream.
//
// The three fixtures are one command varied by one flag, from ffmpeg 9.0.1 /
// libx264:
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=320x240:rate=25:duration=0.2" \
//	  -c:v libx264 -preset ultrafast -pix_fmt {yuv420p,yuv422p,yuv420p10le} \
//	  -f h264 out.264
//
// Measured while producing them, and the reason the pairs in
// internal/channel/initfields_test.go are not isolated: **x264 will not hold a
// profile across a pixel format.** `-profile:v high422 -pix_fmt yuv420p`
// produced profile 0x42, byte-identical to plain 4:2:0 — the profile tracks the
// grid rather than the request.
func TestTheSamplingReaderReadsTheGridAndNotTheProfile(t *testing.T) {
	pps := []byte{0x68, 0xCE, 0x0F, 0xC8}
	for _, tc := range []struct {
		name string
		sps  []byte
		want Sampling
	}{
		{
			name: "yuv420p",
			sps: []byte{
				0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x04, 0x40, 0x00, 0x00,
				0x03, 0x00, 0x40, 0x00, 0x00, 0x0C, 0x83, 0xC5, 0x0A, 0xA8,
			},
			want: Sampling{Chroma: 1, LumaDepth: 8, ChromaDepth: 8},
		},
		{
			name: "yuv422p",
			sps: []byte{
				0x67, 0x7A, 0x00, 0x0D, 0xBC, 0xB4, 0x0A, 0x0F, 0xD8, 0x08, 0x80, 0x00,
				0x00, 0x03, 0x00, 0x80, 0x00, 0x00, 0x19, 0x07, 0x8A, 0x15, 0x50,
			},
			want: Sampling{Chroma: 2, LumaDepth: 8, ChromaDepth: 8},
		},
		{
			name: "yuv420p10le",
			sps: []byte{
				0x67, 0x6E, 0x00, 0x0D, 0xA6, 0xCB, 0x40, 0xA0, 0xFD, 0x80, 0x88, 0x00,
				0x00, 0x03, 0x00, 0x08, 0x00, 0x00, 0x03, 0x01, 0x90, 0x78, 0xA1, 0x55,
			},
			want: Sampling{Chroma: 1, LumaDepth: 10, ChromaDepth: 10},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sets := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{tc.sps, pps}}
			got, err := VideoSampling(sets)
			if err != nil {
				t.Fatalf("VideoSampling: %v", err)
			}
			if got != tc.want {
				t.Errorf("VideoSampling = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestTheSamplingReaderAnswersForHEVCToo, on the committed HEVC capture's own
// parameter sets: 4:2:0 8-bit, which is what x265's defaults produce and what
// internal/slate's patternRefusal is written against.
func TestTheSamplingReaderAnswersForHEVCToo(t *testing.T) {
	got, err := VideoSampling(hevcSets())
	if err != nil {
		t.Fatalf("VideoSampling: %v", err)
	}
	if want := (Sampling{Chroma: 1, LumaDepth: 8, ChromaDepth: 8}); got != want {
		t.Errorf("VideoSampling = %+v, want %+v", got, want)
	}
}

// TestTheSamplingReaderRefusesACodecItCannotRead: an AV1 track is detected,
// named and alarmed upstream while staying unpackaged (ADR-0014), and a reader
// that answered zero for it would let a comparison call two AV1 epochs
// identical because nothing was read.
func TestTheSamplingReaderRefusesACodecItCannotRead(t *testing.T) {
	if _, err := VideoSampling(api.ParamSets{Codec: api.CodecAAC}); err == nil {
		t.Error("VideoSampling answered for an audio codec")
	}
}

// TestTheSampleAspectRatioIsReadFromBothCodecsVUI is #1160's reader. The first
// three sets are real encoder output, one frame of testsrc2 through ffmpeg 8 with
// -vf setsar=…: libx264 at 720x576 16:11, which it writes as aspect_ratio_idc 4,
// and at 7:5, which is no Table E-1 entry and goes out as Extended_SAR; libx265
// at 1440x1080 4:3, aspect_ratio_idc 14. The rest are what the standard calls
// unspecified (ISO 14496-10 E.2.1), each read as square: no VUI in either codec,
// aspect_ratio_idc 0, and an Extended_SAR with a zero on either side.
func TestTheSampleAspectRatioIsReadFromBothCodecsVUI(t *testing.T) {
	x264PPS := []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
	for _, tc := range []struct {
		name         string
		sets         api.ParamSets
		wantW, wantH int
	}{
		{"x264 PAL 16:9", api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{
			0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xb4, 0x12, 0x6c, 0x10, 0x40, 0x00, 0x00, 0x03, 0x00,
			0x40, 0x00, 0x00, 0x0c, 0x83, 0xc5, 0x8b, 0x65, 0x80,
		}, x264PPS}}, 16, 11},
		{"x264 Extended_SAR", api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{
			0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xb4, 0x12, 0x6f, 0xfc, 0x00, 0x1c, 0x00, 0x14, 0x40,
			0x00, 0x00, 0x03, 0x00, 0x40, 0x00, 0x00, 0x0c, 0x83, 0xc5, 0x8b, 0x65, 0x80,
		}, x264PPS}}, 7, 5},
		{"x265 HDV", api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{{
			0x40, 0x01, 0x0c, 0x01, 0xff, 0xff, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03,
			0x00, 0x00, 0x03, 0x00, 0x78, 0x95, 0x98, 0x09,
		}, {
			0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03,
			0x00, 0x78, 0xa0, 0x02, 0xd0, 0x80, 0x10, 0xe5, 0x96, 0x56, 0x69, 0x24, 0xca, 0xf0, 0xe6, 0x80,
			0x80, 0x00, 0x00, 0x03, 0x00, 0x80, 0x00, 0x00, 0x0c, 0x84,
		}, testHEVCPPS}}, 4, 3},
		{"AVC with no VUI", craftedAVCSets(craftAVCSPS(120, 68, true, 0, 0, 0, 4)), 1, 1},
		{"HEVC with no VUI", craftedHEVCSets(craftHEVCSPS(1920, 1080, false, 0, 0, 0, 0)), 1, 1},
		{"aspect_ratio_idc 0", craftedAVCSets(craftSARSPS(0, 0, 0)), 1, 1},
		{"Extended_SAR 0:0", craftedAVCSets(craftSARSPS(255, 0, 0)), 1, 1},
		{"Extended_SAR 4:0", craftedAVCSets(craftSARSPS(255, 4, 0)), 1, 1},
		{"Extended_SAR 0:3", craftedAVCSets(craftSARSPS(255, 0, 3)), 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, h, err := SampleAspectRatio(tc.sets)
			if err != nil {
				t.Fatalf("SampleAspectRatio: %v", err)
			}
			if w != tc.wantW || h != tc.wantH {
				t.Errorf("SampleAspectRatio = %d:%d, want %d:%d", w, h, tc.wantW, tc.wantH)
			}
		})
	}
	if _, _, err := SampleAspectRatio(api.ParamSets{Codec: api.CodecAAC}); err == nil {
		t.Error("SampleAspectRatio answered for an audio codec")
	}
}

// craftSARSPS is a 1920x1080 Baseline SPS whose VUI states aspect_ratio_idc
// and, for 255 (Extended_SAR), the sar_width and sar_height given, and nothing
// else.
func craftSARSPS(idc, sarWidth, sarHeight uint) []byte {
	var out bytes.Buffer
	w := bits.NewEBSPWriter(&out)
	w.Write(0x67, 8) // nal_ref_idc 3, nal_unit_type 7
	w.Write(66, 8)   // profile_idc, Baseline
	w.Write(0, 8)    // constraint flags and reserved bits
	w.Write(40, 8)   // level_idc
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0) // log2_max_frame_num_minus4
	w.WriteExpGolomb(2) // pic_order_cnt_type
	w.WriteExpGolomb(1) // max_num_ref_frames
	w.Write(0, 1)       // gaps_in_frame_num_value_allowed_flag
	w.WriteExpGolomb(119)
	w.WriteExpGolomb(67)
	w.Write(1, 1) // frame_mbs_only_flag
	w.Write(1, 1) // direct_8x8_inference_flag
	w.Write(1, 1) // frame_cropping_flag: 1088 down to 1080
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(4)
	w.Write(1, 1) // vui_parameters_present_flag
	w.Write(1, 1) // aspect_ratio_info_present_flag
	w.Write(idc, 8)
	if idc == 255 {
		w.Write(sarWidth, 16)
		w.Write(sarHeight, 16)
	}
	w.Write(0, 9) // overscan, video signal, chroma loc, timing, both HRDs, pic_struct, restriction
	w.WriteRbspTrailingBits()
	if err := w.AccError(); err != nil {
		panic("paramsets: the test's SAR SPS does not encode: " + err.Error())
	}
	return out.Bytes()
}

// TestVideoColourBoundsTheHRDLoopThatMp4ffLeavesOpen is #171's regression, and
// it is an allocation bound rather than a wall-clock one: the defect is 274 GB
// of churn, and a machine fast enough to do that in the test's time budget would
// pass a wall-clock assertion while still being the denial-of-service this
// guards against.
//
// The input is the seed committed beside this file: a 15-byte AVC SPS whose
// cpb_cnt_minus1 decodes to 2^24. Through unpatched mp4ff, VideoColour on it
// allocated ~2 GB (2^28 would be ~274 GB); the wrap now refuses it before mp4ff
// is asked, so the whole call allocates a few hundred bytes.
//
// The number below is generous — a few KB against a floor of a few hundred
// bytes — because the point is the three-order-of-magnitude gap to two
// gigabytes, not a tight fit. A regression that removed the bound would allocate
// millions of times this.
func TestVideoColourBoundsTheHRDLoopThatMp4ffLeavesOpen(t *testing.T) {
	// A 15-byte Baseline SPS: valid up to the VUI, nal_hrd_parameters_present,
	// then cpb_cnt_minus1 = 2^24 as an Exp-Golomb value, then truncated. See
	// testdata/fuzz/FuzzParamSets/avc-sps-with-an-unbounded-hrd-cpb-count.
	hostile := []byte{
		0x67, 0x42, 0xc0, 0x0d, 0xda, 0x05, 0x07, 0xe8,
		0x20, 0x00, 0x00, 0x10, 0x00, 0x00, 0x10,
	}
	sets := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{hostile, {0x68, 0xCE, 0x0F, 0xC8}}}

	const budget = 1 << 16 // 64 KiB; the refusal costs a few hundred bytes
	var used uint64
	allocs := testing.AllocsPerRun(1, func() {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if _, err := VideoColour(sets); err == nil {
			t.Fatal("VideoColour accepted an SPS with an out-of-spec HRD cpb count")
		}
		runtime.ReadMemStats(&after)
		used = after.TotalAlloc - before.TotalAlloc
	})
	_ = allocs
	if used > budget {
		t.Errorf("VideoColour allocated %d bytes on the hostile SPS, want under %d; "+
			"the HRD loop mp4ff leaves open is not bounded (#171)", used, budget)
	}

	// And the refusal names the field, so an operator reading the log knows why.
	if _, err := VideoColour(sets); err == nil || !strings.Contains(err.Error(), "cpb_cnt_minus1") {
		t.Errorf("the refusal is %v, want it to name cpb_cnt_minus1", errString(err))
	}
}

// TestTheHRDBoundRefusesNothingAValidStreamCarries is the other half: every
// real parameter set this package's tests carry, and the isolating fixtures
// from the field-comparison work, must pass the guard untouched — including the
// bt709 SPS whose VUI is present and whose colour description the guard walks
// past to reach the (absent) HRD.
//
// The three HRD rows are #552's. x264 --nal-hrd writes a NAL HRD and no VCL
// one, and the guard used to take the bit after the NAL block's count as the
// VCL flag: that bit is bit_rate_scale's top bit, so a scale of 8 or more read
// as a VCL HRD and the walk refused a count read out of the middle of the NAL
// block. The 2048k/1500k encode is that stream, and before the fix it was
// refused as "cpb_cnt_minus1 = 63" and never packaged.
func TestTheHRDBoundRefusesNothingAValidStreamCarries(t *testing.T) {
	for name, sps := range map[string][]byte{
		"720p High":        testSPS,
		"bt709 full-range": testBT709SPS,
		"x264 --nal-hrd, maxrate 4000k bufsize 4000k (bit_rate_scale 0)": craftHRDSPS(1,
			&avcHRD{bitRateValueMinus1: 62499, cpbSizeValueMinus1: 249999}, nil),
		"x264 --nal-hrd, maxrate 2048k bufsize 1500k (bit_rate_scale 8)": craftHRDSPS(1,
			&avcHRD{bitRateScale: 8, cpbSizeScale: 1, bitRateValueMinus1: 124, cpbSizeValueMinus1: 46874}, nil),
		"a NAL and a VCL HRD, both in spec": craftHRDSPS(1,
			&avcHRD{bitRateScale: 8, cpbSizeScale: 1, bitRateValueMinus1: 124, cpbSizeValueMinus1: 46874},
			&avcHRD{cpbCntMinus1: 1, bitRateScale: 10, cpbSizeScale: 2, bitRateValueMinus1: 30, cpbSizeValueMinus1: 93749}),
	} {
		// The fixture guard: mp4ff parses each of these whole, so a refusal
		// below is a refusal of a record the real parse accepts.
		if _, err := avc.ParseSPSNALUnit(sps, true); err != nil {
			t.Fatalf("%s does not parse in mp4ff: %v", name, err)
		}
		if err := refuseUnboundedHRD(sps); err != nil {
			t.Errorf("%s was refused by the HRD bound: %v", name, err)
		}
		// And the reader it guards still returns what it always did.
		if _, err := VideoColour(api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{sps, testPPS}}); err != nil {
			t.Errorf("VideoColour on %s errored after the guard: %v", name, err)
		}
	}
}

// TestAnOutOfSpecHRDCountIsRefusedWhereverTheWalkMeetsIt is #552's other
// consequence, #171 reopened: a VCL HRD behind a NAL one was never reached,
// because the walk stopped at the NAL block's count and read the VCL flag from
// inside it. With the usual bit_rate_scale below 8 the flag read as clear, the
// guard returned nil, and mp4ff then looped over the VCL count — 2^28 of which
// is #171's 274 GB.
//
// The second row is the same walk's other way of losing its place: mp4ff
// v0.56.0 kept chroma_format_idc as a byte, so 259 was 3 to it, and the guard
// compared the uint. The separate_colour_plane_flag between them leaves the
// guard a bit behind mp4ff for the rest of the record.
//
// Since v0.58.0 mp4ff refuses both records itself, the count above 31 and the
// chroma_format_idc above 3, so the fixture guard holds it to that.
func TestAnOutOfSpecHRDCountIsRefusedWhereverTheWalkMeetsIt(t *testing.T) {
	nal := &avcHRD{bitRateValueMinus1: 62499, cpbSizeValueMinus1: 249999}
	hostile := &avcHRD{cpbCntMinus1: 1000, bitRateValueMinus1: 1, cpbSizeValueMinus1: 1}
	for name, row := range map[string]struct {
		sps   []byte
		mp4ff string
	}{
		"a VCL cpb_cnt_minus1 of 1000 behind a NAL HRD": {craftHRDSPS(1, nal, hostile), "cpb_cnt_minus1 1000"},
		"the same behind a chroma_format_idc of 259":    {craftHRDSPS(259, nal, hostile), "chroma_format_idc 259"},
	} {
		sps := row.sps
		if _, err := avc.ParseSPSNALUnit(sps, true); err == nil || !strings.Contains(err.Error(), row.mp4ff) {
			t.Fatalf("%s: mp4ff returned %s, want %q refused", name, errString(err), row.mp4ff)
		}
		err := refuseUnboundedHRD(sps)
		if err == nil || !strings.Contains(err.Error(), "cpb_cnt_minus1 = 1000") {
			t.Errorf("%s: the HRD bound returned %v, want the VCL count of 1000 refused by name", name, errString(err))
		}
		if _, err := VideoColour(api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{sps, testPPS}}); err == nil ||
			!strings.Contains(err.Error(), "cpb_cnt_minus1") {
			t.Errorf("%s: VideoColour returned %v, want the refusal before mp4ff is asked", name, errString(err))
		}
	}
}

// avcHRD is one hrd_parameters() block (ISO/IEC 14496-10 E.1.2). Every CPB
// entry carries the same two values, which is what x264 writes for its one.
type avcHRD struct {
	cpbCntMinus1, bitRateScale, cpbSizeScale uint
	bitRateValueMinus1, cpbSizeValueMinus1   uint
}

// craftHRDSPS writes the SPS x264 writes for a 1080p High-profile encode with a
// VUI — BT.709 colour, 30000/1001 timing — and the HRD blocks given, at the
// chroma_format_idc given. A block declaring more than two CPBs is cut after
// two, which is a hostile record's shape: the count is the cost, and the bytes
// behind it need not exist.
func craftHRDSPS(chromaFormatIDC uint, nal, vcl *avcHRD) []byte {
	var out bytes.Buffer
	w := bits.NewEBSPWriter(&out)
	w.Write(0x67, 8)    // nal_ref_idc 3, nal_unit_type 7
	w.Write(100, 8)     // profile_idc, High
	w.Write(0, 8)       // constraint flags and reserved bits
	w.Write(40, 8)      // level_idc
	w.WriteExpGolomb(0) // seq_parameter_set_id
	w.WriteExpGolomb(chromaFormatIDC)
	if byte(chromaFormatIDC) == 3 {
		w.Write(0, 1) // separate_colour_plane_flag
	}
	w.WriteExpGolomb(0) // bit_depth_luma_minus8
	w.WriteExpGolomb(0) // bit_depth_chroma_minus8
	w.Write(0, 1)       // qpprime_y_zero_transform_bypass_flag
	w.Write(0, 1)       // seq_scaling_matrix_present_flag
	w.WriteExpGolomb(0) // log2_max_frame_num_minus4
	w.WriteExpGolomb(0) // pic_order_cnt_type
	w.WriteExpGolomb(2) // log2_max_pic_order_cnt_lsb_minus4
	w.WriteExpGolomb(4) // max_num_ref_frames
	w.Write(0, 1)       // gaps_in_frame_num_value_allowed_flag
	w.WriteExpGolomb(119)
	w.WriteExpGolomb(67)
	w.Write(1, 1) // frame_mbs_only_flag
	w.Write(1, 1) // direct_8x8_inference_flag
	w.Write(1, 1) // frame_cropping_flag: 1088 down to 1080
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(0)
	w.WriteExpGolomb(4)
	w.Write(1, 1)  // vui_parameters_present_flag
	w.Write(1, 1)  // aspect_ratio_info_present_flag
	w.Write(1, 8)  // aspect_ratio_idc 1:1
	w.Write(0, 1)  // overscan_info_present_flag
	w.Write(1, 1)  // video_signal_type_present_flag
	w.Write(5, 3)  // video_format, unspecified
	w.Write(0, 1)  // video_full_range_flag
	w.Write(1, 1)  // colour_description_present_flag
	w.Write(1, 24) // BT.709 primaries, transfer and matrix
	w.Write(0, 1)  // chroma_loc_info_present_flag
	w.Write(1, 1)  // timing_info_present_flag
	w.Write(1001, 32)
	w.Write(60000, 32)
	w.Write(1, 1) // fixed_frame_rate_flag
	for _, hrd := range []*avcHRD{nal, vcl} {
		if hrd == nil {
			w.Write(0, 1)
			continue
		}
		w.Write(1, 1)
		w.WriteExpGolomb(hrd.cpbCntMinus1)
		w.Write(hrd.bitRateScale, 4)
		w.Write(hrd.cpbSizeScale, 4)
		for i := uint(0); i <= hrd.cpbCntMinus1 && i < 2; i++ {
			w.WriteExpGolomb(hrd.bitRateValueMinus1)
			w.WriteExpGolomb(hrd.cpbSizeValueMinus1)
			w.Write(0, 1) // cbr_flag
		}
		if hrd.cpbCntMinus1 > 1 {
			break // cut: the hostile shape
		}
		w.Write(23, 5) // initial_cpb_removal_delay_length_minus1
		w.Write(23, 5) // cpb_removal_delay_length_minus1
		w.Write(23, 5) // dpb_output_delay_length_minus1
		w.Write(24, 5) // time_offset_length
	}
	if nal != nil || vcl != nil {
		w.Write(0, 1) // low_delay_hrd_flag
	}
	w.Write(1, 1) // pic_struct_present_flag
	w.Write(0, 1) // bitstream_restriction_flag
	w.WriteRbspTrailingBits()
	if err := w.AccError(); err != nil {
		panic("paramsets: the test's HRD SPS does not encode: " + err.Error())
	}
	return out.Bytes()
}

func errString(err error) string {
	if err == nil {
		return "<nil>"
	}
	return err.Error()
}

// TestAnAudioSpecificConfigOutsideM1sAudioIsRefusedByName is #177's regression,
// and it is three rows because the one reader every init path crosses was
// missing all three of `internal/demux/es`'s validateADTSForM1 bounds — not
// only the channel count the fuzz target found.
//
// The seed is the two-byte record: AAC-LC, 48 kHz, channelConfiguration 0.
// That value is *legal* per ISO/IEC 14496-3 — the layout rides in a
// program_config_element in the payload — and mp4ff reports it faithfully, so
// nothing refused it and internal/packager wrote uint16(0) into the mp4a
// entry. #148 bounded the same field for ADTS in the demux; every other door
// builds its epoch without crossing the demux.
func TestAnAudioSpecificConfigOutsideM1sAudioIsRefusedByName(t *testing.T) {
	for _, tc := range []struct {
		name     string
		asc      []byte
		mentions string
	}{
		{
			// The fuzz finding. \x11\x80 is objectType 2, samplingFrequencyIndex
			// 3 (48 kHz), channelConfiguration 0.
			name:     "channel_configuration 0, which is legal and unpackageable",
			asc:      []byte{0x11, 0x80},
			mentions: "neither mono nor stereo",
		},
		{
			// Same shape with channelConfiguration 6. #148's defect, arriving
			// by a door that does not cross the demux.
			name:     "channel_configuration 6, a 5.1 track the slate cannot fill",
			asc:      []byte{0x11, 0xB0},
			mentions: "neither mono nor stereo",
		},
		{
			// objectType 5 is HE-AAC. Packaged as AAC-LC it is an init a player
			// trusts and a decoder rejects.
			name:     "an object type that is not AAC-LC",
			asc:      []byte{0x29, 0x97, 0x80, 0x00, 0x00, 0x08, 0x00},
			mentions: "not AAC-LC",
		},
		{
			// samplingFrequencyIndex 15 is the escape, followed by an explicit
			// 24-bit frequency: 1 000 000 Hz, and uint16(1000000) is 16 960.
			name:     "a sampling frequency that does not fit the sample entry",
			asc:      []byte{0x17, 0x87, 0xA1, 0x20, 0x10},
			mentions: "does not fit",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sets := api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{tc.asc}}
			_, _, _, err := AudioCodecString(sets)
			if err == nil {
				t.Fatalf("AudioCodecString accepted %x; it reaches an mp4a sample entry", tc.asc)
			}
			if !strings.Contains(err.Error(), tc.mentions) {
				t.Errorf("the refusal is %q, want it to say %q", err.Error(), tc.mentions)
			}

			// The init path is refused by consequence and not asserted here:
			// internal/packager's describeAudio asks this reader for the entry
			// name and the two numbers *before* it builds the box, so a record
			// this function refuses never reaches an mp4a. Asserting it from
			// this package would need it to import internal/packager, which
			// imports this one.
		})
	}
}

// TestTheAudioBoundRefusesNothingM1CarriesIsTheOtherHalf: mono and stereo
// AAC-LC at the rates this tree uses stay accepted, so the bound is about the
// record and not about the reader.
func TestTheAudioBoundRefusesNothingM1CarriesIsTheOtherHalf(t *testing.T) {
	for name, asc := range map[string][]byte{
		"48 kHz stereo":          {0x11, 0x90},
		"48 kHz mono":            {0x11, 0x88},
		"the tree's own fixture": testASC,
	} {
		sets := api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{asc}}
		codec, rate, channels, err := AudioCodecString(sets)
		if err != nil {
			t.Errorf("%s was refused: %v", name, err)
			continue
		}
		if codec == "" || rate <= 0 || channels < 1 || channels > 2 {
			t.Errorf("%s read as %q, %d Hz, %d channels", name, codec, rate, channels)
		}
	}
}
