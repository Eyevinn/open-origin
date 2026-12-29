package ingest

import "bytes"

// The bounded reorder window: ING-11's edge, and the only place in the pipeline
// where loss is permitted.
//
// Its contract is stated as a negative, because that is what NFR-3 asks for: it
// never blocks the reader. A datagram arriving out of order is held until the gap
// in front of it closes, and if the window fills before it does, the gap is
// declared lost and counted. Waiting instead would stall the socket read, and a
// stalled read on a multicast group is not a pause — it is the kernel dropping
// datagrams nobody counted.
//
// Loss is countable at all because RTP numbers its packets. That is why ING-2 asks
// for the sequence number rather than merely for the header strip: with it, a
// datagram the kernel dropped while this process was busy is a hole in the sequence
// this window reports, and without it the only evidence is a continuity-counter
// break the demuxer finds later.

// defaultWindow is how many out-of-order datagrams are held. Sixteen is a few
// milliseconds of a contribution feed — generous against the reordering a single
// network hop produces, tight enough that the recovery latency of a genuinely lost
// datagram is not visible at a two-second segment duration.
const defaultWindow = 16

// maxDropout and maxMisorder are RFC 3550 Appendix A.1's MAX_DROPOUT and
// MAX_MISORDER: how far a datagram may sit from the highest sequence number
// accepted (A.1's max_seq) and still belong to the sender the window is
// following. Ahead, udelta must be under maxDropout, so 2999 past max_seq is
// still the sender and 3000 is not. Behind is measured from next, not from
// max_seq: 100 behind next is reordering and 101 is not, which is A.1's 99 and
// 100 behind max_seq only with nothing held, when next is one past max_seq (see
// pastDropout for max_seq). Anything further, or anything under a different
// SSRC, is not reordering or loss but a different sender, and is put on
// probation instead (see probation).
const (
	maxDropout  = 3000
	maxMisorder = 100
)

// window releases datagrams in sequence order, dropping what does not arrive in
// time.
type window struct {
	size int

	next    uint16
	ssrc    uint32
	started bool

	// pending is what arrived early, keyed by sequence number. It is bounded by
	// size, which is the whole of the memory this edge can be made to use.
	pending map[uint16][]byte

	// candidate is the last datagram that did not belong to the sender being
	// followed, held on probation, and resyncs counts the times one became the
	// sender. See probation.
	candidate *candidate
	resyncs   int
}

// candidate is one datagram of what may be a new sender.
type candidate struct {
	ssrc     uint32
	sequence uint16
	payload  []byte
}

func newWindow(size int) *window {
	if size <= 0 {
		size = defaultWindow
	}
	return &window{size: size, pending: make(map[uint16][]byte, size)}
}

// add offers one datagram and returns what became releasable, plus how many
// datagrams are now known to be lost.
//
// The payload is cloned only when it is held. A datagram that is in order — which
// is nearly all of them — is passed straight through, so the ordinary path
// allocates nothing.
func (w *window) add(ssrc uint32, sequence uint16, payload []byte) ([][]byte, int, int) {
	if !w.started {
		w.next, w.ssrc, w.started = sequence, ssrc, true
	}
	if delta := int16(sequence - w.next); ssrc != w.ssrc || w.pastDropout(delta) || delta < -maxMisorder {
		return w.probation(ssrc, sequence, payload)
	}

	switch delta := int16(sequence - w.next); {
	case delta < 0:
		// Late or duplicate. It cannot be placed: everything after it has already
		// gone downstream, and a transport stream out of order is worse than one
		// with a hole.
		return nil, 1, 0

	case delta == 0:
		w.next++
		recovered := w.drain()
		return append([][]byte{payload}, recovered...), 0, len(recovered)

	default:
		if _, held := w.pending[sequence]; held {
			return nil, 1, 0
		}
		w.pending[sequence] = bytes.Clone(payload)
		if len(w.pending) < w.size {
			return nil, 0, 0
		}
		// The window is full, so the gap in front of it is not going to close.
		// Declaring it lost is what keeps the reader moving.
		released, lost := w.forward()
		return released, lost, 0
	}
}

