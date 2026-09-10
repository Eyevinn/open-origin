package es

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/bits"
)

// The bound this file puts on a sequence parameter set before anything
// downstream allocates from one.
//
// It was written against a defect. mp4ff v0.55.0's avc.ParseSPSNALUnit read
// num_ref_frames_in_pic_order_cnt_cycle as an unbounded exponential-Golomb value
// and immediately allocated a slice of that many words (avc/sps.go:184), so a
// hand-crafted 30-byte SPS asked for a hundred terabytes; a fuzz run over this
// repository's annex-B splitter found exactly that within five seconds, and the
// bytes arrive from any multicast group anyone on the segment can send to.
//
// mp4ff v0.56.0 bounds the field itself. avc/sps.go:184-190 rejects anything
// above 255 with an explicit range error before the allocation, and the
// changelog credits fuzzing for the find. It was not that package's only such
// door either: the same release bounded num_slice_groups_minus1 in
// avc.ParsePPSNALUnit, 10 GiB from a 7-byte PPS — and that one was never behind
// this walk, because a PPS crosses the demux as bytes and is first parsed in
// internal/slate, on the fill path.
//
// So what stands here is defence in depth, kept for what it makes rather than
// for what it still prevents. It makes the refusal this repository's own: the
// bound is applied before mp4ff sees the bytes, a set that fails it is reported
// as errMalformedSPS by the stage that read it off the wire, and none of that
// depends on which mp4ff go.mod names — a downgrade, or a regression in a parser
// that has regressed here once, does not quietly re-open the door. That the two
// bounds now agree is the point rather than a duplication: 255 is ISO/IEC
// 14496-10 7.4.2.1.1's number, neither mp4ff's nor ours, so agreeing with
// upstream refuses no legal bitstream. Reaching the field still needs a walk,
// because every field ahead of it is variable-length. This is what pkg/api's
// stdlib-only boundary is for in practice: media crosses it as bytes so that an
// upstream's mistake is bounded in an internal adapter rather than discovered in
// production.
//
// Deleting the walk needs three things true and staying true: that no mp4ff
// parse this repository reaches allocates from an unchecked count, that the floor
// in go.mod can only move forward, and that the demux is content to describe a
// dangerous set in an upstream parser's words instead of its own. It is also a
// change to what internal/demux refuses and to what FuzzAVCAccessUnit covers, so
// it belongs in a commit that says so rather than in a version bump.
//
// It is a check and not a second parser. Nothing here is kept: mp4ff still reads
// the SPS for everything the packager needs, and this walk exists only to say
// whether it is safe to let it — which is also why the walk reads through mp4ff's
// own bits.EBSPReader (emulation prevention included) rather than a reader of its
// own.
const maxRefFramesInPicOrderCntCycle = 255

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

	reader := bits.NewEBSPReader(bytes.NewReader(nalu[1:]))

	profile := reader.Read(8)
	reader.Read(8)         // constraint flags and reserved bits
	reader.Read(8)         // level_idc
	reader.ReadExpGolomb() // seq_parameter_set_id

	if highProfile(profile) {
		chroma := reader.ReadExpGolomb()
		if chroma == 3 {
			reader.Read(1) // separate_colour_plane_flag
		}
		reader.ReadExpGolomb() // bit_depth_luma_minus8
		reader.ReadExpGolomb() // bit_depth_chroma_minus8
		reader.Read(1)         // qpprime_y_zero_transform_bypass_flag
		if reader.Read(1) == 1 {
			lists := 8
			if chroma == 3 {
				lists = 12
			}
			for i := range lists {
				if reader.Read(1) == 0 {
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

	reader.ReadExpGolomb() // log2_max_frame_num_minus4
	if reader.ReadExpGolomb() != 1 {
		// Only pic_order_cnt_type 1 reaches the field this walk is here for, so
		// anything else needs no further walk.
		return spsError(reader)
	}

	reader.Read(1)            // delta_pic_order_always_zero_flag
	reader.ReadSignedGolomb() // offset_for_non_ref_pic
	reader.ReadSignedGolomb() // offset_for_top_to_bottom_field

	count := reader.ReadExpGolomb()
	if err := spsError(reader); err != nil {
		return err
	}
	if count > maxRefFramesInPicOrderCntCycle {
		return fmt.Errorf(
			"es: the sequence parameter set asks for %d reference frames in the picture-order cycle, "+
				"more than the %d the format allows", count, maxRefFramesInPicOrderCntCycle)
	}
	return nil
}

// spsError folds the reader's accumulated error — a truncated or crafted set
// reads past its end exactly once — into this file's one error.
func spsError(reader *bits.EBSPReader) error {
	if err := reader.AccError(); err != nil {
		return fmt.Errorf("%w: %w", errMalformedSPS, err)
	}
	return nil
}

// highProfile reports whether a profile carries the chroma and scaling-list fields
// that sit between the level and the picture-order type.
func highProfile(profile uint) bool {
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
func skipScalingList(reader *bits.EBSPReader, size int) {
	last, next := 8, 8
	for range size {
		if next != 0 {
			next = (last + reader.ReadSignedGolomb() + 256) % 256
		}
		if next != 0 {
			last = next
		}
	}
}
