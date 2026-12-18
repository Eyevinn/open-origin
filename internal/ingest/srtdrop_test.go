package ingest

import (
	"context"
	"encoding/binary"
	"net"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// holeRelay forwards datagrams between one SRT peer and the door, except every
// copy of one data packet from the peer: the original and each retransmission a
// NAK asks for. The packet is named by its place among the peer's data packets,
// counted from its first, so the hole is never recovered and TSBPD has to skip
// it once the packet after it is due (TLPKTDROP, #2239).
type holeRelay struct {
	front, back *net.UDPConn
	peer        atomic.Pointer[net.UDPAddr]

	// withheld counts the copies of the hole's packet the relay did not forward.
	withheld atomic.Int64
}

func newHoleRelay(t *testing.T, target string, hole uint32) *holeRelay {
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
	r := &holeRelay{front: front, back: back}
	t.Cleanup(func() { _ = front.Close(); _ = back.Close() })

	go func() {
		buffer := make([]byte, 2048)
		var first uint32
		seen := false
		for {
			n, from, err := front.ReadFromUDP(buffer)
			if err != nil {
				return
			}
			r.peer.Store(from)
			// A data packet has the header's top bit clear and its sequence
			// number in the rest of the first word (SRT's packet header).
			if n >= 4 && buffer[0]&0x80 == 0 {
				sequence := binary.BigEndian.Uint32(buffer) & 0x7fffffff
				if !seen {
					first, seen = sequence, true
				}
				if sequence == (first+hole)&0x7fffffff {
					r.withheld.Add(1)
					continue
				}
			}
			_, _ = back.Write(buffer[:n])
		}
	}()
	go func() {
		buffer := make([]byte, 2048)
		for {
			n, err := back.Read(buffer)
			if err != nil {
				return
			}
			if peer := r.peer.Load(); peer != nil {
				_, _ = front.WriteToUDP(buffer[:n], peer)
			}
		}
	}()
	return r
}

// TestAPacketTSBPDSkippedIsTheConnectionsDropAndTheReadersGap is MON-17's drop
// count against a real gosrt receiver (#2239, user 2026-11-19): one packet the
// sender sent and retransmitted, none of which arrived, is skipped by TSBPD,
// and that skip is what the connection's Dropped reads, the same gap the reader
// reports on the ingest-demux edge. gosrt's PktRecvDrop does not move for it:
// it counts copies that arrived late or twice, and none of this hole's did.
func TestAPacketTSBPDSkippedIsTheConnectionsDropAndTheReadersGap(t *testing.T) {
	t.Parallel()

	const (
		messages = 30
		hole     = 10 // mid-stream, so the reader has seeded its count before it
	)
	rig := newSRTRig(t, nil)
	arriving := rig.register(t, "ladder/hi")
	relay := newHoleRelay(t, rig.door.Addr(), hole)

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
	counting := &countingReport{}
	reader := &srtReader{
		conn:   taken.conn,
		peer:   taken.peer,
		buffer: make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock:  timing.NewScriptedClock(srtEpoch),
		report: report{to: counting},
		input:  "hi",
		edge:   "ingest-demux",
		// A read that never comes fails the test rather than hanging it.
		read: srtDeadlineCeiling,
	}
	t.Cleanup(func() { _ = reader.Close() })

	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		payload[off] = 0x47
	}
	sent := make(chan error, 1)
	go func() {
		for range messages {
			if _, err := peer.Write(payload); err != nil {
				sent <- err
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
		sent <- nil
	}()

	for i := range messages - 1 {
		if _, _, err := reader.ReadDatagram(context.Background()); err != nil {
			t.Fatalf("read %d of the %d messages that arrive: %v", i, messages-1, err)
		}
	}
	if err := <-sent; err != nil {
		t.Fatalf("the peer's write: %v", err)
	}

	var raw srt.Statistics
	taken.conn.Stats(&raw)
	t.Logf("relay withheld %d copies of the hole; gosrt PktRecvLost=%d PktRecvDrop=%d PktRecvLoss=%d",
		relay.withheld.Load(), raw.Accumulated.PktRecvLost, raw.Accumulated.PktRecvDrop, raw.Accumulated.PktRecvLoss)

	if got := counting.dropped["ingest-demux"]; got != 1 {
		t.Fatalf("the reader reported %d dropped units on ingest-demux, want the 1 packet TSBPD skipped", got)
	}
	stats := reader.stats()
	if stats.Dropped != 1 {
		t.Errorf("stats().Dropped = %d, want 1: the packet TSBPD skipped, the gap the reader reported", stats.Dropped)
	}
	if stats.Lost < stats.Dropped {
		t.Errorf("stats().Lost = %d, under Dropped's %d: a packet given up on was first found missing",
			stats.Lost, stats.Dropped)
	}
}
