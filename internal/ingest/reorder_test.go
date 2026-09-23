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
		released, dropped, reordered := w.add(testSSRC, sequence, payloadFor(sequence))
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

func TestAHeldPayloadIsCopiedSoTheReaderMayReuseItsBuffer(t *testing.T) {
	w := newWindow(8)

	buffer := []byte{0x00, 0x65}
	if released, _, _ := w.add(testSSRC, 100, buffer); len(released) != 1 {
		t.Fatalf("the first datagram released %d, want 1", len(released))
	}
	// 102 is held, so the window keeps it; the reader then reuses its buffer.
	buffer = []byte{0x00, 0x66}
	if released, _, _ := w.add(testSSRC, 102, buffer); len(released) != 0 {
		t.Fatalf("an out-of-order datagram was released immediately")
	}
	copy(buffer, []byte{0xFF, 0xFF})

	released, _, _ := w.add(testSSRC, 101, []byte{0x00, 0x65})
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

// testSSRC is the sender every single-sender test above is from.
const testSSRC = 0xDEADBEEF

// sender is one RTP sender's run of consecutive sequence numbers.
type sender struct {
	ssrc  uint32
	first uint16
	count int
}

// releaseSenders offers each sender's run in turn and reports what came out,
// as sequence numbers, and what was counted lost.
func releaseSenders(w *window, senders ...sender) ([]uint16, int) {
	var out []uint16
	lost := 0
	for _, s := range senders {
		for i := range s.count {
			sequence := s.first + uint16(i)
			released, dropped, _ := w.add(s.ssrc, sequence, payloadFor(sequence))
			lost += dropped
			for _, payload := range released {
				out = append(out, uint16(payload[0])<<8|uint16(payload[1]))
			}
		}
	}
	return out, lost
}

// TestARestartedSenderIsFollowedWhereverItsSequenceBegins is #294: a sender
// restart behind a bound UDP socket is not a redial, so the window outlives
// the sender it was built for and has to recognise the next one itself. Every
// datagram the restarted sender sends is released, in order, and nothing is
// counted lost — before the fix a new base behind the old one released none
// of them and one ahead counted the jump as thousands of lost datagrams.
func TestARestartedSenderIsFollowedWhereverItsSequenceBegins(t *testing.T) {
	for _, tc := range []struct {
		name      string
		restarted sender
	}{
		{"a new SSRC, behind", sender{0x1234, 10000, 1400}},
		{"a new SSRC, ahead", sender{0x1234, 60000, 1400}},
		{"a new SSRC, just ahead", sender{0x1234, 40210, 1400}},
		{"a new SSRC, just behind", sender{0x1234, 40190, 1400}},
		{"the same SSRC, far behind", sender{testSSRC, 10000, 1400}},
		{"the same SSRC, far ahead", sender{testSSRC, 60000, 1400}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWindow(defaultWindow)
			first := sender{testSSRC, 40000, 200}
			got, lost := releaseSenders(w, first, tc.restarted)
			if lost != 0 {
				t.Errorf("%d datagrams were counted lost across a restart that lost none", lost)
			}
			if len(got) != first.count+tc.restarted.count {
				t.Fatalf("the window released %d datagrams, want all %d of both senders",
					len(got), first.count+tc.restarted.count)
			}
			for i, sequence := range got[first.count:] {
				if want := tc.restarted.first + uint16(i); sequence != want {
					t.Fatalf("the restarted sender's datagram %d came out as %d, want %d in order",
						i, sequence, want)
				}
			}
			if w.resyncs != 1 {
				t.Errorf("the window followed a new sender %d times, want once", w.resyncs)
			}
		})
	}
}

// TestAStrayDatagramDoesNotMoveTheWindow is probation's other half: on a
// multicast group anyone can send one datagram, and a single datagram from
// elsewhere — another SSRC, even one numbered exactly where this sender is, or
// this SSRC far from this sender's sequence — is not a new sender. It is never
// released, it is counted once something supersedes it, and the sender being
// followed loses nothing.
func TestAStrayDatagramDoesNotMoveTheWindow(t *testing.T) {
	strayPayload := []byte{0xEE, 0xEE, 0xEE}
	for _, stray := range []struct {
		ssrc     uint32
		sequence uint16
	}{{0x1234, 100}, {testSSRC, 7000}} {
		w := newWindow(defaultWindow)
		var out []uint16
		lost := 0
		offer := func(ssrc uint32, sequence uint16, payload []byte) {
			released, dropped, _ := w.add(ssrc, sequence, payload)
			lost += dropped
			for _, p := range released {
				if bytes.Equal(p, strayPayload) {
					t.Fatalf("stray %+v: the stray datagram was released", stray)
				}
				out = append(out, uint16(p[0])<<8|uint16(p[1]))
			}
		}
		for sequence := uint16(0); sequence < 200; sequence++ {
			if sequence == 100 {
				offer(stray.ssrc, stray.sequence, strayPayload)
			}
			offer(testSSRC, sequence, payloadFor(sequence))
		}
		offer(0x5678, 3, strayPayload)
		if len(out) != 200 || out[0] != 0 || out[199] != 199 {
			t.Errorf("stray %+v: the window released %d of the sender's 200 datagrams", stray, len(out))
		}
		if w.resyncs != 0 {
			t.Errorf("stray %+v: one datagram moved the window to a new sender", stray)
		}
		if lost != 1 {
			t.Errorf("stray %+v: %d datagrams counted lost, want the one superseded stray", stray, lost)
		}
	}
}

// TestWhatTheOldSenderLeftIsReleasedWithItsGapCounted: a restart can land while
// the window holds datagrams behind a gap. The gap was real loss and is
// counted; the datagrams behind it are released before the new sender's.
func TestWhatTheOldSenderLeftIsReleasedWithItsGapCounted(t *testing.T) {
	w := newWindow(defaultWindow)
	got, lost := releaseSenders(w, sender{testSSRC, 100, 3}, sender{testSSRC, 104, 2},
		sender{0x1234, 9000, 3})
	if want := []uint16{100, 101, 102, 104, 105, 9000, 9001, 9002}; !equal(got, want) {
		t.Errorf("the window released %v, want %v", got, want)
	}
	if lost != 1 {
		t.Errorf("%d datagrams counted lost, want 103 alone", lost)
	}
}
