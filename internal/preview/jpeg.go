package preview

import (
	"bytes"

	"github.com/Eyevinn/hi264/pkg/frame"
	"github.com/Eyevinn/hi264/pkg/yuv"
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

// encodeJPEG renders a decoded frame.
//
// The colour space comes from the frame, which got it from the SPS VUI, for the
// same reason internal/slate reads it when it draws: a BT.709 channel rendered
// through BT.601 coefficients is not a subtly different picture, it is visibly
// wrong in the greens — and a preview whose colours are wrong is a preview an
// operator learns to distrust. A stream that declares nothing means BT.601 limited
// range by convention, which is what hi264 assumes when it is told nothing.
func encodeJPEG(f *frame.Frame) ([]byte, error) {
	space, valueRange := yuv.BT601, yuv.LimitedRange
	if f.ColorDescriptionValid {
		space = yuv.ColorSpaceFromMatrixCoefficients(f.MatrixCoefficients)
	}
	if f.VideoFullRangeFlag {
		valueRange = yuv.FullRange
	}

	var out bytes.Buffer
	if err := yuv.WriteJPEGCS(&out, f, jpegQuality, space, valueRange); err != nil {
		return nil, failed(ReasonDecode, "encoding the picture as JPEG: %s", err)
	}
	return out.Bytes(), nil
}
