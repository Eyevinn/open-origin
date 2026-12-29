package slate

import (
	"bytes"
	"reflect"
	"testing"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAPadNamesThePictureShownLastAndNothingElse is dev-342 at the slice header.
// After a tail decoded I, P4, B2, the picture shown last (P4) is not the
// reference decoded last (B2), and a P_Skip copies the default list's first
// entry, B2. So the first pad frame names P4 in a list-0 modification, the
// header libx264 gives the P-frame after such a mini-GOP, and differs from
// hi264's own P_Skip in nothing else. Every later frame copies the one before
// it, the default, and a non-reference picture shown last is not in the decoded
// picture buffer to be named.
//
// Once on a CABAC stream and once on a CAVLC one, because the slice data after
// a longer header are spliced differently for each.
func TestAPadNamesThePictureShownLastAndNothingElse(t *testing.T) {
	for _, stream := range []struct {
		name     string
		cabac    bool
		sps, pps []byte
	}{
		{"CABAC", true, live720SPS, live720PPS},
		{"CAVLC", false, bt709FullRangeSPS, bt709FullRangePPS},
	} {
		t.Run(stream.name, func(t *testing.T) {
			sets := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{stream.sps, stream.pps}}
			sps, err := avc.ParseSPSNALUnit(stream.sps, true)
			if err != nil {
				t.Fatalf("parsing the SPS: %v", err)
			}
			pps, err := avc.ParsePPSNALUnit(stream.pps, map[uint32]*avc.SPS{sps.ParameterID: sps})
			if err != nil {
				t.Fatalf("parsing the PPS: %v", err)
			}
			if pps.EntropyCodingModeFlag != stream.cabac {
				t.Fatalf("the %s fixture has entropy_coding_mode_flag %v", stream.name, pps.EntropyCodingModeFlag)
			}
			spsMap := map[uint32]*avc.SPS{sps.ParameterID: sps}
			ppsMap := map[uint32]*avc.PPS{pps.PicParameterSetID: pps}
			code := func(frameNum, pocLsb uint32, reference bool) []byte {
				slice, err := encode.EncodePSkipSlice(sps, pps, frameNum, pocLsb, deblockOn)
				if err != nil {
					t.Fatalf("coding a tail picture: %v", err)
				}
				if !reference {
					slice = nonReference(t, sps, pps, slice, frameNum, pocLsb)
				}
				return avc.ConvertByteStreamToNaluSample(slice)
			}
			read := func(sample []byte) *avc.SliceHeader {
				nalus := splitSample(t, sample)
				if len(nalus) != 1 {
					t.Fatalf("a pad frame carries %d NAL units, want one coded slice", len(nalus))
				}
				header, err := avc.ParseSliceHeader(nalus[0], spsMap, ppsMap)
				if err != nil {
					t.Fatalf("parsing a pad frame: %v", err)
				}
				return header
			}

			// B2 is frame_num 2 at POC 4, P4 frame_num 1 at POC 8.
			repeats, err := RepeatAVC(sets, code(2, 4, true), code(1, 8, true), 3)
			if err != nil {
				t.Fatalf("repeating: %v", err)
			}
			first := read(repeats[0])
			want := *read(code(3, 10, true))
			want.RefPicListModificationL0Flag = true
			want.ModificationOfPicNumsIDC = 3 // mp4ff keeps the list's terminator
			want.AbsDiffPicNumMinus1 = 1      // PicNum 3 − 2 = 1, P4's
			want.Size = first.Size
			if !reflect.DeepEqual(*first, want) {
				t.Errorf("the first pad frame's header is\n%+v\nwant hi264's P_Skip naming P4:\n%+v", *first, want)
			}
			for i, repeat := range repeats[1:] {
				if header := read(repeat); header.RefPicListModificationL0Flag || header.FrameNum != uint32(4+i) {
					t.Errorf("pad frame %d has frame_num %d and modification %v, want %d and none",
						i+1, header.FrameNum, header.RefPicListModificationL0Flag, 4+i)
				}
			}

			// P4 as a non-reference picture: there is nothing to name.
			repeats, err = RepeatAVC(sets, code(2, 4, true), code(1, 8, false), 1)
			if err != nil {
				t.Fatalf("repeating after a non-reference picture shown last: %v", err)
			}
			if read(repeats[0]).RefPicListModificationL0Flag {
				t.Errorf("the pad names a non-reference picture, which is not in the decoded picture buffer")
			}
		})
	}
}

// nonReference codes hi264's P_Skip as a non-reference picture. Clearing
// nal_ref_idc does not make one: a non-reference header has no
// dec_ref_pic_marking() (7.3.3), so the adaptive_ref_pic_marking_mode_flag
// hi264 writes would be read as the field after it. The header is written
// field for field as pSkipReferencing writes its own, and the slice data are
// hi264's.
func nonReference(t *testing.T, sps *avc.SPS, pps *avc.PPS, plain []byte, frameNum, pocLsb uint32) []byte {
	t.Helper()
	const startCodeAndHeader = 5
	rbsp := unescape(plain[startCodeAndHeader:])

	slice := func(reference bool) []byte {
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
			w.WriteUE(0)
		}
		w.WriteBit(0) // ref_pic_list_modification_flag_l0
		if pps.WeightedPredFlag {
			w.WriteUE(0)
			w.WriteUE(0)
			w.WriteBit(0)
			w.WriteBit(0)
		}
		if reference {
			w.WriteBit(0) // adaptive_ref_pic_marking_mode_flag
		}
		if pps.EntropyCodingModeFlag {
			w.WriteUE(0) // cabac_init_idc
		}
		w.WriteSE(0) // slice_qp_delta
		if pps.DeblockingFilterControlPresentFlag {
			w.WriteUE(deblockOn)
			w.WriteSE(0)
			w.WriteSE(0)
		}
		hi264Header := w.BitsWritten() // hi264's data follow a header with the flag
		if !reference {
			hi264Header++
		}
		if !pps.EntropyCodingModeFlag {
			w.WriteUE(uint32(((int(sps.Width) + 15) / 16) * ((int(sps.Height) + 15) / 16))) // mb_skip_run
			w.WriteBit(1)                                                                   // rbsp_stop_one_bit
			w.AlignToByte()
			return w.Bytes()
		}
		for w.BitsWritten()%8 != 0 {
			w.WriteBit(1) // cabac_alignment_one_bit
		}
		return append(w.Bytes(), rbsp[min((hi264Header+7)/8, len(rbsp)):]...)
	}
	if !bytes.Equal(slice(true), rbsp) {
		t.Fatal("the reference slice written here is not hi264's, so its non-reference twin is not either")
	}
	var out bytes.Buffer
	if err := encode.WriteNALU(&out, byte(avc.NALU_NON_IDR), 0, slice(false)); err != nil {
		t.Fatalf("framing a non-reference P_Skip: %v", err)
	}
	return out.Bytes()
}
