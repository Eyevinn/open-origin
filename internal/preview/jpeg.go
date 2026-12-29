package preview

import (
	"bytes"
	"image"
	"image/jpeg"

	"github.com/Eyevinn/hi264/pkg/frame"
	"github.com/Eyevinn/hi264/pkg/yuv"
	hevcframe "github.com/Eyevinn/hi265/pkg/frame"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// jpegQuality is what the preview is encoded at.
//
// Eighty rather than image/jpeg's default seventy-five, and rather than something
// higher, because of what the picture is for. An operator looks at it to answer
// "is this the right feed" — a question decided by a station logo, a scoreboard,
// or a face — and those are chroma detail, which is the first thing a JPEG
// quantizer spends. Above eighty the file grows faster than the answer improves;
// a 1920x1088 frame is roughly 70 kB here, which is one screenshot, not a stream.
const jpegQuality = 80

// pictureOf renders a frame hi264 decoded into RGB, which is the picture both
// halves share: `/preview.jpg` encodes it whole, and a thumbnail tile scales it
// first (dev-479).
//
// The colour comes from the epoch's records rather than off the frame, even
// though hi264 fills ColorDescriptionValid, MatrixCoefficients and
// VideoFullRangeFlag in while it reconstructs the picture. Reading it here
// means one reader of a VUI colour description for the whole tree — the same
// paramsets.VideoColour internal/slate draws through and internal/packager
// writes the colr box from — so a channel's preview cannot end up describing a
// colour volume the init does not. Why it matters at all: a BT.709 channel
// rendered through BT.601 coefficients is not a subtly different picture, it is
// visibly wrong in the greens, and a preview whose colours are wrong is a
// preview an operator learns to distrust.
func pictureOf(f *frame.Frame, colour paramsets.Colour) *image.NRGBA {
	space, valueRange := previewColour(colour)
	return yuv.FrameToImageCS(f, space, valueRange)
}

// hevcPictureOf renders a frame hi265 decoded, which takes two steps the hi264
// path does not.
//
// The first is the frame type. hi265 returns its own *frame.Frame and not
// hi264's, despite the nearly identical shape, so the planes are carried across
// into the type hi264's RGB conversion takes. Nothing is copied: the three plane
// fields are slice headers over hi265's own buffers, which nothing writes to
// again once the picture is finished, and the whole frame is unreachable at the
// end of this call either way.
//
// The second used to be the colour description, and now is not: a hi265 frame
// carries none at all where a hi264 frame carries its own, and this path once
// re-parsed the sequence parameter set to make up the difference. Both paths
// now read the epoch through paramsets.VideoColour, so the asymmetry is gone
// and with it the second parse. It mattered more for HEVC than for AVC rather
// than less: an HEVC contribution feed is BT.709 or BT.2020 far more often than
// it is BT.601, so a silent default is wrong on the common case instead of the
// rare one.
func hevcPictureOf(f *hevcframe.Frame, colour paramsets.Colour) *image.NRGBA {
	return pictureOf(&frame.Frame{
		Width:   f.Width,
		Height:  f.Height,
		Y:       f.Y,
		Cb:      f.Cb,
		Cr:      f.Cr,
		StrideY: f.StrideY,
		StrideC: f.StrideC,
	}, colour)
}

// colourOf reads what the epoch says about its colour, for whichever codec the
// cell holds.
//
// An epoch this reader cannot describe is not an error, and that is the whole
// difference between this call and internal/slate's. These bytes have already
// been admitted, already been budgeted and already been decoded into a picture
// an operator is waiting for; refusing to encode it because its records will
// not split would be throwing away the answer over the caption. What is left in
// that case is a stream that says nothing about colour, and a stream that says
// nothing means BT.601 limited range — hi264's convention, and the only answer
// that is not a guess from the resolution.
func colourOf(latest *IDR) paramsets.Colour {
	colour, err := paramsets.VideoColour(api.ParamSets{Codec: latest.Codec, Records: latest.Records})
	if err != nil {
		return paramsets.Colour{}
	}
	return colour
}

// previewColour turns a colour description into the two arguments hi264's RGB
// conversion takes. Only the matrix is read of the three code points, for
// internal/slate's stated reason: the yuv package derives its whole conversion
// from the matrix, and a renderer that guessed a colour space from the
// primaries would disagree with the decoder it is rendering for.
//
// The six lines are internal/slate's colorimetry twice over, and they stay
// twice over: the shared half is which field of the VUI to trust, and that now
// lives in paramsets.VideoColour, where a change to it reaches both. What is
// left here is a mapping onto a third-party decoder's enum, which neither
// package should be importing from the other to get.
func previewColour(colour paramsets.Colour) (yuv.ColorSpace, yuv.Range) {
	space, valueRange := yuv.BT601, yuv.LimitedRange
	if colour.Present {
		space = yuv.ColorSpaceFromMatrixCoefficients(uint(colour.Matrix))
	}
	if colour.FullRange {
		valueRange = yuv.FullRange
	}
	return space, valueRange
}

// writeJPEG is the encode every picture shares — both codecs' previews and the
// thumbnail sheet — so the quality, the writer and the failure's reason are
// settled once. It is the same jpeg.Encode yuv.WriteJPEGCS runs over the same
// conversion, so splitting the decode from the encode moved no preview byte.
func writeJPEG(picture image.Image) ([]byte, error) {
	var out bytes.Buffer
	if err := jpeg.Encode(&out, picture, &jpeg.Options{Quality: jpegQuality}); err != nil {
		return nil, failed(ReasonDecode, "encoding the picture as JPEG: %s", err)
	}
	return out.Bytes(), nil
}
