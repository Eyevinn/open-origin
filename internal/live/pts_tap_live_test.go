//go:build live

package live

import (
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// This file is a transparent relay-and-tap: it sits between the feed and the
// node, forwarding every UDP packet unmodified while parsing each transport
// packet's PES header for the first PTS on each track. It exists so
// repeat_live_test.go can measure real cross-leg PTS offsets across a node
// restart without the node ever seeing anything other than the same feed it
// would see directly — a passive sniffer on the wire could not sit inline with
// a restarted process reconnecting to a fixed port. mark/firstVideoAfter give a
// caller a "since I last checked" cursor rather than requiring it to replay the
// whole capture. TestFirstVideoAfterSkipsEarlierAudio and
// TestMediaPESPTSClassifiesVideoAndAudio are untagged-shaped unit tests kept in
// this `//go:build live` file because the tap type itself has no use outside a
// live scenario.

type udpPTSTap struct {
	conn   *net.UDPConn
	target *net.UDPAddr
	mu     sync.Mutex
	media  []mediaPESObservation
	done   chan struct{}

	// armed and returned are how a scenario timestamps "the input came back".
	// The next datagram this tap reads is stamped, once, and the stamp is taken
	// before the packet is parsed and before it is forwarded — so it is strictly
	// earlier than the instant the node under test can record as that media's
	// arrival, and a floor measured from it is the floor rather than less.
	//
	// A tap is armed from birth, because the tap restoreLeg puts back is itself
	// the return; armReturn is for the case where the tap never went away and the
	// encoder behind it did.
	armed    bool
	returned time.Time

	// edit, when set, is handed each datagram before it is forwarded and returns
	// what the node gets instead. cues_live_test.go sets it; every other lane's
	// tap forwards what it read.
	edit func(datagram []byte) []byte
}

// rewrite sets the tap's edit.
func (t *udpPTSTap) rewrite(edit func(datagram []byte) []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.edit = edit
}

type mediaPESObservation struct {
	Kind     string `json:"kind"`
	StreamID byte   `json:"streamID"`
	PTS90k   uint64 `json:"pts90k"`
}

// adoptUDPPTSTap starts a tap on a socket that is already bound, which is how
// the harness hands a leg its port: the reservation held that socket from the
// kernel `:0` that chose it, so no one else could be given the number in
// between. newUDPPTSTap is the bind-it-here path, left for restoreLeg, where
// cutLeg has already closed the socket and there is nothing to adopt.
func adoptUDPPTSTap(conn *net.UDPConn, targetPort int) *udpPTSTap {
	t := &udpPTSTap{conn: conn, target: &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: targetPort}, done: make(chan struct{}), armed: true}
	go t.run()
	return t
}

func newUDPPTSTap(listenPort, targetPort int) (*udpPTSTap, error) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: listenPort})
	if err != nil {
		return nil, err
	}
	return adoptUDPPTSTap(conn, targetPort), nil
}

func (t *udpPTSTap) run() {
	defer close(t.done)
	buf := make([]byte, 64<<10)
	for {
		n, _, err := t.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		read := time.Now()
		t.mu.Lock()
		if t.armed {
			t.returned, t.armed = read, false
		}
		edit := t.edit
		t.mu.Unlock()
		body := buf[:n]
		for at := 0; at+188 <= len(body); at += 188 {
			if observation, ok := mediaPESPTS(body[at : at+188]); ok {
				t.mu.Lock()
				t.media = append(t.media, observation)
				t.mu.Unlock()
			}
		}
		if edit != nil {
			body = edit(body)
		}
		_, _ = t.conn.WriteToUDP(body, t.target)
	}
}

