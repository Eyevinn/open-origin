package ingest

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/ingest/handoff"
	"github.com/Eyevinn/open-origin/internal/ingest/sockbuf"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-282: the join, and the per-packet sync check, each asserted where it is
// made.

// recordedJoin is one call a join made on its socket.
type recordedJoin struct {
	sourceSpecific bool
	iface          string
	group, source  string
}

type recordingJoiner struct{ joins []recordedJoin }

// nameOf is an interface's name, and empty for the nil that means the default
// route's.
func nameOf(ifi *net.Interface) string {
	if ifi == nil {
		return ""
	}
	return ifi.Name
}

func (r *recordingJoiner) JoinGroup(ifi *net.Interface, group net.Addr) error {
	r.joins = append(r.joins, recordedJoin{iface: nameOf(ifi), group: group.String()})
	return nil
}

func (r *recordingJoiner) JoinSourceSpecificGroup(ifi *net.Interface, group, source net.Addr) error {
	r.joins = append(r.joins, recordedJoin{
		sourceSpecific: true, iface: nameOf(ifi), group: group.String(), source: source.String(),
	})
	return nil
}

// TestAnAllowlistIsOneSourceSpecificJoinPerSourceOnTheDeclaredInterface is
// ING-3's two settings as the calls they become: an allowlist is a
// source-specific join per named source and never an any-source join, and every
// join is made on the interface the document named rather than the default
// route's.
func TestAnAllowlistIsOneSourceSpecificJoinPerSourceOnTheDeclaredInterface(t *testing.T) {
	loopback := loopbackInterface(t)
	group := net.ParseIP("239.1.2.3")

	for _, tc := range []struct {
		name  string
		allow []string
		want  []recordedJoin
	}{
		{"no allowlist", nil, []recordedJoin{
			{iface: loopback, group: "239.1.2.3:0"},
		}},
		{"two sources", []string{"10.0.0.4", "10.0.0.5"}, []recordedJoin{
			{sourceSpecific: true, iface: loopback, group: "239.1.2.3:0", source: "10.0.0.4:0"},
			{sourceSpecific: true, iface: loopback, group: "239.1.2.3:0", source: "10.0.0.5:0"},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			joiner := &recordingJoiner{}
			address := Address{
				Transport: TransportUDP, Host: group.String(), Port: 5000,
				Interface: loopback, AllowSources: tc.allow,
			}
			if err := join(joiner, group, address); err != nil {
				t.Fatalf("joining: %v", err)
			}
			if !slices.Equal(joiner.joins, tc.want) {
				t.Errorf("the join made %+v, want %+v", joiner.joins, tc.want)
			}
		})
	}
}

// loopbackInterface names this host's loopback interface: an interface that
// exists everywhere and is never the one a nil *net.Interface would name.
func loopbackInterface(t *testing.T) string {
	t.Helper()
	interfaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("listing interfaces: %v", err)
	}
	for _, each := range interfaces {
		if each.Flags&net.FlagLoopback != 0 {
			return each.Name
		}
	}
	t.Skip("this host has no loopback interface")
	return ""
}

// TestADatagramWithOneMisalignedPacketFeedsNothing is the sync check on every
// packet rather than on the first: seven packets, the third starting with 0x46,
// is one drop and not six packets fed around one bad one.
//
// What the first two packets carry is a PAT and a PMT announcing MPEG-2 video,
// because that is a packet the demuxer is observed to have read: it moves the
// door's unsupported-codec counter. The control sends the same datagram with the
// third packet repaired, so a counter that stays flat is about the check and not
// about the fixture.
func TestADatagramWithOneMisalignedPacketFeedsNothing(t *testing.T) {
	for _, tc := range []struct {
		name               string
		sync               byte
		drops, unsupported int
	}{
		{"packet three misaligned", 0x46, 1, 0},
		{"control: packet three aligned", 0x47, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &recordingReporter{}
			refusals := newRecordingDoor()
			b := &branch{
				input: InputSpec{
					Name:    "main",
					Address: Address{Transport: TransportUDP},
					Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
				},
				options:               CompositeOptions{Refusals: refusals, Edge: "ingest-demux"},
				report:                report{to: recorder},
				log:                   slog.New(slog.DiscardHandler),
				said:                  map[string]bool{},
				reportedFormatChanges: map[api.TrackID]int{},
			}
			session, err := demux.New(demux.Options{Input: "main", Tracks: b.input.Tracks})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}

			datagram := mpeg2VideoDatagram()
			for range 5 {
				datagram = append(datagram, nullPacket()...)
			}
			if len(datagram) != datagramSize {
				t.Fatalf("the fixture is %d bytes, want seven packets", len(datagram))
			}
			datagram[2*demux.PacketSize] = tc.sync

			var units []api.MediaUnit
			b.demuxDatagram(session, datagram, time.Unix(0, 0).UTC(), &units)

			recorder.mu.Lock()
			drops := recorder.drops["ingest-demux"]
			recorder.mu.Unlock()
			if drops != tc.drops {
				t.Errorf("the datagram counted %d drops, want %d", drops, tc.drops)
			}
			if got := refusals.count(TransportUDP, RefusedUnsupportedCodec); got != tc.unsupported {
				t.Errorf("the demuxer read the datagram's PMT %d times, want %d", got, tc.unsupported)
			}
		})
	}
}

