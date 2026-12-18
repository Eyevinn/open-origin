package output

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// OUT-11 is a rule about content, not about routes or clients: the two manifest
// protocols compress when the client offers gzip, and init and media segments
// never do, even when the same client offers it on the same connection. The
// second half is the interesting one — it is what a listener-wide compression
// middleware would break, silently, by spending CPU on bytes that are already
// compressed and by making byte ranges (OUT-3, PKG-12) and CDN range caching
// meaningless. So the segment cases below are not decoration: they are the
// assertions that fail if anyone ever "fixes" hlsreport's item 4 the easy way.

// manifestPaths is every document the public origin renders. All four negotiate,
// because all four are text and all four are fetched repeatedly by a player.
func manifestPaths() map[string]string {
	at := millis(originEpoch.Add(6 * time.Second))
	return map[string]string{
		"dash/manifest.mpd": "/channels/ch-a/dash/manifest.mpd?nowMS=" + at,
		"dash/timeline.mpd": "/channels/ch-a/dash/timeline.mpd?nowMS=" + at,
		"hls/index.m3u8":    "/channels/ch-a/hls/index.m3u8?nowMS=" + at,
		"hls/v720.m3u8":     "/channels/ch-a/hls/v720.m3u8?nowMS=" + at,
	}
}

// segmentPaths is an init and a media segment: the two objects that must stay
// plain however the request is framed. The media segment is asked for at both
// of its addresses, because dash/timeline.mpd's $Time$ template sends a player
// to the second one and it is served by a handler of its own.
func segmentPaths() map[string]string {
	return map[string]string{
		"init":          "/channels/ch-a/1/v720/init-1.mp4",
		"media":         "/channels/ch-a/1/v720/" + decimal(firstSegment) + ".m4s",
		"media by time": "/channels/ch-a/1/v720/time/" + decimal(firstSegment*2*timing.VideoTimescale) + ".m4s",
	}
}

// TestAManifestOfferedGzipIsCompressedAndStillCorrect is OUT-11's first half: the
// header is what turns compression on, and what comes back must decode to exactly
// the document the same request without the header returns. A compressed manifest
// that is not byte-identical to the plain one is a different document, and the
// golden that pins the plain one would never see it.
func TestAManifestOfferedGzipIsCompressedAndStillCorrect(t *testing.T) {
	origin, _ := fixture(t)

	for name, path := range manifestPaths() {
		t.Run(name, func(t *testing.T) {
			plain, plainResponse := get(t, origin, path)
			if plainResponse.Code != http.StatusOK {
				t.Fatalf("GET %s = %d: %s", path, plainResponse.Code, plain)
			}

			body, response := getAccepting(t, origin, path, "gzip")
			if response.Code != http.StatusOK {
				t.Fatalf("GET %s with gzip offered = %d: %s", path, response.Code, body)
			}
			if got, want := response.Header().Get("Content-Encoding"), "gzip"; got != want {
				t.Fatalf("Content-Encoding = %q, want %q (OUT-11)", got, want)
			}
			if got, want := response.Header().Get("Vary"), "Accept-Encoding"; got != want {
				t.Errorf("Vary = %q, want %q — a cache would serve this body to a client "+
					"that cannot read it", got, want)
			}
			if got, want := response.Header().Get("Content-Length"), strconv.Itoa(len(body)); got != want {
				t.Errorf("Content-Length = %q, want %q: the length describes the encoded body", got, want)
			}
			// Measured rather than assumed, and the tightest thing in this
			// file: on this fixture the HLS index is 331 bytes down to 260, a
			// 71-byte margin, while the other three land between 0.43 and 0.63
			// of their size. It is the line a fixture that got smaller would
			// fail first.
			if len(body) >= len(plain) {
				t.Errorf("the compressed document is %d bytes and the plain one %d — "+
					"nothing was compressed", len(body), len(plain))
			}

			decoded := ungzip(t, body)
			if string(decoded) != string(plain) {
				t.Errorf("the decoded document is not the one served uncompressed:\n%s\n---\n%s",
					decoded, plain)
			}
		})
	}
}

