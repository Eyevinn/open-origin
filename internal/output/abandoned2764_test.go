package output

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern file: a stored read that fails partway through its response (dev-2764).
// A segment is streamed with no length and cached for an hour, so a response
// that ends cleanly after a failed read is a short segment a CDN keeps. These
// tests read the response as a client does, over HTTP/1.1 and HTTP/2, since the
// two end a response differently: a chunked terminator, an END_STREAM.

// bothProtocols is the origin's handler behind a plaintext HTTP/1.1 server and
// a TLS server that negotiates HTTP/2, each with the client that speaks it.
func bothProtocols(t *testing.T, handler http.Handler) map[string]*httptest.Server {
	t.Helper()
	plain := httptest.NewServer(handler)
	t.Cleanup(plain.Close)
	h2 := httptest.NewUnstartedServer(handler)
	h2.EnableHTTP2 = true
	h2.StartTLS()
	t.Cleanup(h2.Close)
	return map[string]*httptest.Server{"HTTP/1.1": plain, "HTTP/2": h2}
}

// TestASegmentReadAbandonedMidResponseEndsAsAFailedTransfer is dev-2764 at the
// store: a client is reading the live edge when the write session closes with
// the segment still open, which abandons it. A graceful stop its deadline cut
// does that today (dev-2318), and a takeover's stop will once dev-2770 lands; this
// test closes the session directly. The client must see the transfer fail,
// not a 200 that ends at the bytes it already had.
func TestASegmentReadAbandonedMidResponseEndsAsAFailedTransfer(t *testing.T) {
	origin, written := fixture(t)
	for name, server := range bothProtocols(t, origin) {
		t.Run(name, func(t *testing.T) {
			major := map[string]int{"HTTP/1.1": 1, "HTTP/2": 2}[name]
			// One track per protocol: positions are monotonic per track, and the
			// subtests run in map order.
			track := map[int]api.TrackID{1: "v720", 2: "a-main"}[major]
			growing := int64(firstSegment) + 100
			session, err := written.segments.OpenWrite(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
			if err != nil {
				t.Fatalf("opening a write session: %v", err)
			}
			// The store's ReadAt fills the copy's whole buffer before it
			// returns, so the first chunk is far past any buffer io.Copy uses:
			// headers and bytes reach the client while the segment is open.
			if err := session.AppendChunk(track, growing, bytes.Repeat([]byte{0x5a}, 1<<20)); err != nil {
				t.Fatalf("appending to the growing segment: %v", err)
			}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet,
				server.URL+"/channels/ch-a/1/"+string(track)+"/"+decimal(growing)+".m4s", nil)
			if err != nil {
				t.Fatalf("building the GET: %v", err)
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.ProtoMajor != major {
				t.Fatalf("the response came over %s, want %s", resp.Proto, name)
			}
			first := make([]byte, 1)
			if _, err := io.ReadFull(resp.Body, first); err != nil {
				t.Fatalf("reading the bytes already written: %v", err)
			}

			// The session ends with the segment still open.
			if err := session.Close(); err != nil {
				t.Fatalf("closing the session: %v", err)
			}

			rest, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Errorf("the abandoned segment's response ended cleanly: %d, %d bytes with Cache-Control %q, "+
					"a short segment a client and any cache take as complete (dev-2764)",
					resp.StatusCode, len(first)+len(rest), resp.Header.Get("Cache-Control"))
			}
		})
	}
}

// failingReader holds data and then answers err, as a stored segment does once
// it is complete (io.EOF) or abandoned (store.ErrAbandoned).
type failingReader struct {
	data []byte
	err  error
}

func (f failingReader) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(f.data)) {
		return 0, f.err
	}
	return copy(p, f.data[off:]), nil
}

// TestAStoredReadThatFailsIsAFailedTransferAndOneThatCompletesIsUnchanged
// holds copyStored on both sides of dev-2764 through one observer. A read that
// fails before its first byte must not become an empty 200 with
// Content-Length: 0, which net/http sends for a handler that returns having
// written nothing; one that fails after its bytes must not become a chunked 200
// with its terminator. One that completes arrives whole, byte for byte.
func TestAStoredReadThatFailsIsAFailedTransferAndOneThatCompletesIsUnchanged(t *testing.T) {
	cases := map[string]struct {
		reader failingReader
		failed bool
	}{
		"fails before its first byte": {failingReader{nil, store.ErrAbandoned}, true},
		"fails after its bytes":       {failingReader{[]byte("partial"), store.ErrAbandoned}, true},
		"completes":                   {failingReader{[]byte("a whole segment"), io.EOF}, false},
	}
	for name, c := range cases {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			copyStored(w, r, c.reader, "video/mp4")
		})
		for protocol, server := range bothProtocols(t, handler) {
			t.Run(name+"/"+protocol, func(t *testing.T) {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, nil)
				if err != nil {
					t.Fatalf("building the GET: %v", err)
				}
				resp, err := server.Client().Do(req)
				var body []byte
				if err == nil {
					body, err = io.ReadAll(resp.Body)
					_ = resp.Body.Close()
				}
				switch {
				case c.failed && err == nil:
					t.Errorf("a failed read answered a whole %d of %d bytes (Content-Length %q): "+
						"a client and any cache take it as the segment (dev-2764)",
						resp.StatusCode, len(body), resp.Header.Get("Content-Length"))
				case !c.failed && err != nil:
					t.Errorf("a completed read failed: %v", err)
				case !c.failed && (resp.StatusCode != http.StatusOK || !bytes.Equal(body, c.reader.data)):
					t.Errorf("a completed read answered %d %q, want 200 %q", resp.StatusCode, body, c.reader.data)
				}
			})
		}
	}
}

// endless is a segment that never ends, for a client to walk away from.
type endless struct{}

func (endless) ReadAt(p []byte, _ int64) (int, error) { return len(p), nil }

// TestAClientThatGoesAwayMidSegmentStillEndsItsResponseByReturning is the
// other side of dev-2764's abort: only a failed read aborts. A copy that fails
// because the client went away returns as it always has, so the delivery
// metrics, which count a request after its handler returns, still count it.
func TestAClientThatGoesAwayMidSegmentStillEndsItsResponseByReturning(t *testing.T) {
	aborted := make(chan any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { aborted <- recover() }()
		copyStored(w, r, endless{}, "video/mp4")
	}))
	t.Cleanup(server.Close)

	resp, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	if _, err := io.ReadFull(resp.Body, make([]byte, 1)); err != nil {
		t.Fatalf("reading the first byte: %v", err)
	}
	_ = resp.Body.Close()
	server.CloseClientConnections()

	select {
	case recovered := <-aborted:
		if recovered != nil {
			t.Errorf("a client going away aborted the handler with %v; only a failed read aborts (dev-2764)", recovered)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the handler went on writing to a client that had gone away")
	}
}
