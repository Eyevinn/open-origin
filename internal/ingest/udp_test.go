package ingest

import (
	"log/slog"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// #282: the join, and the per-packet sync check, each asserted where it is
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