// TestAManifestNotOfferedGzipIsPlain is the other half of the negotiation: this is
// compression offered, never compression assumed. A client that says nothing gets
// the document it can read.
func TestAManifestNotOfferedGzipIsPlain(t *testing.T) {
	origin, _ := fixture(t)

	for name, path := range manifestPaths() {
		t.Run(name, func(t *testing.T) {
			// No Accept-Encoding at all, and then the one header value that
			// names gzip while refusing it. Both are "do not compress this".
			for _, offered := range []string{"", "identity", "gzip;q=0", "br"} {
				body, response := getAccepting(t, origin, path, offered)
				if response.Code != http.StatusOK {
					t.Fatalf("GET %s (Accept-Encoding: %q) = %d: %s", path, offered, response.Code, body)
				}
				if got := response.Header().Get("Content-Encoding"); got != "" {
					t.Errorf("Accept-Encoding: %q was answered Content-Encoding: %q", offered, got)
				}
				// The plain answer varies by the header as much as the
				// compressed one does. A cache told nothing would store this
				// body for the URL and then hand the next client, which did
				// offer gzip, a plain body it could have had compressed — or,
				// the other way round, keep a compressed one for a client
				// that cannot read it.
				if got, want := response.Header().Get("Vary"), "Accept-Encoding"; got != want {
					t.Errorf("Accept-Encoding: %q was answered Vary: %q, want %q", offered, got, want)
				}
				if len(body) == 0 || body[0] == 0x1f {
					t.Errorf("Accept-Encoding: %q was answered %d bytes beginning %x",
						offered, len(body), body[:min(2, len(body))])
				}
			}
		})
	}
}

// TestASegmentOfferedGzipIsNeverCompressed is the assertion that stops a
// listener-wide middleware. The client offers gzip on exactly the request shape a
// player sends after reading a playlist it just received compressed, and the
// segment comes back as the bytes the store holds.
func TestASegmentOfferedGzipIsNeverCompressed(t *testing.T) {
	origin, written := fixture(t)

	stored := map[string][]byte{}
	init, err := written.segments.ReadInit(initRefFor(t), 1)
	if err != nil {
		t.Fatalf("the fixture's init is not in the store: %v", err)
	}
	stored["init"] = init
	stored["media"] = []byte("first-segment-bytes")
	stored["media by time"] = stored["media"]

	for name, path := range segmentPaths() {
		t.Run(name, func(t *testing.T) {
			body, response := getAccepting(t, origin, path, "gzip")
			if response.Code != http.StatusOK {
				t.Fatalf("GET %s with gzip offered = %d: %s", path, response.Code, body)
			}
			if got := response.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("a segment was served Content-Encoding: %q — it is already "+
					"compressed, and encoding it breaks byte ranges (OUT-3, PKG-12) "+
					"and CDN range caching (OUT-11)", got)
			}
			if got, want := response.Header().Get("Content-Type"), "video/mp4"; got != want {
				t.Errorf("Content-Type = %q, want %q", got, want)
			}
			if string(body) != string(stored[name]) {
				t.Errorf("the served %s is not the stored one: %q", name, body)
			}
		})
	}
}

