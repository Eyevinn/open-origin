package ingest

import (
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// These are dev-781's door mechanics under a rotated key, at unit level: what the
// composition root's tests (cmd/open-origin/keyrotation_test.go) cannot pin down,
// because a real peer does not stall its close or leave a connection queued on
// demand.

// stallingConn is a connection whose Close stalls until released, the way a TLS
// close_notify to a peer that has stopped reading waits out its write deadline.
type stallingConn struct {
	net.Conn
	entered, release chan struct{}
}

func newStallingConn(t *testing.T) (*stallingConn, net.Conn) {
	t.Helper()
	server, client := net.Pipe()
	c := &stallingConn{Conn: server, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(func() {
		select {
		case <-c.release:
		default:
			close(c.release)
		}
		_ = client.Close()
	})
	return c, client
}

func (c *stallingConn) Close() error {
	close(c.entered)
	<-c.release
	return c.Conn.Close()
}

// closedWithin reports whether the far end of a pipe sees its connection closed
// within bound.
func closedWithin(client net.Conn, bound time.Duration) bool {
	_ = client.SetReadDeadline(time.Now().Add(bound))
	_, err := client.Read(make([]byte, 1))
	var timeout net.Error
	return err != nil && (!errors.As(err, &timeout) || !timeout.Timeout())
}

// TestARotatedERTMPKeyHangsUpEachPublishOnItsOwn: one publish whose close
// stalls (a TLS close_notify to a peer that stopped reading waits up to its 5 s
// write deadline) must not hold every other rotated publish on air behind it.
func TestARotatedERTMPKeyHangsUpEachPublishOnItsOwn(t *testing.T) {
	old, rotated := []byte("the-leaked-door-key"), []byte("the-rotated-door-key")
	stalled, _ := newStallingConn(t)
	server, client := net.Pipe()
	t.Cleanup(func() { _ = client.Close() })

	first := ertmpRouteID{channel: "rotationstalls", input: "hi"}
	second := ertmpRouteID{channel: "rotationfollows", input: "hi"}
	for id, conn := range map[ertmpRouteID]net.Conn{first: stalled, second: server} {
		ertmpRoutes.mu.Lock()
		ertmpRoutes.routes[id] = &ertmpRoute{id: id, router: ertmpRoutes, arrivals: make(chan *ertmpPublisher, 1),
			held: &ertmpPublisher{conn: conn, admittedWith: CredentialDigest(old)}}
		ertmpRoutes.mu.Unlock()
		t.Cleanup(func() {
			ertmpRoutes.mu.Lock()
			delete(ertmpRoutes.routes, id)
			ertmpRoutes.mu.Unlock()
		})
	}

	CloseRotatedERTMP([]ERTMPKey{
		{Channel: first.channel, Input: first.input, Digest: CredentialDigest(rotated)},
		{Channel: second.channel, Input: second.input, Digest: CredentialDigest(rotated)},
	})
	select {
	case <-stalled.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the first rotated publish was never hung up")
	}
	if !closedWithin(client, time.Second) {
		t.Error("the second rotated publish is still on air while the first one's close stalls")
	}
}

// TestADeliveryHangsUpAStalePublishOutsideTheRouterLock: a publish cut by a
// rotation can still sit in its route's arrivals while the branch waits out its
// redial delay. A new publish that drains it must not hang it up under the
// router's lock, or an install's CloseRotatedERTMP and a resolve's RotatedERTMP
// wait on that close (dev-751).
func TestADeliveryHangsUpAStalePublishOutsideTheRouterLock(t *testing.T) {
	r := newERTMPRouter()
	id := ertmpRouteID{channel: "stale", input: "hi"}
	stalled, _ := newStallingConn(t)
	route := &ertmpRoute{id: id, router: r, arrivals: make(chan *ertmpPublisher, 1)}
	route.arrivals <- &ertmpPublisher{conn: stalled}
	r.routes[id] = route

	fresh, freshClient := net.Pipe()
	t.Cleanup(func() { _ = freshClient.Close(); _ = fresh.Close() })
	delivered := make(chan error, 1)
	go func() { delivered <- r.deliver(id, &ertmpPublisher{conn: fresh}, func() bool { return true }) }()
	select {
	case <-stalled.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the stale publish was never hung up")
	}

	// What an install's CloseRotatedERTMP and a resolve's RotatedERTMP ask of
	// the router, under its lock.
	locked := make(chan struct{})
	go func() {
		r.mu.Lock()
		_ = r.rotated(ERTMPKey{Channel: id.channel, Input: id.input})
		r.mu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(time.Second):
		t.Error("the router's lock is held while a stale publish's close stalls")
	}
	close(stalled.release)
	if err := <-delivered; err != nil {
		t.Errorf("the new publish was refused: %v", err)
	}
}

// TestARotatedSRTKeyFreesTheQueueForTheNewKeysDial: a session cut by a rotation
// can still be queued for a branch that has not come back round its redial
// loop. The new key's dial must take the queue rather than be refused behind
// it as a republish.
func TestARotatedSRTKeyFreesTheQueueForTheNewKeysDial(t *testing.T) {
	route := SRTRoute{Channel: "ladder", Input: "hi"}
	restore := InstallSRT(&SRTSettings{Passphrases: map[SRTRoute][]byte{route: []byte("the-leaked-srt-passphrase")}})
	t.Cleanup(func() { InstallSRT(restore) })
	rig := newSRTRig(t, nil)
	arriving := rig.register(t, "ladder/hi")

	leaked, err := rig.dial("ladder/hi", "the-leaked-srt-passphrase")
	if err != nil {
		t.Fatalf("the old key was refused: %v", err)
	}
	t.Cleanup(func() { _ = leaked.Close() })

	InstallSRT(&SRTSettings{Door: rig.door, Passphrases: map[SRTRoute][]byte{
		route: []byte("the-rotated-srt-passphrase"),
	}})
	rig.door.CloseRotated()
	rotated, err := rig.dial("ladder/hi", "the-rotated-srt-passphrase")
	if err != nil {
		t.Fatalf("the new key was refused: %v", err)
	}
	t.Cleanup(func() { _ = rotated.Close() })

	select {
	case taken := <-arriving:
		_ = taken.conn.Close()
		if port(taken.peer) != port(rotated.LocalAddr().String()) {
			t.Errorf("the input was handed %s, the cut session, and not the new key's dial from %s",
				taken.peer, rotated.LocalAddr())
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("nothing was handed to the input")
	}
}

// TestAnSRTKeyRotatedDuringAdmissionEndsTheSession (dev-1149): an install that
// swaps the key and sweeps between admit's read of the key and its locked
// handover finds no live session to cut, so the handover itself must see the
// new key, close the connection admitted on the old one and count it as the
// old key's next dial would be counted.
func TestAnSRTKeyRotatedDuringAdmissionEndsTheSession(t *testing.T) {
	route := SRTRoute{Channel: "ladder", Input: "hi"}
	restore := InstallSRT(&SRTSettings{Passphrases: map[SRTRoute][]byte{route: []byte("the-leaked-srt-passphrase")}})
	t.Cleanup(func() { InstallSRT(restore) })
	rig := newSRTRig(t, nil, func(door *SRTDoor) {
		// What the composition root's srtKeyring.install does, in its order.
		door.handover = func() {
			InstallSRT(&SRTSettings{Door: door, Passphrases: map[SRTRoute][]byte{
				route: []byte("the-rotated-srt-passphrase"),
			}})
			door.CloseRotated()
		}
	})
	arriving := rig.register(t, "ladder/hi")

	leaked, err := rig.dial("ladder/hi", "the-leaked-srt-passphrase")
	if err != nil {
		t.Fatalf("the old key was refused before the rotation: %v", err)
	}
	t.Cleanup(func() { _ = leaked.Close() })

	deadline := time.Now().Add(testsupport.WaitCap(t))
	for rig.report.count(TransportSRT, RefusedEncryption) == 0 {
		select {
		case taken := <-arriving:
			_ = taken.conn.Close()
			t.Fatal("the input was handed a session admitted on the rotated-out key")
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the session admitted on the rotated-out key was not counted as refused")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case taken := <-arriving:
		_ = taken.conn.Close()
		t.Error("the input was handed a session the door counted as refused")
	default:
	}
}

// TestAnERTMPKeyRotatedDuringTheHandoverRefusesThePublish (dev-1149): the same
// gap on eRTMP, between routeForKey and the router's handover. The publish is
// refused as the old key's next publish would be, under stream-key.
func TestAnERTMPKeyRotatedDuringTheHandoverRefusesThePublish(t *testing.T) {
	old, rotated := []byte("the-leaked-door-key"), []byte("the-rotated-door-key")
	table := func(key []byte) *[]ERTMPKey {
		keys := []ERTMPKey{{Channel: "one", Input: "main", App: "live", Key: key, Digest: CredentialDigest(key)}}
		return &keys
	}
	var keys atomic.Pointer[[]ERTMPKey]
	keys.Store(table(old))
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", republish: "refuse",
		keys: func() []ERTMPKey { return *keys.Load() },
		// The keyring's table swap. Its CloseRotatedERTMP would find nothing
		// held on this route yet, which is the gap.
		delivering: func() { keys.Store(table(rotated)) },
	})

	if err := publishERTMP(t, rig.listener.Addr(), "live", string(old), ertmpFeed{frames: 1, stepMS: 40}); err != nil {
		t.Logf("the publisher's own error, which is expected: %v", err)
	}

	want := "ertmp/" + RefusedStreamKey
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for !slices.Contains(rig.refusals.counted(), want) {
		rig.router.mu.Lock()
		held := rig.route.held
		rig.router.mu.Unlock()
		if held != nil {
			t.Fatal("the input holds a publish routed by the rotated-out key")
		}
		if time.Now().After(deadline) {
			t.Fatalf("the door counted %v, want %s", rig.refusals.counted(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func port(addr string) string {
	_, p, _ := net.SplitHostPort(addr)
	return p
}
