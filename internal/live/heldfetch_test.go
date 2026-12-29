package live

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// The drain lanes' held fetch, untagged so its one property that does not need
// a node is held in `make check`: the fetch's own pipeline must not be what cuts
// a response the drain lets finish (dev-2031).

// heldFetchVolume is how many bytes of delivery response the held connection
// asks for and never reads. It is the whole trick: nothing here can make the
// origin's handler slow, so instead it is given more to write than any socket
// can hold, and the handler blocks mid-write. A connection whose handler is
// still running is in http.Server's active set, which is what keeps
// Listeners.Shutdown waiting on it.
//
// The obvious technique — one request over a socket opened with a tiny
// SO_RCVBUF — was written first and does not survive contact with macOS, whose
// TCP resets the receive buffer to its own auto-tuned size the moment the
// socket connects (measured: a 2048-byte request came back as 326640, and a
// 470 KiB segment went out in full without the client reading a byte). Volume
// does not depend on a socket option being honoured, and 16 MiB is far past any
// plausible pair of send and receive buffers.
const heldFetchVolume = 16 << 20

// originReadBuffer is how many bytes of request net/http's server takes off a
// connection ahead of the one it is answering: conn.serve reads requests
// through a bufio.Reader of bufio's default size (newBufioReader in
// net/http/server.go). A draining server closes the connection after the
// response it is writing, and a close with request bytes still unread in the
// kernel is a TCP reset, which throws away whatever of that response the socket
// had not yet delivered (dev-2031). So the pipeline is capped at what the origin
// has read already. That holds only if the whole pipeline, one write of at most
// 4096 B, lands in the server's first read, which loopback's MSS (16 KB on
// macOS, 64 KB on Linux) guarantees and every lane dials loopback; over a real
// network it could arrive in pieces behind a blocked handler. The volume above is a goal the cap may cut short: at
// the smallest segment the matrix serves (cmafposter, about 275 KB) the cap
// still asks for some 12 MB.
const originReadBuffer = 4096

// heldFetch is the delivery traffic this scenario controls the completion of.
//
// It is spoken by hand rather than through http.Client for two reasons a client
// does not give up: pipelining several requests onto one connection without
// waiting for the answers, and stopping reading a response mid-body without
// cancelling the request. A cancelled request is not an in-flight one — it is a
// client that went away, which is the case NFR-13 is not about.
//
// The requests are all for the same position, because what is being held open
// is the *connection*, and one position that is already whole makes the "it
// finished, byte for byte" assertion exact.
type heldFetch struct {
	conn     net.Conn
	reader   *bufio.Reader
	first    *http.Response
	requests int
}

// holdFetch pipelines GETs for segment over conn, an open connection to addr's
// origin, and reads the first answer's headers.
func holdFetch(t *testing.T, conn net.Conn, addr, segment string, reference []byte) *heldFetch {
	t.Helper()

	// No Connection header: HTTP/1.1 keeps the connection alive by default, and
	// asking for a close would have the origin serve one request and stop
	// reading the rest.
	request := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", segment, addr)
	requests := min(heldFetchVolume/len(reference)+1, originReadBuffer/len(request))
	if _, err := io.WriteString(conn, strings.Repeat(request, requests)); err != nil {
		_ = conn.Close()
		t.Fatalf("writing %d held requests: %v", requests, err)
	}

	// A small reader for the same reason nothing reads the bodies: every byte
	// buffered here is a byte the origin managed to hand off.
	reader := bufio.NewReaderSize(conn, 1024)
	//nolint:bodyclose // heldFetch.Close closes it; holding a response open past
	// the call that read its headers is the whole technique.
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("reading the first held response's headers: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		_ = conn.Close()
		t.Fatalf("GET %s over the held connection = %d, want 200", segment, response.StatusCode)
	}
	return &heldFetch{conn: conn, reader: reader, first: response, requests: requests}
}

// readSome takes the first n bytes of the first body, which is what makes the
// exchange observably under way rather than merely dispatched: the origin has
// read a request and started answering it.
func (f *heldFetch) readSome(t *testing.T, n int) []byte {
	t.Helper()
	body := make([]byte, n)
	if _, err := io.ReadFull(f.first.Body, body); err != nil {
		t.Fatalf("reading the first %d bytes of the held response: %v", n, err)
	}
	return body
}

