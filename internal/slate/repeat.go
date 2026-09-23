package slate

import (
	"encoding/binary"
	"fmt"

	"github.com/Eyevinn/hi264/pkg/encode"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// real stream's last slice header rather than assumed.
//
// The bytes depend on the parameter sets and on those two numbers, so they are
// not cached the way a slate's are: a pad is one damaged segment's tail rather
// than a span that repeats, and the run is a few dozen slices of a handful of
// bytes each.
func RepeatAVC(sets api.ParamSets, last []byte, count int) ([][]byte, error) {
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

	header, err := lastSliceHeader(last, sps, pps)
	if err != nil {
		return nil, err
	}

	maxFrameNum := uint32(1) << (sps.Log2MaxFrameNumMinus4 + 4)
	repeats := make([][]byte, 0, count)
	for frame := 1; frame <= count; frame++ {
		// The same wrapping rule encodePSkips applies to a slate's own run, and
		// for the same reason: MaxFrameNum can be smaller than the run, the
		// standard says the count wraps there, and EncodePSkipSlice masks
		// pic_order_cnt_lsb to the width the SPS declared.
		slice, err := encode.EncodePSkipSlice(sps, pps,
			(header.FrameNum+uint32(frame))%maxFrameNum,
			header.PicOrderCntLsb+uint32(2*frame), deblockOn)
		if err != nil {
			return nil, fmt.Errorf("slate: coding repeat %d: %w", frame, err)
		}
		repeats = append(repeats, avc.ConvertByteStreamToNaluSample(slice))
	}
	return repeats, nil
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
func lastSliceHeader(sample []byte, sps *avc.SPS, pps *avc.PPS) (*avc.SliceHeader, error) {
	var (
		spsMap = map[uint32]*avc.SPS{sps.ParameterID: sps}
		ppsMap = map[uint32]*avc.PPS{pps.PicParameterSetID: pps}
		header *avc.SliceHeader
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
				return nil, fmt.Errorf("slate: reading the last frame's numbering: %w: %w",
					err, api.ErrUnsupportedCodec)
			}
			header = parsed
		}
	}
	if header == nil {
		// A truncated access unit, or one that carries no picture at all. There
		// is nothing to continue, and refusing by name is what lets the caller
		// publish the position short rather than publish a frame whose
		// numbering is a guess.
		return nil, fmt.Errorf("slate: the frame to repeat carries no coded slice: %w",
			api.ErrUnsupportedCodec)
	}
	return header, nil
}

// RepeatHEVC is RepeatAVC's twin for an HEVC ladder: the run of P-skips that
// holds an already-decoded HEVC picture on screen, which is GEN-8's `pad`.
//
// The same argument as RepeatAVC's, in HEVC's vocabulary. The last sample is a
// parameter rather than a count because a P-skip continues a picture order
// count, and a run that restarted it at zero would put two pictures with the
// same POC in the decoded picture buffer — the HEVC shape of the gap_in_frame_num
// AVC's version exists to avoid. One thing genuinely differs: HEVC counts
// pictures, so the next POC is the last one plus one, where AVC advances
// frame_num by one and pic_order_cnt_lsb by two. encode.StreamState documents
// that stride difference and this is where it is paid.
func RepeatHEVC(sets api.ParamSets, last []byte, count int) ([][]byte, error) {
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

	poc, err := lastPictureOrderCount(last, sps, pps)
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
