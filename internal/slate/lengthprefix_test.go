package slate

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The NAL length the slate writes is four bytes, big-endian: the framing an avcC
// or hvcC with lengthSizeMinusOne = 3 declares (ISO/IEC 14496-15), which the
// init the packager builds states once for every sample. The tests that walk a
// slate's samples do so with lengthPrefix, so a width moved in the constant
// moves their parser with it; these two assert the bytes the slate produced,
// with the width and the byte order written out.

// TestAnAVCSampleIsFramedWithAFourByteBigEndianLength reads the framing off the
// function that writes it. The second unit is 300 bytes so that the length's
// high byte is nonzero and a little-endian writer shows.
func TestAnAVCSampleIsFramedWithAFourByteBigEndianLength(t *testing.T) {
	short := []byte{0x65, 0xAA, 0xBB, 0xCC}
	long := bytes.Repeat([]byte{0x41}, 300)

	got := avccSample([][]byte{short}, [][]byte{long})

	want := []byte{0x00, 0x00, 0x00, 0x04}
	want = append(want, short...)
	want = append(want, 0x00, 0x00, 0x01, 0x2C) // 300
	want = append(want, long...)
	if !bytes.Equal(got, want) {
		t.Errorf("avccSample wrote %x, want %x", got[:12], want[:12])
	}
}

// TestAHEVCSampleOpensWithTheTimeCodeSEIAndItsFourByteLength reads the same
// framing off a generated unit: the Time Code SEI is eleven bytes, so the sample
// opens with 00 00 00 0b.
func TestAHEVCSampleOpensWithTheTimeCodeSEIAndItsFourByteLength(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 176)
	target := timecodeTarget(sets, api.Rational{Num: 25, Den: 1}, 480000)

	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: 7, Segments: 1, Elapsed: time.Minute,
	})
	if err != nil {
		t.Fatalf("generating a span: %v", err)
	}
	if want := []byte{0x00, 0x00, 0x00, 0x0B}; !bytes.HasPrefix(units[0].Payload, want) {
		t.Errorf("the first sample opens with %x, want the Time Code SEI's length %x", units[0].Payload[:4], want)
	}
}
