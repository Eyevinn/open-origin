//go:build !unix

package ingest

import "syscall"

// sizeReceiveBuffer leaves the OS default where this build does not size it,
// as setReusePort does nothing there: the door still binds and reports a grant
// of zero, which reads as "not sized".
func sizeReceiveBuffer(_ syscall.RawConn, _ int) (int, error) { return 0, nil }

// sizeSendBuffer leaves the OS default as sizeReceiveBuffer does.
func sizeSendBuffer(_ syscall.RawConn, _ int) (int, error) { return 0, nil }

// receiveBuffer reads nothing back where this build does not size the buffer,
// and zero is never compared (#2266).
func receiveBuffer(syscall.RawConn) int { return 0 }
