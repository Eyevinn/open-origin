//go:build !linux

package ingest

import "net"

// ownGroupsOnly does nothing off Linux: IP_MULTICAST_ALL is Linux's, and the BSD
// stacks (macOS among them) already deliver a group only to the sockets that
// joined it.
func ownGroupsOnly(*net.UDPConn) error { return nil }
