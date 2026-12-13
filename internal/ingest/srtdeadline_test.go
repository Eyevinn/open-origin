package ingest

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The SRT door's three connection deadlines (#285): idleTimeout is gosrt's
// peer-idle timeout, and readHeaderTimeout and readTimeout are this package's
// own bounds on the wait for a payload.
//
// The two kinds are tested against two different peers, because they end two
// different faults. A peer whose path has gone sends nothing at all, which only
// a relay that stops forwarding can produce on loopback. A peer that is alive
// but has no media is what a plain gosrt caller that never writes already is:
// its acknowledgements reset the peer-idle timeout indefinitely, which is why
// the payload bounds exist.

// srtDeadlineBound is the deadline under test, and srtDeadlineCeiling the
// longest a test waits for it: well under gosrt's own five-second peer-idle
// timeout, which is what an unapplied IdleTimeout looks like, and under any
// payload bound that was never armed, which is forever.
const (
	srtDeadlineBound   = 400 * time.Millisecond
	srtDeadlineCeiling = 3 * time.Second
)

// udpRelay forwards datagrams between one SRT peer and the door until it is
// cut, after which it drops everything in both directions: the path going away
// with both processes still alive.
type udpRelay struct {
	front, back *net.UDPConn
	peer        atomic.Pointer[net.UDPAddr]
	cut         atomic.Bool
}

func newUDPRelay(t *testing.T, target string) *udpRelay {
	t.Helper()
	front, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("binding the relay: %v", err)
	}
	door, err := net.ResolveUDPAddr("udp4", target)
	if err != nil {
		t.Fatalf("resolving the door: %v", err)
	}
	back, err := net.DialUDP("udp4", nil, door)
	if err != nil {
		t.Fatalf("dialling the door from the relay: %v", err)
	}
	r := &udpRelay{front: front, back: back}
	t.Cleanup(func() { _ = front.Close(); _ = back.Close() })

	go func() {
		buffer := make([]byte, 2048)
		for {
			n, from, err := front.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			r.peer.Store(from)
			if !r.cut.Load() {
				_, _ = back.Write(buffer[:n])
			}
		}
	}()
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, err := back.Read(buffer)
			if err != nil {
				return
			}
			if peer := r.peer.Load(); peer != nil && !r.cut.Load() {
				_, _ = front.WriteToUDP(buffer[:n], peer)
			}
		}
	}()
	return r
}

// A peer that goes silent is dropped at the door's idleTimeout and not at
// gosrt's own five seconds. The read is on the admitted connection itself,
// beneath the reader, so no payload bound of this package's can be what ends it.
func TestTheSRTDoorsIdleTimeoutIsThePeerIdleTimeoutItsConnectionsGet(t *testing.T) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.IdleTimeout = srtDeadlineBound })
	arriving := rig.register(t, "ladder/hi")
	relay := newUDPRelay(t, rig.door.Addr())

	config := srt.DefaultConfig()
	config.StreamId = "ladder/hi"
	peer, err := srt.Dial("srt", relay.front.LocalAddr().String(), config)
	if err != nil {
		t.Fatalf("dialling the door through the relay: %v", err)
	}
	t.Cleanup(func() { _ = peer.Close() })

	var taken srtConnection
	select {
	case taken = <-arriving:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the connection never reached the registered input")
	}
	t.Cleanup(func() { _ = taken.conn.Close() })

	relay.cut.Store(true)
	began := time.Now()
	ended := make(chan error, 1)
	go func() {
		_, err := taken.conn.ReadPacket()
		ended <- err
	}()
	select {
	case <-ended:
		t.Logf("the silent peer was dropped %s after its path was cut", time.Since(began))
	case <-time.After(srtDeadlineCeiling):
		t.Fatalf("a peer silent for %s is still connected with a %s idleTimeout; gosrt's own "+
			"default is five seconds, which is what an unapplied option looks like",
			srtDeadlineCeiling, srtDeadlineBound)
	}
}

