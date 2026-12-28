//go:build unix

package ingest

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/handoff"
	"github.com/Eyevinn/open-origin/internal/ingest/sockbuf"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The udp reader through a takeover, over real sockets (ADR-0017, #2263, #2264):
// a socket passed and read by one process at a time, and what the reader does
// while its taker stalls, goes away or is refused. The hand-off's own sequence
// is held by its package's handoff_test.go, and the same through serve by
// cmd/open-origin's.

// TestADatagramSocketPassedIsReadOnceByTheOldReaderThenTheNew is #2263's
// criterion 1 and 3: an input's socket and the channel's anchor cross the
// hand-off socket; listen in the new process takes the passed socket rather
// than binding; and with one reader at a time (rule e), every datagram is read
// exactly once, those queued before the old reader stopped included.
func TestADatagramSocketPassedIsReadOnceByTheOldReaderThenTheNew(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	old, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	anchors := map[api.ChannelID]api.TimingAnchor{
		"news": {PTS: 8_100_000, At: time.Date(2026, 11, 22, 9, 0, 2, 0, time.UTC)},
	}

	sender, err := net.DialUDP("udp4", nil, old.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	send := func(from, to int) {
		for i := from; i < to; i++ {
			if _, err := sender.Write([]byte(strconv.Itoa(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	seen := map[int]int{}
	read := func(conn *net.UDPConn, n int) {
		buf := make([]byte, 64)
		for range n {
			_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
			size, err := conn.Read(buf)
			if err != nil {
				t.Fatalf("read %d of %d: %v", len(seen), n, err)
			}
			i, _ := strconv.Atoi(string(buf[:size]))
			seen[i]++
		}
	}

	send(0, 100)
	read(old, 40) // the old reader is part way through its queue

	_, received := takingOver(t, func() handoff.Offer {
		offer := onlySocket(address.String())()
		offer.Anchors = anchors
		return offer
	})
	if got := received.Anchors["news"]; got.PTS != anchors["news"].PTS || !got.At.Equal(anchors["news"].At) {
		t.Errorf("the anchor arrived as %+v, want %+v", got, anchors["news"])
	}
	handoff.Inherit(received.Sockets)
	taken, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen after the hand-off: %v", err)
	}
	defer func() { _ = taken.Close() }()
	if taken.LocalAddr().String() != old.LocalAddr().String() {
		t.Fatalf("listen bound %s rather than taking the passed socket on %s", taken.LocalAddr(), old.LocalAddr())
	}

	_ = old.Close() // its queue ends; the new reader reads from here
	send(100, 201)  // 200 is the end: the queue is FIFO, so nothing is left after it
	for seen[200] == 0 {
		read(taken, 1)
	}
	for i := range 201 {
		if seen[i] != 1 {
			t.Errorf("datagram %d was read %d times, want once", i, seen[i])
		}
	}
}

// handedSocket is a datagram socket as dialSocket builds one for key, with
// the queue a takeover installed for it, if any.
func handedSocket(conn *net.UDPConn, key string) *datagramSocket {
	socket := &datagramSocket{conn: conn, buffer: make([]byte, readBufferSize), oob: make([]byte, stampSpace),
		clock: timing.SystemClock{}, wall: time.Now, key: key}
	if q := handoff.QueueFor(key); q != nil {
		socket.queue.Store(q)
	}
	return socket
}

// serveTakeover answers a taker on a fresh hand-off socket at path with offer,
// and hands over the running node's half of the takeover, open until the test
// ends, as a node's is until its takenOver returns.
func serveTakeover(t *testing.T, offer func() handoff.Offer) (path string, running <-chan *handoff.Handoff) {
	t.Helper()
	t.Cleanup(handoff.ReadAgain)
	path = filepath.Join(testsupport.ShortTempDir(t), "handoff.sock")
	listener, err := handoff.Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	handed, finish := make(chan *handoff.Handoff, 1), make(chan struct{})
	served := make(chan error, 1)
	go func() {
		served <- handoff.Serve(listener, offer, func(h *handoff.Handoff) { handed <- h; <-finish })
	}()
	t.Cleanup(func() {
		close(finish)
		_ = listener.Close()
		<-served
	})
	return path, handed
}

// takingOver runs one takeover of offer, and returns the running node's half and
// the taker's.
func takingOver(t *testing.T, offer func() handoff.Offer) (*handoff.Handoff, *handoff.Taking) {
	t.Helper()
	path, running := serveTakeover(t, offer)
	taking, err := handoff.Takeover(t.Context(), path)
	if err != nil {
		t.Fatalf("Takeover: %v", err)
	}
	t.Cleanup(taking.Close)
	return <-running, taking
}

// pausedTakeover is takingOver to a taker that reads nothing the running node
// sends until the test runs its read: one stopped, as a descheduled or stopped
// process is.
func pausedTakeover(t *testing.T, offer func() handoff.Offer) (*handoff.Handoff, *handoff.Taking, func()) {
	t.Helper()
	path, running := serveTakeover(t, offer)
	taking, read, err := handoff.TakeoverUnread(t.Context(), path)
	if err != nil {
		t.Fatalf("TakeoverUnread: %v", err)
	}
	t.Cleanup(taking.Close) // the first cleanup to run: lets go a running node blocked on it
	return <-running, taking, read
}

// onlySocket offers the node's datagram sockets, all but key's closed: another
// test's.
func onlySocket(key string) func() handoff.Offer {
	return func() handoff.Offer {
		sockets := handoff.DatagramSockets()
		for k, file := range sockets {
			if k != key {
				_ = file.Close()
				delete(sockets, k)
			}
		}
		return handoff.Offer{Sockets: sockets}
	}
}

// waitFor fails the test unless ch closes within the wait cap.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("%s never happened", what)
	}
}

// TestOneProcessReadsEachSocketThroughATakeover is #2264's criterion 1 at the
// read, under rule b (the user, 2026-11-24): the running node goes on reading
// after it passed its sockets and forwards every datagram it reads; the taker
// reads only those, in order, until the running node stopped reading (End),
// and the socket after them. So one process reads the socket at a time, and
// every datagram is the taker's once, none lost between the two and none read
// twice.
func TestOneProcessReadsEachSocketThroughATakeover(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)

	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	send := func(from, to int) {
		for i := from; i < to; i++ {
			if _, err := sender.Write([]byte(strconv.Itoa(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	read := func(socket *datagramSocket) int {
		_ = socket.conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
		datagram, _, err := socket.receive(t.Context())
		if err != nil {
			t.Fatalf("receive: %v", err)
		}
		i, _ := strconv.Atoi(string(datagram))
		return i
	}

	send(0, 100)
	for range 40 { // before the takeover: the running node's alone
		read(running)
	}
	h, taking := takingOver(t, onlySocket(key))
	taking.Queue()
	handoff.Inherit(taking.Sockets)
	inherited, err := handoff.InheritedUDP(key)
	if err != nil || inherited == nil {
		t.Fatalf("taking the passed socket: %v", err)
	}
	defer func() { _ = inherited.Close() }()
	taker := handedSocket(inherited, key)

	for range 30 { // forwarded: the taker's as well as the running node's
		read(running)
	}
	if err := h.End(h.Newest()); err != nil {
		t.Fatalf("End: %v", err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	if datagram, _, err := running.receive(stopped); datagram != nil || err != nil {
		t.Errorf("the running node read %q (%v) after it stopped reading for its taker", datagram, err)
	}
	handoff.ReadAgain() // the two processes are one here: the taker's never ceased

	send(100, 201)
	seen := map[int]int{}
	var order []int
	for seen[200] == 0 {
		i := read(taker)
		seen[i]++
		order = append(order, i)
	}
	for i := 40; i <= 200; i++ {
		if seen[i] != 1 {
			t.Errorf("the taker read datagram %d %d times, want once", i, seen[i])
		}
	}
	for n, i := range order[:min(30, len(order))] {
		if i != 40+n {
			t.Fatalf("the taker's read %d is datagram %d, want %d: the forwarded ones come first, in order",
				n, i, 40+n)
		}
	}
}

// TestAReadBlockedOnAnEmptySocketWaitsOnceTheRunningNodeEnds holds a read that
// was already waiting for a datagram when End stopped the reads (#2264): the
// deadline that wakes it is the takeover's and not a fault of the socket, so the
// read waits. One returned as an error is a lost input, which its branch would
// redial, on a socket the taker reads.
func TestAReadBlockedOnAnEmptySocketWaitsOnceTheRunningNodeEnds(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	h, _ := takingOver(t, onlySocket(key))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	first, last := make(chan struct{}), make(chan error, 1)
	go func() {
		if _, _, err := running.receive(ctx); err != nil {
			last <- err
			return
		}
		close(first)
		_, _, err := running.receive(ctx) // nothing more is sent: it blocks on the socket
		last <- err
	}()
	if _, err := sender.Write([]byte("the only one")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, first, "the running node reading its one datagram")
	if err := h.End(h.Newest()); err != nil { // returns with no read under way
		t.Fatalf("End: %v", err)
	}
	cancel()
	select {
	case err := <-last:
		if err != nil {
			t.Errorf("the read End woke returned %v, want it to wait", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the read End woke never returned, its context done")
	}
}

// TestARefusedTakerNeverReadsItsSocket is the other half of the refusal: a
// taker refused reads nothing from the socket the running node still reads, even
// with a datagram waiting there, which stays the running node's to read.
func TestARefusedTakerNeverReadsItsSocket(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()

	h, taking := takingOver(t, onlySocket(key))
	taking.Queue()
	taker := handedSocket(conn, key)
	h.Refuse(errors.New("the test refuses it"))
	waitFor(t, taking.Gone(), "the taker reading the refusal")
	if _, ended, handed := taking.Queued(key); !ended || handed {
		t.Fatalf("the refused taker's queue ended=%v handed=%v, want ended unhanded", ended, handed)
	}
	if _, err := sender.Write([]byte("the running node's")); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // a read that reads nothing waits on ctx
	if datagram, _, err := taker.receive(ctx); datagram != nil || err != nil {
		t.Errorf("the refused taker read %q (%v) from the running node's socket", datagram, err)
	}
	if datagram, _, err := running.receive(t.Context()); string(datagram) != "the running node's" || err != nil {
		t.Errorf("the running node read %q (%v), want the datagram waiting in its socket", datagram, err)
	}
}

// TestATakerThatStopsReadingHasTheTakeoverTakenBack is #2314's criterion (the
// user, 2026-11-24): with the taker's reads stopped, the running node's udp
// reader reads on, forwarding what it can and never waiting; the first frame
// the hand-off connection cannot take at once ends the forwarding and decides
// the gate against the takeover, and the taker, reading the connection's end
// before a seal, never reads its socket. Both ends asked for sockbuf.UDP per
// forwarded socket (decision 2).
func TestATakerThatStopsReadingHasTheTakeoverTakenBack(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()

	h, taking, read := pausedTakeover(t, onlySocket(key))
	for side, buffer := range map[string]func() (int, int){"running node's send": h.Buffer, "taker's receive": taking.Buffer} {
		if asked, granted := buffer(); asked != sockbuf.UDP || granted <= 0 {
			t.Errorf("the %s buffer asked %d and read back %d, want %d asked and a grant read back",
				side, asked, granted, sockbuf.UDP)
		}
	}

	// Send and read in step, so the udp socket never drops: far past what the
	// hand-off connection holds, then on for as many reads again.
	payload := make([]byte, datagramSize)
	type outcome struct {
		forwarded, after int
		err              error
	}
	done := make(chan outcome, 1)
	go func() {
		var o outcome
		defer func() { done <- o }()
		for o.after < 100 && o.forwarded < 1<<16 {
			if _, o.err = sender.Write(payload); o.err != nil {
				return
			}
			_ = running.conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
			if _, _, o.err = running.receive(t.Context()); o.err != nil {
				return
			}
			select {
			case <-h.Agreed():
				o.after++
			default:
				o.forwarded++
			}
		}
	}()
	var o outcome
	select {
	case o = <-done:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node's udp reader stopped reading: its forward waits on a taker that reads nothing")
	}
	if o.err != nil {
		t.Fatalf("the running node's read: %v", o.err)
	}
	if o.after < 100 {
		t.Fatalf("the takeover was never taken back: %d datagrams forwarded to a taker that reads nothing",
			o.forwarded)
	}
	t.Logf("%d datagrams of %d bytes forwarded before the hand-off connection stalled", o.forwarded, datagramSize)
	if err := h.GateErr(); !errors.Is(err, handoff.ErrTakerStalled) {
		t.Errorf("the gate decided %v, want %v", err, handoff.ErrTakerStalled)
	}
	if handoff.Forwarding() {
		t.Error("the running node still forwards to a taker that stopped reading")
	}
	if err := h.Seal(nil); !errors.Is(err, handoff.ErrTakerStalled) {
		t.Errorf("Seal on a stalled connection returned %v, want %v and nothing sent", err, handoff.ErrTakerStalled)
	}

	h.Close() // as hand returns: the take-back
	go read()
	waitFor(t, taking.Sealed(), "the taker reading the running node's end")
	if taking.Outcome() == nil {
		t.Error("the taker read a connection closed before a seal as sealed")
	}
	if _, ended, handed := taking.Queued(key); !ended || handed {
		t.Errorf("the taker's queue ended=%v handed=%v, want ended and never handed", ended, handed)
	}
}

// stallAfterTheSeal seals h towards a taker that reads nothing, then sends and
// reads datagrams in step on running, so the udp socket never drops, until a
// forward the hand-off connection cannot take pauses the reads. It returns how
// many datagrams the running node read, every one forwarded or kept.
func stallAfterTheSeal(t *testing.T, h *handoff.Handoff, running *datagramSocket, sender *net.UDPConn) int {
	t.Helper()
	if err := h.Seal(nil); err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, datagramSize)
	read := 0
	for handoff.Halted() == nil {
		if read == 1<<16 || !handoff.Forwarding() {
			t.Fatalf("after %d datagrams the reads never paused: a stall after the seal took the takeover back", read)
		}
		if _, err := sender.Write(payload); err != nil {
			t.Fatal(err)
		}
		_ = running.conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
		if _, _, err := running.receive(t.Context()); err != nil {
			t.Fatalf("the running node's read: %v", err)
		}
		read++
	}
	return read
}

// The lines a stall after the seal tells (#2665 (2), the user 2026-12-10): as
// the reads pause, and as they end or resume.
const (
	pausedLine  = `level=WARN msg="the process taking this node over stopped reading what this node forwards after the seal`
	endedLine   = `level=WARN msg="this node's udp socket reads, paused since a stall after the seal, end here`
	resumedLine = `level=WARN msg="this node resumes reading its udp sockets, paused since a stall after the seal: ` +
		`the process taking it over went away or did not answer within the drain timeout, or this node stops; ` +
		`what overflowed a socket's kernel buffer meanwhile is lost"`
)

// pauseLogged is where h tells of a stall after the seal.
func pauseLogged(h *handoff.Handoff) *safeBuffer {
	logs := &safeBuffer{}
	h.LogTo(slog.New(slog.NewTextHandler(logs, nil)))
	return logs
}

// TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers is
// #2314's decision for a stall between 'S' and 'A' (the user, 2026-11-24): the
// running node stops reading and keeps the connection open, so what arrives
// waits in the socket's own buffer; once the taker answers and reads, End
// sends what the node read and could not send ahead of its 'E', and the taker
// has every datagram the node read, the rest still in the socket for it.
func TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()

	h, taking, resume := pausedTakeover(t, onlySocket(key))
	logs := pauseLogged(h)
	read := stallAfterTheSeal(t, h, running, sender)
	t.Logf("%d datagrams of %d bytes read before the hand-off connection stalled", read, datagramSize)
	if err := h.GateErr(); err != nil {
		t.Errorf("a stall after the seal decided the gate %v", err)
	}
	const waiting = 50
	for range waiting {
		if _, err := sender.Write(make([]byte, datagramSize)); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // a paused read waits on ctx
	if datagram, _, err := running.receive(ctx); datagram != nil || err != nil {
		t.Fatalf("the paused running node read %d bytes (%v) from its socket", len(datagram), err)
	}

	taking.Answer()
	waitFor(t, h.Answered(), "the running node reading the answer")
	if err := h.Err(); err != nil {
		t.Fatalf("the answer read as %v", err)
	}
	go resume()
	held := func() int { datagrams, _, _ := taking.Queued(key); return datagrams }
	for deadline := time.Now().Add(testsupport.WaitCap(t)); held() < read-1; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the taker read %d of the %d datagrams forwarded", held(), read-1)
		}
	}
	if err := h.End(h.Newest()); err != nil {
		t.Fatalf("End to a taker that answered and read: %v", err)
	}
	h.Close()
	if logged := logs.String(); strings.Count(logged, pausedLine) != 1 || strings.Count(logged, endedLine) != 1 ||
		strings.Contains(logged, resumedLine) {
		t.Errorf("a pause the answer ended was not told once as it paused and once as it ended:\n%s", logged)
	}
	waitFor(t, taking.Gone(), "the taker reading the running node's end")
	if err := taking.Outcome(); err != nil {
		t.Errorf("the taker's outcome is %v", err)
	}
	if got, _, handed := taking.Queued(key); got != read || !handed {
		t.Errorf("the taker holds %d datagrams, handed=%v; want the %d the running node read, and the socket",
			got, handed, read)
	}
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	buffer := make([]byte, datagramSize)
	for i := range waiting {
		if _, _, err := conn.ReadFromUDP(buffer); err != nil {
			t.Fatalf("datagram %d of the %d sent while the reads paused is not in the socket: %v", i, waiting, err)
		}
	}
}

// TestATakerGoneBetweenTheSealAndTheAnswerResumesTheReads is the other end of
// that pause (the user, 2026-11-24): a taker that goes instead of answering
// leaves the running node reading again, from what waited in its socket.
func TestATakerGoneBetweenTheSealAndTheAnswerResumesTheReads(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()

	h, taking, _ := pausedTakeover(t, onlySocket(key))
	logs := pauseLogged(h)
	stallAfterTheSeal(t, h, running, sender)
	if _, err := sender.Write([]byte("waited")); err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	go func() {
		datagram, _, _ := running.receive(t.Context())
		got <- datagram
	}()

	taking.Close() // without an answer
	waitFor(t, h.Answered(), "the running node reading the taker's end")
	if h.Err() == nil {
		t.Fatal("a taker that went away was read as having answered")
	}
	h.Close() // as hand returns: the take-back
	select {
	case datagram := <-got:
		if string(datagram) != "waited" {
			t.Errorf("the resumed read returned %q, want the datagram that waited in the socket", datagram)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node's reads stayed paused after its taker went away")
	}
	if logged := logs.String(); strings.Count(logged, pausedLine) != 1 || strings.Count(logged, resumedLine) != 1 ||
		strings.Contains(logged, endedLine) {
		t.Errorf("a pause its taker's going ended was not told once as it paused and once as it resumed:\n%s", logged)
	}
}

// TestATakerResumedAfterTheTakeBackReadsNoSocket is #2347 (R2-1 of the #2343
// review): a taker wedged past the drain timeout after the seal has a full
// connection, so the running node's refusal is kept and never sent, and its
// take-back closes the connection. The resumed taker reads 'S' and the end;
// that is no hand-over, since the running node may have taken its terms back,
// so its queue stays unhanded and it reads nothing of the socket the running
// node reads, until the taker, having answered and found its terms its own,
// hands it (Hand).
func TestATakerResumedAfterTheTakeBackReadsNoSocket(t *testing.T) {
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	key := address.String()
	conn, err := listen(t.Context(), address)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = conn.Close() }()
	running := handedSocket(conn, key)
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()

	h, taking, resume := pausedTakeover(t, onlySocket(key))
	stallAfterTheSeal(t, h, running, sender)
	h.Refuse(errors.New("the taker did not answer")) // kept: the connection takes nothing
	h.Close()                                        // as hand returns, after the take-back
	if _, err := sender.Write([]byte("the running node's")); err != nil {
		t.Fatal(err)
	}
	taking.Queue()
	go resume() // the taker resumes
	waitFor(t, taking.Gone(), "the resumed taker reading the running node's end")
	if refused := taking.Refused(); refused != nil {
		t.Fatalf("the refusal reached the taker (%v): the premise is a refusal that never arrives", refused)
	}
	q := handoff.QueueFor(key)
	for held, _, _ := taking.Queued(key); held > 0; held-- { // what was forwarded before the stall
		if _, state := q.Next(t.Context()); state != handoff.QueueGot {
			t.Fatalf("draining the forwarded datagrams found state %d", state)
		}
	}
	taker := handedSocket(conn, key)
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // a read that reads nothing waits on ctx
	datagram, _, err := taker.receive(ctx)
	if datagram != nil || err != nil {
		t.Fatalf("the resumed taker read %q (%v) from the socket the running node took back", datagram, err)
	}
	taking.Hand() // answered, and its terms its own
	datagram, _, err = taker.receive(t.Context())
	if string(datagram) != "the running node's" || err != nil {
		t.Errorf("once handed the taker read %q (%v), want the datagram waiting in the socket", datagram, err)
	}
}
