package handoff

import (
	"context"
	"net"
)

// What a test outside this package drives a takeover by. The node itself calls
// none of it.

// Stalls is how many hand-off connections have stalled in this process (send),
// so that a test waits on the stall rather than infers it from a timed silence
// (dev-2386).
func Stalls() int64 { return stalls.Load() }

// StallForwarding stalls the hand-off this process forwards to as a frame its
// connection could not take whole before the seal does (send): the forwarding
// ends, the same-cut gate is decided against the takeover unless it is decided
// already, and every later send, the seal's included, returns ErrTakerStalled.
// It reports whether there was such a hand-off, not yet sealed, to stall: a
// stall at the seal with no flood and no wait (dev-2717).
func StallForwarding() bool {
	h := forwardingTo.Load()
	if h == nil {
		return false
	}
	h.write.Lock()
	defer h.write.Unlock()
	if h.sealed || !forwardingTo.CompareAndSwap(h, nil) {
		return false
	}
	h.stallBeforeSeal()
	return true
}

// Forwarding is whether this process forwards what it reads to a taker.
func Forwarding() bool { return forwardingTo.Load() != nil }

// TakeoverUnread is Takeover by a taker that reads nothing the running node
// sends until read is run: one stopped, as a descheduled process is. Its
// connection's buffers are sized as a taker's.
func TakeoverUnread(ctx context.Context, path string) (taking *Taking, read func(), err error) {
	conn, err := new(net.Dialer).DialContext(ctx, "unix", path)
	if err != nil {
		return nil, nil, err
	}
	taking, err = receiveOffer(conn.(*net.UnixConn))
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return taking, taking.receive, nil
}

// Queued is the state of the queue under key: how many datagrams it holds, and
// whether it has ended and was handed.
func (t *Taking) Queued(key string) (datagrams int, ended, handed bool) {
	q := t.queues[key]
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.items), q.done, q.handed
}

// ReadAgain lets this process read its sockets again after End stopped its
// reads or a stall paused them: a test's running node and taker are one process.
func ReadAgain() {
	ceasedReading.Store(false)
	resumeReading()
}
