package ingest

import (
	"errors"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// The eRTMP door's two deadlines beside its idle one (dev-285): readHeaderTimeout
// bounds the handshake, connect, publish and routing decision, and writeTimeout
// bounds each write once the publish is handed over.

// A peer that connects and never starts the handshake is closed at the door's
// readHeaderTimeout. Without it the connection holds a door slot for as long as
// the peer does: the idle deadline is armed only once the routing pair is known.
func TestAnRTMPPeerThatNeverHandshakesIsClosedAtReadHeaderTimeout(t *testing.T) {
	const header = 300 * time.Millisecond
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse", readHeaderTimeout: header,
		tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
	})

	// The door arms the deadline at accept, which can land before Dial returns, so
	// the clock starts before Dial: the wait can then only be longer than the
	// deadline, never shorter by the accept-to-return gap (dev-872).
	began := time.Now()
	conn, err := net.Dial("tcp", rig.listener.Addr().String())
	if err != nil {
		t.Fatalf("connecting to the door: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// No ceiling but the test's own deadline (dev-1433): nothing else on this door
	// closes a peer before routing, so a build without the deadline fails here.
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a silent peer is still connected after %s with a %s readHeaderTimeout",
			time.Since(began), header)
	}
	if waited := time.Since(began); waited < header {
		t.Errorf("the door closed a silent peer after %s, before its %s readHeaderTimeout", waited, header)
	}
}

// Every write the door makes once the publish is handed over is under its
// writeTimeout, armed on the socket immediately before the write.
//
// This asserts the deadline on the socket and not a write that blocks: the
// door's writes after the handover are a status reply and an acknowledgement per
// window, and loopback buffers far more than either, so no unit test can make
// one of them block on demand. That a deadline armed on a net.Conn ends a
// blocked write is the net package's contract, not this door's.
func TestEveryRTMPWriteAfterTheHandoverIsUnderTheDoorsWriteTimeout(t *testing.T) {
	const write = 7 * time.Second
	recorder := &writeDeadlines{}
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse", writeTimeout: write,
		tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		wrap:   func(l net.Listener) net.Listener { recorder.Listener = l; return recorder },
	})

	publishERTMPAndFreeze(t, rig.listener.Addr(), "live", "the-key")
	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()
	drainERTMP(t, open, 5)

	armed := recorder.armed()
	if len(armed) == 0 {
		t.Fatal("the door wrote its publish reply with no write deadline on the socket")
	}
	for _, remaining := range armed {
		if remaining <= write-time.Second || remaining > write {
			t.Errorf("a write deadline was armed %s ahead, want the door's %s writeTimeout", remaining, write)
		}
	}
}

// writeDeadlines is a listener whose connections record every write deadline
// the door arms on them, as the time remaining when it was armed.
type writeDeadlines struct {
	net.Listener
	mu        sync.Mutex
	remaining []time.Duration
}

func (l *writeDeadlines) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &writeDeadlineConn{Conn: conn, record: l}, nil
}

func (l *writeDeadlines) armed() []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]time.Duration(nil), l.remaining...)
}

type writeDeadlineConn struct {
	net.Conn
	record *writeDeadlines
}

func (c *writeDeadlineConn) SetWriteDeadline(deadline time.Time) error {
	c.record.mu.Lock()
	c.record.remaining = append(c.record.remaining, time.Until(deadline))
	c.record.mu.Unlock()
	return c.Conn.SetWriteDeadline(deadline)
}
