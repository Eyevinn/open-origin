//go:build !unix

package ingest

import (
	"errors"
	"net"
	"os"
	"syscall"
)

// setReusePort does nothing where the option does not exist.
//
// It is a build-tagged no-op rather than a compile error because the option is an
// optimization for running two packagers on one group, not a correctness
// requirement: a single reader binds the port either way. A platform that reaches
// here still ingests; it just cannot share a port with a sibling process.
func setReusePort(_, _ string, _ syscall.RawConn) error { return nil }

// errNoRights is the hand-off where descriptors cannot be passed.
var errNoRights = errors.New("ingest: this platform cannot pass a socket to another process")

func unixRights(*os.File) ([]byte, error) { return nil, errNoRights }

func parseRights([]byte) ([]int, error) { return nil, errNoRights }

// errWouldBlock is a write the socket could not take without waiting.
var errWouldBlock = errors.New("ingest: the socket cannot take the write without waiting")

// writeNow writes as conn.Write does where no hand-off can be made.
func writeNow(conn *net.UnixConn, b []byte) (int, error) { return conn.Write(b) }
