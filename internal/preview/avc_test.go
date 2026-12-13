package preview

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The sequence and picture parameter sets of one x264 (core 165) IDR each, from
// the 24h-trial self-review's M4 measurement (#1157), where every one of them
// failed in hi264 three runs of three: High 10 panicked, High 4:2:2 failed in
// CABAC, 4:2:2 10-bit and the two MBAFF pictures came back incomplete. Only the
// parameter sets are carried: the refusal is taken on them, before any slice.
var hi264CannotReconstruct = []struct {
	what     string
	sps, pps string
	names    string
}{
	{"High 10", "676e0028a6cd940780227e5c0440000003004000000c83c60c6580", "68ebe3cb22c0", "10-bit luma"},
	{"High 4:2:2", "677a0028bcd940780227e27011000003000100000300320f183196", "68ebe3cb22c0", "chroma_format_idc 2"},
	{"High 4:2:2 10-bit", "677a0028b6cd940780227e27011000000300100000030320f1831960", "68ebe3cb22c0", "10-bit luma"},
	{"MBAFF 1080i", "67640028acd94078044fde0220000003002000000643e2c5b2c0", "68fba3cb22c0", "MBAFF"},
	{"MBAFF 576i", "674d401eeca05a126ffc010000b440000003004000000c87c50a6580", "68fba3cb20", "MBAFF"},
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestAnAVCStreamHi264CannotReconstructIsRefusedByNameAndNotAsADecodeError is the
// HEVC test of the same name over the other codec (#1157): a standing property of
// the feed is a 422 that names it, not a decode error or a panic per tile.
func TestAnAVCStreamHi264CannotReconstructIsRefusedByNameAndNotAsADecodeError(t *testing.T) {
	for _, unsupported := range hi264CannotReconstruct {
		t.Run(unsupported.what, func(t *testing.T) {
			cells := NewCells()
			d := New(Options{Cells: cells, Clock: timing.NewScriptedClock(epoch), Cadence: defaultCadence, Budget: defaultBudget()})
			records := [][]byte{unhex(t, unsupported.sps), unhex(t, unsupported.pps)}
			_, payload := annexBIDR(t, "x264-fake-interlaced-1080p-idr.h264")
			cells.For("ch-a").Put(api.CodecAVC, records, payload, epoch)

			_, err := d.JPEG(t.Context(), "ch-a")
			if err == nil {
				t.Fatalf("a %s AVC picture decoded on a node whose decoder is 8-bit 4:2:0 progressive", unsupported.what)
			}
			if !UnsupportedCodec(err) {
				t.Fatalf("a %s AVC picture was refused as %q, want %q: %v", unsupported.what,
					reasonOf(t, err), ReasonUnsupported, err)
			}
			if !strings.Contains(err.Error(), unsupported.names) {
				t.Errorf("the refusal does not name what is unsupported: %v", err)
			}
		})
	}
}

// TestAFakeInterlacedAVCPictureStillDecodes holds the MBAFF refusal to MBAFF: x264
// --fake-interlaced codes a progressive picture with frame_mbs_only_flag cleared
// and no MBAFF, hi264 reconstructs it, and refusing every frame_mbs_only_flag of
// zero would cost such a broadcast feed its pictures (#1157).
func TestAFakeInterlacedAVCPictureStillDecodes(t *testing.T) {
	records, payload := annexBIDR(t, "x264-fake-interlaced-1080p-idr.h264")
	sps, err := avc.ParseSPSNALUnit(records[0], false)
	if err != nil {
		t.Fatal(err)
	}
	if sps.FrameMbsOnlyFlag || sps.MbAdaptiveFrameFieldFlag {
		t.Fatalf("the fixture is not PAFF-flagged progressive: frame_mbs_only_flag %v, mb_adaptive_frame_field_flag %v",
			sps.FrameMbsOnlyFlag, sps.MbAdaptiveFrameFieldFlag)
	}

	cells := NewCells()
	d := New(Options{Cells: cells, Clock: timing.NewScriptedClock(epoch), Cadence: defaultCadence, Budget: defaultBudget()})
	cells.For("ch-a").Put(api.CodecAVC, records, payload, epoch)

	picture, err := d.JPEG(t.Context(), "ch-a")
	if err != nil {
		t.Fatalf("a fake-interlaced 1080p IDR did not decode: %v", err)
	}
	image, err := jpeg.Decode(bytes.NewReader(picture.Bytes))
	if err != nil {
		t.Fatalf("the answer is not a JPEG: %v", err)
	}
	if got := image.Bounds(); got.Dx() != 1920 || got.Dy() != 1080 {
		t.Errorf("the picture is %v, want 1920x1080", got)
	}
}

// annexBIDR reads one Annex B access unit from testdata into the cell's shape:
// parameter sets as records, slices length-prefixed as the payload.
func annexBIDR(t *testing.T, name string) (records [][]byte, payload []byte) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	for _, nalu := range avc.ExtractNalusFromByteStream(raw) {
		switch avc.GetNaluType(nalu[0]) {
		case avc.NALU_SPS, avc.NALU_PPS:
			records = append(records, nalu)
		case avc.NALU_IDR, avc.NALU_NON_IDR:
			payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
			payload = append(payload, nalu...)
		}
	}
	return records, payload
}
