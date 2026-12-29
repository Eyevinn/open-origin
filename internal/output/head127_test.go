package output

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// liveServer puts the origin behind a real net/http server, which is what these
// tests need and a ResponseRecorder cannot give them: the recorder records what
// the handler writes, and it is the *server* that drops a HEAD's body. Asserting
// "no body" against a recorder would assert something no client ever sees.
func liveServer(t *testing.T, origin *Origin) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(origin)
	t.Cleanup(server.Close)
	return server
}

// answer is what a client saw: the status line, the headers, and the bytes that
// arrived. The *http.Response never leaves this function, which is what keeps
// the body's close in one place.
type answer struct {
	status int
	header http.Header
	body   []byte
}

func request(t *testing.T, server *httptest.Server, method, path string) answer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, nil)
	if err != nil {
		t.Fatalf("building the %s: %v", method, err)
	}
	// The request carries its own Accept-Encoding: the transport would otherwise
	// add one and decompress transparently, stripping the very headers under
	// test.
	req.Header.Set("Accept-Encoding", "gzip")

	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the %s response: %v", method, err)
	}
	return answer{status: resp.StatusCode, header: resp.Header.Clone(), body: body}
}

// TestAHeadAnswersWhatItsGetWouldMinusTheBody is dev-127.
//
// The origin registered Get only, so a HEAD against any delivery URL answered
// 405 — while the user guide tells an operator to put a CDN or a reverse proxy
// in front of it, and both of those, and Apple's validator, issue HEAD for
// freshness, revalidation and content-type probes.
//
// RFC 9110 §9.3.2 makes HEAD the same request minus the body, and net/http
// discards the body a handler writes for one, so what this asserts is that the
// *headers* match the GET's — including the compressed Content-Length when gzip
// was negotiated, which is the header a cache and a validator actually read.
func TestAHeadAnswersWhatItsGetWouldMinusTheBody(t *testing.T) {
	origin, _ := fixture(t)
	server := liveServer(t, origin)

	all := map[string]string{}
	for name, path := range manifestPaths() {
		all["manifest "+name] = path
	}
	for name, path := range segmentPaths() {
		all["segment "+name] = path
	}

	for name, path := range all {
		t.Run(name, func(t *testing.T) {
			get := request(t, server, http.MethodGet, path)
			if get.status != http.StatusOK {
				t.Fatalf("GET %s = %d: %s", path, get.status, get.body)
			}

			head := request(t, server, http.MethodHead, path)
			if head.status != http.StatusOK {
				t.Fatalf("HEAD %s = %d, want 200. A CDN or a validator probing this URL gets an "+
					"error from an origin that serves the GET perfectly well (dev-127)", path, head.status)
			}
			if len(head.body) != 0 {
				t.Errorf("HEAD %s returned %d body bytes; a HEAD has no body (RFC 9110 9.3.2)",
					path, len(head.body))
			}
			for _, header := range []string{"Content-Type", "Content-Length", "Content-Encoding", "Vary", "Cache-Control"} {
				if got, want := head.header.Get(header), get.header.Get(header); got != want {
					t.Errorf("HEAD %s %s = %q, want %q — the GET's. A HEAD that disagrees with its "+
						"GET about a header is worse than no HEAD: a cache stores the answer to one "+
						"and serves it for the other", path, header, got, want)
				}
			}
		})
	}
}

// TestAHeadOnAGrowingSegmentDoesNotWaitForItToFinish is the half of dev-127 that
// needed more than a route.
//
// A stored segment is streamed from a reader that reports io.EOF when the
// segment is *complete*, not when it merely has no bytes right now — which is
// what lets a client start playing the live edge. A HEAD that fell into that
// copy would hold a goroutine and a store reader for up to a segment duration
// producing bytes net/http then throws away, which is a worse answer than the
// 405 it used to give.
func TestAHeadOnAGrowingSegmentDoesNotWaitForItToFinish(t *testing.T) {
	origin, written := fixture(t)
	server := liveServer(t, origin)

	// A segment that exists and is still being written: opened by its first
	// chunk, well above anything the fixture completed, and never completed
	// here. Its GET reads until the store reports EOF, which is when something
	// completes it — so nothing here does.
	growing := int64(firstSegment) + 100
	session, err := written.segments.OpenWrite(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("opening a write session: %v", err)
	}
	if err := session.AppendChunk("v720", growing, []byte("partial")); err != nil {
		t.Fatalf("appending to the growing segment: %v", err)
	}

	path := "/channels/ch-a/1/v720/" + decimal(growing) + ".m4s"
	head := request(t, server, http.MethodHead, path)

	if head.status != http.StatusOK {
		t.Fatalf("HEAD on a growing segment = %d, want 200: the segment exists", head.status)
	}
	if len(head.body) != 0 {
		t.Errorf("HEAD returned %d body bytes", len(head.body))
	}
	if length := head.header.Get("Content-Length"); length != "" {
		t.Errorf("HEAD on a growing segment declared Content-Length %q. Its GET declares none, "+
			"because the segment may still grow, and a HEAD must state what its GET would", length)
	}
}
