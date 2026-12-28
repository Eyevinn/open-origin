//go:build unix

package ingest

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// setReusePort is the SO_REUSEPORT half of ING-3, in house.
//
// It is two setsockopt calls rather than a dependency on go-reuseport, which
// exists and does exactly this: a module whose whole content is this function is
// a module whose supply chain is larger than its code.
//
// It does take a dependency, and the older version of this comment had the
// reason backwards — it claimed the platforms this build targets all define the
// option in the standard library's own constant set. They do not.
// syscall.SO_REUSEPORT is undefined on linux/amd64, one of OPS-6's two
// deployment architectures, although it resolves on linux/arm64 and on darwin:
// syscall's per-platform tables are frozen, and the option arrived after
// amd64's. So the constant has to come from golang.org/x/sys/unix, which this
// file is the only importer of in the whole binary. The trade is a golang.org/x
// module the Go team ships beside the standard library against a third-party
// module for one function — not a dependency against none.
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
