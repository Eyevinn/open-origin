package live

import (
	"errors"
	"net"
	"syscall"
	"testing"
)

// A concern file: the RTCP neighbour of the port an RTP sender is aimed at
// (dev-623). It has no build tag so that `make test` holds the allocator, and
// harness_live_test.go's reservePorts is its one caller.
//
// An RTP sender aimed at port P sends its RTCP to P+1. That is RFC 3550 §11's
// convention and ffmpeg's default (rtpproto.c: rtcp_port = rtp_port + 1), and
// matrix_live_test.go's ffmpeg arm on the udp-rtp row sends an RTCP sender
// report there every five seconds. A sender report read as RTP has payload type
// 200 & 0x7f = 72, so when P+1 was a node's input port the node logged "this
// input's RTP payload type is not MPEG-2 transport stream" with type=72 and
// counted the packet as a dropped unit — the cold-start rtp/ffmpeg arm's
// teardown sweep, red once in a parallel run. The kernel picks `:0` ports at
// random across 49152–65535 on this machine, so P+1 was any other harness's
// port, or this one's, by chance.

// reserveRTPPort binds a port for an RTP sender to aim at and, with it, the port
// above it, which is where the sender's RTCP goes. Holding the second socket for
// as long as the first is held is what keeps any node, this harness's or
// another's, from being handed the number its RTCP lands on.
func reserveRTPPort() (rtp, rtcp *net.UDPConn, err error) {
	loopback := net.ParseIP("127.0.0.1")
	for range 64 {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback})
		if err != nil {
			return nil, nil, err
		}
		port := socket.LocalAddr().(*net.UDPAddr).Port
		if port < 65535 {
			neighbour, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback, Port: port + 1})
			if err == nil {
				return socket, neighbour, nil
			}
		}
		_ = socket.Close()
	}
	return nil, nil, errors.New("no port with a free neighbour in 64 tries")
}

// TestAnRTPPortIsReservedWithItsRTCPNeighbour: the port above an RTP sender's is
// held with it, so no `:0` bind anywhere on the machine is handed it while the
// reservation lasts. A thousand reservations, each checked by binding P+1, which
// must fail as in use.
func TestAnRTPPortIsReservedWithItsRTCPNeighbour(t *testing.T) {
	for i := range 1000 {
		rtp, rtcp, err := reserveRTPPort()
		if err != nil {
			t.Fatal(err)
		}
		port := rtp.LocalAddr().(*net.UDPAddr).Port
		probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port + 1})
		if err == nil {
			_ = probe.Close()
		}
		_ = rtp.Close()
		if rtcp != nil {
			_ = rtcp.Close()
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			t.Fatalf("reservation %d: port %d's RTCP neighbour %d was free to bind (bind error: %v), so "+
				"a node could be handed the number this sender's RTCP lands on", i, port, port+1, err)
		}
	}
}
