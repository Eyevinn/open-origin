package preview

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image/jpeg"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/yuv"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/hevc"
	dto "github.com/prometheus/client_model/go"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The HEVC half of MON-4, which is the same four properties over a second
// decoder. What is asserted here is what differs between the two codecs — the
// budget read off a different sequence parameter set, the depth and the chroma
// format hi265 will not reconstruct, the picture count hi265's entry point does
// not bound — and not the machinery around the decode, which is the same for
// both codecs and is asserted once, in decoder_test.go, through the work seam.

// generatedHEVCIDR builds a synthetic HEVC access unit at the requested size, in
// the shape the media path delivers one: the VPS/SPS/PPS epoch as bare records,
// the IRAP slice as a length-prefixed sample.
//
// It is generatedIDR's sibling and the same picture — a different colour per
// coding tree unit rather than a flat field, so a test that decodes it is
// decoding something a real encoder would have spent bits on.
//
// The colour space is declared BT.709 rather than left unsaid, because for HEVC
// that is the interesting case: hi265's frame carries no colour description of
// its own, so a preview of an HEVC channel is rendered through whatever the SPS
// VUI said, and a generator that said nothing would exercise only the default.
func generatedHEVCIDR(t testing.TB, width, height int) (records [][]byte, payload []byte) {
	t.Helper()

	ctuWidth, ctuHeight := (width+15)/16, (height+15)/16
	params := h265.EncodeParams{
		Width: ctuWidth * 16, Height: ctuHeight * 16, QP: 26,
		ColorSpace: yuv.BT709, Range: yuv.LimitedRange,
	}

	sets, err := h265.GenerateVPSSPSPPS(params)
	if err != nil {
		t.Fatalf("generating a VPS/SPS/PPS triple: %v", err)
	}
	for _, kind := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		found := hevc.ExtractNalusOfTypeFromByteStream(kind, sets, true)
		if len(found) != 1 {
			t.Fatalf("the generated triple carries %d NAL units of type %s, want 1", len(found), kind)
		}
		records = append(records, found...)
	}

	rows := make([][]byte, ctuHeight)
	colors := yuv.ColorMap{}
	for y := range rows {
		row := make([]byte, ctuWidth)
		for x := range row {
			key := byte('a' + (x*7+y*13)%26)
			row[x] = key
			colors[key] = yuv.RGBToYCbCr(key*7, 255-key*5, key*11)
		}
		rows[y] = row
	}
	idr, err := h265.GenerateIDR(params,
		&yuv.Grid{Chars: rows, Width: ctuWidth, Height: ctuHeight}, colors)
	if err != nil {
		t.Fatalf("generating an IDR: %v", err)
	}

	// The same annex-B splitter the AVC generator uses: mp4ff's per-type HEVC
	// extractor takes a type, and what is wanted here is every NAL unit the
	// picture is made of, in order.
	for _, nalu := range avc.ExtractNalusFromByteStream(idr) {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}
	return records, payload
}

