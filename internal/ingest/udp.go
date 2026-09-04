package ingest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"golang.org/x/net/ipv4"

	"github.com/Eyevinn/fluxpackr/internal/demux"
)

// The transports, ING-1 through ING-3: plain UDP and RTP, unicast and multicast.
//
// The transport is declared and never sniffed. Guessing a framing from the first
// datagram is a decision made on adversarial input, and the operator already knows
// which one they configured — which is why internal/config's #Address makes it a
// closed disjunction rather than a string.

// Transports, as the schema spells them.
const (
	TransportUDP = "udp"
	TransportRTP = "rtp"
)

// datagramSize is 7 × 188, the standard transport-stream-over-UDP payload: seven
// packets, and small enough that the datagram stays under a 1500-byte MTU. The read
// buffer is larger so an oversized datagram is refused as one rather than silently
// truncated into a stream that resumes mid-packet — and one byte past a multiple of
// 188, because the kernel truncates to the buffer's length and a cut landing on a
// whole number of packets would parse as a transport stream that happens to end
// early. On the odd length the truncation is caught by the same check that refuses
// a stray datagram.
const (
	datagramSize   = 7 * demux.PacketSize
	readBufferSize = 4*datagramSize + 1

	// socketBuffer is the kernel receive buffer. It is large deliberately: a 6
	// Mbps feed overruns the default within a scheduling hiccup, and the loss
	// that produces looks exactly like encoder artifacts — which is the failure
	// docs/internal/ffmpeg-references.md warns about on the receive side.
	socketBuffer = 4 << 20
)

// Address is where an input is read from — structured fields, mirroring
// internal/config's #Address, because a URL is one opaque leaf nothing can
// validate.
type Address struct {
	Transport string
	Host      string
	Port      int

	// Interface is the interface the multicast join happens on (ING-3). On a host
	// with more than one route the default is usually the wrong one.
	Interface string

	// AllowSources is an optional source allowlist. Anyone on the segment can
	// inject into a group, so a source that can be named should be — and when one
	// is, the join becomes source-specific and the kernel does the filtering.
	AllowSources []string
}

// String renders the address the way a log line and a SourceInfo endpoint want it.
func (a Address) String() string {
	return a.Transport + "://" + net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// listen binds the socket for one input and joins the group if there is one.
//
// The returned close function is the only way the socket is released, and closing
// it is also how a blocked read is interrupted: net.UDPConn has no way to cancel a
// read in flight, so the caller arranges for the context's cancellation to close
// the socket and lets the read fail.
func listen(ctx context.Context, address Address) (*net.UDPConn, error) {
	ip := net.ParseIP(address.Host)
	if ip == nil {
		return nil, fmt.Errorf("ingest: %q is not an IP address; an input names an address, not a host", address.Host)
	}

	config := net.ListenConfig{Control: setReusePort}
	bind := net.JoinHostPort("", strconv.Itoa(address.Port))
	if !ip.IsMulticast() {
		// A unicast input binds the address it was given, so a host with several
		// interfaces receives on the one the operator named rather than on all of
		// them.
		bind = net.JoinHostPort(address.Host, strconv.Itoa(address.Port))
	}

	listener, err := config.ListenPacket(ctx, "udp4", bind)
	if err != nil {
		return nil, fmt.Errorf("ingest: binding %s: %w", address, err)
	}
	conn, ok := listener.(*net.UDPConn)
	if !ok {
		_ = listener.Close()
		return nil, fmt.Errorf("ingest: binding %s produced a %T rather than a UDP connection", address, listener)
	}
	if err := conn.SetReadBuffer(socketBuffer); err != nil {
		// A kernel that refuses the size still delivers datagrams, just fewer of
		// them under load. Failing the input over it would be worse.
		_ = err
	}

	if ip.IsMulticast() {
		if err := join(conn, ip, address); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return conn, nil
}

// join performs the IGMP join, source-specific when the operator named sources.
func join(conn *net.UDPConn, group net.IP, address Address) error {
	var iface *net.Interface
	if address.Interface != "" {
		found, err := net.InterfaceByName(address.Interface)
		if err != nil {
			return fmt.Errorf("ingest: joining %s on interface %q: %w", address, address.Interface, err)
		}
		iface = found
	}

	packets := ipv4.NewPacketConn(conn)
	if len(address.AllowSources) == 0 {
		if err := packets.JoinGroup(iface, &net.UDPAddr{IP: group}); err != nil {
			return fmt.Errorf("ingest: joining %s: %w", address, err)
		}
		return nil
	}

	// A source allowlist becomes a source-specific join, so the filtering happens
	// in the kernel rather than in a comparison this process would have to do per
	// datagram.
	for _, source := range address.AllowSources {
		ip := net.ParseIP(source)
		if ip == nil {
			return fmt.Errorf("ingest: the source allowlist for %s names %q, which is not an IP address",
				address, source)
		}
		if err := packets.JoinSourceSpecificGroup(iface, &net.UDPAddr{IP: group}, &net.UDPAddr{IP: ip}); err != nil {
			return fmt.Errorf("ingest: joining %s for source %s: %w", address, source, err)
		}
	}
	return nil
}

// errShortDatagram reports a datagram that is not a whole number of transport
// packets. It is counted rather than fatal: on a multicast group, a stray datagram
// from something else entirely is an ordinary event.
var errShortDatagram = errors.New("ingest: the datagram is not a whole number of transport packets")

// packets splits a datagram into transport packets.
//
// The sync byte is checked on each one, not only the first. A datagram whose length
// happens to be a multiple of 188 is not a transport stream, and a receiver that
// assumed it was would route the shifted bytes to whatever PID they spell.
func packets(datagram []byte) ([][]byte, error) {
	if len(datagram) == 0 || len(datagram)%demux.PacketSize != 0 {
		return nil, fmt.Errorf("%w: %d bytes", errShortDatagram, len(datagram))
	}

	out := make([][]byte, 0, len(datagram)/demux.PacketSize)
	for off := 0; off < len(datagram); off += demux.PacketSize {
		if datagram[off] != 0x47 {
			return nil, fmt.Errorf("%w: the packet at byte %d starts with 0x%02x",
				errShortDatagram, off, datagram[off])
		}
		out = append(out, datagram[off:off+demux.PacketSize])
	}
	return out, nil
}
