package slate

import (
	"bytes"
	"encoding/binary"
	"fmt"

	"github.com/Eyevinn/hi264/pkg/encode"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// RepeatAVC codes the frames that hold an already-decoded picture on screen: a
// run of P_Skips continuing whatever `last` left in the decoder.
//
// It is GEN-8's `pad` and nothing else. The distinction from the slate this
// package otherwise produces is the whole reason it is a separate entry point:
// slate is a picture of its own, opened by an IDR that resets the frame
// numbering, and pad is the *absence* of a new picture — every frame says "copy
// the reference", so the run is only legal where the reference actually is.
//
// Which is why the last sample is a parameter rather than a count. A P_Skip
// carries frame_num and pic_order_cnt_lsb, and both continue the encoder's own
// counting; a run that restarted them at zero would be a gap_in_frame_num to
// every conforming decoder, which is the "frame the decoder rejects" a repeat is
// otherwise the easiest way to produce. So the two numbers are read out of the
// real stream's slice headers rather than assumed.
//
// They are read from two samples, because in a stream that reorders the picture
// decoded last is not the one shown last. frame_num counts in decode order, so
// it continues `last`. pic_order_cnt_lsb is the output order, so it continues
// `latest`, the sample the tail presents last. After a tail cut at I, P4, B2 the
// two are B2 and P4, and a run continuing B2's count would order its first
// frame before P4 and its second with it (dev-340). On a stream that does not
// reorder they are the same sample.
//
// frame_num continues PrevRefFrameNum, the last *reference* picture's, which is
// `last` itself only when `last` is a reference. A non-reference picture already
// carries PrevRefFrameNum + 1, the only other value 7.4.3 lets a frame carry, so
// the run starts on it rather than one past it (dev-342).
//
// And the first frame names its reference. A P_Skip copies RefPicList0[0], and
// the default list is ordered by frame_num, so after I, P4, B2 it is B2: the run
// would hold a picture two frames older than the one on screen. When `latest` is
// a reference other than PrevRefFrameNum's, the first frame's
// ref_pic_list_modification moves it to index 0 — the header libx264 itself
// gives the P-frame that follows such a mini-GOP. Every later frame copies the
// frame before it, which is the default. A non-reference `latest` is not in the
// decoded picture buffer to be named, so the run keeps the default there.
//
// The bytes depend on the parameter sets and on those two numbers, so they are
// not cached the way a slate's are: a pad is one damaged segment's tail rather
// than a span that repeats, and the run is a few dozen slices of a handful of
// bytes each.
func RepeatAVC(sets api.ParamSets, last, latest []byte, count int) ([][]byte, error) {
	if count <= 0 {
		// Nothing to repeat is not a failure, for the reason Generate's empty
		// span is not one: a caller that has just measured a shortfall of zero
		// should not have to special-case the call.
		return nil, nil
	}

	spsRecords, ppsRecords, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		return nil, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}
	sps, err := avc.ParseSPSNALUnit(spsRecords[0], true)
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the SPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	pps, err := avc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*avc.SPS{sps.ParameterID: sps})
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the PPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	if err := supportedSPS(sps); err != nil {
		return nil, err
	}

	header, lastIsReference, err := lastSliceHeader(last, sps, pps)
	if err != nil {
		return nil, err
	}
	shown, shownIsReference, err := lastSliceHeader(latest, sps, pps)
	if err != nil {
		return nil, err
	}

	maxFrameNum := uint32(1) << (sps.Log2MaxFrameNumMinus4 + 4)
	first := header.FrameNum // PrevRefFrameNum + 1
	if lastIsReference {
		first = (first + 1) % maxFrameNum
	}
	// How far the picture shown last lies below the first frame in PicNum
	// (8.2.4.1); 1 is PrevRefFrameNum's picture, the default reference.
	back := (first + maxFrameNum - shown.FrameNum) % maxFrameNum

	repeats := make([][]byte, 0, count)
	for frame := 1; frame <= count; frame++ {
		// The same wrapping rule encodePSkips applies to a slate's own run, and
		// for the same reason: MaxFrameNum can be smaller than the run, the
		// standard says the count wraps there, and EncodePSkipSlice masks
		// pic_order_cnt_lsb to the width the SPS declared.
		frameNum := (first + uint32(frame-1)) % maxFrameNum
		poc := shown.PicOrderCntLsb + uint32(2*frame)
		var slice []byte
		if frame == 1 && shownIsReference && back > 1 {
			slice, err = pSkipReferencing(sps, pps, frameNum, poc, back-1)
		} else {
			slice, err = encode.EncodePSkipSlice(sps, pps, frameNum, poc, deblockOn)
		}
		if err != nil {
			return nil, fmt.Errorf("slate: coding repeat %d: %w", frame, err)
		}
		repeats = append(repeats, avc.ConvertByteStreamToNaluSample(slice))
	}
	return repeats, nil
}

