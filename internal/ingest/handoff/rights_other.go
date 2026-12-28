//go:build !unix

package handoff

import (
	"errors"
	"net"
	"os"
)

// errNoRights is the hand-off where descriptors cannot be passed.
var errNoRights = errors.New("ingest: this platform cannot pass a socket to another process")

func unixRights(*os.File) ([]byte, error) { return nil, errNoRights }

func parseRights([]byte) ([]int, error) { return nil, errNoRights }

// errWouldBlock is a write the socket could not take without waiting.
var errWouldBlock = errors.New("ingest: the socket cannot take the write without waiting")

// writeNow writes as conn.Write does where no hand-off can be made.
func writeNow(conn *net.UnixConn, b []byte) (int, error) { return conn.Write(b) }
