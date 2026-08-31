package ingest

import (
	"bytes"
	"testing"
)

// This file drives the UDP jitter window: a datagram out of sequence is held
// until its gap closes rather than passed through or dropped, a gap that never
// closes is eventually declared lost rather than waited on forever, a late or
// duplicate arrival is dropped and counted rather than re-released, the sequence
// number wraps without the window mistaking wraparound for loss, and a flush or
// reset accounts for what it held rather than reporting either silently or as a
// window of loss it did not observe. internal/packager's reorder_test.go (same
// basename) is a false friend — it drives B-frame reordering inside an
// already-in-order encoder stream, an unrelated concern that happens to share
// the word "reorder".

func payloadFor(sequence uint16) []byte { return []byte{byte(sequence >> 8), byte(sequence)} }

// release drains a window over a sequence of arrivals and reports what came out in
// order, and how much was declared lost.
func release(w *window, arrivals []uint16) ([]uint16, int, int) {
	var (
		out       []uint16
		lost      int
		recovered int
	)
	for _, sequence := range arrivals {
		released, dropped, reordered := w.add(sequence, payloadFor(sequence))
		lost += dropped
		recovered += reordered
		for _, payload := range released {
			out = append(out, uint16(payload[0])<<8|uint16(payload[1]))
		}
	}
	return out, lost, recovered
}

func TestDatagramsInOrderPassStraightThrough(t *testing.T) {
	w := newWindow(8)

	got, lost, recovered := release(w, []uint16{100, 101, 102, 103})
	if lost != 0 {
		t.Errorf("%d datagrams were declared lost in an unbroken run", lost)
	}
	if recovered != 0 {
		t.Errorf("%d datagrams were reported recovered in an in-order run", recovered)
	}
	if want := []uint16{100, 101, 102, 103}; !equal(got, want) {
		t.Errorf("the window released %v, want %v", got, want)
	}
	if w.depth() != 0 {
		t.Errorf("the window holds %d datagrams after an unbroken run", w.depth())
	}
}

func TestAReorderedDatagramIsHeldUntilTheGapCloses(t *testing.T) {
	w := newWindow(8)

	// 102 arrives before 101, which is one hop's worth of reordering.
	got, lost, recovered := release(w, []uint16{100, 102, 101, 103})
	if lost != 0 {
		t.Errorf("%d datagrams were declared lost, but all four arrived", lost)
	}
	if recovered != 1 {
		t.Errorf("%d held datagrams were reported recovered, want 1", recovered)
	}
	if want := []uint16{100, 101, 102, 103}; !equal(got, want) {
		t.Errorf("the window released %v, want them in order as %v", got, want)
	}
}

// TestAGapThatDoesNotCloseIsDeclaredLostRatherThanWaitedFor is ING-11's contract as
// a negative: the window never blocks the reader. Waiting for a datagram that is
// not coming would stall the socket read, and a stalled read on a multicast group
// is the kernel dropping datagrams nobody counted.
func TestAGapThatDoesNotCloseIsDeclaredLostRatherThanWaitedFor(t *testing.T) {
	const size = 4
	w := newWindow(size)

	// 100 arrives, then 101 goes missing forever and the window fills behind it.
	got, lost, _ := release(w, []uint16{100, 102, 103, 104, 105})
	if lost != 1 {
		t.Errorf("%d datagrams were declared lost, want exactly the one that never arrived", lost)
	}
	if want := []uint16{100, 102, 103, 104, 105}; !equal(got, want) {
		t.Errorf("the window released %v, want %v with the hole skipped", got, want)
	}
	if w.depth() > size {
		t.Errorf("the window holds %d datagrams against a bound of %d", w.depth(), size)
	}
}

func TestALateOrDuplicateDatagramIsDroppedAndCounted(t *testing.T) {
	w := newWindow(8)

	got, lost, _ := release(w, []uint16{100, 101, 100, 101, 102})
	if lost != 2 {
		t.Errorf("%d datagrams were declared lost, want the two duplicates", lost)
	}
	if want := []uint16{100, 101, 102}; !equal(got, want) {
		t.Errorf("the window released %v, want %v — a replay may not be reinserted", got, want)
	}
}

func TestTheWindowWrapsWithTheSequenceNumber(t *testing.T) {
	w := newWindow(8)

	got, lost, _ := release(w, []uint16{0xFFFE, 0xFFFF, 0x0000, 0x0001})
	if lost != 0 {
		t.Errorf("%d datagrams were declared lost across the wrap", lost)
	}
	if want := []uint16{0xFFFE, 0xFFFF, 0x0000, 0x0001}; !equal(got, want) {
		t.Errorf("the window released %v across the wrap, want %v", got, want)
	}
}

func TestFlushingReleasesWhatIsHeldAndCountsTheRest(t *testing.T) {
	w := newWindow(8)

	if _, lost, _ := release(w, []uint16{100, 103, 104}); lost != 0 {
		t.Fatalf("%d datagrams were lost before the flush", lost)
	}
	released, lost := w.flush()
	if len(released) != 2 {
		t.Errorf("the flush released %d datagrams, want the two held", len(released))
	}
	if lost != 2 {
		t.Errorf("the flush counted %d lost, want the two that never arrived", lost)
	}
	if w.depth() != 0 {
		t.Errorf("the window holds %d datagrams after a flush", w.depth())
	}
}

// TestAResetForgetsTheSequenceRatherThanReportingAWindowOfLoss is why a redial
// resets: the numbers on the far side of a reconnect are a different sender's.
func TestAResetForgetsTheSequenceRatherThanReportingAWindowOfLoss(t *testing.T) {
	w := newWindow(8)

	if _, lost, _ := release(w, []uint16{100, 101}); lost != 0 {
		t.Fatalf("%d datagrams lost before the reset", lost)
	}
	w.reset()

	got, lost, _ := release(w, []uint16{50000, 50001})
	if lost != 0 {
		t.Errorf("%d datagrams were declared lost after a reset; the new sender's numbers are its own", lost)
	}
	if want := []uint16{50000, 50001}; !equal(got, want) {
		t.Errorf("the window released %v after a reset, want %v", got, want)
	}
}

func TestAHeldPayloadIsCopiedSoTheReaderMayReuseItsBuffer(t *testing.T) {
	w := newWindow(8)

	buffer := []byte{0x00, 0x65}
	if released, _, _ := w.add(100, buffer); len(released) != 1 {
		t.Fatalf("the first datagram released %d, want 1", len(released))
	}
	// 102 is held, so the window keeps it; the reader then reuses its buffer.
	buffer = []byte{0x00, 0x66}
	if released, _, _ := w.add(102, buffer); len(released) != 0 {
		t.Fatalf("an out-of-order datagram was released immediately")
	}
	copy(buffer, []byte{0xFF, 0xFF})

	released, _, _ := w.add(101, []byte{0x00, 0x65})
	if len(released) != 2 {
		t.Fatalf("closing the gap released %d datagrams, want 2", len(released))
	}
	if !bytes.Equal(released[1], []byte{0x00, 0x66}) {
		t.Errorf("the held datagram is %x, want 0066 — the window aliased the reader's buffer", released[1])
	}
}

func equal(got, want []uint16) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
