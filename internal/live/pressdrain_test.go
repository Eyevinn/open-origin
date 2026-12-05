package live

// Concern file: the press lane's drain check (press_live_test.go; #2400, review
// r2 B3). The lane reads its held fetch once an idle connection has ended, the
// mark that the pressed node's delivery drain has begun. The helpers it uses for
// that are here, and so is the test that proves the order and the check against
// a bare http.Server, with no node.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// idleConnection is a kept-alive delivery connection left idle after one
// whole answer. Its end marks a delivery drain beginning: http.Server.Shutdown
// closes the idle connections first, before it waits on any under way, and a
// node closes no idle connection otherwise before its idleTimeout (120 s at
// the schema's default). The press lane opens one before the press and reads
// its held fetch only once this one has ended, so the response the drain
// finishes is one that was in flight when it began (#2400, review r2 B3).
type idleConnection struct {
	conn   net.Conn
	reader *bufio.Reader
}

// openIdleConnection asks for path over conn, an open connection to addr's
// origin, reads the whole answer and leaves the connection idle.
func openIdleConnection(t *testing.T, conn net.Conn, addr, path string) *idleConnection {
	t.Helper()
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", path, addr); err != nil {
		_ = conn.Close()
		t.Fatalf("asking for %s on the idle connection: %v", path, err)
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, nil)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("reading the idle connection's answer: %v", err)
	}
	_, err = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != http.StatusOK || response.Close {
		_ = conn.Close()
		t.Fatalf("the idle connection's answer = %d (close %t, %v), want a whole 200 kept alive",
			response.StatusCode, response.Close, err)
	}
	return &idleConnection{conn: conn, reader: reader}
}

// ended waits up to within for the origin to close the idle connection, and
// says whether it did: a read that ends in anything but the deadline is the
// connection gone.
func (c *idleConnection) ended(within time.Duration) bool {
	_ = c.conn.SetReadDeadline(time.Now().Add(within))
	_, err := c.reader.ReadByte()
	return err != nil && !errors.Is(err, os.ErrDeadlineExceeded)
}

func (c *idleConnection) Close() { _ = c.conn.Close() }

// requireTheDrainReachedTheFetch fails t unless the drain stopped the held
// pipeline, its signature: a draining server finishes the response it is
// writing and answers no request after it. A pipeline answered whole was read
// before the drain began, and says nothing of a response under way at it.
func requireTheDrainReachedTheFetch(t *testing.T, whole, requests int) {
	t.Helper()
	if !drainReachedTheFetch(whole, requests) {
		t.Fatalf("all %d pipelined requests were answered whole: the drain began after the pipeline was read, "+
			"so no response was under way at it", requests)
	}
}

// drainReachedTheFetch is requireTheDrainReachedTheFetch's verdict.
func drainReachedTheFetch(whole, requests int) bool { return whole < requests }

// TestAnIdleConnectionsEndMarksTheDrainTheHeldFetchIsReadIn is the press
// lane's order without a node (#2400, review r2 B3): a held fetch and an idle
// connection against a bare http.Server. Read before the server's Shutdown,
// the idle connection is still open and the whole pipeline comes back, which
// requireTheDrainReachedTheFetch refuses; read once the idle connection has
// ended, Shutdown has begun, and the pipeline stops after the response it was
// writing, which it passes.
func TestAnIdleConnectionsEndMarksTheDrainTheHeldFetchIsReadIn(t *testing.T) {
	t.Parallel()
	reference := bytes.Repeat([]byte{0x5a}, 256<<10)
	for _, drained := range []bool{false, true} {
		t.Run(fmt.Sprintf("drained=%t", drained), func(t *testing.T) {
			t.Parallel()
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

			idle := openIdleConnection(t, dialHeldFetch(t, addr), addr, "/channels/pdt/hls/v1000.m3u8")
			defer idle.Close()
			held := holdFetch(t, dialHeldFetch(t, addr), addr, "/channels/pdt/1a2b3c4d5e6f/video/1763290000.m4s", reference)
			defer held.Close()
			opening := held.readSome(t, 1)
			last := int64(-1)
			waitUntil(t, "the server to block mid-response", func() bool {
				done, began := finished.Load(), started.Load()
				blocked := began == done+1 && done == last
				last = done
				return blocked
			})

			if !drained {
				if idle.ended(100 * time.Millisecond) {
					t.Fatalf("the idle connection ended with no Shutdown")
				}
				if whole := held.finish(t, opening, reference); drainReachedTheFetch(whole, held.requests) {
					t.Fatalf("read before any Shutdown, %d of %d came back, and the check took it for a drain",
						whole, held.requests)
				}
				return
			}
			shutdown := make(chan error, 1)
			go func() { shutdown <- server.Shutdown(context.Background()) }()
			if !idle.ended(testsupport.WaitCap(t)) {
				t.Fatalf("the idle connection did not end after Shutdown before the test's deadline")
			}
			whole := held.finish(t, opening, reference)
			requireTheDrainReachedTheFetch(t, whole, held.requests)
			if err := <-shutdown; err != nil {
				t.Fatalf("Shutdown: %v", err)
			}
		})
	}
}
