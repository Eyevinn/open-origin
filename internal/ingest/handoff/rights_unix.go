//go:build unix

package handoff

import (
	"errors"
	"net"
	"os"
	"syscall"
)

// unixRights is the control message that passes file's descriptor over a Unix
// socket (SCM_RIGHTS). The descriptor is read through Control and not Fd, which
// would set the open file the running node still reads to blocking.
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
// is what it took, and errWouldBlock is none of it (dev-2314).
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
