//go:build unix

package ingest

import (
	"errors"
	"syscall"

	"golang.org/x/sys/unix"
)

// receiveBuffer reads SO_RCVBUF back as the kernel reports it, Linux's
// doubled figure included, and zero where it cannot be read (#2266).
func receiveBuffer(conn syscall.RawConn) (granted int) {
	_ = conn.Control(func(fd uintptr) {
		granted, _ = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF)
	})
	return granted
}

// sizeReceiveBuffer asks for an asked-byte SO_RCVBUF on the socket before it is
// bound and returns what the kernel then reports, which is the size the door
// runs on (#1359).
//
// The ask is clamped to the OS cap, never forced past it, and the two kernels
// this build targets clamp differently. Linux takes any ask and caps it at
// net.core.rmem_max without an error, then doubles what it took as its
// allowance for bookkeeping overhead, and keeps and reports the doubled figure
// (socket(7)). Darwin refuses an ask above its cap, kern.ipc.maxsockbuf, with
// ENOBUFS and keeps the buffer it had, so the largest size it takes is
// searched for rather than read from a sysctl only darwin has.
func sizeReceiveBuffer(conn syscall.RawConn, asked int) (granted int, err error) {
	return sizeBuffer(conn, unix.SO_RCVBUF, asked)
}

// sizeSendBuffer is sizeReceiveBuffer for SO_SNDBUF, Linux's cap being
// net.core.wmem_max (#2314).
func sizeSendBuffer(conn syscall.RawConn, asked int) (granted int, err error) {
	return sizeBuffer(conn, unix.SO_SNDBUF, asked)
}

func sizeBuffer(conn syscall.RawConn, option, asked int) (granted int, err error) {
	controlErr := conn.Control(func(fd uintptr) {
		set := func(size int) error {
			return unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, option, size)
		}
		err = set(asked)
		if errors.Is(err, unix.ENOBUFS) {
			// The last size taken is low's, because low moves only on a
			// success and only up. A cap below one byte leaves the default.
			low, high := 0, asked
			for high-low > 1 {
				if mid := low + (high-low)/2; set(mid) == nil {
					low = mid
				} else {
					high = mid
				}
			}
			err = nil
		}
		if err != nil {
			return
		}
		granted, err = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, option)
	})
	if controlErr != nil {
		return 0, controlErr
	}
	return granted, err
}
