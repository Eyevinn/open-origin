//go:build !unix

package sockbuf

import "syscall"

// SizeReceive leaves the OS default where this build does not size it: the
// socket still binds, and its owner reports a grant of zero, which reads as "not
// sized".
func SizeReceive(_ syscall.RawConn, _ int) (int, error) { return 0, nil }

// SizeSend leaves the OS default as SizeReceive does.
func SizeSend(_ syscall.RawConn, _ int) (int, error) { return 0, nil }

// ReadBack reads nothing back where this build does not size the buffer,
// and zero is never compared (dev-2266).
func ReadBack(syscall.RawConn) int { return 0 }
