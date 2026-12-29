package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// A concern file: binding a loopback UDP port again after its socket closed
// (dev-470, dev-796). It has no build tag so that `make test` holds the bind helper,
// and harness_live_test.go's udpPortLetGo and reclaimUDP are its callers.
//
// Darwin keeps a closed loopback UDP socket's port bound for a few milliseconds
// when another process was feeding it, with no process owning it: at most 13 ms
// over 3168 cuts under stress, up to 1.25 s under a full suite's load (dev-470). A
// bind straight after the close loses to that linger, about one cut in twenty
// under stress, so every bind of a number this harness just let go waits it out.

// udpPortLetGoWithin is how long a bind waits for the kernel to free a UDP port
// whose every socket has already been closed. A port still bound at the deadline
// is held by somebody, and the error names who.
const udpPortLetGoWithin = 5 * time.Second

// bindUDPPort binds 127.0.0.1:port, retrying every 5 ms while the error is
// address-in-use, until udpPortLetGoWithin. It returns the socket, or the error
// with lsof's holders when the port never came free.
func bindUDPPort(port int) (*net.UDPConn, error) { return bindUDPPortWithin(port, udpPortLetGoWithin) }

// bindUDPPortWithin is bindUDPPort over a window of the caller's choosing. A lost
// bind's error counts its attempts and names the longest gap between two, which
// tell a machine stall (few attempts, one gap of seconds) from a long linger
// (about window/5ms attempts, gaps near 5 ms), dev-1877.
func bindUDPPortWithin(port int, window time.Duration) (*net.UDPConn, error) {
	address := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	deadline := time.Now().Add(window)
	attempts, longest, last := 0, time.Duration(0), time.Now()
	for {
		now := time.Now()
		longest, last = max(longest, now.Sub(last)), now
		attempts++
		socket, err := net.ListenUDP("udp4", address)
		if err == nil {
			return socket, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, fmt.Errorf("the bind failed other than on address-in-use, so it was not retried: %w", err)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%w, still after %s over %d attempts, the longest gap between two %s; held by:\n%s",
				err, window, attempts, longest.Round(time.Millisecond), udpPortHolders(port, 2*time.Second))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// udpPortHolders is lsof's list of the processes holding a UDP port, bounded by
// within so that a hung lsof cannot hold up teardown.
func udpPortHolders(port int, within time.Duration) string {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	holders, err := exec.CommandContext(ctx, "lsof", "-nP", fmt.Sprintf("-iUDP:%d", port)).Output()
	if len(holders) == 0 {
		return fmt.Sprintf("lsof listed no holder within %s (lsof: %v)", within, err)
	}
	return string(holders)
}

// afterTheDeadline is what a lost bind says about its port over one more window:
// how long until a bind of it won, or that none did, and whom lsof lists holding
// it meanwhile. dev-1795's lost binds came with lsof killed at 2s each time, so
// whether the kernel's linger outlived udpPortLetGoWithin or another socket had
// taken the number was never told. A linger ends in a win with nobody listed;
// another socket is listed and no bind wins (this test's own are listed under
// its pid, or as its senders). lsof runs beside the binds with the same window,
// so it adds nothing to what the red costs.
func afterTheDeadline(port int, window time.Duration) string {
	holders := make(chan string, 1)
	go func() { holders <- udpPortHolders(port, window) }()
	address := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port}
	won := fmt.Sprintf("no bind won within a further %s", window)
	for start := time.Now(); time.Since(start) < window; time.Sleep(5 * time.Millisecond) {
		if socket, err := net.ListenUDP("udp4", address); err == nil {
			won = fmt.Sprintf("a bind won %s later", time.Since(start).Round(time.Millisecond))
			_ = socket.Close()
			break
		}
	}
	return fmt.Sprintf("%s; this test is pid %d; meanwhile held by:\n%s", won, os.Getpid(), <-holders)
}

// udpSenderEnv makes the test binary a sender: it sends a datagram every 200 µs
// to the port this variable names, until its stdin ends.
const udpSenderEnv = "OPEN_ORIGIN_LIVE_UDP_SENDER_PORT"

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
	var tally bindTally
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range cycles {
				tally.add(closeUnderAFeedAndBindAgain(fedWithin))
			}
		}()
	}
	wg.Wait()
	for _, red := range tally.reds() {
		t.Error(red)
	}
	t.Logf("%d cycles, %d never fed, %d binds, %d lost", tally.cycles.Load(), tally.unfed.Load(),
		tally.cycles.Load()-tally.unfed.Load(), tally.lost.Load())
}

