package handoff

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// What a datagram socket's reader asks of a takeover (internal/ingest's
// datagramSocket is the one there is). The reader brackets each read of the
// socket with StartRead and EndRead, passes on what it read with Forward in
// between, and waits while Halted says so; a taker's reader takes the socket's
// Queue ahead of the socket itself.

// reading is held for reading by each socket read with what it forwards, so
// End sends 'E' only once no read is under way.
var reading sync.RWMutex

// StartRead begins one read of a datagram socket, which EndRead ends, or says
// what to wait on before asking again (Halted): the read has not begun then and
// is not to be ended. What the read forwards (Forward), it forwards before
// EndRead, so End's 'E' comes after it.
func StartRead() (wait <-chan struct{}) {
	reading.RLock()
	if wait := Halted(); wait != nil {
		reading.RUnlock()
		return wait
	}
	return nil
}

// EndRead ends a read StartRead began.
func EndRead() { reading.RUnlock() }

// Forward sends one datagram read under key to the taker, never waiting on it
// (send).
func Forward(key string, stamp time.Time, payload []byte) {
	h := forwardingTo.Load()
	if h == nil {
		return
	}
	frame := datagramFrame(key, stamp, payload)
	h.write.Lock()
	defer h.write.Unlock()
	if forwardingTo.Load() != h {
		return
	}
	_ = h.send(frame)
}

// paused, while set, is closed once this node's socket reads, paused for a
// taker that stopped reading after the seal, may go on (dev-2314).
var paused atomic.Pointer[chan struct{}]

// pauseReading stops this node's socket reads until resumeReading: each read
// under way finishes, and one blocked on an empty socket is woken. sockets is
// held across both, so a resumeReading between them cannot leave the
// deadlines past with the reads not paused.
func pauseReading() {
	wait := make(chan struct{})
	sockets.Lock()
	defer sockets.Unlock()
	if paused.CompareAndSwap(nil, &wait) {
		pastDeadlines()
	}
}

// resumeReading lets the reads pauseReading stopped go on, and says whether
// they were paused.
func resumeReading() bool {
	wait := paused.Swap(nil)
	if wait == nil {
		return false
	}
	sockets.Lock()
	for _, conn := range sockets.bound {
		_ = conn.SetReadDeadline(time.Time{})
	}
	sockets.Unlock()
	close(*wait)
	return true
}

// wakeReads wakes every read blocked on an empty socket, by a read deadline
// already past.
func wakeReads() {
	sockets.Lock()
	defer sockets.Unlock()
	pastDeadlines()
}

// pastDeadlines sets every bound socket's read deadline in the past, sockets
// held.
func pastDeadlines() {
	for _, conn := range sockets.bound {
		_ = conn.SetReadDeadline(time.Unix(1, 0))
	}
}

// never is a wait that never ends: the reads' once this node has stopped
// reading for its taker.
var never = make(chan struct{})

// Halted is nil while this node reads its sockets, and what a read waits on
// otherwise: never once End stopped the reads, and the resumption while a
// stall after the seal paused them.
func Halted() <-chan struct{} {
	if ceasedReading.Load() {
		return never
	}
	if wait := paused.Load(); wait != nil {
		return *wait
	}
	return nil
}

// ceasedReading is whether End has stopped this process's socket reads: for
// good, since the sockets are the taker's from then on.
var ceasedReading atomic.Bool

// Queue is a socket's forwarded datagrams, read ahead of the socket: open
// while the running node forwards, then ended, handed when the socket is this
// process's to read and not when it never will be.
type Queue struct {
	mu     sync.Mutex
	items  []Datagram
	done   bool
	handed bool
	more   chan struct{}
}

func newQueue() *Queue { return &Queue{more: make(chan struct{})} }

func (q *Queue) push(d Datagram) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.done {
		return
	}
	q.items = append(q.items, d)
	close(q.more)
	q.more = make(chan struct{})
}

func (q *Queue) end(handed bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.done {
		return
	}
	q.done, q.handed = true, handed
	close(q.more)
}

// QueueState is what Queue.Next found.
type QueueState int

const (
	QueueGot     QueueState = iota // a datagram
	QueueHanded                    // empty and ended: read the socket
	QueueStopped                   // ended unhanded, or ctx done: read nothing
)

// Next takes the oldest datagram, waiting for one while the queue is open.
func (q *Queue) Next(ctx context.Context) (Datagram, QueueState) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			d := q.items[0]
			q.items = q.items[1:]
			q.mu.Unlock()
			return d, QueueGot
		}
		if q.done {
			handed := q.handed
			q.mu.Unlock()
			if handed {
				return Datagram{}, QueueHanded
			}
			return Datagram{}, QueueStopped
		}
		more := q.more
		q.mu.Unlock()
		select {
		case <-more:
		case <-ctx.Done():
			return Datagram{}, QueueStopped
		}
	}
}

// Front is the oldest datagram queued, and whether the socket is the reader's
// to read once the queue is empty.
func (q *Queue) Front() (Datagram, bool, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) > 0 {
		return q.items[0], true, false
	}
	return Datagram{}, false, q.done && q.handed
}
