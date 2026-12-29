package ingest

import (
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"

	srt "github.com/datarhei/gosrt"
	"github.com/datarhei/gosrt/packet"
)

// A restarted channel's branch takes its SRT route over from a predecessor
// whose deregistration has not run yet (dev-495, the SRT door's half of dev-452). The
// hub cancels the old run before it starts the next, but the deregistration is a
// context.AfterFunc on a goroutine nothing waits for, so the new branch can
// register first. It used to be refused as a second input on the route: a
// spurious SourceLost, a redial a second later, and the encoder's connection in
// that window drained and closed.
//
// The predecessor's context holds its deregistration until the test fires it
// (ertmproute_test.go's heldContext), so the successor always finds the
// predecessor's entry still in the table with its owner ended, and the
// deregistration always runs after it. The table's four clauses are
// routetakeover_test.go's, on every door; what stays here is this door's own
// queue: the late deregistration closes the connections queued on its own
// route and leaves the restarted branch's alone.
func TestARestartedSRTBranchTakesItsRouteFromAPredecessorsLateDeregistration(t *testing.T) {
	rig := newSRTRig(t, nil)
	door := rig.door
	route := SRTRoute{Channel: "restarted", Input: "hi"}
	log := slog.New(slog.DiscardHandler)

	predecessorCtx := newHeldContext(t)
	if _, err := door.register(predecessorCtx, route, nil, 0, log); err != nil {
		t.Fatalf("registering the predecessor: %v", err)
	}
	// A connection that reached the predecessor and was never taken, which is
	// what tells the test the predecessor's deregistration has run: it closes
	// this.
	orphan := &srtCloseSignal{closed: make(chan struct{})}
	door.mu.Lock()
	door.routes[route].arriving <- srtConnection{conn: orphan}
	door.mu.Unlock()

	predecessorCtx.cancel()
	successorCtx := t.Context()
	arriving, err := door.register(successorCtx, route, nil, 0, log)
	if err != nil {
		t.Fatalf("the restarted branch could not register its route while its predecessor's "+
			"deregistration was pending: %v", err)
	}
	// One the successor has not taken yet, which the predecessor's drain must
	// leave alone.
	queued := &srtCloseSignal{closed: make(chan struct{})}
	door.mu.Lock()
	door.routes[route].arriving <- srtConnection{conn: queued}
	door.mu.Unlock()

	predecessorCtx.fire()
	select {
	case <-orphan.closed:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the predecessor's deregistration never ran: the connection queued on its route was not closed")
	}

	select {
	case got := <-arriving:
		if got.conn != queued {
			t.Error("the restarted branch's queue holds a connection it was never handed")
		}
	default:
		t.Fatal("the predecessor's drain took a connection queued for the restarted branch")
	}
	select {
	case <-queued.closed:
		t.Error("the predecessor's drain closed a connection queued for the restarted branch")
	default:
	}
}

// srtCloseSignal is a connection whose only behaviour is saying it was closed.
type srtCloseSignal struct {
	closed chan struct{}
}

func (c *srtCloseSignal) ReadPacket() (packet.Packet, error) { return packet.NewPacket(nil), nil }
func (c *srtCloseSignal) Stats(*srt.Statistics)              {}
func (c *srtCloseSignal) Close() error {
	select {
	case <-c.closed:
	default:
		close(c.closed)
	}
	return nil
}