// craftedHEVCSPS writes a sequence parameter set field by field, so that exactly
// one of them can be poisoned while the rest stay conforming.
//
// It is written rather than spliced out of hi265's generated set because the
// fields that matter here are exponential-Golomb coded: changing
// log2_diff_max_min_luma_coding_block_size from 1 to 37 makes it eight bits longer
// and shifts every field behind it, so a byte patch cannot express it and a bit
// splice would be a second, less readable copy of this syntax.
//
// The syntax is ISO/IEC 23008-2 7.3.2.2 with the optional branches taken so that
// none of them is entered: no conformance window, no sub-layers, no short-term
// reference picture sets, no VUI, no extensions. That keeps the set a fixed
// shape and every field below on the line that names it.
func craftedHEVCSPS(width, height, log2MinCbMinus3, log2DiffMaxMinCb, bitDepthMinus8, chromaFormat uint) []byte {
	var out bytes.Buffer
	// forbidden_zero_bit 0, nal_unit_type 33 (SPS_NUT), nuh_layer_id 0,
	// nuh_temporal_id_plus1 1.
	out.Write([]byte{0x42, 0x01})

	w := bits.NewEBSPWriter(&out)
	w.Write(0, 4) // sps_video_parameter_set_id
	w.Write(0, 3) // sps_max_sub_layers_minus1
	w.Write(1, 1) // sps_temporal_id_nesting_flag

	// profile_tier_level(1, 0): general_profile_space, general_tier_flag,
	// general_profile_idc, the thirty-two compatibility flags, the four
	// constraint flags, forty-three reserved bits written in two halves because
	// the writer takes at most thirty-two at a time, one more reserved bit, and
	// general_level_idc.
	w.Write(0, 2)
	w.Write(0, 1)
	w.Write(1, 5)
	w.Write(1<<30, 32)
	w.Write(1, 1)
	w.Write(0, 1)
	w.Write(0, 1)
	w.Write(1, 1)
	w.Write(0, 22)
	w.Write(0, 21)
	w.Write(0, 1)
	w.Write(93, 8)

	w.WriteExpGolomb(0)            // sps_seq_parameter_set_id
	w.WriteExpGolomb(chromaFormat) // chroma_format_idc
	if chromaFormat == 3 {
		w.Write(0, 1) // separate_colour_plane_flag
	}
	w.WriteExpGolomb(width)          // pic_width_in_luma_samples
	w.WriteExpGolomb(height)         // pic_height_in_luma_samples
	w.Write(0, 1)                    // conformance_window_flag
	w.WriteExpGolomb(bitDepthMinus8) // bit_depth_luma_minus8
	w.WriteExpGolomb(bitDepthMinus8) // bit_depth_chroma_minus8
	w.WriteExpGolomb(4)              // log2_max_pic_order_cnt_lsb_minus4
	w.Write(1, 1)                    // sps_sub_layer_ordering_info_present_flag
	w.WriteExpGolomb(1)              // sps_max_dec_pic_buffering_minus1[0]
	w.WriteExpGolomb(0)              // sps_max_num_reorder_pics[0]
	w.WriteExpGolomb(0)              // sps_max_latency_increase_plus1[0]
	w.WriteExpGolomb(log2MinCbMinus3)
	w.WriteExpGolomb(log2DiffMaxMinCb)
	w.WriteExpGolomb(0) // log2_min_luma_transform_block_size_minus2
	// log2_diff_max_min_luma_transform_block_size: MaxTbLog2SizeY is 5, or the
	// coding tree block's own size where that is smaller, as 7.4.3.2.1 requires.
	w.WriteExpGolomb(min(3+log2MinCbMinus3+log2DiffMaxMinCb, 5) - 2)
	w.WriteExpGolomb(0) // max_transform_hierarchy_depth_inter
	w.WriteExpGolomb(0) // max_transform_hierarchy_depth_intra
	w.Write(0, 1)       // scaling_list_enabled_flag
	w.Write(0, 1)       // amp_enabled_flag
	w.Write(0, 1)       // sample_adaptive_offset_enabled_flag
	w.Write(0, 1)       // pcm_enabled_flag
	w.WriteExpGolomb(0) // num_short_term_ref_pic_sets
	w.Write(0, 1)       // long_term_ref_pics_present_flag
	w.Write(0, 1)       // sps_temporal_mvp_enabled_flag
	w.Write(0, 1)       // strong_intra_smoothing_enabled_flag
	w.Write(0, 1)       // vui_parameters_present_flag
	w.Write(0, 1)       // sps_extension_present_flag
	w.WriteRbspTrailingBits()
	return out.Bytes()
}

// The parameter sets of internal/demux/testdata/capture-hevc-hdr10.ts, which is
// libx265's Main 10 output at 1280x720 (#103), extracted through the independent
// route the demux goldens use: ffmpeg remux, mp4ff readback.
//
// hdr10HEVCSPS is what makes the 10-bit refusal an assertion about a real
// encoder's stream rather than about this file's ability to write one, and it is
// the fuzz corpus's Main 10 seed. It is carried as bytes rather than read out of
// that capture for the reason every fixture in this tree is carried as bytes: a
// fixture shared between two packages is a fixture neither one can change. The
// capture is where the *ingest* side's 10-bit claims are made and stays there.
var (
	hdr10HEVCVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
	}
	hdr10HEVCSPS = []byte{
		0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
		0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
		0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
	}
	hdr10HEVCPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}
)

// The parameter sets of internal/demux/testdata/capture-hevc.ts, as ffmpeg wrote
// them, copied here for the reason every package in this tree keeps its own
// literal fixture bytes. They are the fuzz corpus's real-encoder seed: hi265's
// generator writes the smallest sets its own slices need, and these carry a
// different profile, tier and level, a VUI, and the emulation-prevention
// sequences that only a real set has.
var (
	captureHEVCVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
	}
	captureHEVCSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
		0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
		0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
	}
	captureHEVCPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}
)

// The sequence parameter set of internal/demux/testdata/capture-hevc-full-range.ts,
// copied the same way. It is the tree's one captured set with a 32-sample coding
// tree block; the other three captures are 64.
var fullRangeHEVCSPS = []byte{
	0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
	0x03, 0x00, 0x00, 0x03, 0x00, 0x3F, 0xA0, 0x05, 0x02, 0x01, 0x71, 0xF2,
	0xE5, 0x95, 0x95, 0x29, 0x30, 0xBC, 0x05, 0xB8, 0x08, 0x68, 0x30, 0x20,
	0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
}