// nullPacket is one stuffing packet, PID 0x1FFF.
func nullPacket() []byte {
	pkt := make([]byte, demux.PacketSize)
	pkt[0], pkt[1], pkt[2], pkt[3] = 0x47, 0x1F, 0xFF, 0x10
	return pkt
}

// TestAUnicastInputDropsAndCountsADatagramFromASourceItsAllowlistDoesNotName is
// dev-826 per transport, through the transport's own dial: a datagram from an
// address allowSources does not name is counted on the ts-ingest door edge,
// never on ingest-demux, which is demux faults only (dev-827), and never handed to
// the demuxer, and one from a named address is, whatever port the entry
// carries, because the comparison is on the address.
//
// Every datagram here comes from 127.0.0.1, the one loopback address every test
// host has, so the unlisted case names a documentation address (RFC 5737) and
// the listed case names the sender, with a port it does not send from.
func TestAUnicastInputDropsAndCountsADatagramFromASourceItsAllowlistDoesNotName(t *testing.T) {
	const sent = 3
	for _, transport := range []struct {
		name     string
		dial     func(context.Context, *branch) (session, error)
		datagram func(sequence uint16) []byte
	}{
		{TransportUDP, dialUDP, func(uint16) []byte { return nullPacket() }},
		{TransportRTP, dialRTP, func(sequence uint16) []byte { return rtpDatagram(sequence, nullPacket()) }},
	} {
		for _, tc := range []struct {
			name      string
			allow     []string
			delivered bool
		}{
			{"unlisted source", []string{"192.0.2.7"}, false},
			{"control: listed source", []string{"127.0.0.1:9"}, true},
		} {
			t.Run(transport.name+"/"+tc.name, func(t *testing.T) {
				recorder := &recordingReporter{}
				b := &branch{
					input: InputSpec{
						Name: "main",
						Address: Address{
							Transport: transport.name, Host: "127.0.0.1", Port: freePort(t),
							AllowSources: tc.allow,
						},
						Tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
					},
					options:               CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux"},
					report:                report{to: recorder},
					log:                   slog.New(slog.DiscardHandler),
					said:                  map[string]bool{},
					reportedFormatChanges: map[api.TrackID]int{},
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				s, err := transport.dial(ctx, b)
				if err != nil {
					t.Fatalf("dialing: %v", err)
				}
				reader := s.(*tsSession).reader
				defer func() { _ = reader.Close() }()

				read := make(chan []byte, sent)
				go func() {
					defer close(read)
					for {
						datagram, _, err := reader.ReadDatagram(ctx)
						if err != nil || datagram == nil {
							return
						}
						read <- datagram
					}
				}()

				sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
				if err != nil {
					t.Fatalf("dialing the input: %v", err)
				}
				defer func() { _ = sender.Close() }()
				for i := range sent {
					if _, err := sender.Write(transport.datagram(uint16(i + 1))); err != nil {
						t.Fatalf("sending: %v", err)
					}
				}

				wantDrops := sent
				if tc.delivered {
					wantDrops = 0
					select {
					case <-read:
					case <-time.After(testsupport.WaitCap(t)):
						t.Fatal("no datagram from a listed source reached the demuxer")
					}
				} else {
					for deadline := time.Now().Add(testsupport.WaitCap(t)); recorder.dropped(TSIngestEdge) < sent &&
						time.Now().Before(deadline); {
						time.Sleep(time.Millisecond)
					}
					cancel()
					for datagram := range read {
						t.Errorf("a %d-byte datagram from an unlisted source reached the demuxer", len(datagram))
					}
					// The read goroutine has returned, so the meter is ours to read.
					if got := meteredDatagrams(reader); got != 0 {
						t.Errorf("the arrival meter counted %d datagrams from an unlisted source, want none: "+
							"the filter must sit ahead of the meter (dev-797)", got)
					}
				}
				if got := recorder.dropped(TSIngestEdge); got != wantDrops {
					t.Errorf("ts-ingest counted %d drops, want %d", got, wantDrops)
				}
				if got := recorder.dropped("ingest-demux"); got != 0 {
					t.Errorf("ingest-demux counted %d drops, want none: it is demux faults only (dev-827)", got)
				}
			})
		}
	}
}

// meteredDatagrams is how many datagrams a reader's arrival meter has counted
// in its open window.
func meteredDatagrams(reader datagramReader) int {
	switch r := reader.(type) {
	case udpReader:
		return r.rate.packets
	case *rtpReader:
		return r.rate.packets
	}
	panic(fmt.Sprintf("no meter on a %T", reader))
}

// TestAMulticastInputDropsAUnicastDatagramFromASourceItsAllowlistDoesNotName is
// dev-826's multicast half. A multicast input binds the group's port on every
// interface before it joins (listen), so a unicast datagram sent to any of the
// host's addresses on that port reaches the socket past the kernel's
// source-specific join. The read compares it with the same list.
//
// The socket is dialSocket's, joined on the loopback interface. A host whose
// loopback refuses a source-specific join skips, naming the error.
func TestAMulticastInputDropsAUnicastDatagramFromASourceItsAllowlistDoesNotName(t *testing.T) {
	for _, tc := range []struct {
		name      string
		allow     []string
		delivered bool
	}{
		{"unlisted source", []string{"192.0.2.7"}, false},
		{"control: listed source", []string{"127.0.0.1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &recordingReporter{}
			b := &branch{
				input: InputSpec{Name: "main", Address: Address{
					Transport: TransportUDP, Host: "239.255.82.6", Port: freePort(t),
					Interface: loopbackInterface(t), AllowSources: tc.allow,
				}},
				options: CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux"},
				report:  report{to: recorder},
				log:     slog.New(slog.DiscardHandler), said: map[string]bool{},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			socket, err := dialSocket(ctx, b)
			if err != nil {
				t.Skipf("this host refuses a source-specific join on its loopback interface: %v", err)
			}
			defer func() { _ = socket.Close() }()
			reader := udpReader{socket}

			read := make(chan []byte, 1)
			go func() {
				defer close(read)
				if datagram, _, err := reader.ReadDatagram(ctx); err == nil && datagram != nil {
					read <- datagram
				}
			}()
			sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
			if err != nil {
				t.Fatalf("dialing the input: %v", err)
			}
			defer func() { _ = sender.Close() }()
			if _, err := sender.Write(nullPacket()); err != nil {
				t.Fatalf("sending: %v", err)
			}

			wantDrops := 0
			if tc.delivered {
				select {
				case <-read:
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("a datagram from a listed source never reached the demuxer")
				}
			} else {
				wantDrops = 1
				for deadline := time.Now().Add(testsupport.WaitCap(t)); recorder.dropped(TSIngestEdge) < 1 &&
					time.Now().Before(deadline); {
					time.Sleep(time.Millisecond)
				}
				cancel()
				for datagram := range read {
					t.Errorf("a %d-byte unicast datagram from an unlisted source reached the demuxer", len(datagram))
				}
				if got := meteredDatagrams(reader); got != 0 {
					t.Errorf("the arrival meter counted %d datagrams from an unlisted source, want none", got)
				}
			}
			if got := recorder.dropped(TSIngestEdge); got != wantDrops {
				t.Errorf("ts-ingest counted %d drops, want %d", got, wantDrops)
			}
			if got := recorder.dropped("ingest-demux"); got != 0 {
				t.Errorf("ingest-demux counted %d drops, want none: it is demux faults only (dev-827)", got)
			}
		})
	}
}

// TestBindingAUDPInputReportsTheBufferTheKernelGrantedItsSocket is ING-16's wiring
// (dev-2365): srtbuffer_test.go proves reportReceiveBuffer, and this proves
// dialSocket calls it, so the gauge's source is the socket's own read-back. The
// grant differs by OS (Linux doubles the request, darwin caps it), so the test
// asks for the kind, a non-zero grant equal to what the bound socket reads back,
// and no configured number.
func TestBindingAUDPInputReportsTheBufferTheKernelGrantedItsSocket(t *testing.T) {
	t.Parallel()
	recorder := &recordingReporter{}
	b := &branch{
		log: slog.New(slog.DiscardHandler), said: map[string]bool{},
		input: InputSpec{Name: "main", Address: Address{
			Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t),
		}},
		options: CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux"},
		report:  report{to: recorder},
	}
	socket, err := dialSocket(t.Context(), b)
	if err != nil {
		t.Fatalf("binding the input: %v", err)
	}
	defer func() { _ = socket.Close() }()

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	granted, ok := recorder.receiveBuffer["main"]
	if !ok || granted == 0 {
		t.Fatalf("binding input main reported a receive buffer of %v, want its granted size", recorder.receiveBuffer)
	}
	if readBack := sockbuf.ReadBack(socket.raw); granted != readBack {
		t.Errorf("binding reported %d bytes, but the bound socket reads back %d", granted, readBack)
	}
}

// grantReceiveBufferShort makes listen's ask record each size asked and ask
// the kernel for 64 KiB instead, under any host's cap, so a bound socket is
// granted less than sockbuf.UDP on every host and not only on one whose cap
// is under 4 MiB, as a stock Linux rmem_max is (dev-2787). It swaps a package
// variable, so a test that calls it does not run in parallel.
func grantReceiveBufferShort(t *testing.T) *[]int {
	t.Helper()
	asked, ask := &[]int{}, setReadBuffer
	setReadBuffer = func(conn *net.UDPConn, size int) error {
		*asked = append(*asked, size)
		return conn.SetReadBuffer(64 << 10)
	}
	t.Cleanup(func() { setReadBuffer = ask })
	return asked
}

// TestAUDPInputAsksForFourMiBAtBind is ING-16's ask (dev-2787): binding a udp
// input, which an rtp input binds through too, asks for a 4 MiB receive
// buffer, and the grant it then reports is what the socket reads back, short
// or not. The ask is the requirement's number, so it is asserted as one.
func TestAUDPInputAsksForFourMiBAtBind(t *testing.T) {
	asked := grantReceiveBufferShort(t)
	recorder := &recordingReporter{}
	b := &branch{
		log: slog.New(slog.DiscardHandler), said: map[string]bool{},
		input: InputSpec{Name: "main", Address: Address{
			Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t),
		}},
		options: CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux"},
		report:  report{to: recorder},
	}
	socket, err := dialSocket(t.Context(), b)
	if err != nil {
		t.Fatalf("binding the input: %v", err)
	}
	defer func() { _ = socket.Close() }()
	if !slices.Equal(*asked, []int{4 << 20}) {
		t.Errorf("binding a udp input asked for receive buffers of %v bytes, want one ask of %d", *asked, 4<<20)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if readBack := sockbuf.ReadBack(socket.raw); readBack == 0 || recorder.receiveBuffer["main"] != readBack {
		t.Errorf("a socket granted short reported %v, but reads back %d", recorder.receiveBuffer, readBack)
	}
}

// TestAUDPInputReportsTheBufferOfASocketItInherited is ING-16's inherited half
// (dev-2787): an input that takes the socket a takeover passed it, rather than
// binding one, reports that socket's read-back.
func TestAUDPInputReportsTheBufferOfASocketItInherited(t *testing.T) {
	t.Parallel()
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	passed, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: address.Port})
	if err != nil {
		t.Fatal(err)
	}
	file, err := passed.File()
	_ = passed.Close()
	if err != nil {
		t.Fatal(err)
	}
	handoff.Inherit(map[string]*os.File{address.String(): file})

	recorder := &recordingReporter{}
	b := &branch{
		log: slog.New(slog.DiscardHandler), said: map[string]bool{},
		input:   InputSpec{Name: "main", Address: address},
		options: CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux"},
		report:  report{to: recorder},
	}
	socket, err := dialSocket(t.Context(), b)
	if err != nil {
		t.Fatalf("taking the passed socket: %v", err)
	}
	defer func() { _ = socket.Close() }()
	if left := handoff.TakeInherited(address.String()); left != nil {
		_ = left.Close()
		t.Fatal("the input bound a socket of its own and left the passed one untaken")
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if readBack := sockbuf.ReadBack(socket.raw); readBack == 0 || recorder.receiveBuffer["main"] != readBack {
		t.Errorf("an input on an inherited socket reported %v, but the socket reads back %d",
			recorder.receiveBuffer, readBack)
	}
}

// TestASocketsQueueFloorOnlyMovesForward (dev-2268): the reader and the channel's
// tick both move a socket's since, and an older stamp landing after a newer
// empty-queue instant must not hold the clock back further than either says
// (dev-2265).
func TestASocketsQueueFloorOnlyMovesForward(t *testing.T) {
	t.Parallel()
	var s datagramSocket
	empty, read := time.Unix(1_800_000_001, 0), time.Unix(1_800_000_000, 0)
	s.advance(empty)
	s.advance(read)
	if got := time.Unix(0, s.since.Load()); !got.Equal(empty) {
		t.Errorf("a stamp read %v after the queue was seen empty at %v moved since to %v, want %v",
			read, empty, got, empty)
	}
}
