//go:build unix

package ingest

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/Eyevinn/open-origin/internal/ingest/sockbuf"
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

// TestAUDPInputGrantedLessThanItAskedSaysSoOnceAndExportsTheGrant is the
// user's decision of 2026-11-18 on #2266: a UDP or RTP input whose socket the
// kernel granted less than sockbuf.UDP logs one WARN, "udp receive buffer
// smaller than requested", with the asked and granted bytes and the sysctl to
// raise, however often it redials, and the gauge holds the raw read-back. The
// seam that grants less is a real socket sized to 64 KiB, below any cap; a
// full grant is a read-back no kernel here would give to an unprivileged
// socket, so it is handed in.
func TestAUDPInputGrantedLessThanItAskedSaysSoOnceAndExportsTheGrant(t *testing.T) {
	t.Parallel()
	bind := func(granted func(*branch)) (warnings []string, gauge map[string]int) {
		var lines bytes.Buffer
		recorded := &recordingReporter{}
		b := &branch{
			log: slog.New(slog.NewTextHandler(&lines, nil)), said: map[string]bool{},
			report: report{to: recorded}, input: InputSpec{Name: "main"},
		}
		for range 2 { // a redial
			granted(b)
		}
		for _, line := range strings.Split(strings.TrimSpace(lines.String()), "\n") {
			if strings.Contains(line, "level=WARN") {
				warnings = append(warnings, line)
			}
		}
		return warnings, recorded.receiveBuffer
	}

	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadBuffer(64 << 10); err != nil {
		t.Fatal(err)
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	readBack := sockbuf.ReadBack(raw)
	short, gauge := bind(func(b *branch) { b.reportReceiveBuffer(sockbuf.ReadBack(raw)) })
	if len(short) != 1 || !strings.Contains(short[0], `msg="udp receive buffer smaller than requested"`) ||
		!strings.Contains(short[0], "requested_bytes=4194304") ||
		!strings.Contains(short[0], "granted_bytes="+strconv.Itoa(readBack)) ||
		!strings.Contains(short[0], "net.core.rmem_max") {
		t.Errorf("an input granted %d bytes, bound twice, logged %q; want one WARN with the asked and "+
			"granted bytes and net.core.rmem_max", readBack, short)
	}
	if readBack == 0 || gauge["main"] != readBack {
		t.Errorf("the gauge holds %v for a read-back of %d, want the read-back", gauge, readBack)
	}

	// Linux reports double what it took, darwin what it took: 8 MiB read back
	// is a full grant on both, and 4 MiB is a full grant only on darwin.
	for readBack, short := range map[int]bool{8 << 20: false, 4 << 20: runtime.GOOS == "linux"} {
		warnings, gauge := bind(func(b *branch) { b.reportReceiveBuffer(readBack) })
		if (len(warnings) == 1) != short || len(warnings) > 1 {
			t.Errorf("a read-back of %d on %s logged %q; want a WARN: %v", readBack, runtime.GOOS, warnings, short)
		}
		if gauge["main"] != readBack {
			t.Errorf("a read-back of %d exported %v, want the read-back", readBack, gauge)
		}
	}
}

// TestATakersSRTDoorBindsOnlyOnceTheRunningNodesHasClosed is #2264's SRT door:
// serve --takeover builds its door while the running node's still holds the
// port, binds it once that one has closed, and a door closed unbound ends its
// Serve with nothing bound.
func TestATakersSRTDoorBindsOnlyOnceTheRunningNodesHasClosed(t *testing.T) {
	options := func(port int, later bool) SRTDoorOptions {
		return SRTDoorOptions{Host: "127.0.0.1", Port: port, Clock: timing.NewScriptedClock(srtEpoch), BindLater: later}
	}
	running, err := NewSRTDoor(options(0, false))
	if err != nil {
		t.Fatalf("binding the running node's door: %v", err)
	}
	_, port, _ := net.SplitHostPort(running.Addr())
	p, _ := strconv.Atoi(port)
	taker, err := NewSRTDoor(options(p, true))
	if err != nil {
		t.Fatalf("building the taker's door beside the running node's: %v", err)
	}
	// Read the listener rather than try a second bind: the door sets
	// SO_REUSEADDR, so on Linux an early bind would succeed beside the running
	// node's and could not be told from a later one (#2808).
	taker.bindMu.Lock()
	early := taker.listener != nil
	taker.bindMu.Unlock()
	if early {
		t.Fatal("the taker's door bound at construction, while the running node's still held the port")
	}
	served := make(chan error, 1)
	go func() { served <- taker.Serve() }()
	_ = running.Close()
	if err := taker.Bind(); err != nil {
		t.Fatalf("binding the taker's door once the running node's closed: %v", err)
	}
	if taker.Addr() != running.Addr() {
		t.Errorf("the taker's door took %s, want the running node's %s", taker.Addr(), running.Addr())
	}
	_ = taker.Close()
	if err := <-served; err != nil {
		t.Errorf("Serve: %v", err)
	}

	unbound, err := NewSRTDoor(options(p, true))
	if err != nil {
		t.Fatal(err)
	}
	go func() { served <- unbound.Serve() }()
	_ = unbound.Close()
	if err := <-served; err != nil || unbound.Bind() != nil {
		t.Errorf("a door closed before it bound served %v and bound again", err)
	}
}