// poisonedHEVCIDR is a real HEVC access unit whose picture parameter set has
// been replaced by one that panics hi265, and it is the corpus entry #66 found
// missing: the one input that reaches the decoding goroutine's recover with a
// panic raised by a decoder rather than by a test.
//
// The poison is init_qp_minus26 = -27, one below the -26 that ISO/IEC 23008-2
// 7.4.3.3.1 allows at eight bits, so SliceQpY is -1. hi265 dequantizes at that QP
// without clipping it, and LevelScale[qp%6] is an index out of range in
// transform.Dequantize, raised inside DecodeNALUs on the first coded residual.
// The set is hi265's own generator's at QP -1, which differs from the clean
// one in that field alone, so the slice header still parses as it was coded.
//
// It used to be a coding tree block of 2^64, which divided by zero, and then a
// picture one sample narrower than its slices, which wrote past hi265's frame;
// mp4ff v0.61.0 refuses both in the parse, before hi265 sees the set (#1226).
//
// Everything else about the access unit conforms, and that is the point of it:
// the picture it declares is small enough to pass any budget these tests set,
// the depth is eight, the chroma format 4:2:0 and the set declares no tiles, so
// nothing before hi265 has a reason to refuse it. The pixel budget cannot catch
// this and is not supposed to — a panic is what the recover is for, and the
// allocation bounds are for what a recover cannot save a process from.
func poisonedHEVCIDR(t testing.TB, width, height int) (records [][]byte, payload []byte) {
	t.Helper()

	records, payload = generatedHEVCIDR(t, width, height)
	sets, err := h265.GenerateVPSSPSPPS(h265.EncodeParams{Width: width, Height: height, QP: -1})
	if err != nil {
		t.Fatalf("generating the poisoned picture parameter set: %v", err)
	}
	poisoned := hevc.ExtractNalusOfTypeFromByteStream(hevc.NALU_PPS, sets, true)
	if len(poisoned) != 1 {
		t.Fatalf("the generated triple carries %d picture parameter sets, want 1", len(poisoned))
	}
	return hevcRecords(t, records, poisoned[0]), payload
}

// hevcRecords replaces one parameter set of a generated HEVC epoch, leaving the
// other two the picture was coded against in place.
//
// Which one it replaces is the replacement's own NAL unit type rather than an
// argument, so a caller cannot ask for a sequence parameter set and hand over a
// picture parameter set.
func hevcRecords(t testing.TB, records [][]byte, replacement []byte) [][]byte {
	t.Helper()

	kind := hevc.GetNaluType(replacement[0])
	out := make([][]byte, len(records))
	copy(out, records)
	for i, record := range out {
		if hevc.GetNaluType(record[0]) == kind {
			out[i] = replacement
			return out
		}
	}
	t.Fatalf("the generated HEVC epoch carries no %s to replace", kind)
	return nil
}

// craftedHEVCPPS writes a picture parameter set field by field, so that the tile
// grid it declares can be anything while the rest of it stays conforming.
//
// It is craftedHEVCSPS's sibling and exists for the same reason: the two tile
// counts are exponential-Golomb coded, so 2^30 columns is thirty-one bits longer
// than one column and shifts every field behind it. A byte patch of hi265's
// generated set cannot express that.
//
// The syntax is ISO/IEC 23008-2 7.3.2.3 with tiles enabled, uniform spacing, and
// every other optional branch declined. Uniform spacing is the allocating path
// and not an incidental choice: with uniform_spacing_flag set, hi265 derives the
// column widths from the count alone (tiles.UniformSizes' make([]int, n)), where
// the explicit path reads a list whose length the NAL unit itself bounds.
func craftedHEVCPPS(columnsMinus1, rowsMinus1 uint) []byte {
	var out bytes.Buffer
	// forbidden_zero_bit 0, nal_unit_type 34 (PPS_NUT), nuh_layer_id 0,
	// nuh_temporal_id_plus1 1.
	out.Write([]byte{0x44, 0x01})

	w := bits.NewEBSPWriter(&out)
	w.WriteExpGolomb(0) // pps_pic_parameter_set_id
	w.WriteExpGolomb(0) // pps_seq_parameter_set_id
	w.Write(0, 1)       // dependent_slice_segments_enabled_flag
	w.Write(0, 1)       // output_flag_present_flag
	w.Write(0, 3)       // num_extra_slice_header_bits
	w.Write(0, 1)       // sign_data_hiding_enabled_flag
	w.Write(0, 1)       // cabac_init_present_flag
	w.WriteExpGolomb(0) // num_ref_idx_l0_default_active_minus1
	w.WriteExpGolomb(0) // num_ref_idx_l1_default_active_minus1
	w.WriteExpGolomb(0) // init_qp_minus26, signed, zero
	w.Write(0, 1)       // constrained_intra_pred_flag
	w.Write(0, 1)       // transform_skip_enabled_flag
	w.Write(0, 1)       // cu_qp_delta_enabled_flag
	w.WriteExpGolomb(0) // pps_cb_qp_offset, signed, zero
	w.WriteExpGolomb(0) // pps_cr_qp_offset, signed, zero
	w.Write(0, 1)       // pps_slice_chroma_qp_offsets_present_flag
	w.Write(0, 1)       // weighted_pred_flag
	w.Write(0, 1)       // weighted_bipred_flag
	w.Write(0, 1)       // transquant_bypass_enabled_flag
	w.Write(1, 1)       // tiles_enabled_flag
	w.Write(0, 1)       // entropy_coding_sync_enabled_flag
	w.WriteExpGolomb(columnsMinus1)
	w.WriteExpGolomb(rowsMinus1)
	w.Write(1, 1)       // uniform_spacing_flag
	w.Write(1, 1)       // loop_filter_across_tiles_enabled_flag
	w.Write(1, 1)       // pps_loop_filter_across_slices_enabled_flag
	w.Write(0, 1)       // deblocking_filter_control_present_flag
	w.Write(0, 1)       // pps_scaling_list_data_present_flag
	w.Write(0, 1)       // lists_modification_present_flag
	w.WriteExpGolomb(0) // log2_parallel_merge_level_minus2
	w.Write(0, 1)       // slice_segment_header_extension_present_flag
	w.Write(0, 1)       // pps_extension_present_flag
	w.WriteRbspTrailingBits()
	return out.Bytes()
}