// TestASenderThatNeverFedItsPortIsNoLostBind is the split dev-1795 made: a cycle
// whose sender's datagrams did not arrive tried no bind, so it reds on its own
// line and is not counted as a lost bind.
func TestASenderThatNeverFedItsPortIsNoLostBind(t *testing.T) {
	var tally bindTally
	tally.add(closeUnderAFeedAndBindAgain(time.Millisecond)) // a re-executed sender cannot send 100 datagrams in 1 ms
	if reds := tally.reds(); len(reds) != 1 || !strings.HasPrefix(reds[0], "1 of 1 cycles tried no bind") {
		t.Errorf("a cycle whose sender never fed its port was reported as %q", reds)
	}
}

// errNeverFed is a cycle that stopped before its bind: the sender's datagrams did
// not arrive, so the port was never closed under a feed (dev-1795).
var errNeverFed = errors.New("the sender's datagrams never arrived")

// fedWithin is how long a cycle waits for its sender's first 100 datagrams.
const fedWithin = 5 * time.Second

// bindTally counts a run's cycles, the binds among them that lost, and apart
// from both the cycles whose sender never fed the port, which tried no bind.
type bindTally struct {
	cycles, lost, unfed   atomic.Int64
	firstLost, firstUnfed atomic.Value // one type each: the causes differ
}

func (b *bindTally) add(err error) {
	b.cycles.Add(1)
	switch {
	case errors.Is(err, errNeverFed):
		b.unfed.Add(1)
		b.firstUnfed.CompareAndSwap(nil, err.Error())
	case err != nil:
		b.lost.Add(1)
		b.firstLost.CompareAndSwap(nil, err.Error())
	}
}

// reds is what a run fails on, one line for lost binds and one for cycles never fed.
func (b *bindTally) reds() []string {
	var reds []string
	if n := b.lost.Load(); n > 0 {
		reds = append(reds, fmt.Sprintf("%d of %d binds of a port closed under a feed lost, so a cut leg's relay port "+
			"would sit in the kernel's pool for the rest of the cut; first: %v", n, b.cycles.Load()-b.unfed.Load(), b.firstLost.Load()))
	}
	if n := b.unfed.Load(); n > 0 {
		reds = append(reds, fmt.Sprintf("%d of %d cycles tried no bind: their sender never fed the port, "+
			"which is not a lost bind (dev-1795); first: %v", n, b.cycles.Load(), b.firstUnfed.Load()))
	}
	return reds
}

// closeUnderAFeedAndBindAgain is one cycle: bind a port, have a sender feed it,
// close it while the sender still sends, and bind it again. A sender whose first
// 100 datagrams have not arrived within fed ends the cycle with errNeverFed.
func closeUnderAFeedAndBindAgain(fed time.Duration) error {
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		return err
	}
	port := socket.LocalAddr().(*net.UDPAddr).Port
	full, read := make(chan struct{}), make(chan struct{})
	var arrived atomic.Int64
	go func() {
		defer close(read)
		buf := make([]byte, 2048)
		for {
			if _, _, err := socket.ReadFromUDP(buf); err != nil {
				return
			}
			if arrived.Add(1) == 100 {
				close(full)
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
	case <-full:
	case <-time.After(fed):
		_ = socket.Close()
		return fmt.Errorf("port %d: %w: %d of 100 within %s", port, errNeverFed, arrived.Load(), fed)
	}
	_ = socket.Close() // the sender is still sending
	<-read
	again, err := bindUDPPort(port)
	if err != nil {
		return fmt.Errorf("%w\n%s", err, afterTheDeadline(port, udpPortLetGoWithin))
	}
	return again.Close()
}

// TestALostBindSaysWhetherItsPortCameFree is the red the test above gives when
// a bind loses: it tells a port that came free after the bound (a bind wins
// later) from one somebody kept (none does), dev-1795.
func TestALostBindSaysWhetherItsPortCameFree(t *testing.T) {
	holder, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	port := holder.LocalAddr().(*net.UDPAddr).Port
	if got := afterTheDeadline(port, 200*time.Millisecond); !strings.HasPrefix(got, "no bind won") {
		t.Errorf("a port held throughout was reported as %q", got)
	}
	_, err = bindUDPPortWithin(port, 100*time.Millisecond)
	if err == nil || !regexp.MustCompile(`still after 100ms over \d+ attempts, the longest gap between two [0-9.]+m?s; held by`).MatchString(err.Error()) {
		t.Errorf("a lost bind's error does not count its attempts and name its longest gap: %v", err)
	}
	time.AfterFunc(50*time.Millisecond, func() { _ = holder.Close() })
	if got := afterTheDeadline(port, udpPortLetGoWithin); !strings.HasPrefix(got, "a bind won") {
		t.Errorf("a port let go of 50ms in was reported as %q", got)
	}
}

// sendUntilStdinEnds is the sender's side of TestAPortClosedUnderAFeedBindsAgain.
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
