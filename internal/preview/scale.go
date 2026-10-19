package preview

import "image"

// tileWidth is a thumbnail tile's width in pixels (epic O4, accepted
// 2026-09-30): a common scrub-bar size.
const tileWidth = 320

// TileSize is the tile a width x height picture of sarWidth:sarHeight samples
// becomes (O4, PRD F10): 320 px wide, and as tall as the picture's display
// aspect ratio makes it, rounded to the nearest even number of rows. The display
// width is width·sarWidth/sarHeight, so an anamorphic source's tile is drawn
// unsquashed: 720x576 at 16:11 and 720x480 at 40:33 are 320x176, and 1440x1080
// at 4:3 is 320x180 (#1160).
//
// A tile is never upscaled (F10): its width is the least of 320, the picture's
// width and its display width, and its height follows the display aspect at that
// width (decision on #1160, 2026-10-19). So below 320 px wide samples shorten
// the tile rather than widen it (240x180 at 4:3 is 240x135), tall ones narrow it
// to the display width, and both round to the nearest pixel. A square-sampled
// picture no wider than 320 px is its own size.
//
// It takes the cropped size, which is what both decoders hand back: hi264 builds
// its frame from the cropped size mp4ff reads off the sequence parameter set, and
// hi265 crops to the conformance window. So a 1080p channel's tile is 320x180,
// and a renderer that derives the tile from the same sequence parameter set
// (paramsets.VideoDimensions and paramsets.SampleAspectRatio) gets the same
// number. A coded picture with no crop, such as 1920x1088, is a different aspect
// and a different tile (320x182).
//
// The sample aspect ratio is positive, 1:1 for square samples, as
// paramsets.SampleAspectRatio reports it. A 320-wide tile is never below two
// rows, the smallest even height there is, so a sliver of a picture still has a
// tile.
func TileSize(width, height, sarWidth, sarHeight int) (int, int) {
	switch {
	case width >= tileWidth && width*sarWidth > tileWidth*sarHeight:
		// height*tileWidth/displayWidth to the nearest multiple of two, halves
		// rounding up, kept as one fraction so nothing rounds before the last step.
		rows := 2 * ((height*tileWidth*sarHeight + width*sarWidth) / (2 * width * sarWidth))
		return tileWidth, max(rows, 2)
	case sarWidth >= sarHeight:
		// The display is at least as wide as the picture: the picture's width,
		// and height·sarHeight/sarWidth rows to the nearest one.
		return width, max((2*height*sarHeight+sarWidth)/(2*sarWidth), 1)
	default:
		// The display is narrower: the display width to the nearest pixel.
		return max((2*width*sarWidth+sarHeight)/(2*sarHeight), 1), height
	}
}

// Tile scales a decoded picture to a width x height tile, the TileSize of its
// track. The size is the caller's because the picture alone does not carry its
// sample aspect ratio.
func Tile(picture *image.NRGBA, width, height int) *image.NRGBA {
	bounds := picture.Bounds()
	if width == bounds.Dx() && height == bounds.Dy() {
		return picture
	}
	return scale(picture, width, height)
}

// scale resizes a picture to width x height with a box filter (epic O3,
// accepted 2026-09-30): each output pixel is the plain average of the source
// pixels its rectangle covers. Hand-written and not golang.org/x/image/draw,
// because a 1/3 to 1/12 downscale to 320 px needs nothing better and the box
// filter adds no module for api-deps to judge.
//
// The rectangles are whole source pixels, so where the ratio is not a whole
// number the averages are over runs that differ by one pixel. At these ratios
// that is invisible, and it keeps the filter integer arithmetic over the Pix
// slice. An output pixel covers at least one source pixel, so a call that
// enlarges repeats pixels instead of reading none; Sheet relies on that for a
// tile whose size is not the sheet's.
func scale(src *image.NRGBA, width, height int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, width, height))
	bounds := src.Bounds()
	for y := range height {
		top, bottom := covered(y, height, bounds.Dy())
		for x := range width {
			left, right := covered(x, width, bounds.Dx())
			var sum [4]int
			for row := top; row < bottom; row++ {
				start := src.PixOffset(bounds.Min.X+left, bounds.Min.Y+row)
				pixels := src.Pix[start : start+4*(right-left)]
				for i := 0; i < len(pixels); i += 4 {
					sum[0] += int(pixels[i])
					sum[1] += int(pixels[i+1])
					sum[2] += int(pixels[i+2])
					sum[3] += int(pixels[i+3])
				}
			}
			count := (bottom - top) * (right - left)
			out := dst.PixOffset(x, y)
			for c, total := range sum {
				dst.Pix[out+c] = uint8((total + count/2) / count)
			}
		}
	}
	return dst
}

// covered is the run of source pixels, out of size, that output pixel i of n
// covers: [i*size/n, (i+1)*size/n), and never empty.
func covered(i, n, size int) (int, int) {
	first, end := i*size/n, (i+1)*size/n
	return first, max(end, first+1)
}
