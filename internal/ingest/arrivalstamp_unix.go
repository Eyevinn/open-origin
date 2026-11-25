//go:build linux || darwin

package ingest

import (
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// stampSpace is the control-message room one kernel receive stamp takes.
var stampSpace = unix.CmsgSpace(int(unsafe.Sizeof(unix.Timeval{})))

// stampArrivals asks the kernel to stamp every datagram with its arrival
// (SO_TIMESTAMP), before the bind: a stamp is only kept for a datagram queued
// after the option is set (#2265). A kernel that refuses it leaves each read
// stamped with its own instant (next), and dialSocket says so once per input
// (warnUnstamped; the user, 2026-11-21).
func stampArrivals(conn syscall.RawConn) {
	_ = conn.Control(func(fd uintptr) {
		_ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMP, 1)
	})
}

// stamping says whether the kernel stamps conn's datagrams: SO_TIMESTAMP is on.
func stamping(conn syscall.RawConn) bool {
	var on int
	if err := conn.Control(func(fd uintptr) {
		on, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_TIMESTAMP)
	}); err != nil {
		return false
	}
	return on != 0
}

// receiveStamp is the kernel's arrival stamp in oob, a read's control messages,
// or false if it carries none.
func receiveStamp(oob []byte) (time.Time, bool) {
	for len(oob) > 0 {
		header, data, rest, err := unix.ParseOneSocketControlMessage(oob)
		if err != nil {
			return time.Time{}, false
		}
		if header.Level == unix.SOL_SOCKET && header.Type == unix.SCM_TIMESTAMP &&
			len(data) >= int(unsafe.Sizeof(unix.Timeval{})) {
			stamp := (*unix.Timeval)(unsafe.Pointer(&data[0]))
			return time.Unix(stamp.Unix()), true
		}
		oob = rest
	}
	return time.Time{}, false
}

// queued says whether a datagram waits in conn's receive queue.
func queued(conn syscall.RawConn) bool {
	var waiting int
	if err := conn.Control(func(fd uintptr) {
		waiting, _ = unix.IoctlGetInt(int(fd), inQueue)
	}); err != nil {
		return false
	}
	return waiting > 0
}
