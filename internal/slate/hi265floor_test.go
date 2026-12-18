package slate

import (
	"testing"

	"github.com/Eyevinn/hi264/pkg/yuv"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/hi265/pkg/timecode"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The HEVC floor this package will encode against, asserted at compile time.
//
// hi265 v0.5.0 entered go.mod before anything imported it, because the epic
// that adds the HEVC slate wanted the module graph, go.sum and `make api-deps`
// settled by one commit rather than by the commit that also writes an encoder
// (#100). A module nothing imports is a module `go mod tidy` deletes, so this
// file is the importer — and rather than import hi265 for nothing, it pins the
// exact surface the epic was planned against.
//
// So this is not a test of hi265. It is a test of the assumptions the plans for
// #101, #102 and #104 rest on: that an IDR can be coded against a *parsed* SPS
// and PPS rather than against parameters of hi265's choosing (which is what
// GEN-4's shared-init rule requires of any slate backend), that a P_Skip can
// continue a given picture order count, that a gray IDR needs no grid at all,
// and that a Time Code SEI can be built without the SPS VUI having promised
// anything. If a hi265 bump moves one of those, `make check` says so here, in
// the package that would have to change, rather than the change being
// discovered halfway through the task that depends on it.
var (
	_ func(*hevc.SPS, *hevc.PPS, *yuv.Grid, yuv.ColorMap) ([]byte, error) = h265.EncodeIDRSliceFromSPSPPS
	_ func(*hevc.SPS, *hevc.PPS, int) ([]byte, error)                     = h265.EncodePSkipSliceFromSPSPPS
	_ func(*hevc.SPS, *hevc.PPS) ([]byte, error)                          = h265.EncodeGrayIDRSliceFromSPSPPS
	_ func(h265.EncodeParams) ([]byte, error)                             = h265.GenerateVPSSPSPPS
	_ func(h265.TimeCode) ([]byte, error)                                 = h265.BuildTimeCodeSEINALU
	_ func(int64, int, bool) (int, int, int, int, bool)                   = timecode.Components
)

// TestTheHEVCFloorIsWhatTheEpicPlannedAgainst reads the hi265 facts the epic's
// task files state as given, so a bump that keeps the signatures but changes the
// answers is caught too.
//
// Only facts a later task builds on are here. Everything about how a slate
// *looks* belongs to the task that draws one.
func TestTheHEVCFloorIsWhatTheEpicPlannedAgainst(t *testing.T) {
	sets, err := h265.GenerateVPSSPSPPS(h265.EncodeParams{
		Width:      64,
		Height:     64,
		QP:         26,
		ColorSpace: yuv.BT709,
		Range:      yuv.LimitedRange,
	})
	if err != nil {
		t.Fatalf("generating a VPS/SPS/PPS triple: %v", err)
	}

	// One annex-B blob carrying three sets, which is the shape a synthesised
	// HEVC epoch has to arrive in. It is split with mp4ff's per-type extractor
	// rather than its GetParameterSetsFromByteStream, which emits a set only
	// when it meets the *next* start code and so drops the last set of a stream
	// that ends in one — exactly the shape here. That is one of the reasons
	// internal/paramsets owns the split (#100's floor record).
	var records [][]byte
	for _, want := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		got := hevc.ExtractNalusOfTypeFromByteStream(want, sets, true)
		if len(got) != 1 {
			t.Fatalf("the triple carries %d NAL units of type %s, want 1", len(got), want)
		}
		records = append(records, got...)
	}

	// The records have to satisfy this repository's own splitter and the
	// dimensions it derives, because a synthesised epoch takes the ordinary path
	// through the packager rather than a path of its own.
	if _, _, _, err := paramsets.SplitHEVC(records); err != nil {
		t.Fatalf("this repository's splitter refused hi265's triple: %v", err)
	}
	w, h, err := paramsets.VideoDimensions(api.ParamSets{Codec: api.CodecHEVC, Records: records})
	if err != nil {
		t.Fatalf("reading the dimensions of hi265's triple: %v", err)
	}
	if w != 64 || h != 64 {
		t.Errorf("the synthesised SPS states %dx%d, want 64x64", w, h)
	}

	// A time code needs no parameter-set prerequisite: HEVC carries the clock in
	// its own SEI rather than in pic_timing behind a VUI flag. #104's inband
	// timecode is planned on exactly that.
	nalu, err := h265.BuildTimeCodeSEINALU(h265.TimeCode{
		Hours:     23,
		Minutes:   59,
		Seconds:   59,
		Frames:    24,
		Dropped:   false,
		DropFrame: false,
	})
	if err != nil {
		t.Fatalf("building a Time Code SEI NAL unit: %v", err)
	}
	if len(nalu) == 0 {
		t.Fatal("a Time Code SEI NAL unit came back empty")
	}
	if got := hevc.GetNaluType(nalu[0]); got != hevc.NALU_SEI_PREFIX {
		t.Errorf("the Time Code SEI is NAL unit type %s, want %s", got, hevc.NALU_SEI_PREFIX)
	}

	// Drop-frame counting is arithmetic this package does not want to own and
	// #104 plans to take from here. At 30000/1001 the labels 00 and 01 are
	// skipped at the top of every minute except every tenth, so the first frame
	// of minute one is labelled :02.
	if _, m, s, f, dropped := timecode.Components(1800, 30, true); m != 1 || s != 0 || f != 2 || !dropped {
		t.Errorf("frame 1800 at 30 drop-frame is %02d:%02d:%02d dropped=%v, want 01:00:02 dropped=true",
			m, s, f, dropped)
	}
}

// TestTheAVCFloorStillSynthesisesAgainstItsOwnSets is the AVC half of the same
// promise. The two libraries are separate modules on separate release cadences
// and this package holds both wraps; a floor that named only the new one would
// let the older seam move unobserved.
func TestTheAVCFloorStillSynthesisesAgainstItsOwnSets(t *testing.T) {
	sets, err := SynthesiseAVC(64, 64, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising AVC parameter sets: %v", err)
	}
	if sets.Codec != api.CodecAVC {
		t.Errorf("the synthesised sets name codec %q, want %q", sets.Codec, api.CodecAVC)
	}
	if len(sets.Records) == 0 {
		t.Fatal("the synthesised parameter sets carry no records")
	}
}
