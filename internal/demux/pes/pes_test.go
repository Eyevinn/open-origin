package pes

import (
	"bytes"
	"errors"
	"testing"
)

// videoHeader is a PES header for a video stream carrying both timestamps and a
// declared length of zero — the ordinary case, and the one where the accumulator
// rather than a length field decides where the access unit ends.
//
//	00 00 01 E0   start code prefix, stream_id (video)
//	00 00         PES_packet_length 0 — "delimited by the next start"
//	80            marker bits, no flags
//	C0            PTS and DTS both present
//	0A            PES_header_data_length
//	then five bytes of PTS and five of DTS
var videoHeader = []byte{
	0x00, 0x00, 0x01, 0xE0,
	0x00, 0x00,
	0x80, 0xC0, 0x0A,
	0x31, 0x00, 0x03, 0x00, 0x03, // PTS
	0x11, 0x00, 0x03, 0x00, 0x03, // DTS
}

func frame(payload ...byte) []byte {
	return append(bytes.Clone(videoHeader), payload...)
}

func TestAFrameIsClosedByTheNextPayloadUnitStart(t *testing.T) {
	assembler := NewAssembler(1 << 16)

	if _, complete, err := assembler.Add(Packet{Payload: frame(0xAA, 0xBB), Start: true}); err != nil || complete {
		t.Fatalf("the first start completed %v with %v; a frame is closed by the next one", complete, err)
	}
	if _, complete, err := assembler.Add(Packet{Payload: []byte{0xCC}}); err != nil || complete {
		t.Fatalf("a continuation completed %v with %v", complete, err)
	}

	got, complete, err := assembler.Add(Packet{Payload: frame(0xDD), Start: true})
	if err != nil {
		t.Fatalf("the second start: %v", err)
	}
	if !complete {
		t.Fatal("the second start did not close the first frame")
	}
	if !bytes.Equal(got.Payload, []byte{0xAA, 0xBB, 0xCC}) {
		t.Errorf("the frame carries %x, want aabbcc", got.Payload)
	}
	if !got.HasPTS {
		t.Error("the frame reports no presentation timestamp, but its header carried one")
	}
}

func TestTheLastFrameOfAStreamIsClosedByFlushing(t *testing.T) {
	assembler := NewAssembler(1 << 16)

	if _, _, err := assembler.Add(Packet{Payload: frame(0x01, 0x02), Start: true}); err != nil {
		t.Fatalf("the start: %v", err)
	}
	got, complete, err := assembler.Flush()
	if err != nil {
		t.Fatalf("flushing: %v", err)
	}
	if !complete || !bytes.Equal(got.Payload, []byte{0x01, 0x02}) {
		t.Errorf("flushing produced complete=%v payload=%x, want true and 0102", complete, got.Payload)
	}
}

func TestPayloadBeforeTheFirstStartIsDropped(t *testing.T) {
	assembler := NewAssembler(1 << 16)

	if _, complete, err := assembler.Add(Packet{Payload: []byte{0x99, 0x98}}); err != nil || complete {
		t.Fatalf("a continuation with no start produced complete=%v err=%v", complete, err)
	}
	if buffered := assembler.Buffered(); buffered != 0 {
		t.Errorf("%d bytes were kept for a frame whose head never arrived", buffered)
	}
}

func TestAFrameOverItsBoundIsRefusedAndTheAssemblerStaysUsable(t *testing.T) {
	const bound = 512
	assembler := NewAssembler(bound)

	if _, _, err := assembler.Add(Packet{Payload: frame(0x00), Start: true}); err != nil {
		t.Fatalf("the start: %v", err)
	}

	var failed error
	for range 100 {
		if _, _, err := assembler.Add(Packet{Payload: make([]byte, 184)}); err != nil {
			failed = err
			break
		}
	}
	if !errors.Is(failed, ErrFrameTooLarge) {
		t.Fatalf("continuation past the bound failed with %v, want ErrFrameTooLarge", failed)
	}
	if buffered := assembler.Buffered(); buffered != 0 {
		t.Errorf("%d bytes survived the refusal; the frame must be dropped whole", buffered)
	}

	// And the next well-formed frame still assembles: one bad frame is one bad
	// frame, not a dead PID.
	if _, _, err := assembler.Add(Packet{Payload: frame(0x07), Start: true}); err != nil {
		t.Fatalf("the frame after the refusal: %v", err)
	}
	got, complete, err := assembler.Flush()
	if err != nil || !complete || !bytes.Equal(got.Payload, []byte{0x07}) {
		t.Errorf("the frame after the refusal is complete=%v payload=%x err=%v", complete, got.Payload, err)
	}
}