// pSkipReferencing codes EncodePSkipSlice's P_Skip with one field added: a
// ref_pic_list_modification (7.3.3.1) whose one entry, modification_of_pic_nums_idc
// 0, moves the reference absDiffPicNumMinus1 + 1 PicNums below this frame to list
// 0 index 0 (8.2.4.3.1), the one reference a P_Skip copies.
//
// hi264 always writes ref_pic_list_modification_flag_l0 as zero and keeps its
// CABAC engine internal. So the header is written here, field for field in the
// order encode.WritePSliceHeader writes it, and the slice data are hi264's own.
// They do not depend on the header: CAVLC's is one skip run over every
// macroblock, and CABAC's starts byte-aligned after the header and is initialised
// from the slice QP alone. The slice written without the modification has to be
// hi264's byte for byte, so a hi264 that changed its layout is refused here
// rather than spliced into a slice no decoder reads.
func pSkipReferencing(sps *avc.SPS, pps *avc.PPS, frameNum, pocLsb, absDiffPicNumMinus1 uint32) ([]byte, error) {
	plain, err := encode.EncodePSkipSlice(sps, pps, frameNum, pocLsb, deblockOn)
	if err != nil {
		return nil, err
	}
	const startCodeAndHeader = 5 // 00 00 00 01, then nal_ref_idc 2 and nal_unit_type 1
	rbsp := unescape(plain[startCodeAndHeader:])

	header := func(modified bool) *encode.BitWriter {
		w := encode.NewBitWriter()
		w.WriteUE(0) // first_mb_in_slice
		w.WriteUE(0) // slice_type: P
		w.WriteUE(pps.PicParameterSetID)
		w.WriteBits(frameNum, int(sps.Log2MaxFrameNumMinus4+4))
		if sps.PicOrderCntType == 0 {
			w.WriteBits(pocLsb, int(sps.Log2MaxPicOrderCntLsbMinus4+4))
		}
		w.WriteBit(bit(pps.WeightedPredFlag)) // num_ref_idx_active_override_flag
		if pps.WeightedPredFlag {
			w.WriteUE(0) // one active reference, so one pred_weight_table entry
		}
		w.WriteBit(bit(modified)) // ref_pic_list_modification_flag_l0
		if modified {
			w.WriteUE(0) // modification_of_pic_nums_idc: below the predicted PicNum
			w.WriteUE(absDiffPicNumMinus1)
			w.WriteUE(3) // the end of list 0's modifications
		}
		if pps.WeightedPredFlag {
			w.WriteUE(0)  // luma_log2_weight_denom
			w.WriteUE(0)  // chroma_log2_weight_denom
			w.WriteBit(0) // luma_weight_l0_flag
			w.WriteBit(0) // chroma_weight_l0_flag
		}
		w.WriteBit(0) // adaptive_ref_pic_marking_mode_flag: sliding window
		if pps.EntropyCodingModeFlag {
			w.WriteUE(0) // cabac_init_idc
		}
		w.WriteSE(0) // slice_qp_delta
		if pps.DeblockingFilterControlPresentFlag {
			w.WriteUE(deblockOn)
			w.WriteSE(0) // slice_alpha_c0_offset_div2
			w.WriteSE(0) // slice_beta_offset_div2
		}
		return w
	}
	// CABAC's data follow hi264's own header and its alignment bits.
	cabacData := min((header(false).BitsWritten()+7)/8, len(rbsp))
	slice := func(modified bool) []byte {
		w := header(modified)
		if !pps.EntropyCodingModeFlag {
			w.WriteUE(uint32(((int(sps.Width) + 15) / 16) * ((int(sps.Height) + 15) / 16))) // mb_skip_run
			w.WriteBit(1)                                                                   // rbsp_stop_one_bit
			w.AlignToByte()
			return w.Bytes()
		}
		for w.BitsWritten()%8 != 0 {
			w.WriteBit(1) // cabac_alignment_one_bit
		}
		return append(w.Bytes(), rbsp[cabacData:]...)
	}
	if !bytes.Equal(slice(false), rbsp) {
		return nil, fmt.Errorf("slate: hi264's P_Skip is not the slice a reference can be named in: %w",
			api.ErrUnsupportedCodec)
	}
	var named bytes.Buffer
	if err := encode.WriteNALU(&named, byte(avc.NALU_NON_IDR), 2, slice(true)); err != nil {
		return nil, fmt.Errorf("slate: framing a P_Skip: %w", err)
	}
	return named.Bytes(), nil
}

