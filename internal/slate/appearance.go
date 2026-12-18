package slate

import (
	"fmt"
	"time"

	"github.com/Eyevinn/hi264/pkg/yuv"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// textBlock is the 8-pixel grid hi264's 2x font is drawn on. It is finer than
// the 16-pixel macroblock the picture is coded per, and deliberately: four
// values per macroblock is what makes "No input 00:01:23" readable rather than
// blocky at 720p, and hi264's I_16x16 DC path codes the finer grid without any
// change to the bitstream's shape.
const textBlock = 8

// clockCeiling clamps the overlay's elapsed time at 99:59:59. The clamp is what
// keeps the rendered string a fixed width for the life of a Configuration, so
// the scale chosen once when a backend is prepared stays the scale that fits —
// and a channel that has been dead for four days has had GEN-7's max-filler
// alarm firing for most of them, so the digits are not the reporting surface
// that matters by then.
const clockCeiling = 100*time.Hour - time.Second

// font is one of hi264's two glyph sets, named for the cell size it measures a
// slate's overlay in rather than for its own magnification, because the cell
// size is the thing the two video backends differ in and the whole reason there
// are two of them.
//
// AVC lays its overlay out in 8-pixel blocks: hi264 takes a plane of per-block
// values, so a macroblock carries four of them and the glyphs have somewhere to
// put a stroke. HEVC has no equivalent — hi265's pattern encoder takes one flat
// colour per 16x16 coding tree unit and nothing finer — so its overlay is
// measured and drawn a whole CTU at a time, which is what hi265's own hi265gen
// does and the reason HEVC slate's legend is coarser than AVC's at the same
// picture size. It is not a quality setting: it is the finest granularity the
// two encoders respectively accept.
type font struct {
	autoScale func(text string, cellW, cellH int) int
	width     func(text string) int
	height    func(text string) int
}

// The two glyph sets, bound to the measurements that go with them. hi264 ships
// each as three free functions rather than as a type, so this is the binding
// that keeps a 2x scale from ever being measured with 1x metrics — which would
// not fail, it would silently overflow the picture.
var (
	blockFont = font{yuv.AutoTextScale2x, yuv.TextWidth2x, yuv.TextHeight2x}
	ctuFont   = font{yuv.AutoTextScale, yuv.TextWidth, yuv.TextHeight}
)

// overlayLabel is what precedes the clock. It is a constant rather than an
// operator's string: the schema has no label field, so every slate this node
// draws says the same thing, and the glyph set is upper case.
const overlayLabel = "NO INPUT"

// legend is the overlay as laid out: what is written over the picture, how
// large, in which colours, and whether it is written at all.
//
// It is a value rather than a set of fields on a backend because both video
// backends need exactly this and the layout arithmetic behind it is the same
// arithmetic — only the cell size and the glyph set differ, and those are
// arguments. A backend embeds one and calls text on it per frame.
type legend struct {
	// label is what precedes the clock, defaulted and never empty.
	label string

	// separator joins the label to the clock — a space when both fit on one
	// line, a newline when only a stacked layout fits, and drawn is false when
	// neither does (a slate with no legend still says more than an encode that
	// failed).
	separator string
	scale     int

	fg, bg yuv.Color

	drawn bool
}

// layOutText picks the overlay's layout and scale once, against the widest
// string the clock can ever render — which is why the clock is clamped. A layout
// chosen per frame would let the picture reflow mid-outage, and a scale chosen
// against "00:00:00" would overflow the first time the minutes reached double
// digits if the digits were not fixed-width. They are, so it does not.
//
// The two colours are derived here rather than passed in because they are not an
// operator's choice: the legend is white on black, and the only question is what
// white and black are in the colour space the live stream declared.
func layOutText(o Options, f font, cellW, cellH int,
	space yuv.ColorSpace, valueRange yuv.Range) legend {

	laid := legend{
		label: overlayLabel,
		fg:    yuv.RGBToYCbCrCS(255, 255, 255, space, valueRange),
		bg:    yuv.RGBToYCbCrCS(0, 0, 0, space, valueRange),
	}
	if o.Overlay == OverlayNone {
		// The operator asked for the picture without the legend, which lands in
		// the same state a rendition too small to hold one reaches below: there
		// is nothing to lay out, so nothing is drawn and the IDR is coded from
		// the background alone.
		return laid
	}
	for _, separator := range []string{" ", "\n"} {
		widest := laid.label + separator + "00:00:00"
		scale := f.autoScale(widest, cellW, cellH)
		if scale*f.width(widest) <= cellW && scale*f.height(widest) <= cellH {
			laid.separator, laid.scale, laid.drawn = separator, scale, true
			return laid
		}
	}
	// Neither layout fits — a very small rendition, or a very long label. The
	// bars still say "this channel is up and has nothing to show", which is
	// most of what the overlay was for.
	return laid
}

// text renders the overlay for an elapsed time, or "" when none fits.
func (l legend) text(elapsed time.Duration) string {
	if !l.drawn {
		return ""
	}
	return l.label + l.separator + clock(elapsed)
}

// clock formats an elapsed duration as HH:MM:SS, clamped at both ends. A
// negative elapsed time is a caller's arithmetic error rather than a reason to
// refuse a fill, and it renders as zero.
func clock(elapsed time.Duration) string {
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed > clockCeiling {
		elapsed = clockCeiling
	}
	seconds := int64(elapsed / time.Second)
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

// colorimetry reads the colour space and sample range a stream declares, falling
// back to BT.601 limited range — which is what a stream that declares nothing
// means by convention, and what hi264 and hi265 both assume when told nothing.
//
// It takes the epoch rather than a parsed sequence parameter set, and asks
// internal/paramsets what the epoch says, because there is one reader of a VUI
// colour description in this tree and this is not it. Two backends used to hand
// this function four values apiece out of two unrelated mp4ff structs, which
// worked and meant that the rule about which fields to trust lived in three
// places; the rule is subtle enough to be worth having once. Behind a clear
// colour_description_present_flag mp4ff leaves the three code points at 0
// rather than at the 2 the standard infers, so a reader keyed on the values
// would draw BT.709 bars on a stream that named no colour at all.
//
// Only the matrix coefficients are read of the three code points: hi264's yuv
// package derives its whole conversion from the matrix, and the primaries and
// transfer characteristics are carried into the init by internal/packager
// rather than used to pick a Y'CbCr triple here — a slate that guessed a colour
// space from the primaries would disagree with the very decoder it is drawn
// for.
func colorimetry(sets api.ParamSets) (yuv.ColorSpace, yuv.Range, error) {
	colour, err := paramsets.VideoColour(sets)
	if err != nil {
		return 0, 0, fmt.Errorf("slate: %w: %w", err, api.ErrUnsupportedCodec)
	}

	space, valueRange := yuv.BT601, yuv.LimitedRange
	if colour.Present {
		space = yuv.ColorSpaceFromMatrixCoefficients(uint(colour.Matrix))
	}
	if colour.FullRange {
		valueRange = yuv.FullRange
	}
	return space, valueRange, nil
}

// backgroundGrid draws the picture the overlay sits on, one flat colour per
// cell. What a cell is belongs to the caller: 8 pixels for the AVC backend,
// which then resolves the grid onto a plane, and one 16x16 coding tree unit for
// the HEVC backend, which hands the grid to hi265 as it stands.
func backgroundGrid(o Options, cellW, cellH int, space yuv.ColorSpace,
	valueRange yuv.Range) (*yuv.Grid, yuv.ColorMap) {

	if o.Pattern == PatternSolid {
		return uniformGrid(cellW, cellH,
			yuv.RGBToYCbCrCS(o.Colour.R, o.Colour.G, o.Colour.B, space, valueRange))
	}

	// The bars are one row wide and repeated down the frame: SMPTE 75%
	// bars are a function of the column, so a row is the whole picture.
	bars, barColors := yuv.SMPTEBarsGridCS(cellW, space, valueRange)
	chars := make([][]byte, cellH)
	for y := range chars {
		chars[y] = make([]byte, cellW)
		copy(chars[y], bars.Chars[0])
	}
	return &yuv.Grid{Chars: chars, Width: cellW, Height: cellH}, barColors
}

// backgroundPlane resolves the background grid onto the plane hi264 codes from.
func backgroundPlane(o Options, blockW, blockH int, space yuv.ColorSpace,
	valueRange yuv.Range) (*yuv.PlaneGrid, error) {

	grid, colors := backgroundGrid(o, blockW, blockH, space, valueRange)
	plane, err := yuv.GridToPlaneGridBS(grid, colors, textBlock)
	if err != nil {
		return nil, fmt.Errorf("slate: building the background: %w: %w", err, api.ErrUnsupportedCodec)
	}
	return plane, nil
}

// uniformGrid is one colour everywhere, in cell units. yuv.SolidGrid rounds to
// macroblocks, and the AVC overlay is drawn on a finer grid than that.
func uniformGrid(cellW, cellH int, c yuv.Color) (*yuv.Grid, yuv.ColorMap) {
	chars := make([][]byte, cellH)
	for y := range chars {
		row := make([]byte, cellW)
		for x := range row {
			row[x] = '.'
		}
		chars[y] = row
	}
	return &yuv.Grid{Chars: chars, Width: cellW, Height: cellH}, yuv.ColorMap{'.': c}
}