// --- The picture ------------------------------------------------------------

// TestTheLatestHEVCIDRComesBackAsADecodableJPEG is the feature: bytes into the
// cell, a JPEG out, at the channel's own resolution, over real hi265 rather than
// the harness.
func TestTheLatestHEVCIDRComesBackAsADecodableJPEG(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 320, 240)

	cells := NewCells()
	d := New(Options{Cells: cells, Clock: timing.NewScriptedClock(epoch), Cadence: defaultCadence, Budget: defaultBudget()})
	cells.For("ch-a").Put(api.CodecHEVC, records, payload, epoch)

	picture, err := d.JPEG(t.Context(), "ch-a")
	if err != nil {
		t.Fatalf("decoding a generated 320x240 HEVC IDR: %v", err)
	}
	if !picture.At.Equal(epoch) {
		t.Errorf("the picture is stamped %v, want the access unit's arrival %v", picture.At, epoch)
	}

	image, err := jpeg.Decode(bytes.NewReader(picture.Bytes))
	if err != nil {
		t.Fatalf("the answer is not a JPEG: %v", err)
	}
	if got := image.Bounds(); got.Dx() != 320 || got.Dy() != 240 {
		t.Errorf("the picture is %v, want 320x240", got)
	}

	// And Status says a picture is expected, which is what the operator page
	// renders an <img> on. Before hi265 this channel was answered "unsupported"
	// there and 501 on the wire.
	if err := d.Status("ch-a"); err != nil {
		t.Errorf("Status for an HEVC channel = %v, want nil", err)
	}
}

// TestAnHEVCPictureIsRenderedThroughTheColourItsSPSDeclares pins the half of the
// HEVC path that has no equivalent on the AVC side: hi265's frame carries no
// colour description, so if nothing read the SPS VUI a BT.709 channel would be
// rendered through BT.601 coefficients and be visibly wrong in the greens.
//
// The discriminator is the picture itself. One epoch declares BT.709 and one
// declares nothing; both code the same samples, so a renderer that ignored the
// VUI would produce two identical JPEGs.
func TestAnHEVCPictureIsRenderedThroughTheColourItsSPSDeclares(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 64, 64)

	declared, err := decodeHEVC(&IDR{Codec: api.CodecHEVC, Records: records, Payload: payload},
		defaultBudget())
	if err != nil {
		t.Fatalf("decoding the BT.709 epoch: %v", err)
	}

	// The same picture with the colour description taken out of the sequence
	// parameter set, which is what a stream that declares nothing looks like.
	silent, err := decodeHEVC(&IDR{
		Codec:   api.CodecHEVC,
		Records: hevcRecords(t, records, craftedHEVCSPS(64, 64, 0, 1, 0, 1)),
		Payload: payload,
	}, defaultBudget())
	if err != nil {
		t.Fatalf("decoding the epoch that declares no colour: %v", err)
	}

	if bytes.Equal(declared, silent) {
		t.Error("a BT.709 epoch and one that declares no colour rendered identically; " +
			"the SPS VUI is not being read, so every HEVC preview is BT.601")
	}
}

// --- The refusals hi265's own limits produce --------------------------------