func TestADeclaredLengthThatDisagreesWithWhatArrivedIsReported(t *testing.T) {
	assembler := NewAssembler(1 << 16)

	lying := bytes.Clone(videoHeader)
	lying[4], lying[5] = 0x10, 0x00 // claims 4096 bytes
	lying = append(lying, 0x01, 0x02)

	if _, _, err := assembler.Add(Packet{Payload: lying, Start: true}); err != nil {
		t.Fatalf("the start: %v", err)
	}
	if _, complete, err := assembler.Flush(); err == nil || complete {
		t.Fatalf("a header claiming 4096 bytes over a 21-byte packet produced complete=%v err=%v", complete, err)
	}
}

func TestPayloadThatIsNotAPESPacketIsRefused(t *testing.T) {
	assembler := NewAssembler(1 << 16)

	if _, _, err := assembler.Add(Packet{Payload: []byte{0x47, 0x00, 0x00, 0x10, 0xFF, 0xFF}, Start: true}); err != nil {
		t.Fatalf("the start: %v", err)
	}
	if _, complete, err := assembler.Flush(); err == nil || complete {
		t.Fatalf("bytes with no start code prefix produced complete=%v err=%v", complete, err)
	}
}

// FuzzPESAssembler drives the cross-packet accumulator, which is the piece gots
// does not provide and therefore the piece with no upstream hardening behind it.
//
// The bound is deliberately tiny. Whatever the input claims, the assembler may
// never hold more than the bound and may never hand out a frame larger than it —
// which is the difference between a length field being checked and a length field
// being believed.
func FuzzPESAssembler(f *testing.F) {
	f.Add(videoHeader, true, 3)
	f.Add([]byte{0x00, 0x00, 0x01, 0xC0, 0x00, 0x07, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}, true, 2)
	f.Add([]byte{0x00, 0x00, 0x01, 0xE0, 0xFF, 0xFF}, true, 9)
	f.Add([]byte{}, false, 1)

	f.Fuzz(func(t *testing.T, payload []byte, start bool, repeats int) {
		const bound = 1024

		assembler := NewAssembler(bound)
		if repeats < 1 || repeats > 32 {
			repeats = 4
		}

		for i := range repeats {
			// Every packet after the first is a continuation unless the seed said
			// otherwise, which is how a frame gets long enough to meet the bound.
			frame, complete, _ := assembler.Add(Packet{Payload: payload, Start: start && i == 0})
			if complete && len(frame.Payload) > bound {
				t.Fatalf("a %d-byte frame came out of a %d-byte bound", len(frame.Payload), bound)
			}
			if buffered := assembler.Buffered(); buffered > bound {
				t.Fatalf("the assembler holds %d bytes against a %d-byte bound", buffered, bound)
			}
		}

		frame, complete, _ := assembler.Flush()
		if complete && len(frame.Payload) > bound {
			t.Fatalf("flushing produced a %d-byte frame from a %d-byte bound", len(frame.Payload), bound)
		}
		if buffered := assembler.Buffered(); buffered != 0 {
			t.Fatalf("%d bytes survived a flush", buffered)
		}
	})
}

// TestATimestampAtOrAbove2To32IsKeptAndOnlyTheThirtyThirdBitWraps pins ptsWrap's
// 33 bits (ISO/IEC 13818-1 Section 2.4.3.7: PTS and DTS are 33-bit fields). The
// header below is written byte by byte, not built with an encoder, so the test
// measures the parser rather than agreeing with its own writer:
//
//	PTS 6442450944 = 0x1_8000_0000: 0x3D = '0011' (PTS then DTS follow), PTS[32..30] = 110, marker
//	                 0x00 0x01 = PTS[29..15] = 0 and marker, 0x00 0x01 = PTS[14..0] = 0 and marker
//	DTS 4294967296 = 0x1_0000_0000: 0x19 = '0001', DTS[32..30] = 100, marker, then the same zero tail
//
// Both are at or above 2^32 and below 2^33, so a wrap at 2^32 turns them into
// 2147483648 and 0.
func TestATimestampAtOrAbove2To32IsKeptAndOnlyTheThirtyThirdBitWraps(t *testing.T) {
	header := []byte{
		0x00, 0x00, 0x01, 0xE0,
		0x00, 0x00,
		0x80, 0xC0, 0x0A,
		0x3D, 0x00, 0x01, 0x00, 0x01, // PTS 0x1_8000_0000
		0x19, 0x00, 0x01, 0x00, 0x01, // DTS 0x1_0000_0000
	}
	assembler := NewAssembler(1 << 16)
	if _, _, err := assembler.Add(Packet{Payload: append(header, 0xAA), Start: true}); err != nil {
		t.Fatalf("the start: %v", err)
	}
	got, complete, err := assembler.Flush()
	if err != nil || !complete {
		t.Fatalf("flushing produced complete=%v err=%v", complete, err)
	}
	if got.PTS != 6442450944 || got.DTS != 4294967296 {
		t.Errorf("the frame says PTS %d DTS %d, want 6442450944 and 4294967296", got.PTS, got.DTS)
	}
}