func mediaPESPTS(packet []byte) (mediaPESObservation, bool) {
	if len(packet) != 188 || packet[0] != 0x47 || packet[1]&0x40 == 0 {
		return mediaPESObservation{}, false
	}
	at := 4
	control := packet[3] >> 4 & 3
	if control == 0 || control == 2 {
		return mediaPESObservation{}, false
	}
	if control == 3 {
		at += 1 + int(packet[4])
	}
	if at+14 > len(packet) || packet[at] != 0 || packet[at+1] != 0 || packet[at+2] != 1 || packet[at+7]&0x80 == 0 {
		return mediaPESObservation{}, false
	}
	streamID := packet[at+3]
	kind := ""
	if streamID >= 0xc0 && streamID <= 0xdf {
		kind = "audio"
	} else if streamID >= 0xe0 && streamID <= 0xef {
		kind = "video"
	} else {
		return mediaPESObservation{}, false
	}
	p := packet[at+9 : at+14]
	if p[0]&1 == 0 || p[2]&1 == 0 || p[4]&1 == 0 {
		return mediaPESObservation{}, false
	}
	pts := uint64(p[0]&0x0e)<<29 | uint64(p[1])<<22 | uint64(p[2]&0xfe)<<14 | uint64(p[3])<<7 | uint64(p[4]>>1)
	return mediaPESObservation{Kind: kind, StreamID: streamID, PTS90k: pts}, true
}

func (t *udpPTSTap) mark() int { t.mu.Lock(); defer t.mu.Unlock(); return len(t.media) }
func (t *udpPTSTap) firstVideoAfter(mark int) (mediaPESObservation, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if mark < 0 || mark >= len(t.media) {
		return mediaPESObservation{}, false
	}
	for _, observation := range t.media[mark:] {
		if observation.Kind == "video" {
			return observation, true
		}
	}
	return mediaPESObservation{}, false
}

// armReturn makes this tap forget any return it has already stamped and stamp
// the next datagram instead.
func (t *udpPTSTap) armReturn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.armed, t.returned = true, time.Time{}
}

// returnedAt is when this tap read the first datagram since it was armed.
func (t *udpPTSTap) returnedAt() (time.Time, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.returned, !t.returned.IsZero()
}
func (t *udpPTSTap) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return fmt.Sprintf("media=%v", t.media)
}
func (t *udpPTSTap) Close() {
	if t == nil {
		return
	}
	_ = t.conn.Close()
	<-t.done
}

func TestFirstVideoAfterSkipsEarlierAudio(t *testing.T) {
	t.Parallel()
	tap := &udpPTSTap{media: []mediaPESObservation{
		{Kind: "video", StreamID: 0xe0, PTS90k: 90},
		{Kind: "audio", StreamID: 0xc0, PTS90k: 180},
		{Kind: "video", StreamID: 0xe0, PTS90k: 270},
		{Kind: "audio", StreamID: 0xc0, PTS90k: 360},
	}}
	observation, ok := tap.firstVideoAfter(1)
	if !ok || observation.Kind != "video" || observation.StreamID != 0xe0 || observation.PTS90k != 270 {
		t.Fatalf("first video after earlier audio = %#v, %t; want video stream 0xe0 PTS 270", observation, ok)
	}
	if _, ok := tap.firstVideoAfter(3); ok {
		t.Fatal("firstVideoAfter returned audio when no video remained")
	}
	if _, ok := tap.firstVideoAfter(len(tap.media)); ok {
		t.Fatal("firstVideoAfter returned an observation at the end")
	}
}

func TestMediaPESPTSClassifiesVideoAndAudio(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		streamID byte
		kind     string
	}{{0xe0, "video"}, {0xc0, "audio"}} {
		packet := make([]byte, 188)
		packet[0], packet[1], packet[3] = 0x47, 0x40, 0x10
		copy(packet[4:], []byte{0, 0, 1, test.streamID, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1})
		observation, ok := mediaPESPTS(packet)
		if !ok || observation.Kind != test.kind || observation.PTS90k != 0 {
			t.Fatalf("stream id %#x parsed as %#v, %t; want %s PTS 0", test.streamID, observation, ok, test.kind)
		}
	}
}