// unescape removes a NAL unit payload's emulation prevention bytes (7.4.1),
// leaving its RBSP.
func unescape(ebsp []byte) []byte {
	rbsp := make([]byte, 0, len(ebsp))
	zeros := 0
	for _, b := range ebsp {
		if zeros >= 2 && b == 3 {
			zeros = 0
			continue
		}
		rbsp = append(rbsp, b)
		if b == 0 {
			zeros++
		} else {
			zeros = 0
		}
	}
	return rbsp
}

func bit(set bool) uint8 {
	if set {
		return 1
	}
	return 0
}

// lastSliceHeader reads the header of the final coded slice in a length-prefixed
// sample — the frame a repeat continues.
//
// The last rather than the first, because an access unit that opens a parameter
// set epoch carries its SPS and PPS in front of the picture exactly as the
// encoder sent them, and because a picture coded as several slices ends on the
// one whose numbers the next frame follows.
//
// hi264's own LastFrameState answers the same question and is deliberately not
// used: it reads the parameter sets out of the byte stream it is given, so it
// cannot answer for a stream that carries them out of band — which is every
// stream this packager handles (PKG-1, avc1). It also converts in place, and the
// sample it would be converting is the packager's own, still unflushed in the
// open chunk. Reading the header with the sets already in hand avoids both.
//
// It also says whether the frame is a reference (nal_ref_idc), which the header
// itself does not record and frame_num's continuation depends on.
func lastSliceHeader(sample []byte, sps *avc.SPS, pps *avc.PPS) (*avc.SliceHeader, bool, error) {
	var (
		spsMap    = map[uint32]*avc.SPS{sps.ParameterID: sps}
		ppsMap    = map[uint32]*avc.PPS{pps.PicParameterSetID: pps}
		header    *avc.SliceHeader
		reference bool
	)
	for offset := 0; offset+lengthPrefix <= len(sample); {
		size := int(binary.BigEndian.Uint32(sample[offset:]))
		offset += lengthPrefix
		if size <= 0 || offset+size > len(sample) {
			break
		}
		nalu := sample[offset : offset+size]
		offset += size

		switch avc.GetNaluType(nalu[0]) {
		case avc.NALU_IDR, avc.NALU_NON_IDR:
			parsed, err := avc.ParseSliceHeader(nalu, spsMap, ppsMap)
			if err != nil {
				return nil, false, fmt.Errorf("slate: reading the last frame's numbering: %w: %w",
					err, api.ErrUnsupportedCodec)
			}
			header, reference = parsed, nalu[0]&0x60 != 0
		}
	}
	if header == nil {
		// A truncated access unit, or one that carries no picture at all. There
		// is nothing to continue, and refusing by name is what lets the caller
		// publish the position short rather than publish a frame whose
		// numbering is a guess.
		return nil, false, fmt.Errorf("slate: the frame to repeat carries no coded slice: %w",
			api.ErrUnsupportedCodec)
	}
	return header, reference, nil
}

