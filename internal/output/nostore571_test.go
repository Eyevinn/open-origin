package output

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestEveryOriginErrorIsNoStore is dev-571: every error the origin gives is
// transient, so none may be cached. A CDN that applies its own negative-caching
// default to an answer with no Cache-Control serves a 404 "nothing is complete
// yet" to every viewer behind it after the manifest exists. The unmatched path
// and the wrong method are in the table because chi's own answers to them set
// no header at all.
func TestEveryOriginErrorIsNoStore(t *testing.T) {
	origin, _ := fixture(t)
	before := millis(originEpoch.Add(time.Second))

	for _, tc := range []struct {
		name   string
		method string
		path   string
		want   int
	}{
		{"a configuration id that is not a number", http.MethodGet, "/channels/ch-a/x/v720/" + decimal(firstSegment) + ".m4s", http.StatusBadRequest},
		{"an unknown track", http.MethodGet, "/channels/ch-a/1/nosuchtrack/" + decimal(firstSegment) + ".m4s", http.StatusNotFound},
		{"a segment not yet written", http.MethodGet, "/channels/ch-a/1/v720/" + decimal(firstSegment+3) + ".m4s", http.StatusNotFound},
		{"a time that is not a boundary", http.MethodGet, "/channels/ch-a/1/v720/time/1.m4s", http.StatusNotFound},
		{"an init that does not exist", http.MethodGet, "/channels/ch-a/1/v720/init-7.mp4", http.StatusNotFound},
		{"a manifest before the first segment", http.MethodGet, "/channels/ch-a/dash/timeline.mpd?nowMS=" + before, http.StatusNotFound},
		{"a playlist before the first segment", http.MethodGet, "/channels/ch-a/hls/v720.m3u8?nowMS=" + before, http.StatusNotFound},
		{"a channel with no configuration", http.MethodGet, "/channels/ch-nothing/dash/manifest.mpd?nowMS=" + before, http.StatusNotFound},
		{"an unmatched path", http.MethodGet, "/nothing-here", http.StatusNotFound},
		{"an unmatched path under a channel", http.MethodGet, "/channels/ch-a/dash/nothing.mpd", http.StatusNotFound},
		{"a wrong method", http.MethodPost, "/channels/ch-a/dash/manifest.mpd", http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := httptest.NewRecorder()
			origin.ServeHTTP(response, httptest.NewRequest(tc.method, tc.path, nil))
			if response.Code != tc.want {
				t.Fatalf("%s %s = %d, want %d: %s", tc.method, tc.path, response.Code, tc.want, response.Body)
			}
			if got := response.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s %s answers %d with Cache-Control %q, want no-store", tc.method, tc.path, response.Code, got)
			}
			if tc.want == http.StatusMethodNotAllowed {
				// RFC 9110 §15.5.6: a 405 names what the resource does answer.
				if got := response.Header().Get("Allow"); !strings.Contains(got, http.MethodGet) || !strings.Contains(got, http.MethodHead) {
					t.Errorf("the 405 carries Allow %q, want GET and HEAD", got)
				}
			}
		})
	}
}

// TestASuccessfulAnswerKeepsItsCacheControl is the other half of dev-571's
// decision: only error answers change. A stored segment stays cacheable for an
// hour under either address, and an init and every manifest stay no-cache.
func TestASuccessfulAnswerKeepsItsCacheControl(t *testing.T) {
	origin, _ := fixture(t)
	after := millis(originEpoch.Add(2 * time.Second))
	const d = 2 * timing.VideoTimescale

	for path, want := range map[string]string{
		"/channels/ch-a/1/v720/" + decimal(firstSegment) + ".m4s":        "public, max-age=3600",
		"/channels/ch-a/1/v720/time/" + decimal(firstSegment*d) + ".m4s": "public, max-age=3600",
		"/channels/ch-a/1/v720/init-1.mp4":                               "no-cache",
		"/channels/ch-a/dash/manifest.mpd?nowMS=" + after:                "no-cache",
		"/channels/ch-a/dash/timeline.mpd?nowMS=" + after:                "no-cache",
		"/channels/ch-a/hls/index.m3u8?nowMS=" + after:                   "no-cache",
		"/channels/ch-a/hls/v720.m3u8?nowMS=" + after:                    "no-cache",
	} {
		body, response := get(t, origin, path)
		if response.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %s", path, response.Code, body)
			continue
		}
		if got := response.Header().Get("Cache-Control"); got != want {
			t.Errorf("GET %s answers Cache-Control %q, want %q", path, got, want)
		}
	}
}
