package slate

import (
	"reflect"
	"testing"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestAPadNamesThePictureShownLastAndNothingElse is #342 at the slice header.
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
				sample := avc.ConvertByteStreamToNaluSample(slice)
				if !reference {
					sample[lengthPrefix] &^= 0x60 // nal_ref_idc 0
				}
				return sample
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