// RepeatHEVC is RepeatAVC's twin for an HEVC ladder: the run of P-skips that
// holds an already-decoded HEVC picture on screen, which is GEN-8's `pad`.
//
// The same argument as RepeatAVC's, in HEVC's vocabulary. The sample is a
// parameter rather than a count because a P-skip continues a picture order
// count, and a run that restarted it at zero would put two pictures with the
// same POC in the decoded picture buffer — the HEVC shape of the gap_in_frame_num
// AVC's version exists to avoid. One thing genuinely differs: HEVC counts
// pictures, so the next POC is the last one plus one, where AVC advances
// frame_num by one and pic_order_cnt_lsb by two. encode.StreamState documents
// that stride difference and this is where it is paid.
//
// HEVC has no frame_num, so the one sample is `latest`, the one the tail
// presents last, for RepeatAVC's reason. A run continuing a B-frame decoded
// after it would repeat the P-frame's count, and ffmpeg drops that frame as
// "Duplicate POC in a sequence" (dev-340).
func RepeatHEVC(sets api.ParamSets, latest []byte, count int) ([][]byte, error) {
	if count <= 0 {
		return nil, nil
	}

	_, spsRecords, ppsRecords, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		return nil, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}
	sps, err := hevc.ParseSPSNALUnit(spsRecords[0])
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the SPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	pps, err := hevc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
	if err != nil {
		return nil, fmt.Errorf("slate: parsing the PPS: %w: %w", err, api.ErrUnsupportedCodec)
	}
	if err := supportedHEVC(sps, pps); err != nil {
		return nil, err
	}

	poc, err := lastPictureOrderCount(latest, sps, pps)
	if err != nil {
		return nil, err
	}

	repeats := make([][]byte, 0, count)
	for frame := 1; frame <= count; frame++ {
		// hi265 masks the value to log2_max_pic_order_cnt_lsb, so a run that
		// crosses the wrap writes the low bits the standard asks for and the
		// decoder derives the rest from the picture before (8.3.1).
		slice, err := h265.EncodePSkipSliceFromSPSPPS(sps, pps, poc+frame)
		if err != nil {
			return nil, fmt.Errorf("slate: coding repeat %d: %w", frame, err)
		}
		repeats = append(repeats, avc.ConvertByteStreamToNaluSample(slice))
	}
	return repeats, nil
}

// lastPictureOrderCount reads the picture order count of the final coded slice
// in a length-prefixed HEVC sample — the picture a repeat continues.
//
// hi265's own LastFrameState answers this question and is deliberately not used,
// for exactly the reason lastSliceHeader above does not use hi264's: it reads
// the parameter sets out of the byte stream it is handed, so it cannot answer
// for a stream that carries them out of band — which is every stream this
// packager handles (PKG-1, hvc1), and doubly so for HEVC, whose samples this
// repository strips the sets out of at the demux (es/hevc.go). Reading the
// header with the sets already in hand is the only way to ask.
//
// An IDR carries no slice_pic_order_cnt_lsb because its count is zero by
// definition (7.4.7.1), and mp4ff leaves the field at its zero value there, so
// the two cases need no branch.
func lastPictureOrderCount(sample []byte, sps *hevc.SPS, pps *hevc.PPS) (int, error) {
	var (
		spsMap = map[uint32]*hevc.SPS{uint32(sps.SpsID): sps}
		ppsMap = map[uint32]*hevc.PPS{pps.PicParameterSetID: pps}
		poc    = -1
	)
	for offset := 0; offset+lengthPrefix <= len(sample); {
		size := int(binary.BigEndian.Uint32(sample[offset:]))
		offset += lengthPrefix
		if size <= 0 || offset+size > len(sample) {
			break
		}
		nalu := sample[offset : offset+size]
		offset += size

		// HEVC's VCL types are 0..31 and everything above is a parameter set, an
		// SEI or a delimiter (ISO 23008-2 Table 7-1). A picture coded as several
		// slices ends on the one whose count the next frame follows, so the
		// walk keeps going rather than stopping at the first.
		if hevc.GetNaluType(nalu[0]) > 31 {
			continue
		}
		header, err := hevc.ParseSliceHeader(nalu, spsMap, ppsMap)
		if err != nil {
			return 0, fmt.Errorf("slate: reading the last picture's order count: %w: %w",
				err, api.ErrUnsupportedCodec)
		}
		poc = int(header.PicOrderCntLsb)
	}
	if poc < 0 {
		// A truncated access unit, or one that carries no picture at all. There
		// is nothing to continue, and refusing by name is what lets the caller
		// publish the position short rather than publish a frame whose count is
		// a guess.
		return 0, fmt.Errorf("slate: the frame to repeat carries no coded slice: %w",
			api.ErrUnsupportedCodec)
	}
	return poc, nil
}