// finish reads every answer the origin still has for this connection and holds
// each one to being whole.
//
// A draining http.Server finishes the response it is writing and then closes
// the connection rather than picking up the next pipelined request, so the read
// loop ending in an error is the expected shape and is not itself a failure.
// What would be a failure is a *body* that ends early: that is the drain having
// dropped a response it had already begun, which is the one thing NFR-13
// promises it will not do.
func (f *heldFetch) finish(t *testing.T, opening, reference []byte) int {
	t.Helper()

	rest, err := io.ReadAll(f.first.Body)
	if err != nil {
		t.Fatalf("the in-flight segment response did not finish: %v "+
			"(NFR-13 completes responses that were already under way)", err)
	}
	served := make([]byte, 0, len(opening)+len(rest))
	served = append(served, opening...)
	served = append(served, rest...)
	if !bytes.Equal(served, reference) {
		t.Fatalf("the held response was truncated by the drain: %d bytes of %d (NFR-13)",
			len(served), len(reference))
	}

	whole := 1
	for whole < f.requests {
		response, err := http.ReadResponse(f.reader, nil)
		if err != nil {
			// The draining server closed the connection rather than answering
			// the requests it had not started. That is stopping new work, not
			// dropping work in progress.
			break
		}
		body, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			t.Fatalf("response %d of %d ended mid-body (%v); the drain cut off a response it had begun (NFR-13)",
				whole+1, f.requests, readErr)
		}
		if response.StatusCode != http.StatusOK || !bytes.Equal(body, reference) {
			t.Fatalf("response %d of %d came back %d with %d bytes, want 200 with %d",
				whole+1, f.requests, response.StatusCode, len(body), len(reference))
		}
		whole++
	}
	return whole
}

func (f *heldFetch) Close() {
	_ = f.first.Body.Close()
	_ = f.conn.Close()
}

// TestAHeldFetchComesBackWholeThroughAnHTTPServerShutdown is dev-2031 without a
// node: the drain lanes' held fetch against a bare http.Server, which is what
// the origin is, shut down while a response is blocked mid-write. Every
// response the server began must come back whole.
//
// Before the cap, a pipeline longer than the server's read buffer (the
// cmafposter arm's 62 requests, some 5.6 KB) left request bytes unread when the
// server closed after the in-flight response, and the close reset the
// connection under that response's tail: one live run in five. Here the reader
// takes a kilobyte at a time, which leaves more queued behind the close. Run
// with the cap removed, the five trials went red in 58 of 60 runs, so the test
// misses the defect about once in thirty runs.
func TestAHeldFetchComesBackWholeThroughAnHTTPServerShutdown(t *testing.T) {
	t.Parallel()

	// About the cmafposter arm's segment.
	reference := bytes.Repeat([]byte{0x5a}, 256<<10)
	for trial := range 5 {
		if whole, requests := heldThroughAShutdown(t, reference); whole >= requests {
			t.Fatalf("trial %d: all %d responses came back, so nothing was held through the shutdown",
				trial, whole)
		}
	}
}

// heldThroughAShutdown holds a fetch of reference open against a new
// http.Server, shuts the server down once a response is blocked mid-write, and
// says how many responses came back whole of how many were asked for.
func heldThroughAShutdown(t *testing.T, reference []byte) (whole, requests int) {
	t.Helper()

	var started, finished atomic.Int64
	server := &http.Server{
		ReadHeaderTimeout: time.Minute,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			started.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(reference)))
			_, _ = w.Write(reference)
			finished.Add(1)
		}),
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	defer func() { _ = server.Close() }()

	addr := listener.Addr().String()
	// The lane's address shape, so the pipeline is as long as the lane's.
	held := holdFetch(t, kilobyteReads{dialHeldFetch(t, addr)}, addr, "/channels/ladder/1a2b3c4d5e6f/video/1763290000.m4s", reference)
	defer held.Close()
	opening := held.readSome(t, 1)

	// Blocked mid-write: a handler under way, and none finishing. A connection
	// between two responses is one Shutdown closes as idle, which is not the
	// case under test.
	last, lastBegan := int64(-1), int64(-1)
	waitUntil(t, "the server to block mid-response", func() bool {
		done, began := finished.Load(), started.Load()
		if done != last || began != lastBegan {
			// The counts a give-up is read against: the last line logged.
			t.Logf("the server has started %d and finished %d of %d responses", began, done, held.requests)
		}
		blocked := began == done+1 && done == last
		last, lastBegan = done, began
		return blocked
	})

	draining := make(chan struct{})
	server.RegisterOnShutdown(func() { close(draining) })
	shutdown := make(chan error, 1)
	go func() { shutdown <- server.Shutdown(context.Background()) }()
	<-draining
	whole = held.finish(t, opening, reference)
	if err := <-shutdown; err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	return whole, held.requests
}

// dialHeldFetch opens holdFetch's connection to addr. A loopback connect is
// answered or refused at once, so it gives up only at the run's own deadline.
func dialHeldFetch(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, testsupport.WaitCap(t))
	if err != nil {
		t.Fatalf("dialling %s: %v", addr, err)
	}
	return conn
}

// kilobyteReads hands its reader at most a kilobyte per Read, so a socket it
// reads from has more queued behind each read.
type kilobyteReads struct{ net.Conn }

func (c kilobyteReads) Read(p []byte) (int, error) {
	return c.Conn.Read(p[:min(len(p), 1024)])
}
