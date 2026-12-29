//go:build live

package live

import (
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestCuttingALegUnderARunningFeedOnlyDropsDatagrams is dev-429's reading of the
// rig itself: what reaches a node's input when a scenario cuts and restores the
// leg the audio rides on.
//
// dev-84's audio collapsed on one sub-frame step, and PR dev-85 left the harness's
// own cutLeg → reclaimUDP → startTap hand-over as the unconvicted suspect for
// where that step came from. This test drives exactly those three, unchanged,
// between a sender playing the committed capture into the hi leg's relay port
// and a socket standing where the node's hi input would be, and needs no node:
// the question is what the rig forwards, so the forwarded datagrams are the
// whole of the evidence.
//
// Two things are asserted, and the second follows from the first. Every datagram
// forwarded is one the feed sent, byte for byte, in the order it was sent and at
// most once: the path can drop and can do nothing else. And the forwarded bytes,
// demuxed, give an audio track no step shorter than one AAC frame and no decode
// time the uncut capture lacks. Dropping units from one encoder's clock can only
// lengthen a step, so a sub-frame step would need a replayed, reordered or
// rewritten datagram, which the first assertion is there to catch.
//
// The cut lands at a different datagram every cycle and is held for a different
// span, the zero hold being restoreLeg straight after cutLeg: the closest a
// cycle comes to handing the reclaimed socket back mid-burst. The drop is then
// swept over every datagram of the capture without the rig.
func TestCuttingALegUnderARunningFeedOnlyDropsDatagrams(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../channel/testdata/capture.ts")
	if err != nil {
		t.Fatalf("reading the capture: %v", err)
	}
	// ffmpeg's udp:// output sends seven transport packets per datagram
	// (pkt_size=1316), which is what startFeedWithSizes asks it for. Each one
	// here carries an eighth, a null packet numbering it: the capture repeats
	// whole datagrams byte for byte, so without a number the order could not be
	// read off the bytes, and a null packet is the one thing a demux must ignore.
	const datagramSize = 7 * demux.PacketSize
	var datagrams [][]byte
	for at := 0; at < len(raw); at += datagramSize {
		datagram := append([]byte(nil), raw[at:min(at+datagramSize, len(raw))]...)
		numbered := make([]byte, demux.PacketSize)
		numbered[0], numbered[1], numbered[2], numbered[3] = 0x47, 0x1f, 0xff, 0x10
		binary.BigEndian.PutUint32(numbered[4:], uint32(len(datagrams)))
		datagrams = append(datagrams, append(datagram, numbered...))
	}
	sentAs := func(datagram []byte) (int, bool) {
		if len(datagram) < 2*demux.PacketSize {
			return 0, false
		}
		index := int(binary.BigEndian.Uint32(datagram[len(datagram)-demux.PacketSize+4:]))
		return index, index < len(datagrams) && bytes.Equal(datagram, datagrams[index])
	}
	uncut := map[int64]bool{}
	uncutAudio := audioDecodeTimes(t, datagrams, nil)
	for _, dts := range uncutAudio {
		uncut[dts] = true
	}
	// One 1024-sample AAC frame at 48 kHz, in the 90 kHz clock a transport
	// stream counts in. Read off the capture rather than assumed, so the bound
	// below is the capture's own cadence.
	frame := uncutAudio[1] - uncutAudio[0]
	for i := 2; i < len(uncutAudio); i++ {
		if step := uncutAudio[i] - uncutAudio[i-1]; step != frame {
			t.Fatalf("the uncut capture's audio steps %d then %d at unit %d, so it has no one cadence to hold a cut against", frame, step, i)
		}
	}

	h := &Harness{t: t, reservation: reservePorts(t)}
	h.ports = h.reservation.ports
	t.Cleanup(func() {
		h.stopTaps()
		h.reservation.release()
	})
	// The node's hi input, as the reservation holds it until a node would be
	// handed it.
	node := h.reservation.takeUDP(h.ports.Hi)
	if node == nil {
		t.Fatal("the reservation is not holding the hi input port")
	}
	defer func() { _ = node.Close() }()
	var mu sync.Mutex
	var received [][]byte
	var arrivals []time.Time
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, _, err := node.ReadFromUDP(buf)
			if err != nil {
				return
			}
			at := time.Now()
			mu.Lock()
			received = append(received, append([]byte(nil), buf[:n]...))
			arrivals = append(arrivals, at)
			mu.Unlock()
		}
	}()
	if err := h.startTaps(); err != nil {
		t.Fatal(err)
	}
	feed, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: h.ports.RelayHi})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = feed.Close() }()

	holds := []time.Duration{0, 3 * time.Millisecond, 20 * time.Millisecond}
	cycles, audioLost := 12, 0
	for cycle := range cycles {
		mu.Lock()
		received, arrivals = nil, nil
		mu.Unlock()
		cutAt := 100 + cycle*47
		hold := holds[cycle%len(holds)]

		reached := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			for i, datagram := range datagrams {
				_, _ = feed.Write(datagram)
				if i == cutAt {
					close(reached)
				}
				time.Sleep(200 * time.Microsecond)
			}
		}()
		<-reached
		h.cutLeg("hi")
		time.Sleep(hold)
		h.restoreLeg("hi")
		<-done
		quietFor(&mu, &received, 300*time.Millisecond)

		mu.Lock()
		got, at := received, arrivals
		mu.Unlock()
		previous, gaps := -1, 0
		for i, datagram := range got {
			index, known := sentAs(datagram)
			if !known {
				t.Errorf("cycle %d: datagram %d forwarded is not one the feed sent", cycle, i)
				continue
			}
			if index <= previous {
				t.Errorf("cycle %d: the feed's datagram %d was forwarded after its datagram %d", cycle, index, previous)
			}
			if index > previous+1 {
				gaps++
			}
			previous = index
		}
		dropped := len(datagrams) - len(got)

		audio := audioDecodeTimes(t, got, at)
		for i, dts := range audio {
			if !uncut[dts] {
				t.Errorf("cycle %d: audio unit %d decodes at %d, which the uncut capture never does", cycle, i, dts)
			}
			if i > 0 && dts-audio[i-1] < frame {
				t.Errorf("cycle %d: audio steps %d ticks from unit %d to %d, under one frame of %d", cycle, dts-audio[i-1], i-1, i, frame)
			}
		}
		audioLost += len(uncutAudio) - len(audio)
		t.Logf("cycle %d: cut at datagram %d held %s: %d of %d datagrams dropped in %d run(s), %d of %d audio units lost",
			cycle, cutAt, hold, dropped, len(datagrams), gaps, len(uncutAudio)-len(audio), len(uncutAudio))
	}
	if audioLost == 0 {
		t.Errorf("no cut in %d cycles cost an audio unit, so none of them tested a cut through the audio", cycles)
	}

	// The cycles above land where the scheduler puts them. Having established
	// that a cut only drops, every place a drop could start is then read without
	// the rig: each datagram in turn, for a drop of one datagram and for one of
	// sixty-two, which is longer than the capture's longest audio PES packet
	// spans on the wire (424 transport packets, sixty-one datagrams).
	for _, length := range []int{1, 62} {
		for from := range datagrams {
			kept := append(append([][]byte(nil), datagrams[:from]...), datagrams[min(from+length, len(datagrams)):]...)
			audio := audioDecodeTimes(t, kept, nil)
			for i, dts := range audio {
				if !uncut[dts] || (i > 0 && dts-audio[i-1] < frame) {
					t.Fatalf("dropping %d datagram(s) from %d: audio unit %d decodes at %d after %d, one frame is %d", length, from, i, dts, audio[max(i-1, 0)], frame)
				}
			}
		}
	}
}

