package preview

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/bits"
)

// TestASequenceParameterSetsPicOrderCycleIsBoundedAtTwoHundredFiftyFive holds
// boundSPS's limit from both sides. ISO/IEC 14496-10 7.4.2.1.1 puts
// num_ref_frames_in_pic_order_cnt_cycle in 0..255, and the one test of it
// refuses a count of 13 245 881 256 971, which any bound from 256 up passes.
// The counts are written out, not taken from maxRefFramesInPicOrderCntCycle.
func TestASequenceParameterSetsPicOrderCycleIsBoundedAtTwoHundredFiftyFive(t *testing.T) {
	if err := boundSPS(picOrderCycleSPS(255)); err != nil {
		t.Errorf("a cycle of 255 reference frames was refused: %v", err)
	}
	err := boundSPS(picOrderCycleSPS(256))
	if err == nil {
		t.Fatal("a cycle of 256 reference frames was admitted; the format allows 255")
	}
	if !strings.Contains(err.Error(), "256 reference frames") {
		t.Errorf("the refusal does not name the count: %v", err)
	}
}

// picOrderCycleSPS is a baseline-profile SPS up to the field boundSPS reads last:
// pic_order_cnt_type 1 and the cycle's count, which is all the walk needs.
func picOrderCycleSPS(count uint) []byte {
	var out bytes.Buffer
	w := bits.NewEBSPWriter(&out)
	w.Write(0x67, 8)    // nal_ref_idc 3, nal_unit_type 7
	w.Write(66, 8)      // profile_idc, Baseline: not a high profile, no chroma fields
	w.Write(0, 8)       // constraint flags and reserved bits
	w.Write(30, 8)      // level_idc
	w.WriteExpGolomb(0) // seq_parameter_set_id
	w.WriteExpGolomb(0) // log2_max_frame_num_minus4
	w.WriteExpGolomb(1) // pic_order_cnt_type
	w.Write(0, 1)       // delta_pic_order_always_zero_flag
	w.WriteExpGolomb(0) // offset_for_non_ref_pic, signed zero
	w.WriteExpGolomb(0) // offset_for_top_to_bottom_field, signed zero
	w.WriteExpGolomb(count)
	w.WriteRbspTrailingBits()
	return out.Bytes()
}
