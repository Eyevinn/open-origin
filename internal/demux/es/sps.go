package es

import (
	"errors"
	"fmt"
)

// The bound the sequence-parameter-set parser downstream does not have.
//
// mp4ff v0.55.0's avc.ParseSPSNALUnit reads num_ref_frames_in_pic_order_cnt_cycle
// as an unbounded exponential-Golomb value and immediately allocates a slice of
// that many words (avc/sps.go:184). A hand-crafted 30-byte SPS can therefore ask
// for a hundred terabytes, and a fuzz run over the annex-B splitter found exactly
// that within five seconds. It is the only unbounded allocation in that package,
// and it is reachable from any multicast group anyone on the segment can send to.
//
// So this file is the bounds check in front of it. ISO 14496-10 puts
// num_ref_frames_in_pic_order_cnt_cycle in [0, 255], so refusing anything larger
// refuses no legal bitstream — and pre-parsing to reach it is the only way to know,
// because the fields ahead of it are variable-length. This is what pkg/api's
// stdlib-only boundary is for in practice: media crosses it as bytes precisely so
// that an upstream's mistake is bounded in an internal adapter rather than
// discovered in production.
//
// It is a check and not a second parser. Nothing here is kept: mp4ff still reads
// the SPS for everything the packager needs, and this walk exists only to say
// whether it is safe to let it.
const maxRefFramesInPicOrderCntCycle = 255

// maxLeadingZeros bounds one exponential-Golomb code. A value needing more than
// this many leading zeros is larger than any field in a sequence parameter set can
// legally be, so refusing it costs nothing and keeps the reader from walking a
// crafted bitstream to its end one bit at a time.
const maxLeadingZeros = 32

// errMalformedSPS reports a sequence parameter set this walk could not follow. It
// is deliberately one error rather than a field-by-field taxonomy: the caller's
// decision is the same for all of them, and mp4ff's own message is the one worth
// showing when the set is merely unsupported rather than dangerous.
var errMalformedSPS = errors.New("es: the sequence parameter set does not parse")

// checkSPSBounds walks a sequence parameter set far enough to bound every
// allocation reading it can ask for.
func checkSPSBounds(nalu []byte) error {
	if len(nalu) < 4 {
		return fmt.Errorf("%w: %d bytes", errMalformedSPS, len(nalu))
	}

	reader := &bitReader{data: rbsp(nalu[1:])}

	profile := reader.bits(8)
	reader.bits(8) // constraint flags and reserved bits
	reader.bits(8) // level_idc
	reader.ue()    // seq_parameter_set_id

	if highProfile(profile) {
		chroma := reader.ue()
		if chroma == 3 {
			reader.bits(1) // separate_colour_plane_flag
		}
		reader.ue()    // bit_depth_luma_minus8
		reader.ue()    // bit_depth_chroma_minus8
		reader.bits(1) // qpprime_y_zero_transform_bypass_flag
		if reader.bits(1) == 1 {
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := range lists {
				if reader.bits(1) == 0 {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				skipScalingList(reader, size)
			}
		}
	}

	reader.ue() // log2_max_frame_num_minus4
	if reader.ue() != 1 {
		// Only pic_order_cnt_type 1 reaches the unbounded field, so anything else
		// needs no further walk.
		return reader.err()
	}

	reader.bits(1) // delta_pic_order_always_zero_flag
	reader.se()    // offset_for_non_ref_pic
	reader.se()    // offset_for_top_to_bottom_field

	count := reader.ue()
	if err := reader.err(); err != nil {
		return err
	}
	if count > maxRefFramesInPicOrderCntCycle {
		return fmt.Errorf(
			"es: the sequence parameter set asks for %d reference frames in the picture-order cycle, "+
				"more than the %d the format allows", count, maxRefFramesInPicOrderCntCycle)
	}
	return nil
}

// highProfile reports whether a profile carries the chroma and scaling-list fields
// that sit between the level and the picture-order type.
func highProfile(profile uint32) bool {
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		return true
	default:
		return false
	}
}

// skipScalingList consumes one scaling list. The number of codes it holds depends
// on the values in it, so it cannot be skipped by arithmetic — but it is bounded
// by size either way.
func skipScalingList(reader *bitReader, size int) {
	last, next := 8, 8
	for range size {
		if next != 0 {
			next = (last + int(reader.se()) + 256) % 256
		}
		if next != 0 {
			last = next
		}
	}
}

// rbsp removes the emulation-prevention bytes, which is what makes the bit
// positions below the ones the format describes.
func rbsp(nalu []byte) []byte {
	out := make([]byte, 0, len(nalu))
	zeros := 0
	for _, b := range nalu {
		if zeros == 2 && b == 0x03 {
			zeros = 0
			continue
		}
		if b == 0x00 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, b)
	}
	return out
}

// bitReader reads a bounded bit stream. It records the first overrun and then
// reads zeros, so a truncated or crafted set produces one error rather than a
// panic — the same shape the unit-fixture reader in internal/channel uses.
type bitReader struct {
	data []byte
	pos  int
	fail error
}

func (r *bitReader) err() error { return r.fail }

func (r *bitReader) bits(n int) uint32 {
	var value uint32
	for range n {
		if r.fail != nil || r.pos >= len(r.data)*8 {
			r.overrun()
			return 0
		}
		bit := r.data[r.pos/8] >> (7 - r.pos%8) & 0x01
		value = value<<1 | uint32(bit)
		r.pos++
	}
	return value
}

// ue reads an unsigned exponential-Golomb code.
func (r *bitReader) ue() uint32 {
	zeros := 0
	for {
		if r.fail != nil {
			return 0
		}
		if r.bits(1) == 1 {
			break
		}
		if r.fail != nil {
			return 0
		}
		zeros++
		if zeros > maxLeadingZeros {
			r.fail = fmt.Errorf("%w: an exponential-Golomb code with more than %d leading zeros",
				errMalformedSPS, maxLeadingZeros)
			return 0
		}
	}
	if zeros == 0 {
		return 0
	}
	return (1<<zeros - 1) + r.bits(zeros)
}

// se reads a signed exponential-Golomb code.
func (r *bitReader) se() int32 {
	value := r.ue()
	if value%2 == 0 {
		return -int32(value / 2)
	}
	return int32(value/2 + 1)
}

func (r *bitReader) overrun() {
	if r.fail == nil {
		r.fail = fmt.Errorf("%w: it ends after %d bits", errMalformedSPS, len(r.data)*8)
	}
}
