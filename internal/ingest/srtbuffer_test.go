//go:build unix

package ingest

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestTheSRTDoorBindsItsSocketWithTheBufferItLogs reads SO_RCVBUF off the
// socket the door actually bound, found among this process's descriptors by
// its port, and holds it to the bind log line and to the OS default (#1359).
// Every connection a door admits shares that one socket, so a door left on
// the default loses media once enough channels arrive at once.
func TestTheSRTDoorBindsItsSocketWithTheBufferItLogs(t *testing.T) {
	t.Parallel()

	var lines bytes.Buffer
	door, err := NewSRTDoor(SRTDoorOptions{
		Host: "127.0.0.1", Clock: timing.NewScriptedClock(srtEpoch), Report: newRecordingDoor(),
		Logger: slog.New(slog.NewJSONHandler(&lines, nil)),
	})
	if err != nil {
		t.Fatalf("binding the srt door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })

	var bound struct {
		Level   string
		Msg     string
		Asked   int `json:"receive_buffer_asked_bytes"`
		Granted int `json:"receive_buffer_granted_bytes"`
	}
	if err := json.Unmarshal(lines.Bytes(), &bound); err != nil {
		t.Fatalf("the door logged no single bind line: %v\n%s", err, lines.String())
	}
	if bound.Level != slog.LevelInfo.String() {
		t.Errorf("the bind line is %s, want INFO: darwin clamps on every bind, so anything louder fires on every start",
			bound.Level)
	}
	if bound.Asked != 12_288_000 {
		t.Errorf("the door asked for %d bytes, want libsrt's SRTO_UDP_RCVBUF default 12,288,000", bound.Asked)
	}

	got := boundReceiveBuffer(t, door.Addr())
	if bound.Granted != got {
		t.Errorf("the bind line says %d bytes were granted, the bound socket holds %d", bound.Granted, got)
	}

	fresh, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a default socket: %v", err)
	}
	defer func() { _ = fresh.Close() }()
	def := boundReceiveBuffer(t, fresh.LocalAddr().String())
	if got <= def {
		t.Errorf("the door's socket holds %d bytes, no more than the OS default %d: it was never sized", got, def)
	}
	t.Logf("asked %d, granted %d, OS default %d", bound.Asked, got, def)
}

// boundReceiveBuffer finds the UDP socket bound to address's port among this
// process's descriptors and reads its SO_RCVBUF. The door does not expose its
// socket, and should not for a test's sake.
func boundReceiveBuffer(t *testing.T, address string) int {
	t.Helper()
	_, portText, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatalf("the door's address %q: %v", address, err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("the door's port %q: %v", portText, err)
	}
	for fd := 0; fd < 4096; fd++ {
		kind, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
		if err != nil || kind != unix.SOCK_DGRAM {
			continue
		}
		name, err := unix.Getsockname(fd)
		if err != nil {
			continue
		}
		switch sa := name.(type) {
		case *unix.SockaddrInet4:
			if sa.Port != port {
				continue
			}
		case *unix.SockaddrInet6:
			if sa.Port != port {
				continue
			}
		default:
			continue
		}
		size, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF)
		if err != nil {
			t.Fatalf("reading SO_RCVBUF off the door's socket: %v", err)
		}
		return size
	}
	t.Fatalf("no UDP socket of this process is bound to port %d", port)
	return 0
}
