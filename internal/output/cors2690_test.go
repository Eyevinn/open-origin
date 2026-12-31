package output

import (
	"net/http"
	"testing"
)

// TestEveryDeliveryAnswerLetsAnyOriginReadDate is dev-2690: a page on another
// origin reads a manifest, a segment, the UTCTiming HEAD of the manifest and a
// refusal, and reads Date off them. Without the two headers dash.js cannot read
// the HEAD's Date and falls back to the instant written in the manifest, up to
// 600 s stale (internal/dash/number.go). A 404 at the live edge is in the table
// because a player that cannot read it sees a network error instead. The same
// answers name the build that made them in Open-Origin, which the page reads too.
func TestEveryDeliveryAnswerLetsAnyOriginReadDate(t *testing.T) {
	origin, _ := fixture(t)
	server := liveServer(t, origin)

	type ask struct {
		method string
		path   string
		want   int
	}
	asks := map[string]ask{
		"the channel list":  {http.MethodGet, "/channels", http.StatusOK},
		"an unmatched path": {http.MethodGet, "/nothing-here", http.StatusNotFound},
		"a missing segment": {http.MethodGet, "/channels/ch-a/1/v720/" + decimal(firstSegment+3) + ".m4s", http.StatusNotFound},
		"a wrong method":    {http.MethodPost, "/channels/ch-a/dash/manifest.mpd", http.StatusMethodNotAllowed},
	}
	for name, path := range manifestPaths() {
		asks["manifest "+name] = ask{http.MethodGet, path, http.StatusOK}
		asks["HEAD of manifest "+name] = ask{http.MethodHead, path, http.StatusOK}
	}
	for name, path := range segmentPaths() {
		asks["segment "+name] = ask{http.MethodGet, path, http.StatusOK}
	}

	for name, a := range asks {
		t.Run(name, func(t *testing.T) {
			got := request(t, server, a.method, a.path)
			if got.status != a.want {
				t.Fatalf("%s %s = %d, want %d: %s", a.method, a.path, got.status, a.want, got.body)
			}
			for header, want := range map[string]string{
				"Access-Control-Allow-Origin":   "*",
				"Access-Control-Expose-Headers": "Date, Open-Origin",
				"Open-Origin":                   fixtureVersion,
			} {
				if v := got.header.Get(header); v != want {
					t.Errorf("%s %s answers %s %q, want %q", a.method, a.path, header, v, want)
				}
			}
		})
	}
}