// TestAByteRangeOverASegmentStillWorks is OUT-3's half of the rule. A range is
// an offset into the stored object, so it means something only while the bytes on
// the wire are the stored bytes — which is precisely what a Content-Encoding would
// take away. The request offers gzip as well, because a player that just fetched a
// compressed playlist sends the same Accept-Encoding on the segment.
//
// This origin answers a range with the whole object and a 200: it implements no
// 206 (nothing has needed one yet — PKG-12's I-frame ranges are the consumer that
// will). The test therefore asserts the property rather than the status — the
// requested range is satisfiable from the response, byte for byte, against the
// store — so it keeps holding the day a 206 arrives and fails the day an encoding
// does.
func TestAByteRangeOverASegmentStillWorks(t *testing.T) {
	origin, written := fixture(t)

	init, err := written.segments.ReadInit(initRefFor(t), 1)
	if err != nil {
		t.Fatalf("the fixture's init is not in the store: %v", err)
	}
	const first, last = 4, 9
	want := init[first : last+1]

	body, response := getRange(t, origin, segmentPaths()["init"], first, last)
	if response.Code != http.StatusOK && response.Code != http.StatusPartialContent {
		t.Fatalf("a ranged GET of an init = %d: %s", response.Code, body)
	}
	if got := response.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("a ranged segment was served Content-Encoding: %q — the range now "+
			"addresses the encoded bytes and names different content (OUT-3)", got)
	}

	got := body
	if response.Code == http.StatusOK {
		// A whole-object answer: the client takes the range itself, which it
		// can do only because these are the stored bytes.
		if len(body) <= last {
			t.Fatalf("a whole-object answer is %d bytes and cannot satisfy bytes=%d-%d",
				len(body), first, last)
		}
		got = body[first : last+1]
	}
	if string(got) != string(want) {
		t.Errorf("bytes=%d-%d over the init is %q, want %q", first, last, got, want)
	}
}

// TestTheNegotiationReadsTheHeaderRatherThanMatchingIt: a real client sends a list,
// with parameters, in whatever case it likes.
func TestTheNegotiationReadsTheHeaderRatherThanMatchingIt(t *testing.T) {
	origin, _ := fixture(t)
	path := manifestPaths()["hls/index.m3u8"]

	for offered, compress := range map[string]bool{
		"gzip":                         true,
		"GZIP":                         true,
		" gzip ":                       true,
		"br, gzip":                     true,
		"deflate, gzip;q=1.0, *;q=0.5": true,
		"gzip;q=0.5":                   true,
		"gzip;q=0":                     false,
		"gzip;q=0.0":                   false,
		"identity":                     false,
		"*":                            false,
		"x-gzip":                       false,
		"":                             false,
	} {
		body, response := getAccepting(t, origin, path, offered)
		encoded := response.Header().Get("Content-Encoding") == "gzip"
		if encoded != compress {
			t.Errorf("Accept-Encoding: %q was answered Content-Encoding: %q",
				offered, response.Header().Get("Content-Encoding"))
			continue
		}
		if encoded && len(ungzip(t, body)) == 0 {
			t.Errorf("Accept-Encoding: %q produced an empty document", offered)
		}
	}
}

// initRefFor names the fixture's video init, which is the one complete object on
// the segment path with a length worth taking a range out of.
func initRefFor(t *testing.T) api.TrackRef {
	t.Helper()
	return api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
}

// getAccepting performs one request with an Accept-Encoding header. An empty
// value sends no header at all, which is what an old client looks like.
func getAccepting(t *testing.T, origin *Origin, path, offered string) ([]byte, *httptest.ResponseRecorder) {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, path, nil)
	if offered != "" {
		request.Header.Set("Accept-Encoding", offered)
	}
	return serve(t, origin, request)
}

// getRange performs one ranged request, with gzip offered.
func getRange(t *testing.T, origin *Origin, path string, first, last int) ([]byte, *httptest.ResponseRecorder) {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Accept-Encoding", "gzip")
	request.Header.Set("Range", "bytes="+strconv.Itoa(first)+"-"+strconv.Itoa(last))
	return serve(t, origin, request)
}

func serve(t *testing.T, origin *Origin, request *http.Request) ([]byte, *httptest.ResponseRecorder) {
	t.Helper()

	response := httptest.NewRecorder()
	origin.ServeHTTP(response, request)

	body, err := io.ReadAll(response.Body)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading the response to %s: %v", request.URL, err)
	}
	return body, response
}

// ungzip decodes a response body, failing the test rather than returning an error:
// a body that says it is gzip and is not is the failure this file exists to catch.
func ungzip(t *testing.T, body []byte) []byte {
	t.Helper()

	reader, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("the body is labelled gzip and does not decode: %v", err)
	}
	decoded, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading the decoded body: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("closing the decoder: %v", err)
	}
	return decoded
}
