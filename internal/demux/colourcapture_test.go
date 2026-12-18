package demux

import (
	"testing"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The two colour captures, and the reason there are two more (#366).
//
// Every capture before them made two colour facts true by accident. Each one
// that described a colour at all described **primaries equal to matrix** —
// 9/16/9 for capture-hevc-hdr10.ts, 1/1/1 for the x264 BT.709 records the unit
// tests carry, 2/2/2 inferred for everything else — so reading
// matrix_coeffs where colour_primaries belongs, in the VUI reader or in the
// DASH CICP writer, wrote the same number and passed every test in the tree.
// And every HEVC capture was **limited range**, so forcing the HEVC
// video_full_range_flag to false passed too. The M3 close-out audit showed all
// three with mutation probes (C2, C3, C4 in
// docs/internal/archive/audit/requirements-m3-closeout-2026-09-26.md). The two sources
// such a mistake mislabels are ordinary: an HD encode tagged with the SD matrix,
// and anything that came from a JPEG-shaped pipeline — a webcam, a screen
// recorder — which is full range with the BT.601 matrix.
//
// So each capture here disagrees with one of those accidents, and each states
// its code points in a way no transposition can hide:
//
//   - capture-avc-bt601-matrix.ts is x264 with BT.709 primaries and transfer
//     over the BT.601 matrix, 1/1/6, at limited range. It is the AVC reader's
//     first stream whose primaries and matrix differ.
//   - capture-hevc-full-range.ts is x265 at **full range** with 1/13/6: BT.709
//     primaries, the sRGB transfer, the BT.601 matrix. Three different numbers,
//     so a swap of any two of them is a different reading, and the HEVC
//     reader's first full-range stream. It is also the one internal/live feeds
//     through a node beside the HDR capture, so its GOP is the grid's: an IDR
//     every 50 frames at 25 fps.
//
// The commands are in docs/internal/ffmpeg-references.md, "The two colour
// captures". The literal expectations below are what ffprobe read off the same
// bytes at derivation time — bt709 / bt709 / smpte170m at tv range, and bt709 /
// iec61966-2-1 / smpte170m at pc range — so the parser is checked against
// ffmpeg's reading and not against itself.
//
// Both tests read the capture three ways, because the defect class is a value
// that is right in one place and wrong in the next: mp4ff's reading of the VUI,
// internal/paramsets' Colour, and the colr box internal/packager writes into
// the init a player receives. The DASH CICP triplet is the fourth place, and it
// is asserted in internal/dash against these captures' own records.

const (
	avcBT601MatrixCapturePath = "testdata/capture-avc-bt601-matrix.ts"
	hevcFullRangeCapturePath  = "testdata/capture-hevc-full-range.ts"
)

// Fixture claim: avc-bt601-matrix.
func TestTheBT601MatrixCaptureStatesItsPrimariesAndItsMatrixApart(t *testing.T) {
	units := demuxVideoOnly(t, avcBT601MatrixCapturePath)

	// 4 s at 25 fps, counted by ffprobe over the same capture.
	if len(units) != 100 {
		t.Fatalf("the capture demuxed into %d access units, want ffprobe's 100", len(units))
	}
	sets := units[0].ParamSets
	if sets == nil || sets.Codec != api.CodecAVC || len(sets.Records) != 2 {
		t.Fatalf("the first unit opened epoch %+v, want an avc one with an SPS and a PPS", sets)
	}
	sps, _, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		t.Fatalf("sorting the AVC records: %v", err)
	}

	// true, for paramsets.VideoColour's own reason: mp4ff stops reading an AVC
	// VUI after the aspect ratio unless asked, and reports what it skipped as
	// absent. This is the reading ffprobe is compared against.
	parsed, err := avc.ParseSPSNALUnit(sps[0], true)
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	vui := parsed.VUI
	if vui == nil || !vui.ColourDescriptionFlag {
		t.Fatalf("the SPS carries no colour description: %+v", vui)
	}
	// colorprim=bt709:transfer=bt709:colormatrix=smpte170m is 1, 1 and 6
	// (ISO/IEC 14496-10 Tables E-3, E-4 and E-5). No range was asked for, and
	// x264 writes studio swing.
	if vui.ColourPrimaries != 1 || vui.TransferCharacteristics != 1 || vui.MatrixCoefficients != 6 ||
		vui.VideoFullRangeFlag {
		t.Errorf("the VUI says %d/%d/%d full=%t, want ffprobe's 1/1/6 at tv range",
			vui.ColourPrimaries, vui.TransferCharacteristics, vui.MatrixCoefficients, vui.VideoFullRangeFlag)
	}

	colour, err := paramsets.VideoColour(*sets)
	if err != nil {
		t.Fatalf("reading the colour: %v", err)
	}
	if want := (paramsets.Colour{Primaries: 1, Transfer: 1, Matrix: 6, Present: true}); colour != want {
		t.Errorf("paramsets reads the capture as %+v, want %+v", colour, want)
	}

	colr, mdcv, clli := initColourBoxes(t, *sets)
	if colr == nil || colr.ColorType != "nclx" || colr.ColorPrimaries != 1 ||
		colr.TransferCharacteristics != 1 || colr.MatrixCoefficients != 6 || colr.FullRangeFlag {
		t.Errorf("the init's colr is %+v, want nclx 1/1/6 limited", colr)
	}
	if mdcv != nil || clli != nil {
		t.Errorf("the init carries mdcv %v and clli %v; x264 wrote no HDR SEI", mdcv, clli)
	}
}

// Fixture claim: hevc-full-range-video.
func TestTheFullRangeHEVCCaptureCarriesItsRangeAndThreeDistinctCodePoints(t *testing.T) {
	units := demuxVideoOnly(t, hevcFullRangeCapturePath)

	// 4 s at 25 fps, with an IDR at decode positions 0 and 50 and nowhere else:
	// keyint=50, min-keyint=50, open-gop=0 is the 2 s closed GOP the live lane's
	// grid stands on (TIME-1, PKG-6).
	if len(units) != 100 {
		t.Fatalf("the capture demuxed into %d access units, want ffprobe's 100", len(units))
	}
	for i, unit := range units {
		if want := i%50 == 0; unit.RandomAccess != want {
			t.Fatalf("unit %d has RandomAccess %t, want %t", i, unit.RandomAccess, want)
		}
	}
	sets := units[0].ParamSets
	if sets == nil || sets.Codec != api.CodecHEVC || len(sets.Records) != 3 {
		t.Fatalf("the first unit opened epoch %+v, want an hevc one with VPS, SPS and PPS", sets)
	}
	_, sps, _, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("sorting the HEVC records: %v", err)
	}
	parsed, err := hevc.ParseSPSNALUnit(sps[0])
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}

	// range=full reaches the bitstream as video_full_range_flag = 1 behind a
	// set video_signal_type_present_flag, and colorprim=bt709,
	// transfer=iec61966-2-1, colormatrix=smpte170m as 1, 13 and 6 (ISO/IEC
	// 23008-2 Tables E.3, E.4 and E.5).
	vui := parsed.VUI
	if vui == nil || !vui.VideoSignalTypePresentFlag || !vui.ColourDescriptionFlag {
		t.Fatalf("the SPS carries no video signal type or no colour description: %+v", vui)
	}
	if !vui.VideoFullRangeFlag {
		t.Error("the VUI's video_full_range_flag is clear; this capture exists to have it set")
	}
	if vui.ColourPrimaries != 1 || vui.TransferCharacteristics != 13 || vui.MatrixCoefficients != 6 {
		t.Errorf("the VUI says %d/%d/%d, want ffprobe's 1/13/6",
			vui.ColourPrimaries, vui.TransferCharacteristics, vui.MatrixCoefficients)
	}
	if parsed.BitDepthLumaMinus8 != 0 {
		t.Errorf("the capture is %d + 8 bits deep, want 8: its subject is the range and not the depth",
			parsed.BitDepthLumaMinus8)
	}

	colour, err := paramsets.VideoColour(*sets)
	if err != nil {
		t.Fatalf("reading the colour: %v", err)
	}
	want := paramsets.Colour{Primaries: 1, Transfer: 13, Matrix: 6, FullRange: true, Present: true}
	if colour != want {
		t.Errorf("paramsets reads the capture as %+v, want %+v", colour, want)
	}

	colr, mdcv, clli := initColourBoxes(t, *sets)
	if colr == nil || colr.ColorType != "nclx" || colr.ColorPrimaries != 1 ||
		colr.TransferCharacteristics != 13 || colr.MatrixCoefficients != 6 || !colr.FullRangeFlag {
		t.Errorf("the init's colr is %+v, want nclx 1/13/6 at full range", colr)
	}
	if mdcv != nil || clli != nil {
		t.Errorf("the init carries mdcv %v and clli %v; x265 was given no HDR metadata", mdcv, clli)
	}

	// The manifest-facing description the live lane expects on the wire.
	codec, err := paramsets.VideoCodecString(*sets)
	if err != nil {
		t.Fatalf("the codec string: %v", err)
	}
	if codec != "hvc1.1.6.L63.90" {
		t.Errorf("the codec string is %q, want hvc1.1.6.L63.90", codec)
	}
}
