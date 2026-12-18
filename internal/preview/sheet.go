package preview

import (
	"image"
	"image/color"
	"image/draw"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// SheetTiles is how many tiles one sheet holds, left to right: timing's, which
// also places the sheets on the grid.
const SheetTiles = timing.SheetTiles

// blank is the colour of a tile whose decode failed: opaque black, this
// package's own "no picture here". It is not borrowed from internal/slate,
// whose default background is SMPTE bars; black is chosen so that a failed tile
// cannot be mistaken for a picture of anything, slate included.
var blank = color.NRGBA{A: 0xff}

// Sheet composes tiles left to right into one SheetTiles x 1 sheet of
// width x height tiles and encodes it as the JPEG a thumbnail segment carries.
// width x height is the TileSize of the rendition the tiles were decoded from.
//
// A nil tile is one whose decode failed, and it is left blank: the sheet is
// still written (PRD F8), so one malformed IDR costs one blank tile and not a
// sheet. A tile of another size — a rendition that changed mid-sheet — is scaled
// into its place rather than cropped or left short.
func Sheet(width, height int, tiles [SheetTiles]*image.NRGBA) ([]byte, error) {
	return writeJPEG(compose(width, height, tiles))
}

// compose is Sheet before the encode, so a test can read the pixels back
// exactly.
func compose(width, height int, tiles [SheetTiles]*image.NRGBA) *image.NRGBA {
	sheet := image.NewNRGBA(image.Rect(0, 0, SheetTiles*width, height))
	draw.Draw(sheet, sheet.Bounds(), image.NewUniform(blank), image.Point{}, draw.Src)
	for i, tile := range tiles {
		if tile == nil {
			continue
		}
		if bounds := tile.Bounds(); bounds.Dx() != width || bounds.Dy() != height {
			tile = scale(tile, width, height)
		}
		slot := image.Rect(i*width, 0, (i+1)*width, height)
		draw.Draw(sheet, slot, tile, tile.Bounds().Min, draw.Src)
	}
	return sheet
}
