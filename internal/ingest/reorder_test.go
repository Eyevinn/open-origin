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

// TestARestartedSenderIsFollowedWhereverItsSequenceBegins is dev-294: a sender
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

// TestTheDistanceBoundsAreRFC3550sConstantsMeasuredFromMaxSeq pins maxDropout
// 3000 and maxMisorder 100, RFC 3550 Appendix A.1's MAX_DROPOUT and
// MAX_MISORDER, at A.1's edges. A.1 measures udelta from max_seq, the highest
// sequence number accepted, and accepts only udelta < MAX_DROPOUT: 2999 past
// max_seq is the sender, 3000 is a very large jump. With nothing held max_seq is
// one behind the next expected number, so a datagram 2998 ahead of next is held
// and 2999 ahead is put on probation. The misorder edge is measured from next
// and is unchanged: 100 behind next is 99 behind max_seq, which A.1 reorders, and
// 101 is a jump.
//
// With datagrams held, max_seq is the highest of them, not next-1: the second
// group holds 1003 behind a gap at 1001, so max_seq is 1003, 4002 is udelta 2999
// from it (held, though 3001 ahead of next) and 4003 is udelta 3000 (probation).
//
// The window follows a sender whose next sequence number is 1001.
func TestTheDistanceBoundsAreRFC3550sConstantsMeasuredFromMaxSeq(t *testing.T) {
	for _, tc := range []struct {
		name      string
		early     []uint16 // held before the datagram under test, so max_seq is their highest
		sequence  uint16
		held      int  // datagrams held as early, the early ones included
		lost      int  // datagrams the add counted dropped
		probation bool // the datagram is a candidate for a new sender
	}{
		{"udelta 2999", nil, 3999, 1, 0, false},
		{"udelta 3000", nil, 4000, 0, 0, true},
		{"udelta 3001", nil, 4001, 0, 0, true},
		{"udelta 3002", nil, 4002, 0, 0, true},
		{"udelta 2999 from a held max_seq", []uint16{1003}, 4002, 2, 0, false},
		{"udelta 3000 from a held max_seq", []uint16{1003}, 4003, 1, 0, true},
		{"100 behind", nil, 901, 0, 1, false},
		{"101 behind", nil, 900, 0, 0, true},
	} {
		w := newWindow(16)
		w.add(testSSRC, 1000, payloadFor(1000)) // in order: next is now 1001
		for _, sequence := range tc.early {
			w.add(testSSRC, sequence, payloadFor(sequence))
		}
		_, lost, _ := w.add(testSSRC, tc.sequence, payloadFor(tc.sequence))
		if w.depth() != tc.held || lost != tc.lost || (w.candidate != nil) != tc.probation {
			t.Errorf("%s: held %d lost %d probation %v, want %d, %d, %v",
				tc.name, w.depth(), lost, w.candidate != nil, tc.held, tc.lost, tc.probation)
		}
	}
}

// TestTheWindowHoldsSixteenDatagramsBeforeGivingUpOnAGap pins the default
// reorder window (newWindow(0)) at 16, the figure user-guide.md states. Sequence
// 1 never arrives; datagrams 2 through 16 are 15 held, and the 16th held
// datagram (17) fills the window, so 1 is declared lost and 2..17 are released.
func TestTheWindowHoldsSixteenDatagramsBeforeGivingUpOnAGap(t *testing.T) {
	w := newWindow(0)
	w.add(testSSRC, 0, payloadFor(0))
	for sequence := uint16(2); sequence <= 16; sequence++ {
		released, lost, _ := w.add(testSSRC, sequence, payloadFor(sequence))
		if released != nil || lost != 0 {
			t.Fatalf("datagram %d released %d and lost %d with the window not yet full", sequence, len(released), lost)
		}
	}
	released, lost, _ := w.add(testSSRC, 17, payloadFor(17))
	if len(released) != 16 || lost != 1 {
		t.Errorf("the 16th held datagram released %d and lost %d, want 16 released and 1 lost", len(released), lost)
	}
}
