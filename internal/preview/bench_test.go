package preview

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/avc"
)

// The measurements the budget defaults are justified by (see budget.go). They are
// benchmarks in the tree rather than numbers in a comment because the comment is
// only worth trusting if the next person can re-run what produced it:
//
//	go test ./internal/preview -run '^$' -bench . -benchtime 30x
//
// Reference reading, Apple M3 Pro / Go 1.26 / hi264 v0.10.0:
//
//	BenchmarkDecode1080p    24.8 ms/op      (1920x1088, 8160 macroblocks)
//	BenchmarkDecode720p     10.5 ms/op
//	BenchmarkJPEG1080p      46.2 ms/op      (~70 kB out)

// generatedIDR builds a synthetic AVC access unit at the requested size, in the
// shape the media path delivers one: parameter sets as bare records, the IDR slice
// as a length-prefixed sample.
//
// The picture is a different colour per macroblock rather than a flat field,
// which matters for the benchmark: a uniform frame codes to a handful of DC
// coefficients and decodes in a fraction of the time, so a budget justified on one
// would be justified on the cheapest input that exists rather than on a channel.
//
// It is still an underestimate of a real broadcast IDR — hi264's encoder codes
// I_16x16 DC blocks and a real encoder spends I_4x4 partitions and full residuals
// — which is one of the reasons the deadline is a generous multiple rather than a
// tight one.
func generatedIDR(t testing.TB, width, height int) (records [][]byte, payload []byte) {
	t.Helper()

	mbWidth, mbHeight := (width+15)/16, (height+15)/16
	params := encode.EncodeParams{Width: mbWidth * 16, Height: mbHeight * 16, QP: 26}

	sps, err := encode.GenerateSPS(params)
	if err != nil {
		t.Fatalf("generating an SPS: %v", err)
	}
	pps, err := encode.GeneratePPS(params)
	if err != nil {
		t.Fatalf("generating a PPS: %v", err)
	}

	rows := make([][]byte, mbHeight)
	colors := yuv.ColorMap{}
	for y := range rows {
		row := make([]byte, mbWidth)
		for x := range row {
			key := byte('a' + (x*7+y*13)%26)
			row[x] = key
			colors[key] = yuv.RGBToYCbCr(key*7, 255-key*5, key*11)
		}
		rows[y] = row
	}
	idr, err := encode.GenerateIDR(params,
		&yuv.Grid{Chars: rows, Width: mbWidth, Height: mbHeight}, colors, 0)
	if err != nil {
		t.Fatalf("generating an IDR: %v", err)
	}

	for _, record := range [][]byte{sps, pps} {
		records = append(records, avc.ExtractNalusFromByteStream(record)...)
	}
	for _, nalu := range avc.ExtractNalusFromByteStream(idr) {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}
	return records, payload
}

func benchSample(b *testing.B, width, height int) []byte {
	b.Helper()
	records, payload := generatedIDR(b, width, height)
	return framedSample(records, payload)
}

func BenchmarkDecode1080p(b *testing.B) {
	sample := benchSample(b, 1920, 1080)
	b.ResetTimer()
	for range b.N {
		if _, err := decoder.New().DecodeAVC(sample); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDecode720p(b *testing.B) {
	sample := benchSample(b, 1280, 720)
	b.ResetTimer()
	for range b.N {
		if _, err := decoder.New().DecodeAVC(sample); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkJPEG1080p(b *testing.B) {
	picture, err := decoder.New().DecodeAVC(benchSample(b, 1920, 1080))
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		var out bytes.Buffer
		if err := yuv.WriteJPEGCS(&out, picture, jpegQuality, yuv.BT601, yuv.LimitedRange); err != nil {
			b.Fatal(err)
		}
	}
}