// TestAnHEVCStreamHi265CannotReconstructIsRefusedByNameAndNotAsADecodeError is
// the difference the runbook has to state: "no decoder for this codec" and "no
// decoder at this depth" are two different answers, and only the second one
// exists on a build that decodes HEVC.
//
// Both are ReasonUnsupported, so /preview.jpg answers 422 and the operator page
// says a retry will not help. What separates them is the sentence, and the
// sentence has to name the depth or the format — an operator told "hevc has no
// in-process decoder" about a node that previews HEVC channels all day would
// have been told something false.
func TestAnHEVCStreamHi265CannotReconstructIsRefusedByNameAndNotAsADecodeError(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 64, 64)

	for _, unsupported := range []struct {
		what  string
		sps   []byte
		names string
	}{
		{"ten-bit", hdr10HEVCSPS, "10-bit luma"},
		{"twelve-bit", craftedHEVCSPS(64, 64, 0, 1, 4, 1), "12-bit luma"},
		{"4:2:2", craftedHEVCSPS(64, 64, 0, 1, 0, 2), "chroma_format_idc 2"},
	} {
		t.Run(unsupported.what, func(t *testing.T) {
			cells := NewCells()
			d := New(Options{Cells: cells, Clock: timing.NewScriptedClock(epoch), Cadence: defaultCadence, Budget: defaultBudget()})
			cells.For("ch-a").Put(api.CodecHEVC, hevcRecords(t, records, unsupported.sps), payload, epoch)

			_, err := d.JPEG(t.Context(), "ch-a")
			if err == nil {
				t.Fatalf("a %s HEVC picture decoded on a node whose decoder is 8-bit 4:2:0", unsupported.what)
			}
			if !UnsupportedCodec(err) {
				t.Fatalf("a %s HEVC picture was refused as %q, want %q: a 503 tells an operator to "+
					"wait for a decode that will never succeed", unsupported.what, reasonOf(t, err),
					ReasonUnsupported)
			}
			if !strings.Contains(err.Error(), unsupported.names) {
				t.Errorf("the refusal does not name what is unsupported: %v", err)
			}
			if strings.Contains(err.Error(), "has no in-process decoder") {
				t.Errorf("the refusal blames the codec rather than the stream: %v", err)
			}
		})
	}
}

// TestAnOversizedHEVCPictureIsRefusedBeforeTheSliceIsDecoded is the AVC test of
// the same name over the other codec, and it is written so that "before" is what
// is asserted rather than assumed.
//
// The access unit carries a well-formed sequence parameter set for a picture
// larger than the budget and a slice body corrupted past decoding. Read the
// budget off the SPS first and the answer is `budget`; decode the slice first and
// check the size afterwards — the mutation — and the answer comes from the
// corrupt bytes instead.
func TestAnOversizedHEVCPictureIsRefusedBeforeTheSliceIsDecoded(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 640, 368)
	corrupt := bytes.Clone(payload)
	for i := 7; i < len(corrupt); i++ {
		corrupt[i] ^= 0xFF
	}

	budget := Budget{Deadline: time.Second, MaxPixels: 320 * 240}
	_, err := decodeHEVC(&IDR{Codec: api.CodecHEVC, Records: records, Payload: corrupt}, budget)
	if err == nil {
		t.Fatal("a 640x368 picture was admitted under a 320x240 budget")
	}
	if got := reasonOf(t, err); got != ReasonBudget {
		t.Fatalf("an oversized picture was refused as %q, want %q — the size was read after the slice "+
			"was decoded, not before", got, ReasonBudget)
	}

	// And the same bytes under a budget that admits them get past this package
	// and fail inside hi265, which is what makes the discriminator above
	// meaningful rather than a refusal that happens to carry the right name. The
	// recover is this test's own because decodeHEVC is being called directly:
	// in production it runs on the goroutine that has one.
	budget.MaxPixels = defaultMaxPixels
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				t.Logf("the corrupted slice panicked inside hi265: %v", recovered)
			}
		}()
		if _, err := decodeHEVC(&IDR{Codec: api.CodecHEVC, Records: records, Payload: corrupt},
			budget); err == nil {
			t.Error("a corrupted slice decoded cleanly, so the test above cannot tell the two paths apart")
		}
	}()
}

