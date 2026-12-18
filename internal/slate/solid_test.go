package slate

import (
	"bytes"
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/Eyevinn/hi264/pkg/yuv"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// solidTolerance is how far, in 8-bit code values, a decoded sample of a solid
// slate may sit from the Y'CbCr triple the operator's colour converts to. Both
// backends quantise what they code, so a flat colour can come back a code off.
// Measured at the pinned hi264 and hi265: both decode solidColour to the triple
// exactly, and hi265 put a darker orange (200/60/30) one code off in Cb. Two
// leaves room for that rounding and nothing more; a sample past it is a
// different colour.
const solidTolerance = 2

// solidColour is the operator's colour the assertions are made against, chosen
// so each way of drawing it wrong lands well past solidTolerance: it is bright,
// so the range the target does not declare moves Y' by eleven codes, and
// saturated, with Cb far below Cr, so a swap moves Cb by about a hundred. The
// dark grey avc_test.go's decodability check draws has both chroma values near
// 128, and a swap would move them by single digits.
var solidColour = Colour{R: 240, G: 200, B: 40}

// planeSamples is a decoded picture's three planes as the assertion reads them,
// so one check serves hi264's frame and hi265's.
type planeSamples struct {
	width, height int
	y, cb, cr     func(x, y int) uint8
}

// TestASolidSlateDrawsTheOperatorsColour is `pattern: solid` (CX FR-1 in the M3
// re-grade, #423): the picture a solid slate decodes to is the operator's
// colour, converted under the colour space and range the target's own parameter
// sets declare, on both video backends.
//
// The expected triple is derived here with hi264's converter rather than
// committed as numbers, and the colour space and range are stated per case from
// what the synthesised sets write, not read back through this package's own
// colorimetry: a slate that read the sets wrongly and a test that read them the
// same way would agree with each other and not with the player.
func TestASolidSlateDrawsTheOperatorsColour(t *testing.T) {
	rate := api.Rational{Num: 25, Den: 1}
	span := api.SlateSpan{FirstSegment: 2, Segments: 1, Elapsed: time.Minute}

	cases := []struct {
		name string
		// The colour space and range the synthesised sets declare: SynthesiseAVC
		// leaves hi264 at BT.601 limited and writes no VUI (avc.go), and
		// SynthesiseHEVC asks hi265 for BT.709 limited (hevc.go).
		space      yuv.ColorSpace
		valueRange yuv.Range
		sets       func() (api.ParamSets, error)
		decode     func(t *testing.T, sets api.ParamSets, units []api.MediaUnit) planeSamples
	}{
		{
			name: "avc", space: yuv.BT601, valueRange: yuv.LimitedRange,
			sets:   func() (api.ParamSets, error) { return SynthesiseAVC(1280, 720, rate) },
			decode: decodeSolidAVC,
		},
		{
			name: "hevc", space: yuv.BT709, valueRange: yuv.LimitedRange,
			sets:   func() (api.ParamSets, error) { return SynthesiseHEVC(1280, 720, rate) },
			decode: decodeSolidHEVC,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sets, err := tc.sets()
			if err != nil {
				t.Fatalf("synthesising the sets: %v", err)
			}
			target := liveTarget()
			target.ParamSets = sets

			// No overlay, so every sample of the picture is the background and
			// the assertion needs no notion of where the legend is drawn.
			units, err := New(Options{Pattern: PatternSolid, Colour: solidColour, Overlay: OverlayNone}).
				Generate(target, span)
			if err != nil {
				t.Fatalf("generating a solid slate: %v", err)
			}

			want := yuv.RGBToYCbCrCS(solidColour.R, solidColour.G, solidColour.B, tc.space, tc.valueRange)
			got := tc.decode(t, sets, units)
			if msg := farthestSample(got, want); msg != "" {
				t.Errorf("RGB %d/%d/%d under %v %v converts to Y'CbCr %d/%d/%d, and %s",
					solidColour.R, solidColour.G, solidColour.B, tc.space, tc.valueRange,
					want.Y, want.Cb, want.Cr, msg)
			}
		})
	}
}

// farthestSample walks every sample of the three planes and describes the first
// component whose worst sample sits past solidTolerance from want, or returns ""
// when the whole picture is within it.
func farthestSample(p planeSamples, want yuv.Color) string {
	planes := []struct {
		name   string
		w, h   int
		sample func(x, y int) uint8
		want   uint8
	}{
		{"Y'", p.width, p.height, p.y, want.Y},
		{"Cb", p.width / 2, p.height / 2, p.cb, want.Cb},
		{"Cr", p.width / 2, p.height / 2, p.cr, want.Cr},
	}
	for _, plane := range planes {
		worst, wx, wy, worstValue := 0, 0, 0, uint8(0)
		for y := range plane.h {
			for x := range plane.w {
				v := plane.sample(x, y)
				if d := absDiff(v, plane.want); d > worst {
					worst, wx, wy, worstValue = d, x, y, v
				}
			}
		}
		if worst > solidTolerance {
			return fmt.Sprintf("the decoded %s sample at (%d,%d) is %d, %d codes off against a tolerance of %d",
				plane.name, wx, wy, worstValue, worst, solidTolerance)
		}
	}
	return ""
}

func absDiff(a, b uint8) int {
	if a > b {
		return int(a - b)
	}
	return int(b - a)
}

// decodeSolidAVC decodes the span's IDR with hi264 and hands back its planes.
func decodeSolidAVC(t *testing.T, _ api.ParamSets, units []api.MediaUnit) planeSamples {
	t.Helper()
	var span bytes.Buffer
	for _, unit := range units {
		span.Write(unit.Payload)
	}
	frames, err := decoder.New().DecodeAllAVC(span.Bytes())
	if err != nil {
		t.Fatalf("decoding a solid AVC slate: %v", err)
	}
	if len(frames) == 0 {
		t.Fatal("a solid AVC slate decoded to no frames")
	}
	f := frames[0]
	return planeSamples{
		width: f.Width, height: f.Height,
		y:  f.GetLumaPixel,
		cb: func(x, y int) uint8 { return f.GetChromaPixel(0, x, y) },
		cr: func(x, y int) uint8 { return f.GetChromaPixel(1, x, y) },
	}
}

// decodeSolidHEVC decodes the span's IDR with hi265 (hevc_test.go's decodeSpan)
// and hands back its planes.
func decodeSolidHEVC(t *testing.T, sets api.ParamSets, units []api.MediaUnit) planeSamples {
	t.Helper()
	frames := decodeSpan(t, sets, units)
	if len(frames) == 0 {
		t.Fatal("a solid HEVC slate decoded to no frames")
	}
	f := frames[0]
	return planeSamples{
		width: f.Width, height: f.Height,
		y:  f.GetLumaPixel,
		cb: func(x, y int) uint8 { return f.GetChromaPixel(0, x, y) },
		cr: func(x, y int) uint8 { return f.GetChromaPixel(1, x, y) },
	}
}
