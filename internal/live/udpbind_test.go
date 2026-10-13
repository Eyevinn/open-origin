package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A concern file: binding a loopback UDP port again after its socket closed
// (#470, #796). It has no build tag so that `make test` holds the bind helper,
// and harness_live_test.go's udpPortLetGo and reclaimUDP are its callers.
//
// Darwin keeps a closed loopback UDP socket's port bound for a few milliseconds
// when another process was feeding it, with no process owning it: at most 13 ms
// over 3168 cuts under stress, up to 1.25 s under a full suite's load (#470). A
// bind straight after the close loses to that linger, about one cut in twenty
// under stress, so every bind of a number this harness just let go waits it out.

// udpPortLetGoWithin is how long a bind waits for the kernel to free a UDP port
// whose every socket has already been closed. A port still bound at the deadline
// is held by somebody, and the error names who.
const udpPortLetGoWithin = 5 * time.Second

// bindUDPPort binds 127.0.0.1:port, retrying every 5 ms while the error is
// address-in-use, until udpPortLetGoWithin. It returns the socket, or the error
// with lsof's holders when the port never came free.
func bindUDPPort(port int) (*net.UDPConn, error) {
	address := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	deadline := time.Now().Add(udpPortLetGoWithin)
	for {
		socket, err := net.ListenUDP("udp4", address)
		if err == nil {
			return socket, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("the bind failed other than on address-in-use, so it was not retried: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w, still after %s; held by:\n%s", err, udpPortLetGoWithin, udpPortHolders(port))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// udpPortHolders is lsof's list of the processes holding a UDP port, bounded so
// that a hung lsof cannot hold up teardown.
func udpPortHolders(port int) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	holders, err := exec.CommandContext(ctx, "lsof", "-nP", fmt.Sprintf("-iUDP:%d", port)).Output()
	if len(holders) == 0 {
		return fmt.Sprintf("lsof listed no holder (lsof: %v)", err)
	}
	return string(holders)
}

// udpSenderEnv makes the test binary a sender: it sends a datagram every 200 µs
// to the port this variable names, until its stdin ends.
const udpSenderEnv = "FLUXPACKR_LIVE_UDP_SENDER_PORT"

// TestAPortClosedUnderAFeedBindsAgain is cutLeg's case, the one reclaimUDP
// serves: a socket another process is feeding is closed while that process
// still sends, and the port is bound again straight away. Each cycle's sender
// is this test binary re-executed, and four loops of cycles run side by side;
// every bind must win. A single bind loses a few cycles in a hundred on Darwin.
// Linux has no linger, so there this test passes either way.
func TestAPortClosedUnderAFeedBindsAgain(t *testing.T) {
	if port := os.Getenv(udpSenderEnv); port != "" {
		sendUntilStdinEnds(port)
		return
	}
	const workers, cycles = 4, 100
	var lost, total atomic.Int64
	var first atomic.Value
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range cycles {
				total.Add(1)
				if err := closeUnderAFeedAndBindAgain(); err != nil {
					lost.Add(1)
					first.CompareAndSwap(nil, err.Error()) // one type: the causes differ
				}
			}
		}()
	}
	wg.Wait()
	if n := lost.Load(); n > 0 {
		t.Errorf("%d of %d binds of a port closed under a feed lost, so a cut leg's relay port "+
			"would sit in the kernel's pool for the rest of the cut; first: %v", n, total.Load(), first.Load())
	}
	t.Logf("%d binds, %d lost", total.Load(), lost.Load())
}

// closeUnderAFeedAndBindAgain is one cycle: bind a port, have a sender feed it,
// close it while the sender still sends, and bind it again.
func closeUnderAFeedAndBindAgain() error {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		return err
	}
	port := socket.LocalAddr().(*net.UDPAddr).Port
	fed, read := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(read)
		buf := make([]byte, 2048)
		for n := 1; ; n++ {
			if _, _, err := socket.ReadFromUDP(buf); err != nil {
				return
			}
			if n == 100 {
				close(fed)
			}
		}
	}()
	sender := exec.Command(os.Args[0], "-test.run=^TestAPortClosedUnderAFeedBindsAgain$")
	sender.Env = append(os.Environ(), fmt.Sprintf("%s=%d", udpSenderEnv, port))
	stop, err := sender.StdinPipe()
	if err == nil {
		err = sender.Start()
	}
	if err != nil {
		_ = socket.Close()
		return err
	}
	defer func() { _ = stop.Close(); _ = sender.Wait() }()
	select {
	case <-fed:
	case <-time.After(5 * time.Second):
		_ = socket.Close()
		return fmt.Errorf("port %d: the sender's datagrams never arrived", port)
	}
	_ = socket.Close() // the sender is still sending
	<-read
	again, err := bindUDPPort(port)
	if err != nil {
		return err
	}
	return again.Close()
}

// sendUntilStdinEnds is the sender's side of the test above.
func sendUntilStdinEnds(port string) {
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()
	n, err := strconv.Atoi(port)
	if err != nil {
		os.Exit(2)
	}
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		os.Exit(2)
	}
	to, datagram := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: n}, make([]byte, 1328)
	for {
		_, _ = socket.WriteToUDP(datagram, to)
		time.Sleep(200 * time.Microsecond)
	}
}