// TestAnHEVCAccessUnitCannotDeclareMoreThanOnePicture is the bound hi265's entry
// point does not provide.
//
// hi264 has DecodeAVC, which returns at the first IDR. hi265 has only
// DecodeNALUs, which decodes every picture in the list and appends a frame for
// each — so a crafted access unit carrying a thousand pictures would allocate a
// thousand frames under a budget that measured one. The discriminator is two
// concatenated pictures of a size the budget admits singly: refused, rather than
// decoded down to the first.
func TestAnHEVCAccessUnitCannotDeclareMoreThanOnePicture(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 320, 240)

	two := append(bytes.Clone(payload), payload...)
	_, err := decodeHEVC(&IDR{Codec: api.CodecHEVC, Records: records, Payload: two},
		defaultBudget())
	if err == nil {
		t.Fatal("an access unit declaring two pictures was decoded; hi265 allocated a frame for each")
	}
	if got := reasonOf(t, err); got != ReasonBudget {
		t.Errorf("an access unit of two pictures was refused as %q, want %q", got, ReasonBudget)
	}

	// One picture still decodes, so the bound is on the count and not on the
	// payload being longer than the generator's.
	if _, err := decodeHEVC(&IDR{Codec: api.CodecHEVC, Records: records, Payload: payload},
		defaultBudget()); err != nil {
		t.Errorf("one picture was refused by the picture-count bound: %v", err)
	}

	// And the second picture counts even when it is not a random-access one,
	// which is the difference between a bound and the appearance of one. hi265
	// allocates a frame for a trailing picture exactly as it does for an IRAP, so
	// a count that looked only at the IRAP segments would let one IDR and a
	// thousand trailing segments through a budget that measured a single frame.
	// Retyping the second copy to TRAIL_R says it: nothing past the NAL unit
	// header and its first payload byte is read before the refusal.
	trailing := bytes.Clone(payload)
	nalus, err := splitNALUs(trailing, defaultBudget().maxAccessUnitNALUs(api.CodecHEVC))
	if err != nil {
		t.Fatalf("walking the generated access unit: %v", err)
	}
	nalus[0][0] = nalus[0][0]&0x81 | byte(hevc.NALU_TRAIL_R)<<1

	_, err = decodeHEVC(&IDR{
		Codec:   api.CodecHEVC,
		Records: records,
		Payload: append(bytes.Clone(payload), trailing...),
	}, defaultBudget())
	if err == nil {
		t.Fatal("an IRAP followed by a trailing picture was decoded; hi265 allocates a frame for each")
	}
	if got := reasonOf(t, err); got != ReasonBudget {
		t.Errorf("an IRAP followed by a trailing picture was refused as %q, want %q", got, ReasonBudget)
	}
}

// TestAnHEVCPictureParameterSetCannotAskForMoreTilesThanAnyLevelPermits is
// #112: the count that becomes memory in hi265 and is nowhere in the SPS.
//
// tiles.FromPPS turns num_tile_columns_minus1 + 1 into make([]int, n) before
// anything checks the geometry, so a thirteen-byte picture parameter set naming
// 2^30 columns is an 8 GB allocation reached from /preview.jpg. None of the three
// defences around it applies: the pixel budget is read off the sequence parameter
// set and this count is in the other one, the recover cannot save a process from
// an allocation that succeeds, and the deadline cannot either because a large
// allocation is fast.
//
// The assertion stops at admit rather than running decodeHEVC, and that is the
// test's subject rather than a shortcut: admit is where the refusal has to
// happen, and a version of this test that called the decoder would, without the
// bound, be the 8 GB allocation itself.
//
// The legal arms are half the test. A ceiling set from the picture's own size in
// coding tree blocks, or from the level in the sequence parameter set, would
// refuse a conforming tiled stream; twenty columns and twenty-two rows is Annex A
// Table A.8's maximum over every level, so the last legal grid is admitted and
// the first illegal one is not.
//
// Those two figures are written out here rather than taken from the constants
// they bound, and that is what makes the arms a measurement rather than a
// restatement: a bound widened to 2^31 still agrees with itself, and would pass a
// test whose grids were sized from it.
func TestAnHEVCPictureParameterSetCannotAskForMoreTilesThanAnyLevelPermits(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 64, 64)
	budget := defaultBudget()

	admit := func(t *testing.T, pps []byte) error {
		t.Helper()
		_, _, err := budget.admit(&IDR{
			Codec:   api.CodecHEVC,
			Records: hevcRecords(t, records, pps),
			Payload: payload,
		})
		return err
	}

	for _, refused := range []struct {
		what string
		pps  []byte
	}{
		{"2^30 tile columns", craftedHEVCPPS(1<<30, 0)},
		{"2^30 tile rows", craftedHEVCPPS(0, 1<<30)},
		{"a twenty-first tile column", craftedHEVCPPS(20, 0)},
		{"a twenty-third tile row", craftedHEVCPPS(0, 22)},
	} {
		t.Run(refused.what, func(t *testing.T) {
			err := admit(t, refused.pps)
			if err == nil {
				t.Fatalf("a picture parameter set declaring %s was admitted; hi265 allocates a slice "+
					"per column and per row from exactly that count", refused.what)
			}
			if got := reasonOf(t, err); got != ReasonBudget {
				t.Fatalf("%s was refused as %q, want %q: %v", refused.what, got, ReasonBudget, err)
			}
			if !strings.Contains(err.Error(), "picture parameter set") {
				t.Errorf("the refusal does not name what is wrong with the stream: %v", err)
			}
		})
	}

	for _, legal := range []struct {
		what string
		pps  []byte
	}{
		{"the twenty-by-twenty-two grid level 6.2 permits", craftedHEVCPPS(19, 21)},
		{"a four-by-four grid", craftedHEVCPPS(3, 3)},
		{"a single tile declared as one", craftedHEVCPPS(0, 0)},
	} {
		t.Run(legal.what, func(t *testing.T) {
			if err := admit(t, legal.pps); err != nil {
				t.Fatalf("%s was refused: %v — the bound is tighter than Annex A and turns a "+
					"conforming tiled stream into a dead preview", legal.what, err)
			}
		})
	}

	// And hi265's own untiled picture parameter set still gets through, which is
	// the arm that would catch a bound applied to a set that declares no tiles at
	// all.
	if _, _, err := budget.admit(&IDR{
		Codec: api.CodecHEVC, Records: records, Payload: payload,
	}); err != nil {
		t.Fatalf("the generated epoch's own picture parameter set was refused: %v", err)
	}
}