// audioDecodeTimes demuxes datagrams the way the node's hi input does and returns
// the audio track's decode times in order. arrivals, when given, stamps each
// datagram with the instant it was read, so the demux sees a cut as the gap in
// arrival it is.
func audioDecodeTimes(t *testing.T, datagrams [][]byte, arrivals []time.Time) []int64 {
	t.Helper()
	session, err := demux.New(demux.Options{Input: "hi", Tracks: []demux.TrackBinding{
		{ID: "v1080", Kind: demux.KindVideo}, {ID: "a-main", Kind: demux.KindAudio},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var units []api.MediaUnit
	start := time.Unix(0, 0)
	for i, datagram := range datagrams {
		arrival := start
		if arrivals != nil {
			arrival = arrivals[i]
		}
		for at := 0; at+demux.PacketSize <= len(datagram); at += demux.PacketSize {
			// A cut can leave half a PES packet, and the demux refusing the
			// packet that shows it is the node's documented response
			// (cutLeg's expectsWarning); it is counted there, not here.
			_ = session.Feed(datagram[at:at+demux.PacketSize], arrival, &units)
		}
	}
	_ = session.Flush(&units)
	var audio []int64
	for _, unit := range units {
		if unit.TrackID == "a-main" {
			audio = append(audio, unit.DTS)
		}
	}
	return audio
}

// quietFor returns once nothing has been appended to *got for idle.
func quietFor(mu *sync.Mutex, got *[][]byte, idle time.Duration) {
	last := -1
	for {
		time.Sleep(idle)
		mu.Lock()
		n := len(*got)
		mu.Unlock()
		if n == last {
			return
		}
		last = n
	}
}
