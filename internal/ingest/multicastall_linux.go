//go:build linux

package ingest

import (
	"net"

	"golang.org/x/sys/unix"
)

// ownGroupsOnly sets IP_MULTICAST_ALL to 0, so the socket receives only the groups
// it joined itself (dev-845).
//
// Linux defaults it to 1: a socket bound to a port receives a datagram for any
// group some socket on the host joined, if it arrives on that port. Inputs share
// ports (ING-3), so without it an input on one group is fed another input's
// group, and neither the source-specific join nor the allowlist's read filter
// stops a sender both inputs admit.
func ownGroupsOnly(conn *net.UDPConn) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		optErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MULTICAST_ALL, 0)
	}); err != nil {
		return err
	}
	return optErr
}