// pastDropout reports whether a datagram delta ahead of next is maxDropout or
// more ahead of max_seq, the highest sequence number accepted. max_seq is not
// stored: every datagram accepted is either released, so below next, or held, so
// in pending, and one dropped as late was never accepted. So max_seq is next-1
// with nothing held, and the furthest held key otherwise. Every held key is under
// 32768 ahead of next, because each was accepted as ahead by an int16.
func (w *window) pastDropout(delta int16) bool {
	if delta < maxDropout-1 { // max_seq is at least next-1, so udelta is at most delta+1
		return false
	}
	reach := 0 // how far max_seq is past next-1
	for held := range w.pending {
		reach = max(reach, int(int16(held-w.next))+1)
	}
	return int(delta)+1-reach >= maxDropout
}

// forward gives up on the gap at the head of the window and advances to the lowest
// sequence number it holds.
func (w *window) forward() ([][]byte, int) {
	lowest, found := uint16(0), false
	for sequence := range w.pending {
		if !found || int16(sequence-lowest) < 0 {
			lowest, found = sequence, true
		}
	}
	if !found {
		return nil, 0
	}

	lost := int(int16(lowest - w.next))
	w.next = lowest
	return w.drain(), lost
}

// probation is RFC 3550 Appendix A.1's source tracking, and it exists because a
// sender restart is not a redial (dev-294).
//
// On UDP and RTP a sender that goes away and comes back closes nothing: the
// socket stays bound, the branch never redials, and this window outlives the
// sender it was built for. A restarted encoder begins at a new random sequence
// number and a new SSRC — ffmpeg, GStreamer and tsduck all do — so before this,
// a new sequence that landed behind the old one had every datagram dropped as
// late until it caught up (up to 32k datagrams, minutes of a contribution
// feed), and one that landed ahead had the jump counted as loss that never
// happened.
//
// A datagram that does not belong to the sender being followed is held, not
// released and not counted, and the window follows the new sender when the
// next datagram continues it: same SSRC, next sequence number. Two in a row is
// A.1's MIN_SEQUENTIAL, and it is what keeps a single stray datagram on a
// multicast group from moving the window. What the old sender left in the
// window is released in order with its gaps counted as lost, because those
// gaps were real; the jump to the new sender is not counted, because it was
// not. A held candidate that something else supersedes was one datagram
// nothing could place, and is counted as such.
func (w *window) probation(ssrc uint32, sequence uint16, payload []byte) ([][]byte, int, int) {
	held := w.candidate
	if held == nil || held.ssrc != ssrc || sequence != held.sequence+1 {
		lost := 0
		if held != nil {
			lost = 1
		}
		w.candidate = &candidate{ssrc: ssrc, sequence: sequence, payload: bytes.Clone(payload)}
		return nil, lost, 0
	}
	var released [][]byte
	lost := 0
	for len(w.pending) > 0 {
		run, gap := w.forward()
		released, lost = append(released, run...), lost+gap
	}
	released = append(released, held.payload, payload)
	w.candidate, w.ssrc, w.next = nil, ssrc, sequence+1
	w.resyncs++
	return released, lost, 0
}

// probing reports whether the datagram just offered is the one held on
// probation: it belongs to no sender yet, so nothing may be measured on it.
func (w *window) probing(ssrc uint32, sequence uint16) bool {
	return w.candidate != nil && w.candidate.ssrc == ssrc && w.candidate.sequence == sequence
}

// drain releases the contiguous run the window now holds.
func (w *window) drain() [][]byte {
	var released [][]byte
	for {
		payload, held := w.pending[w.next]
		if !held {
			return released
		}
		delete(w.pending, w.next)
		w.next++
		released = append(released, payload)
	}
}

// There is deliberately no flush-on-close, and this is the note that stops it
// being written again. A window that emptied itself when the socket went away
// would have nowhere to empty into: both teardowns leave the branch with no
// session to feed it. A redial has already returned from read and dropped its
// demux.Session, and the next bind builds a fresh one whose PES and continuity
// state would take the remainder as fragments with no start indicator; a
// cancelled context has closed the unit channel's only writer, and the send
// that would carry them is the one select abandons on ctx.Done. What is held at
// teardown is at most size-1 datagrams — under 20 kB, tens of milliseconds —
// and it sits behind either a redial delay or a stopping channel, so releasing
// it recovers nothing a viewer could receive. Loss is permitted on this edge
// (NFR-3, ING-11); what is required is that the reader never blocks and that
// what the window gives up on is counted, and both are add's job above.

// depth is how many datagrams the window is holding.
func (w *window) depth() int { return len(w.pending) }
