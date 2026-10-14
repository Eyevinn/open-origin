package preview

import "image"

// tileWidth is a thumbnail tile's width in pixels (epic O4, accepted
// 2026-09-30): a common scrub-bar size.
const tileWidth = 320

// TileSize is the tile a width x height picture becomes (O4, PRD F10): 320 px
// wide, and as tall as the picture's aspect ratio makes it, rounded to the
// nearest even number of rows. A picture no wider than 320 px is never upscaled;
// its tile is the picture's own size.
//
// It takes the picture's display size, which is what both decoders hand back:
// hi264 builds its frame from the cropped size mp4ff reads off the sequence
// parameter set, and hi265 crops to the conformance window. So a 1080p channel's
// tile is 320x180, and a renderer that derives the tile height from the same
// sequence parameter set gets the same number. A coded picture with no crop, such
// as 1920x1088, is a different aspect and a different tile (320x182).
//
// The height is never below two rows, the smallest even height there is, so a
// sliver of a picture still has a tile.
func TileSize(width, height int) (int, int) {
	if width <= tileWidth {
		return width, height
	}
	// height*tileWidth/width to the nearest multiple of two, halves rounding up.
	rows := 2 * ((height*tileWidth + width) / (2 * width))
	return tileWidth, max(rows, 2)
}

// Tile scales a decoded picture down to its TileSize.
func Tile(picture *image.NRGBA) *image.NRGBA {
	bounds := picture.Bounds()
	width, height := TileSize(bounds.Dx(), bounds.Dy())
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
