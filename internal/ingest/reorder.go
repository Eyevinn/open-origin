package ingest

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

// window releases datagrams in sequence order, dropping what does not arrive in
// time.
type window struct {
	size int

	next    uint16
	started bool

	// pending is what arrived early, keyed by sequence number. It is bounded by
	// size, which is the whole of the memory this edge can be made to use.
	pending map[uint16][]byte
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
func (w *window) add(sequence uint16, payload []byte) ([][]byte, int, int) {
	if !w.started {
		w.next, w.started = sequence, true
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
		w.pending[sequence] = clone(payload)
		if len(w.pending) < w.size {
			return nil, 0, 0
		}
		// The window is full, so the gap in front of it is not going to close.
		// Declaring it lost is what keeps the reader moving.
		released, lost := w.forward()
		return released, lost, 0
	}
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

// reset forgets the sequence entirely, for a redial: the sequence numbers on the
// far side of a reconnect are a different sender's, and comparing them to the old
// ones would report a whole window's worth of loss that never happened.
func (w *window) reset() {
	w.started = false
	w.pending = make(map[uint16][]byte, w.size)
}

// depth is how many datagrams the window is holding.
func (w *window) depth() int { return len(w.pending) }

func clone(payload []byte) []byte {
	out := make([]byte, len(payload))
	copy(out, payload)
	return out
}
