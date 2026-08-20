//go:build unix

package ingest

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// setReusePort is the SO_REUSEPORT half of ING-3, in house.
//
// It is four lines of syscall rather than a dependency. go-reuseport exists and
// does exactly this, but a module whose whole content is this function is a module
// whose supply chain is larger than its code — and the only platforms this build
// targets define the option in the standard library's own constant set.
//
// SO_REUSEADDR comes with it, because on some kernels binding a multicast group
// address needs it and on others it is what lets two processes share the port at
// all. Both are set before the bind, which is the only time they can be.
func setReusePort(_, _ string, conn syscall.RawConn) error {
	var controlErr error
	err := conn.Control(func(fd uintptr) {
		if err := unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1); err != nil {
			controlErr = err
			return
		}
		controlErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	})
	if err != nil {
		return err
	}
	return controlErr
}
