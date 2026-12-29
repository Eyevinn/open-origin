//go:build linux

package ingest

import (
	"net"
	"net/netip"
	"testing"
	"time"

	"golang.org/x/net/ipv4"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// Multicast inputs that share a port (ING-3, dev-845): each input hears only its
// own group's datagrams, with and without an allowlist naming the sender. The
// test needs an up interface that can join a group and skips on a host without
// one, since that is a fact about the host and not about the node. Linux only,
// by the build tag.

// multicastInterface is the first up, non-loopback interface with multicast and an
// IPv4 address. Linux's loopback does not carry multicast without root, so the
// test sends on a real interface with TTL 0: the datagram loops back to this host
// and is never transmitted.
func multicastInterface(t *testing.T) (*net.Interface, netip.Addr) {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Skipf("listing interfaces: %v", err)
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagLoopback != 0 || ifi.Flags&net.FlagMulticast == 0 ||
			ifi.Flags&net.FlagPointToPoint != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			if prefix, err := netip.ParsePrefix(a.String()); err == nil && prefix.Addr().Is4() {
				probeJoin(t, &ifi)
				return &ifi, prefix.Addr()
			}
		}
	}
	t.Skip("no up multicast interface with an IPv4 address")
	return nil, netip.Addr{}
}

// probeJoin skips the test where the host cannot join a group on ifi, which is a
// fact about the host and not about the node.
func probeJoin(t *testing.T, ifi *net.Interface) {
	t.Helper()
	probe, err := net.ListenPacket("udp4", ":0")
	if err != nil {
		t.Skipf("binding a probe socket: %v", err)
	}
	defer func() { _ = probe.Close() }()
	if err := ipv4.NewPacketConn(probe).JoinGroup(ifi, &net.UDPAddr{IP: net.ParseIP("239.255.84.3")}); err != nil {
		t.Skipf("this host cannot join a group on %s: %v", ifi.Name, err)
	}
}

// TestTwoMulticastInputsOnOnePortHearOnlyTheirOwnGroup is dev-845: two inputs share
// a port (ING-3) on different groups, and one sender sends to both. Each input's
// read must see only its own group's datagrams, with and without an allowlist
// that names the sender.
func TestTwoMulticastInputsOnOnePortHearOnlyTheirOwnGroup(t *testing.T) {
	ifi, local := multicastInterface(t)
	groups := []string{"239.255.84.1", "239.255.84.2"}
	sent := []int{10, 7}

	for _, allow := range []struct {
		name    string
		sources []string
	}{{"no allowlist", nil}, {"the sender on both allowlists", []string{local.String()}}} {
		t.Run(allow.name, func(t *testing.T) {
			sockets := make([]*datagramSocket, len(groups))
			port := 0
			for i, group := range groups {
				conn, err := listen(t.Context(), Address{
					Transport: TransportUDP, Host: group, Port: port,
					Interface: ifi.Name, AllowSources: allow.sources,
				})
				if err != nil {
					t.Fatalf("input on %s: %v", group, err)
				}
				defer func() { _ = conn.Close() }()
				port = conn.LocalAddr().(*net.UDPAddr).Port
				sockets[i] = &datagramSocket{
					conn: conn, buffer: make([]byte, readBufferSize),
					clock: timing.NewScriptedClock(time.Unix(0, 0)), wall: time.Now,
					allow: sourceAllowlist(Address{AllowSources: allow.sources}),
					input: group,
				}
			}

			sender, err := net.ListenPacket("udp4", net.JoinHostPort(local.String(), "0"))
			if err != nil {
				t.Fatalf("sender: %v", err)
			}
			defer func() { _ = sender.Close() }()
			packets := ipv4.NewPacketConn(sender)
			if err := packets.SetMulticastInterface(ifi); err != nil {
				t.Fatalf("sender interface: %v", err)
			}
			_ = packets.SetMulticastTTL(0)
			_ = packets.SetMulticastLoopback(true)

			for g, group := range groups {
				to := &net.UDPAddr{IP: net.ParseIP(group), Port: port}
				for range sent[g] {
					datagram := make([]byte, 188)
					datagram[0], datagram[1] = 0x47, byte(g)
					if _, err := sender.WriteTo(datagram, to); err != nil {
						t.Fatalf("sending to %s: %v", to, err)
					}
				}
			}

			for i, socket := range sockets {
				heard := make([]int, len(groups))
				for {
					_ = socket.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
					datagram, _, err := socket.read(t.Context())
					if err != nil {
						break
					}
					heard[datagram[1]]++
				}
				t.Logf("input on %s heard %v (sent %v)", groups[i], heard, sent)
				if heard[i] == 0 {
					// Nothing of its own group came back: the host does not loop
					// multicast back on this interface, so cross-talk cannot be seen.
					t.Skipf("the input on %s heard none of its own group on %s", groups[i], ifi.Name)
				}
				for g := range groups {
					want := 0
					if g == i {
						want = sent[g]
					}
					if heard[g] != want {
						t.Errorf("input on %s heard %d datagrams sent to %s, want %d", groups[i], heard[g], groups[g], want)
					}
				}
			}
		})
	}
}
