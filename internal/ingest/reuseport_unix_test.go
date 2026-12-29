//go:build unix

package ingest

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// TestTwoInputsCanBindOnePort is ING-3's SO_REUSEPORT (dev-282): a second listen
// on a port the first already holds binds rather than failing.
//
// The option is also read back off the socket, because the second bind alone
// does not prove it on Linux, where SO_REUSEADDR is enough for two UDP sockets
// to share a port.
func TestTwoInputsCanBindOnePort(t *testing.T) {
	first, err := listen(t.Context(), Address{Transport: TransportUDP, Host: "127.0.0.1"})
	if err != nil {
		t.Fatalf("binding the first socket: %v", err)
	}
	defer func() { _ = first.Close() }()

	port := first.LocalAddr().(*net.UDPAddr).Port
	second, err := listen(t.Context(), Address{Transport: TransportUDP, Host: "127.0.0.1", Port: port})
	if err != nil {
		t.Fatalf("a second input on port %d was refused: %v", port, err)
	}
	defer func() { _ = second.Close() }()

	raw, err := first.SyscallConn()
	if err != nil {
		t.Fatalf("reaching the socket: %v", err)
	}
	var reuse int
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		reuse, optErr = unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT)
	}); err != nil || optErr != nil {
		t.Fatalf("reading SO_REUSEPORT: %v, %v", err, optErr)
	}
	if reuse == 0 {
		t.Error("the socket was bound without SO_REUSEPORT")
	}
}