// srtDeadlineSource starts a listener-mode input on a rig whose door has the
// given payload bounds, on a channel whose lossTimeout is lossTimeout, and
// returns its events and a connected peer. A nil read is a door that wrote no
// readTimeout.
func srtDeadlineSource(t *testing.T, header time.Duration, read *time.Duration, lossTimeout time.Duration) (
	<-chan api.SourceEvent, srt.Conn,
) {
	t.Helper()
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.ReadHeaderTimeout, o.ReadTimeout = header, read })
	restore := InstallSRT(&SRTSettings{Door: rig.door})
	t.Cleanup(func() { InstallSRT(restore) })

	source := Composite(CompositeOptions{
		Channel:   "ladder",
		Clock:     timing.NewScriptedClock(srtEpoch),
		Heartbeat: time.Hour,
		Inputs: []InputSpec{{
			Name:      "hi",
			Address:   Address{Transport: TransportSRT, Mode: SRTModeListener, StreamID: "ladder/hi"},
			Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
			Timescale: SourceTimescale(TransportSRT),
		}},
		Redundancy: Redundancy{Loss: loss.Policy{LossTimeout: lossTimeout}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	units, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting an SRT listener-mode source: %v", err)
	}
	go func() {
		for range units {
		}
	}()

	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		peer, err := rig.dial("ladder/hi", "")
		if err == nil {
			t.Cleanup(func() { _ = peer.Close() })
			awaitEvent(t, events, api.SourceConnected)
			return events, peer
		}
		if time.Now().After(deadline) {
			t.Fatalf("the branch never registered its route: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// awaitLoss waits at most srtDeadlineCeiling for a SourceLost and returns it.
func awaitLoss(t *testing.T, events <-chan api.SourceEvent, why string) api.SourceEvent {
	t.Helper()
	timeout := time.After(srtDeadlineCeiling)
	for {
		select {
		case event := <-events:
			if event.Kind == api.SourceLost {
				return event
			}
		case <-timeout:
			t.Fatalf("no SourceLost within %s: %s", srtDeadlineCeiling, why)
		}
	}
}

// A peer that connects and never delivers a payload is ended at the door's
// readHeaderTimeout. readTimeout is off, so the header bound is the only clock:
// the peer's own acknowledgements keep gosrt's peer-idle timeout from ever
// firing, which is the stalled-capture encoder this bound is for.
func TestAnSRTPeerThatNeverDeliversAPayloadIsEndedAtReadHeaderTimeout(t *testing.T) {
	events, _ := srtDeadlineSource(t, srtDeadlineBound, new(time.Duration), 0)

	lost := awaitLoss(t, events, "a peer that sends nothing outlived the door's readHeaderTimeout")
	if lost.Err == nil || !strings.Contains(lost.Err.Error(), "readHeaderTimeout") {
		t.Errorf("the loss is %v; it must name the door's readHeaderTimeout", lost.Err)
	}
}

// A peer that keeps delivering is never cut, however long it keeps going, and
// one that stops is ended at readTimeout — re-armed per message, and taking over
// from the header bound after the first. The header bound is set far above the
// ceiling, so a reader that never switched to readTimeout would not end the
// silence either.
func TestAnSRTPeerIsEndedAtReadTimeoutOnlyOnceItStopsDelivering(t *testing.T) {
	read := srtDeadlineBound
	events, peer := srtDeadlineSource(t, time.Minute, &read, 0)

	// Null packets: a whole transport-stream payload the demux reads and
	// discards, sent for several times the bound.
	payload := make([]byte, 7*demux.PacketSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		copy(payload[off:], []byte{0x47, 0x1f, 0xff, 0x10})
	}
	for sending := time.Now().Add(4 * srtDeadlineBound); time.Now().Before(sending); {
		if _, err := peer.Write(payload); err != nil {
			t.Fatalf("writing a payload: %v", err)
		}
		select {
		case event := <-events:
			if event.Kind == api.SourceLost {
				t.Fatalf("a peer delivering every 50ms was cut by a %s readTimeout: %v",
					srtDeadlineBound, event.Err)
			}
		case <-time.After(50 * time.Millisecond):
		}
	}

	lost := awaitLoss(t, events, "a peer that stopped delivering outlived the door's readTimeout")
	if lost.Err == nil || !strings.Contains(lost.Err.Error(), "readTimeout") ||
		strings.Contains(lost.Err.Error(), "readHeaderTimeout") {
		t.Errorf("the loss is %v; it must name the door's readTimeout", lost.Err)
	}
}

// A door that writes no readTimeout ends a peer that stopped delivering at the
// lossTimeout of the channel its route admits it to (#2677 row 11), so a live
// stack with no payload is cut when its channel declares the input lost. The
// header bound is a minute, so only the route's read bound can end it.
func TestAnSRTPeerIsEndedAtItsChannelsLossTimeoutWhenTheDoorWritesNoReadTimeout(t *testing.T) {
	events, peer := srtDeadlineSource(t, time.Minute, nil, srtDeadlineBound)
	if _, err := peer.Write(nullPayload()); err != nil {
		t.Fatalf("writing a payload: %v", err)
	}

	lost := awaitLoss(t, events, "a peer that stopped delivering outlived its channel's lossTimeout")
	if lost.Err == nil || !strings.Contains(lost.Err.Error(), "its channel's lossTimeout") {
		t.Errorf("the loss is %v; it must name its channel's lossTimeout, the bound that ended it", lost.Err)
	}
}

// A door that writes "0s" keeps the payload clock off whatever its channels'
// lossTimeout: the override wins over the route's bound (#2677 row 11).
func TestAnSRTDoorsZeroReadTimeoutOverridesItsChannelsLossTimeout(t *testing.T) {
	events, peer := srtDeadlineSource(t, time.Minute, new(time.Duration), srtDeadlineBound)
	if _, err := peer.Write(nullPayload()); err != nil {
		t.Fatalf("writing a payload: %v", err)
	}
	select {
	case event := <-events:
		if event.Kind == api.SourceLost {
			t.Fatalf("a door with readTimeout \"0s\" cut a peer at its channel's %s lossTimeout: %v",
				srtDeadlineBound, event.Err)
		}
	case <-time.After(4 * srtDeadlineBound):
	}
}

// nullPayload is a whole transport-stream payload of null packets, which the
// demux reads and discards.
func nullPayload() []byte {
	payload := make([]byte, 7*demux.PacketSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		copy(payload[off:], []byte{0x47, 0x1f, 0xff, 0x10})
	}
	return payload
}