// TestAnHEVCCodingTreeBlockOutsideAnnexAIsRefusedBeforeHi265 is #1226. hi265
// bounds neither field the coding tree block size is made of, and its intra-mode
// map walks a prediction unit as large as the block whatever the picture: the
// nightly's crasher declared 2^30 on a 96x4 picture and spent 0.22 s in that
// loop, and 2^40 does not come back. The large rows set the minimum coding block
// rather than the difference, because a coding unit splits down to the picture
// until it reaches the minimum, and only one it cannot split is that large a
// prediction unit. Each refusal waits on a timeout of its own for that reason;
// without the bound the 2^40 row is a goroutine that spins on.
//
// The bound is mp4ff's since v0.61.0, so the refusal is the parse's: `decode`,
// naming CtbLog2SizeY. This test is what says so if a bump loses it.
//
// The legal half is Annex A's three sizes. Each is admitted and decoded without
// error as a crafted set over the generated slices (coded at 16, so the 32 and
// 64 rows prove admission rather than a correct picture), and each is admitted
// as a set a real encoder wrote: hi265's generator at 16, capture-hevc-full-range.ts at 32 and
// capture-hevc.ts at 64, the size the tree's other captures declare too.
func TestAnHEVCCodingTreeBlockOutsideAnnexAIsRefusedBeforeHi265(t *testing.T) {
	records, payload := generatedHEVCIDR(t, 64, 64)
	decode := func(minCbMinus3, diffMaxMin uint) <-chan error {
		idr := &IDR{Codec: api.CodecHEVC, Payload: payload,
			Records: hevcRecords(t, records, craftedHEVCSPS(64, 64, minCbMinus3, diffMaxMin, 0, 1))}
		done := make(chan error, 1)
		go func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					done <- fmt.Errorf("hi265 panicked: %v", recovered)
				}
			}()
			_, err := decodeHEVC(idr, defaultBudget())
			done <- err
		}()
		return done
	}

	for _, illegal := range []struct {
		size                    string
		minCbMinus3, diffMaxMin uint
	}{
		{"8", 0, 0},
		{"2^30", 27, 0},
		{"2^40", 37, 0},
		{"2^40 over 8", 0, 37},
		{"2^64", 61, 0},
	} {
		t.Run(illegal.size, func(t *testing.T) {
			select {
			case err := <-decode(illegal.minCbMinus3, illegal.diffMaxMin):
				if err == nil {
					t.Fatalf("a coding tree block of %s decoded", illegal.size)
				}
				if got := reasonOf(t, err); got != ReasonDecode || !strings.Contains(err.Error(), "CtbLog2SizeY") {
					t.Fatalf("a coding tree block of %s was refused as %q, want %q naming CtbLog2SizeY: %v",
						illegal.size, got, ReasonDecode, err)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatalf("a coding tree block of %s reached hi265, which has not come back", illegal.size)
			}
		})
	}

	for _, legal := range []struct {
		size        string
		diffMaxMin  uint
		encoderSet  []byte
		encoderName string
	}{
		{"16", 1, records[1], "hi265's generator"},
		{"32", 2, fullRangeHEVCSPS, "capture-hevc-full-range.ts"},
		{"64", 3, captureHEVCSPS, "capture-hevc.ts"},
	} {
		t.Run(legal.size, func(t *testing.T) {
			select {
			case err := <-decode(0, legal.diffMaxMin):
				if err != nil {
					t.Errorf("a coding tree block of %s did not decode: %v", legal.size, err)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatalf("a coding tree block of %s has not decoded", legal.size)
			}
			if _, err := defaultBudget().admitHEVCSPS(legal.encoderSet); err != nil {
				t.Errorf("%s's set, a coding tree block of %s, was refused: %v", legal.encoderName, legal.size, err)
			}
		})
	}
}

// --- The recover arm, driven by a real decoder ------------------------------

// TestACraftedParameterSetPanicsInsideHi265AndIsCountedNotEscaped is #66's
// missing measurement at unit scale, and the reason the soak's panic bucket is
// no longer empty.
//
// Until this existed, every assertion about the recover boundary was driven by a
// work function that panicked because a test told it to. That proves containment
// and nothing about reachability: it leaves open the possibility that no
// bitstream can reach the boundary at all, which is what #66 suspected of hi264
// and what turns out to be false of hi265. These bytes are a conforming access
// unit with one picture-parameter-set field poisoned; they pass the codec gate,
// the framing walk, the depth, chroma and tile checks and the pixel budget, and
// they raise an index out of range inside hi265's reconstruction.
//
// What is asserted is the whole boundary: the panic becomes a counted failure
// under ReasonPanic, no picture comes back, nothing escapes to the caller, and
// the decode permit is returned — a recover that dropped the permit would leave
// the channel's /preview.jpg and tiles dead, which is the failure mode MON-4 names as the
// worst of them because a hang looks exactly like a healthy quiet node.
func TestACraftedParameterSetPanicsInsideHi265AndIsCountedNotEscaped(t *testing.T) {
	records, payload := poisonedHEVCIDR(t, 64, 64)

	cells := NewCells()
	clock := timing.NewScriptedClock(epoch)
	d := New(Options{Cells: cells, Clock: clock, Cadence: defaultCadence, Budget: defaultBudget()})
	cells.For("ch-a").Put(api.CodecHEVC, records, payload, epoch)

	picture, err := d.JPEG(t.Context(), "ch-a")
	if err == nil {
		t.Fatal("the poisoned access unit decoded; it can no longer measure the recover boundary")
	}
	if got := reasonOf(t, err); got != ReasonPanic {
		t.Fatalf("a panic inside hi265 was reported as %q, want %q: %v", got, ReasonPanic, err)
	}
	if picture.Bytes != nil {
		t.Error("a panicking decode still produced an image")
	}
	if labels := gatheredReasons(t, d, "ch-a"); len(labels) != 1 || labels[0] != string(ReasonPanic) {
		t.Errorf("the failure counter recorded %v, want one sample under %q", labels, ReasonPanic)
	}

	if got := panicCount(t, d); got != 1 {
		t.Errorf("the panic child reads %v, want 1: the contained panic was not counted", got)
	}

	// The permit came back. The same channel's next access unit with ordinary
	// bytes, past the cadence window, proves it: the permit is the channel's
	// (#1604), and a leaked permit is indistinguishable from a slow decode
	// until something else asks for one.
	avcRecords, avcPayload := generatedIDR(t, 64, 64)
	clock.Advance(2 * defaultCadence)
	cells.For("ch-a").Put(api.CodecAVC, avcRecords, avcPayload, clock.Now())
	if _, err := d.JPEG(t.Context(), "ch-a"); err != nil {
		t.Fatalf("the decode after a panic failed: %v — the panicking goroutine kept the decode permit", err)
	}
}

// panicCount reads the panic child's value from the counter /metrics serves.
func panicCount(t *testing.T, d *Decoder) float64 {
	t.Helper()
	var m dto.Metric
	if err := d.failures.WithLabelValues("ch-a", string(ReasonPanic)).Write(&m); err != nil {
		t.Fatalf("reading the panic child: %v", err)
	}
	return m.GetCounter().GetValue()
}

// truncatedHEVCPayload keeps the first eighth of an access unit's first NAL unit
// and rewrites its length prefix, so the sample still walks cleanly in front of
// hi265 and hi265 runs out of slice data partway through the picture.
//
// It is what makes an HEVC corpus entry fail *inside* the decoder rather than in
// front of it, and corrupting the payload is not. An arithmetic decoder turns any
// bit pattern into some sequence of syntax elements, so a garbled slice
// reconstructs a garbled picture and hi265 returns it without complaint. Both
// were measured on the 32x32 picture the soak uses: a full XOR of the slice body
// decoded, and so did a cut to half of it — four coding tree blocks are easily
// covered by nonsense. An eighth is short enough that they are not, which is the
// condition hi265 actually reports.
func truncatedHEVCPayload(t testing.TB, payload []byte) []byte {
	t.Helper()

	nalus, err := splitNALUs(payload, defaultBudget().maxAccessUnitNALUs(api.CodecHEVC))
	if err != nil {
		t.Fatalf("walking the generated HEVC access unit: %v", err)
	}
	head := nalus[0][:len(nalus[0])/8]
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(head))), head...)
}
