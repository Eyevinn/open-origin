package ingest

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestASegmentListedOnAForeignHostIsRefusedAndNeverRequested is #1333: the host
// rule holds a URI a media playlist names directly, not only a redirect hop. A
// playlist whose segments sit on another host name (a second server, reached as
// "localhost" where the origin is "127.0.0.1") is refused host-not-allowed,
// counted under the door's reason, and not one request reaches that server.
func TestASegmentListedOnAForeignHostIsRefusedAndNeverRequested(t *testing.T) {
	var reached atomic.Int64
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		http.NotFound(w, r)
	}))
	defer foreign.Close()
	elsewhere := strings.Replace(foreign.URL, "127.0.0.1", "localhost", 1)

	origin := newPullOrigin(t)
	segments := regexp.MustCompile(`(?m)^(\d+\.m4s)$`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/media.m3u8") {
			_, _ = w.Write([]byte(segments.ReplaceAllString(origin.media(), elsewhere+"/$1")))
			return
		}
		origin.ServeHTTP(w, r)
	}))
	defer server.Close()

	refusals := &recordingRefusals{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, events, err := Composite(CompositeOptions{
		Channel: "pulled", Clock: timing.SystemClock{}, Heartbeat: time.Hour, Report: &recordingReporter{},
		Refusals: refusals, Inputs: []InputSpec{pulledInput(server.URL)},
	})(ctx)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.After(testsupport.WaitCap(t))
	for refusals.count(TransportHLSPull, RefusedHostNotAllowed) == 0 && reached.Load() == 0 {
		select {
		case <-units:
		case <-events:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("neither a %s refusal nor a request to the foreign host within the deadline",
				RefusedHostNotAllowed)
		}
	}
	if refusals.count(TransportHLSPull, RefusedHostNotAllowed) == 0 {
		t.Errorf("no %s refusal for a segment on a foreign host", RefusedHostNotAllowed)
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d requests reached the host the rule does not admit, want 0", n)
	}
}

// TestTheHostRuleAdmitsEverySpellingOfAnAllowedHost is #1615: a host name is
// case-insensitive (RFC 3986 section 3.2.2) and its absolute form, with one
// trailing dot, is the same host, so the rule admits every spelling of the
// master's host and of an allowHosts entry, on either side, and still refuses
// a host that is genuinely another.
func TestTheHostRuleAdmitsEverySpellingOfAnAllowedHost(t *testing.T) {
	master, _ := url.Parse("https://Origin.Example.com/live/master.m3u8")
	rule := newHostRule(master, []string{"CDN.example.com", "Edge.Example.net."})
	for target, allowed := range map[string]bool{
		"https://Origin.Example.com/seg.m4s":   true,
		"https://origin.example.com/seg.m4s":   true,
		"https://origin.example.com./seg.m4s":  true,
		"https://cdn.example.com/seg.m4s":      true,
		"https://CDN.EXAMPLE.COM.:443/seg.m4s": true,
		"https://edge.example.net/seg.m4s":     true,
		"https://cdn.example.com../seg.m4s":    false, // one trailing dot, not any number
		"https://other.example.com/seg.m4s":    false,
		"https://example.com/seg.m4s":          false,
		"http://origin.example.com/seg.m4s":    false, // another scheme stays refused
	} {
		u, err := url.Parse(target)
		if err != nil {
			t.Fatal(err)
		}
		err = rule.check(u)
		if reason, refused := RefusedReason(err); allowed == refused || (refused && reason != RefusedHostNotAllowed) {
			t.Errorf("%s: allowed %t, got %v", target, allowed, err)
		}
	}
}

// TestARedirectToAnotherSpellingOfAnAllowedHostIsFollowed is #1615 on the
// redirect path (ADR-0015: every hop is judged by the same rule): a hop to a
// case- or dot-different spelling of the master's host or of an allowHosts
// entry is followed, and a hop to another host is refused host-not-allowed.
// Every name is dialled to the one test server, so no name has to resolve.
func TestARedirectToAnotherSpellingOfAnAllowedHostIsFollowed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if to := r.URL.Query().Get("to"); to != "" {
			http.Redirect(w, r, to, http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("#EXTM3U\n"))
	}))
	defer server.Close()
	at := server.Listener.Addr().String()
	_, port, _ := net.SplitHostPort(at)

	for hop, allowed := range map[string]bool{
		"origin.example.com.": true,
		"ORIGIN.example.COM":  true,
		"cdn.example.com.":    true,
		"other.example.com":   false,
	} {
		p, err := newPuller(Address{Transport: TransportHLSPull, URL: "http://Origin.Example.com:" + port + "/master.m3u8",
			AllowHosts: []string{"CDN.example.com"}}, 1)
		if err != nil {
			t.Fatal(err)
		}
		p.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, at)
		}
		target, _ := url.Parse(p.master.String() + "?to=" + url.QueryEscape("http://"+hop+":"+port+"/media.m3u8"))
		_, err = p.get(t.Context(), target, FetchedPlaylist, time.Second, time.Now().Add(testsupport.WaitCap(t)),
			RefusedPlaylistTooLarge)
		p.close()
		if reason, _ := RefusedReason(err); (allowed && err != nil) || (!allowed && reason != RefusedHostNotAllowed) {
			t.Errorf("a redirect to %s: allowed %t, got %v", hop, allowed, err)
		}
	}
}
