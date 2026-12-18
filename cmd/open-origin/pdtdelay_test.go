package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// An hls-program-date-time channel's manifest.mpd is a SegmentTimeline document
// whose suggestedPresentationDelay is 2·d plus its playlists' T (ADR-0015's
// 2026-10-31 amendment, the user's decision, replacing #1357's 2·d plus the
// cap). The T reaches the origin through two lines of serve: the
// table the channel's stage records its Frontier in (channel.Options.Frontiers),
// and the lookup the origin reads it from (output.OriginOptions.PresentationDelay).
// The player lane is opt-in and never reads the delay, so with either line gone
// the delay falls back to 2·d, which leaves no room for the origin's listing lag,
// with every gate green. This test runs serve itself, and so asserts neither literal.

// pdtOrigin lists one rendition of 2 s segments, the newest of which ended just
// now, so that the playlist's T is 2 s and the channel's d resolves to 2 s.
func pdtOrigin(t *testing.T) *httptest.Server {
	t.Helper()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
			return
		}
		if !strings.HasSuffix(r.URL.Path, "media.m3u8") {
			http.NotFound(w, r)
			return
		}
		first := time.Now().UTC().Add(-4 * time.Second)
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:9\n"+
			"#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:2.000,\n9.m4s\n"+
			"#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:2.000,\n10.m4s\n",
			first.Format("2006-01-02T15:04:05.000Z"), first.Add(2*time.Second).Format("2006-01-02T15:04:05.000Z"))
	}))
	t.Cleanup(origin.Close)
	return origin
}

// TestAPDTChannelsManifestStatesItsTargetPastTwoSegments: d = 2 s and T = 2 s,
// so the delay is 2·2 s + 2 s. Not PT4S, 2·d alone, which is what an origin
// handed no Frontier states.
func TestAPDTChannelsManifestStatesItsTargetPastTwoSegments(t *testing.T) {
	origin := pdtOrigin(t)
	public := fmt.Sprintf("127.0.0.1:%d", freePort(t))
	log := &lockedLog{}
	flags := &serveFlags{
		configPath: writeConfig(t, fmt.Sprintf(`
channels: news: {
	anchorSource: "hls-program-date-time"
	frameRate:    "25"
	window:       "30s"
	inputs: origin: {
		address: {transport: "hls-pull", url: "%s/master.m3u8"}
		tracks: [{name: "v1000", kind: "video", bandwidth: 1_000_000, resolution: "640x360", rendition: "v1000"}]
	}
}
`, origin.URL)),
		controlAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		publicAddr:  public,
	}
	served := make(chan error, 1)
	go func() { served <- serve(io.Discard, log, flags) }()
	t.Cleanup(func() {
		// A serve that returned early has no signal loop left to take the
		// SIGTERM, which would then end the test binary.
		select {
		case err := <-served:
			t.Errorf("serve returned before the test ended: %v\n%s", err, log)
			return
		default:
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		select {
		case <-served:
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("serve never returned after SIGTERM")
		}
	})

	var last string
	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		response, err := http.Get("http://" + public + "/channels/news/dash/manifest.mpd")
		if err != nil {
			continue
		}
		body, _ := io.ReadAll(response.Body)
		_ = response.Body.Close()
		last = fmt.Sprintf("%d %s", response.StatusCode, body)
		if strings.Contains(last, `suggestedPresentationDelay="PT6S"`) {
			return
		}
	}
	t.Errorf("no manifest.mpd of the channel carried suggestedPresentationDelay=\"PT6S\" (2·d + T) by the test's deadline; last:\n%s\n%s", last, log)
}
