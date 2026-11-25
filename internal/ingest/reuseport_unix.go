//go:build unix

package ingest

import (
	"errors"
	"net"
	"os"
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

// unixRights is the control message that passes file's descriptor over a Unix
// socket (SCM_RIGHTS), the hand-off's other socket-level call (handoff.go).
// The descriptor is read through Control and not Fd, which would set the open
// file the running node still reads to blocking.
func unixRights(file *os.File) ([]byte, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return nil, err
	}
	var rights []byte
	if err := raw.Control(func(fd uintptr) { rights = syscall.UnixRights(int(fd)) }); err != nil {
		return nil, err
	}
	return rights, nil
}

// parseRights is the descriptors one control message carried.
func parseRights(oob []byte) ([]int, error) {
	messages, err := syscall.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var fds []int
	for _, message := range messages {
		got, err := syscall.ParseUnixRights(&message)
		if err != nil {
			return nil, err
		}
		fds = append(fds, got...)
	}
	return fds, nil
}

// errWouldBlock is a write the socket could not take without waiting.
var errWouldBlock = errors.New("ingest: the socket cannot take the write without waiting")

// writeNow writes b to conn once, never waiting for room: n short of len(b)
// is what it took, and errWouldBlock is none of it (#2314).
func writeNow(conn *net.UnixConn, b []byte) (n int, err error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	if rawErr := raw.Write(func(fd uintptr) bool {
		for {
			// syscall's Write, not unix's: it tells the race detector of
			// the write, as conn.Write did, so what a reader of b then
			// sees happened before it.
			n, err = syscall.Write(int(fd), b)
			if !errors.Is(err, syscall.EINTR) {
				return true
			}
		}
	}); rawErr != nil {
		return 0, rawErr
	}
	if errors.Is(err, syscall.EAGAIN) {
		return 0, errWouldBlock
	}
	return max(n, 0), err
}
