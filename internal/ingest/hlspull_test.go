package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// hls-pull's unit tests (#1248): the host rule, the bounds, the selection, the
// first read, the fetch policy and a session against an origin this file
// serves. The fixture origin of the live lanes is hack/cmafposter -serve hls;
// this one is the smallest shape that exercises the same code: one-second
// video segments on a 90 kHz track, listed once ended, PDT on each.

// pullOrigin is a live HLS CMAF origin over one video track, sliding with its
// clock (the wall clock's, unless a test gives it the session's): segment n's
// tfdt is n seconds of the track's own clock from 0, its PDT base+n seconds,
// and it is listed once that PDT plus a second has passed.
type pullOrigin struct {
	t       *testing.T
	init    []byte
	base    int64 // segment 0's PDT, seconds since the epoch
	window  int
	missing int64 // a segment answered 404 while listed; -1 is none
	skew    int64 // seconds every PDT is written behind the node's clock
	samples int   // samples in each 1 s segment; zero is 25
	now     func() time.Time

	mu       sync.Mutex
	requests map[string]int
}

func newPullOrigin(t *testing.T) *pullOrigin { return newPullOriginOn(t, time.Now) }

func newPullOriginOn(t *testing.T, now func() time.Time) *pullOrigin {
	return &pullOrigin{
		t: t, init: encodeInit(t, testAVCInit(t, 90000)),
		base: now().Unix() - 6, window: 5, missing: -1, now: now, requests: map[string]int{},
	}
}

func (o *pullOrigin) edge() int64 { return o.now().Unix() - o.base - 1 }

func (o *pullOrigin) segment(n int64) []byte {
	if o.samples > 0 {
		return testFragment(o.t, uint32(n+1), uint64(n)*90000, testVideoSamples(o.samples, 90000/uint32(o.samples)), 64)
	}
	return testFragment(o.t, uint32(n+1), uint64(n)*90000, testVideoSamples(25, 3600), 64)
}

func (o *pullOrigin) master() string {
	return "#EXTM3U\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"a\",URI=\"audio/media.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=4000000,AUDIO=\"aud\"\nv4000/media.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1000000,AUDIO=\"aud\"\nv1000/media.m3u8\n" +
		"#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=400000,URI=\"v4000/iframe.m3u8\"\n"
}

func (o *pullOrigin) media() string {
	edge := o.edge()
	first := max(edge-int64(o.window)+1, 0)
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n"+
		"#EXT-X-MAP:URI=\"init.mp4\"\n", first)
	for n := first; n <= edge; n++ {
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n%d.m4s\n",
			time.Unix(o.base+n-o.skew, 0).UTC().Format("2006-01-02T15:04:05.000Z"), n)
	}
	return b.String()
}

func (o *pullOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	o.mu.Lock()
	o.requests[r.URL.Path]++
	o.mu.Unlock()
	switch path := r.URL.Path; {
	case path == "/master.m3u8":
		_, _ = io.WriteString(w, o.master())
	case strings.HasSuffix(path, "/media.m3u8"):
		_, _ = io.WriteString(w, o.media())
	case strings.HasSuffix(path, "/init.mp4"):
		_, _ = w.Write(o.init)
	case strings.HasSuffix(path, ".m4s"):
		var n int64
		_, err := fmt.Sscanf(path[strings.LastIndexByte(path, '/')+1:], "%d.m4s", &n)
		if err != nil || n > o.edge() || n == o.missing {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(o.segment(n))
	default:
		http.NotFound(w, r)
	}
}

func (o *pullOrigin) served(path string) int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.requests[path]
}

// pulledInput is one hls-pull input on the origin at server, its video track
// bound to the 4 Mb/s rendition.
func pulledInput(server string) InputSpec {
	return InputSpec{
		Name:      "origin",
		Address:   Address{Transport: TransportHLSPull, URL: server + "/master.m3u8"},
		Tracks:    []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}},
		Pull:      PullSpec{Renditions: map[api.TrackID]string{"v": "v4000"}},
		Timescale: SourceTimescale(TransportHLSPull),
	}
}

// TestAForeignHostIsRefusedUnlessAllowHostsNamesIt is criterion 3: the master's
// scheme and host at any port, or an allowHosts entry; a redirect hop is held
// to the same rule.
func TestAForeignHostIsRefusedUnlessAllowHostsNamesIt(t *testing.T) {
	master, _ := url.Parse("https://origin.example/live/master.m3u8")
	rule := newHostRule(master, []string{"cdn.example", "[::1]"})
	for target, allowed := range map[string]bool{
		"https://origin.example:8443/seg.m4s": true,
		"https://cdn.example/seg.m4s":         true,
		"https://[::1]:9000/seg.m4s":          true,
		"https://foreign.example/seg.m4s":     false,
		"http://origin.example/seg.m4s":       false,
	} {
		u, _ := url.Parse(target)
		err := rule.check(u)
		if reason, refused := RefusedReason(err); allowed == refused || (refused && reason != RefusedHostNotAllowed) {
			t.Errorf("%s: allowed %t, got %v", target, allowed, err)
		}
	}

	// A redirect to "localhost" from an origin named by "127.0.0.1": another
	// host name, so a hop no rule admits.
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n")
	}))
	defer foreign.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(foreign.URL, "127.0.0.1", "localhost", 1)+"/m.m3u8", http.StatusFound)
	}))
	defer redirect.Close()
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: redirect.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	_, err = p.get(t.Context(), p.master, FetchedPlaylist, time.Second, time.Now().Add(testsupport.WaitCap(t)),
		RefusedPlaylistTooLarge)
	if reason, _ := RefusedReason(err); reason != RefusedHostNotAllowed {
		t.Errorf("a redirect to a host the rule does not admit: got %v, want %s", err, RefusedHostNotAllowed)
	}

	allowed, err := newPuller(Address{Transport: TransportHLSPull, URL: redirect.URL + "/master.m3u8",
		AllowHosts: []string{"localhost"}}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer allowed.close()
	if _, err := allowed.get(t.Context(), allowed.master, FetchedPlaylist, time.Second,
		time.Now().Add(testsupport.WaitCap(t)), RefusedPlaylistTooLarge); err != nil {
		t.Errorf("the same redirect with the host in allowHosts: %v", err)
	}
}

// TestAnOversizedOrMalformedPlaylistIsRefusedAndGrowsNoMemory is criterion 4's
// unit half: a body over the object budget is refused having read at most one
// byte past it, a media playlist over its segment bound is refused before the
// parser sees it, and a document that is not a playlist of the kind named is
// refused malformed.
func TestAnOversizedOrMalformedPlaylistIsRefusedAndGrowsNoMemory(t *testing.T) {
	var served int64
	endless := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		line := []byte("# padding\n")
		for served < 2*defaultFragmentBudget {
			n, err := w.Write(line)
			served += int64(n)
			if err != nil {
				return
			}
		}
	}))
	defer endless.Close()
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: endless.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	wait := testsupport.WaitCap(t) // the product's refusal ends this, not a budget (#1433)
	_, err = p.get(t.Context(), p.master, FetchedPlaylist, wait, time.Now().Add(wait), RefusedPlaylistTooLarge)
	if reason, _ := RefusedReason(err); reason != RefusedPlaylistTooLarge {
		t.Errorf("a playlist past the budget: got %v, want %s", err, RefusedPlaylistTooLarge)
	}

	var long strings.Builder
	long.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:1\n")
	for n := range 10 {
		fmt.Fprintf(&long, "#EXTINF:1.0,\n%d.m4s\n", n)
	}
	if _, _, err := parseMedia([]byte(long.String()), 9, time.Second); !hasReason(err, RefusedPlaylistTooLarge) {
		t.Errorf("ten segments against a bound of nine: got %v, want %s", err, RefusedPlaylistTooLarge)
	}
	if _, _, err := parseMedia([]byte(long.String()), 10, time.Second); err != nil {
		t.Errorf("ten segments against a bound of ten: %v", err)
	}
	// The refusal names the window that admits all ten: the inverse of the
	// bound's window/d + 3, (10 − 3)·d, not the listed span 10·d (#2362).
	_, _, err = parseMedia([]byte(long.String()), 5, 6006*time.Millisecond)
	if !hasReason(err, RefusedPlaylistTooLarge) || !strings.Contains(err.Error(), "lists 10 segments") ||
		!strings.Contains(err.Error(), "a window of 42.042s admits them") {
		t.Errorf("ten segments against a bound of five at d 6.006s: got %v, want %s naming a window of 42.042s",
			err, RefusedPlaylistTooLarge)
	}
	// At the first read d is unread (zero) and the bound counts it as 1 s, but
	// the window named is at the source's EXTINF, so the follower, bounded at
	// the d the read takes, admits the playlist under it too.
	var source strings.Builder
	source.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:6\n")
	for n := range 10 {
		fmt.Fprintf(&source, "#EXTINF:6.006,\n%d.m4s\n", n)
	}
	_, _, err = parseMedia([]byte(source.String()), 5, 0)
	if !hasReason(err, RefusedPlaylistTooLarge) || !strings.Contains(err.Error(), "a window of 42.042s admits them") ||
		!strings.Contains(err.Error(), "window over 1s, the d an unread one counts as") {
		t.Errorf("ten 6.006s segments against a bound of five, d unread: got %v, want %s naming the 1s an unread d "+
			"counts as and a window of 42.042s", err, RefusedPlaylistTooLarge)
	}
	named, d := 42042*time.Millisecond, 6006*time.Millisecond
	if _, _, err := parseMedia([]byte(source.String()), int(named/time.Second)+3, 0); err != nil {
		t.Errorf("the first read under the window named: %v", err)
	}
	if _, _, err := parseMedia([]byte(source.String()), int(named/d)+3, d); err != nil {
		t.Errorf("the follower at the source's d under the window named: %v", err)
	}
	// Past the bound the scan only counts: what a refusal costs does not grow
	// with how many segments the playlist lists. Counted outside -race only,
	// whose detector allocates on its own (#2458): make check counts it.
	allocs := func(segments int) float64 {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:1\n")
		for n := range segments {
			fmt.Fprintf(&b, "#EXTINF:1,\n%d\n", n)
		}
		body := []byte(b.String())
		return testing.AllocsPerRun(5, func() { _, _ = scanPlaylist(body, 33, time.Second) })
	}
	if raceEnabled {
		t.Log("allocation count not compared under -race (#2458)")
	} else if short, long := allocs(1_000), allocs(100_000); long > short {
		t.Errorf("refusing 100000 segments against a bound of 33 took %.0f allocations, 1000 took %.0f: "+
			"the scan holds what it refuses", long, short)
	}

	// hls-m3u8 v0.7.0 sets a key on the last segment for a URI with no
	// EXTINF, and with no segment yet that one is nil: the parser panics.
	const panics = "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-KEY:METHOD=NONE\n0.m4s\n"
	if err := guard("a probe", func() error {
		_, _, err := m3u8.DecodeFrom(strings.NewReader(panics), false)
		return err
	}); !errors.Is(err, ErrSourcePanic) {
		t.Fatalf("hls-m3u8 no longer panics on %q (%v): the guard below needs another input", panics, err)
	}
	for what, body := range map[string]string{
		"not a playlist":              "<html>not found</html>",
		"a master where media is due": newPullOrigin(t).master(),
		"one the parser panics on":    panics,
	} {
		if _, _, err := parseMedia([]byte(body), 10, time.Second); !hasReason(err, RefusedPlaylistMalformed) {
			t.Errorf("%s: got %v, want %s", what, err, RefusedPlaylistMalformed)
		}
	}
}

// TestAnUnusableURIIsRefusedWithoutItsQueryOrCredentials is #2462's item 2: a
// target whose String() does not parse again is refused playlist-malformed,
// printed as every fetch detail prints a URI (the user's decisions on #2405),
// never with its query. The loader admits such a master: url.Parse takes an
// IPv6 zone that is not ASCII, and String() escapes it into a form that does
// not parse, so every fetch on that host, the master's and each playlist's it
// names, reaches the refusal, which once quoted the master's query token.
func TestAnUnusableURIIsRefusedWithoutItsQueryOrCredentials(t *testing.T) {
	p, err := newPuller(Address{Transport: TransportHLSPull,
		URL: "http://[fe80::1%25é]/live/master.m3u8?token=secret-token"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	media, err := resolve(p.master, "v/media.m3u8?token=secret-token")
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []*url.URL{p.master, media} {
		_, err = p.get(t.Context(), target, FetchedPlaylist, 0, time.Now().Add(time.Second), RefusedPlaylistTooLarge)
		if !hasReason(err, RefusedPlaylistMalformed) {
			t.Fatalf("%s: got %v, want %s", p.shown(target), err, RefusedPlaylistMalformed)
		}
		if detail := err.Error(); strings.Contains(detail, "secret") || !strings.Contains(detail, p.shown(target)) {
			t.Errorf("an unusable URI was refused as %q, want it shown as %q, with no query", detail,
				p.shown(target))
		}
	}
}

// TestAFetchedSegmentOverTheDoorsBudgetIsRefusedWithTheDoorsReason is
// criterion 5, through the follower's own segment request, so the reason is
// the one that request names (#1336's probe C4), counted once and not retried.
func TestAFetchedSegmentOverTheDoorsBudgetIsRefusedWithTheDoorsReason(t *testing.T) {
	var requests atomic.Int32
	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_, _ = w.Write(make([]byte, defaultFragmentBudget+1))
	}))
	defer big.Close()
	s := testPullSession(t, big.URL, &bytes.Buffer{}, &recordingReporter{})
	refusals := &recordingRefusals{}
	s.branch.options.Refusals = refusals
	f := &follower{s: s, track: "v", target: time.Second}
	at, _ := url.Parse(big.URL + "/v/0.m4s")
	wait := testsupport.WaitCap(t) // the product's refusal ends this, not a budget (#1433)
	if _, ok := f.fetch(t.Context(), at, time.Now().Add(wait), false); ok {
		t.Fatal("a segment of the budget plus one byte was fetched")
	}
	if got := refusals.count(TransportHLSPull, RefusedFragmentTooLarge); got != 1 || len(refusals.byWho) != 1 {
		t.Errorf("a segment of the budget plus one byte was refused %v, want %s once", refusals.byWho,
			RefusedFragmentTooLarge)
	}
	if got := requests.Load(); got != 1 {
		t.Errorf("the refused segment was requested %d times, want once: a refusal is not retried", got)
	}
}

func hasReason(err error, want string) bool {
	reason, refused := RefusedReason(err)
	return refused && reason == want
}

// TestAFailedRequestIsCountedUnderTheClassOfItsFailure: decision 5's closed
// reasons.
func TestAFailedRequestIsCountedUnderTheClassOfItsFailure(t *testing.T) {
	slow := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/404":
			http.NotFound(w, r)
		case "/503":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/slow":
			<-slow
		}
	}))
	defer server.Close()
	defer close(slow)
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: server.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for path, want := range map[string]string{"/404": FetchHTTP4xx, "/503": FetchHTTP5xx, "/slow": FetchTimeout} {
		at, _ := url.Parse(server.URL + path)
		_, err := p.get(t.Context(), at, FetchedSegment, 100*time.Millisecond, time.Now().Add(testsupport.WaitCap(t)),
			RefusedFragmentTooLarge)
		var failed *errFetchFailed
		if !errors.As(err, &failed) || failed.reason != want || failed.object != FetchedSegment {
			t.Errorf("%s: got %v, want a segment failure under %s", path, err, want)
		}
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	at, _ := url.Parse(closed.URL + "/0.m4s")
	gone, err := newPuller(Address{Transport: TransportHLSPull, URL: closed.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = gone.get(t.Context(), at, FetchedSegment, time.Second, time.Now().Add(testsupport.WaitCap(t)), RefusedFragmentTooLarge)
	var failed *errFetchFailed
	if !errors.As(err, &failed) || failed.reason != FetchConnect {
		t.Errorf("a closed server: got %v, want %s", err, FetchConnect)
	}
}

// TestAFailedRequestNamesWhereItStoppedAndOnWhichConnection: the detail a fetch
// failure logs says whether the request never got a connection, waited for
// headers or was reading the body, and the remote and local address of the
// connection it used, so that failures meeting on one local address are
// one connection's and ones meeting on a remote address are one edge's.
func TestAFailedRequestNamesWhereItStoppedAndOnWhichConnection(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/headers":
			<-release
		case "/body":
			w.Header().Set("Content-Length", "10")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-release
		}
	}))
	defer server.Close()
	defer close(release)
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: server.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	remote := strings.TrimPrefix(server.URL, "http://")
	for _, c := range []struct{ path, stage, conn string }{
		{"/headers", "awaiting headers", "connection new"},
		{"/body", "reading the body", "connection new"},
	} {
		at, _ := url.Parse(server.URL + c.path)
		_, err := p.get(t.Context(), at, FetchedSegment, 0, time.Now().Add(200*time.Millisecond), RefusedFragmentTooLarge)
		var failed *errFetchFailed
		if !errors.As(err, &failed) {
			t.Fatalf("%s: got %v, want a fetch failure", c.path, err)
		}
		for _, want := range []string{"(" + c.stage + ")", "via " + remote + " from 127.0.0.1:", c.conn} {
			if !strings.Contains(failed.detail, want) {
				t.Errorf("%s: detail %q lacks %q", c.path, failed.detail, want)
			}
		}
	}

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	at, _ := url.Parse(closed.URL + "/0.m4s")
	gone, err := newPuller(Address{Transport: TransportHLSPull, URL: closed.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = gone.get(t.Context(), at, FetchedSegment, time.Second, time.Now().Add(testsupport.WaitCap(t)), RefusedFragmentTooLarge)
	var failed *errFetchFailed
	if !errors.As(err, &failed) || !strings.Contains(failed.detail, "(no connection yet)") {
		t.Errorf("a closed server: got %v, want a failure before any connection", err)
	}
}

// TestARequestWithNoHeadersAfterHalfTIsSentAgainOnANewConnection: a request
// hung on its headers on the shared connection is sent again on a new one,
// which answers it, even past a redirect; one answered in time is sent once;
// one the origin answers late with a failure fails at once, as unhedged; and
// when both hang, the shared one's failure is the one returned. "At once" is an
// order, not an elapsed time (#1826): the late failure comes once the hedge is
// at the origin, and is returned while the hedge still hangs there with an hour
// of its deadline left.
func TestARequestWithNoHeadersAfterHalfTIsSentAgainOnANewConnection(t *testing.T) {
	release := make(chan struct{})
	refusedHedged := make(chan struct{}) // the hedge of /refused is at the origin
	var mu sync.Mutex
	seen := map[string][]string{} // path → the remote address of each request
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path] = append(seen[r.URL.Path], r.RemoteAddr)
		first := len(seen[r.URL.Path]) == 1
		mu.Unlock()
		switch {
		case r.URL.Path == "/moved":
			http.Redirect(w, r, "/hop", http.StatusFound)
			return
		case r.URL.Path == "/refused" && first:
			select {
			case <-refusedHedged:
			case <-r.Context().Done():
				return
			}
			http.NotFound(w, r)
			return
		case r.URL.Path == "/refused":
			close(refusedHedged)
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/both" || ((r.URL.Path == "/first" || r.URL.Path == "/hop") && first) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return
		}
		_, _ = io.WriteString(w, r.URL.Path)
	}))
	// HTTP/2, as the origin speaks it: on the shared client every request
	// would ride the one connection.
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer close(release)
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: server.URL + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	// The test server's client transport, which trusts its certificate and
	// speaks HTTP/2 to it, keeping each of the puller's own settings.
	shared := server.Client().Transport.(*http.Transport).Clone()
	fresh := shared.Clone()
	fresh.DisableKeepAlives = p.fresh.Transport.(*http.Transport).DisableKeepAlives
	p.transport, p.client.Transport, p.fresh.Transport = shared, shared, fresh

	// T/2 on a scripted clock: run steps it once hedged has asked for its
	// cadence and the first request has reached the origin at path, unless no
	// path is given and the request answers first.
	const half = time.Hour // never reached on the wall clock inside a deadline
	clock := timing.NewScriptedClock(time.Date(2026, 10, 30, 20, 0, 0, 0, time.UTC))
	arrived := func(path string) bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen[path]) > 0
	}
	run := func(at *url.URL, deadline time.Duration, path string) ([]byte, hedge, error) {
		type result struct {
			body []byte
			h    hedge
			err  error
		}
		done := make(chan result, 1)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go func() {
			body, h, err := p.hedged(ctx, request{target: at, object: FetchedSegment,
				deadline: time.Now().Add(deadline), tooLarge: RefusedFragmentTooLarge}, half, clock)
			done <- result{body, h, err}
		}()
		if path != "" {
			for until := time.Now().Add(deadline); clock.Tickers() == 0 || !arrived(path); time.Sleep(time.Millisecond) {
				if time.Now().After(until) {
					t.Errorf("%s: no hedge cadence on the scripted clock by the deadline", path)
					break
				}
			}
			clock.Advance(half)
		}
		select {
		case r := <-done:
			return r.body, r.h, r.err
		case <-time.After(testsupport.WaitCap(t)):
			cancel() // the hung requests end, so the server's Close does not hold the failure past the test's timeout
			t.Fatalf("%s: never answered inside its %s deadline", at.Path, deadline)
			return nil, hedge{}, nil
		}
	}

	for _, c := range []struct {
		path, won string
		requests  int
	}{
		{"/first", HedgeFresh, 2},
		{"/answered", "", 1},
		{"/hop", HedgeFresh, 2}, // reached through /moved: the redirect is not the answer
	} {
		at, _ := url.Parse(server.URL + c.path)
		if c.path == "/hop" {
			at, _ = url.Parse(server.URL + "/moved")
		}
		body, h, err := run(at, 2*time.Second, map[bool]string{true: c.path}[c.won != ""])
		mu.Lock()
		addresses := seen[c.path]
		mu.Unlock()
		if err != nil || string(body) != c.path || h.won != c.won || h.sent != (c.won != "") || len(addresses) != c.requests {
			t.Errorf("%s: got %q, %+v, %v after %d requests, want %q answered by %q after %d", c.path, body, h, err,
				len(addresses), c.path, c.won, c.requests)
		}
		if c.requests == 2 && len(addresses) == 2 && addresses[0] == addresses[1] {
			t.Errorf("%s: the hedge was sent on the hung request's connection %s", c.path, addresses[0])
		}
	}

	at, _ := url.Parse(server.URL + "/refused")
	_, h, err := run(at, time.Hour, "/refused")
	var answered *errFetchFailed
	if !errors.As(err, &answered) || answered.reason != FetchHTTP4xx || h.won != HedgeNeither {
		t.Errorf("answered late with a 404: got %v, %+v, want the 404 while the hedge still hangs", err, h)
	}

	at, _ = url.Parse(server.URL + "/both")
	_, h, err = run(at, 300*time.Millisecond, "/both")
	var failed *errFetchFailed
	if !errors.As(err, &failed) || failed.reason != FetchTimeout || h.won != HedgeNeither {
		t.Errorf("both hung: got %v, %+v, want the shared request's timeout and neither answering", err, h)
	}
	mu.Lock()
	defer mu.Unlock()
	if first, both := seen["/first"], seen["/both"]; len(first) == 2 && len(both) == 2 && first[1] == both[1] {
		t.Errorf("a hedge was sent on an earlier hedge's connection %s", first[1])
	}
}

// TestAPullerKeepsOneIdleConnectionPerTrack is #1616: every track's follower
// fetches at the same instant, so the shared pool keeps as many idle
// connections per host as the input has tracks, and rounds of concurrent
// fetches against an HTTP/1.1 origin reuse them rather than opening new ones
// (Go's default kept two: seven tracks opened 7 + 4 x 5 = 27 over five rounds).
// The fresh client, a hedge's, keeps none whatever the pool's size: it opens a
// connection for every request.
func TestAPullerKeepsOneIdleConnectionPerTrack(t *testing.T) {
	for _, tracks := range []int{1, 7} {
		p, err := newPuller(Address{Transport: TransportHLSPull, URL: "http://origin.example/master.m3u8"}, tracks)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.transport.MaxIdleConnsPerHost; got != tracks {
			t.Errorf("%d tracks: the pool keeps %d idle connections per host, want %d", tracks, got, tracks)
		}
		if !p.fresh.Transport.(*http.Transport).DisableKeepAlives {
			t.Errorf("%d tracks: the fresh client keeps its connections", tracks)
		}
		p.close()
	}

	// The origin holds each round until all of its requests have arrived, so
	// a round needs one connection per track at once.
	type gate struct {
		need    int64
		arrived atomic.Int64
		all     chan struct{}
	}
	var current atomic.Pointer[gate]
	var opened atomic.Int64
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g := current.Load()
		if g.arrived.Add(1) == g.need {
			close(g.all)
		}
		select {
		case <-g.all:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "segment")
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			opened.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	const tracks, rounds = 7, 5
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: server.URL + "/master.m3u8"}, tracks)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	target, _ := url.Parse(server.URL + "/1.m4s")
	ask := request{target: target, object: FetchedSegment, deadline: time.Now().Add(testsupport.WaitCap(t)),
		tooLarge: RefusedFragmentTooLarge}
	for range rounds {
		current.Store(&gate{need: tracks, all: make(chan struct{})})
		var fetched sync.WaitGroup
		for range tracks {
			fetched.Go(func() {
				if _, _, err := p.send(t.Context(), p.client, ask, nil); err != nil {
					t.Error(err)
				}
			})
		}
		fetched.Wait()
	}
	if n := opened.Load(); n > tracks {
		t.Errorf("%d tracks x %d rounds opened %d connections, want at most %d", tracks, rounds, n, tracks)
	}

	// Two hedges, one after the other: each on a connection of its own.
	open := make(chan struct{})
	close(open)
	current.Store(&gate{all: open})
	before := opened.Load()
	for range 2 {
		if _, _, err := p.send(t.Context(), p.fresh, ask, nil); err != nil {
			t.Fatal(err)
		}
	}
	if n := opened.Load() - before; n != 2 {
		t.Errorf("two requests on the fresh client opened %d connections, want 2", n)
	}
}

// TestTheCapSelectsTracksAndEveryDeclaredTrackBindsToOneRendition: the
// selection (ADR-0015), and the first read's two binding refusals.
func TestTheCapSelectsTracksAndEveryDeclaredTrackBindsToOneRendition(t *testing.T) {
	decoded, err := decodePlaylist([]byte(newPullOrigin(t).master()), m3u8.MASTER)
	if err != nil {
		t.Fatal(err)
	}
	ladder := ladderOf(decoded.(*m3u8.MasterPlaylist))
	for _, r := range ladder {
		if strings.Contains(r.uri, "iframe") {
			t.Errorf("the ladder holds the I-frame playlist %s", r.uri)
		}
	}
	tracks := []demux.TrackBinding{
		{ID: "v4000", Kind: demux.KindVideo}, {ID: "v1000", Kind: demux.KindVideo}, {ID: "a", Kind: demux.KindAudio},
	}
	renditions := map[api.TrackID]string{"v4000": "v4000", "v1000": "v1000", "a": "audio"}
	bound, err := bind(shownReference, ladder, tracks, renditions)
	if err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[int]string{0: "v4000 v1000 a", 4_000_000: "v4000 v1000 a", 2_000_000: "v1000 a"} {
		selected, err := selectUnderCap(ladder, tracks, bound, limit)
		if got := fmt.Sprint(selected); err != nil || got != "["+want+"]" {
			t.Errorf("maxBandwidth %d selected %s (%v), want [%s]", limit, got, err, want)
		}
	}
	if _, err := selectUnderCap(ladder, tracks, bound, 500_000); !hasReason(err, RefusedNoRenditionUnderCap) {
		t.Errorf("a cap under every rendition: got %v, want %s", err, RefusedNoRenditionUnderCap)
	}
	for match, want := range map[string]string{"v9000": RefusedRenditionUnknown, "media": RefusedRenditionAmbiguous} {
		_, err := bind(shownReference, ladder, tracks[:1], map[api.TrackID]string{"v4000": match})
		if !hasReason(err, want) {
			t.Errorf("rendition %q: got %v, want %s", match, err, want)
		}
	}
}

// TestAudioFromAGroupOnlyAnOverCapRenditionNamesIsNotPulled is ADR-0015's "What
// it pulls" for audio (#1336, the coverage audit's gap 7): an audio track is
// selected only when a video rendition at or under the cap names its AUDIO
// group, so the high group's audio goes with the rendition the cap excludes.
func TestAudioFromAGroupOnlyAnOverCapRenditionNamesIsNotPulled(t *testing.T) {
	const master = "#EXTM3U\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"lo\",NAME=\"lo\",URI=\"alo/media.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"hi\",NAME=\"hi\",URI=\"ahi/media.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1000000,AUDIO=\"lo\"\nv1000/media.m3u8\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=4000000,AUDIO=\"hi\"\nv4000/media.m3u8\n"
	decoded, err := decodePlaylist([]byte(master), m3u8.MASTER)
	if err != nil {
		t.Fatal(err)
	}
	ladder := ladderOf(decoded.(*m3u8.MasterPlaylist))
	tracks := []demux.TrackBinding{
		{ID: "v4000", Kind: demux.KindVideo}, {ID: "v1000", Kind: demux.KindVideo},
		{ID: "ahi", Kind: demux.KindAudio}, {ID: "alo", Kind: demux.KindAudio},
	}
	bound, err := bind(shownReference, ladder, tracks,
		map[api.TrackID]string{"v4000": "v4000", "v1000": "v1000", "ahi": "ahi", "alo": "alo"})
	if err != nil {
		t.Fatal(err)
	}
	for limit, want := range map[int]string{0: "[v4000 v1000 ahi alo]", 2_000_000: "[v1000 alo]"} {
		selected, err := selectUnderCap(ladder, tracks, bound, limit)
		if got := fmt.Sprint(selected); err != nil || got != want {
			t.Errorf("maxBandwidth %d selected %s (%v), want %s", limit, got, err, want)
		}
	}
}

// TestTheFirstReadTakesTheSourcesSegmentDurationAndRefusesWhatCannotBeTimed: d
// from the selected video renditions' EXTINF, extinf-unequal and
// segment-duration-off-grid (ADR-0015, "Refused at the first read"), on the
// inherited timeline only: on arrival-time a written d is the channel's own, so
// neither refusal applies there (the lead's B6 on #1248), and extinf-unequal
// does when it takes the source's (#2362).
func TestTheFirstReadTakesTheSourcesSegmentDurationAndRefusesWhatCannotBeTimed(t *testing.T) {
	origin := newPullOrigin(t)
	server := httptest.NewServer(origin)
	defer server.Close()
	input := pulledInput(server.URL)
	input.InheritedTimeline = true
	arrival := pulledInput(server.URL)
	if _, err := ReadFirst(t.Context(), []InputSpec{arrival}, 400*time.Millisecond, timing.SystemClock{}); err != nil {
		t.Errorf("an arrival-time channel's d of 0.4s under a 1s source: %v, want no refusal", err)
	}

	read, err := ReadFirst(t.Context(), []InputSpec{input}, 0, timing.SystemClock{})
	if err != nil || read.SegmentDuration != time.Second || read.Target != time.Second ||
		fmt.Sprint(read.Selected["origin"]) != "[v]" {
		t.Fatalf("read %+v, %v; want d 1s, T 1s and v selected", read, err)
	}
	if _, err := ReadFirst(t.Context(), []InputSpec{input}, 500*time.Millisecond, timing.SystemClock{}); err != nil {
		t.Errorf("a written d of 0.5s under a 1s source: %v", err)
	}
	if _, err := ReadFirst(t.Context(), []InputSpec{input}, 400*time.Millisecond, timing.SystemClock{}); !hasReason(
		err, RefusedSegmentDurationOffGrid) {
		t.Errorf("a written d of 0.4s under a 1s source: got %v, want %s", err, RefusedSegmentDurationOffGrid)
	}

	unequal := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			_, _ = io.WriteString(w, origin.master())
			return
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.000,\n0.m4s\n#EXTINF:2.000,\n1.m4s\n")
	}))
	defer unequal.Close()
	timed := pulledInput(unequal.URL)
	timed.InheritedTimeline = true
	if _, err := ReadFirst(t.Context(), []InputSpec{timed}, 0, timing.SystemClock{}); !hasReason(
		err, RefusedExtinfUnequal) {
		t.Errorf("EXTINFs of 1 and 2: got %v, want %s", err, RefusedExtinfUnequal)
	} else if !strings.Contains(err.Error(), "hls-pull refused") || strings.Contains(err.Error(), "cmaf-ingest") {
		t.Errorf("an hls-pull refusal reads %q; want it to name hls-pull and not the door (N3)", err)
	}
	// On arrival-time a written d is the channel's own, so unequal EXTINFs
	// are not refused; with none written the channel takes the source's, and
	// they are, asking for segmentDuration (the user's decision on #2362).
	if _, err := ReadFirst(t.Context(), []InputSpec{pulledInput(unequal.URL)}, time.Second,
		timing.SystemClock{}); err != nil {
		t.Errorf("EXTINFs of 1 and 2 on arrival-time with d written: %v, want no refusal", err)
	}
	_, err = ReadFirst(t.Context(), []InputSpec{pulledInput(unequal.URL)}, 0, timing.SystemClock{})
	if !hasReason(err, RefusedExtinfUnequal) || !strings.Contains(err.Error(), "segmentDuration") {
		t.Errorf("EXTINFs of 1 and 2 on arrival-time with no d written: got %v, want %s asking for segmentDuration",
			err, RefusedExtinfUnequal)
	}
}

// TestASegmentsDeadlineIsItsPositionsOnThePDTAnchorAndFirstListedPlusTwoExtinfElsewhere:
// decision 4's deadline and the lead's O3, as revised for B1.
func TestASegmentsDeadlineIsItsPositionsOnThePDTAnchorAndFirstListedPlusTwoExtinfElsewhere(t *testing.T) {
	pdt := time.Unix(1_000_000, 500_000_000) // half way into position 500 000 of a 2 s grid
	listed := time.Unix(1_000_010, 0)
	inherited := &follower{s: &hlsSession{grid: 2 * deliveredTimescale, branch: &branch{}}}
	if got, want := inherited.deadline(pdt, 2*time.Second, listed), time.Unix(1_000_006, 0); !got.Equal(want) {
		t.Errorf("on the inherited anchor: %v, want the position's end plus 2·d, %v", got, want)
	}
	arrival := &follower{s: &hlsSession{branch: &branch{}}}
	if got, want := arrival.deadline(pdt, 3*time.Second, listed), listed.Add(6*time.Second); !got.Equal(want) {
		t.Errorf("on the arrival anchor: %v, want first listed + 2·EXTINF on the node's clock, never the PDT, %v",
			got, want)
	}
	if got, want := arrival.deadline(time.Time{}, 3*time.Second, listed), listed.Add(6*time.Second); !got.Equal(want) {
		t.Errorf("with no PDT: %v, want first listed + 2·EXTINF, %v", got, want)
	}
}

// TestASegmentCompletedAfterItsDeadlineIsCountedOnTheEdgeAndNeverOffered:
// decision 6, and decision 7's one WARN per track.
func TestASegmentCompletedAfterItsDeadlineIsCountedOnTheEdgeAndNeverOffered(t *testing.T) {
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	s := &hlsSession{
		branch: &branch{
			options: CompositeOptions{Clock: timing.SystemClock{}},
			input:   InputSpec{Name: "origin"},
			log:     slog.New(slog.NewTextHandler(&logged, nil)),
			report:  report{to: reporter},
			said:    map[string]bool{},
		},
		tracks: map[api.TrackID]*cmafTrack{"v": {id: "v"}},
		units:  make(chan api.MediaUnit, ingestUnitBuffer),
		closed: make(chan struct{}),
		said:   newRefusalLog(timing.SystemClock{}),
	}
	f := &follower{s: s, track: "v"}
	origin := newPullOrigin(t)
	if !f.deliver(origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the header was refused")
	}
	if !f.deliver(origin.segment(3), pulled{extinf: 2 * time.Second, digits: 3}, time.Now().Add(-time.Second)) {
		t.Fatal("the late segment was refused")
	}
	if got := len(s.units); got != 0 {
		t.Errorf("a late segment offered %d units", got)
	}
	if got := reporter.dropped(HLSPullEdge); got != 25 {
		t.Errorf("a late segment of 25 samples counted %d on the hls-pull edge", got)
	}
	if !strings.Contains(logged.String(), "samples last other than its EXTINF") {
		t.Errorf("a 1 s segment under an EXTINF of 2.000 was not named:\n%s", logged.String())
	}

	f.deliver(origin.segment(4), pulled{extinf: time.Second, digits: 3}, time.Now().Add(time.Hour))
	if got := len(s.units); got != 25 {
		t.Errorf("a segment in time offered %d units, want 25", got)
	}
	if got := strings.Count(logged.String(), "samples last other than its EXTINF"); got != 1 {
		t.Errorf("the EXTINF warning was said %d times, want once per track", got)
	}
}

// The hls-pull door's ArrivalTS rule (DS1, #1711): one instant per fetched
// object, taken once the fetch is complete, shared by every fragment in it. The
// clock moves on every read, so a stamp taken per fragment would differ.
func TestEveryUnitOfOneFetchedObjectCarriesOneArrivalInstant(t *testing.T) {
	clock := readAdvancingClock{timing.NewScriptedClock(time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC))}
	var logged bytes.Buffer
	s := &hlsSession{
		branch: &branch{
			options: CompositeOptions{Clock: clock},
			input:   InputSpec{Name: "origin"},
			log:     slog.New(slog.NewTextHandler(&logged, nil)),
			report:  report{to: &recordingReporter{}},
			said:    map[string]bool{},
		},
		tracks: map[api.TrackID]*cmafTrack{"v": {id: "v"}},
		units:  make(chan api.MediaUnit, ingestUnitBuffer),
		closed: make(chan struct{}),
		said:   newRefusalLog(timing.SystemClock{}),
	}
	f := &follower{s: s, track: "v"}
	origin := newPullOrigin(t)
	far := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)
	if !f.deliver(origin.init, pulled{}, far) {
		t.Fatal("the header was refused")
	}
	object := append(append([]byte{}, origin.segment(3)...), origin.segment(4)...)
	if !f.deliver(object, pulled{extinf: 2 * time.Second, digits: 3}, far) {
		t.Fatalf("an object of two fragments was refused:\n%s", logged.String())
	}
	if got := len(s.units); got != 50 {
		t.Fatalf("an object of two 25-sample fragments offered %d units, want 50:\n%s", got, logged.String())
	}
	first := <-s.units
	for range 49 {
		if unit := <-s.units; !unit.ArrivalTS.Equal(first.ArrivalTS) {
			t.Fatalf("the unit at DTS %d is stamped %s and the object's first unit %s: "+
				"one fetched object is one arrival", unit.DTS, unit.ArrivalTS, first.ArrivalTS)
		}
	}
}

// readAdvancingClock moves a second on every read, so no two reads agree.
type readAdvancingClock struct{ *timing.ScriptedClock }

func (c readAdvancingClock) Now() time.Time {
	c.Advance(time.Second)
	return c.ScriptedClock.Now()
}

// TestAPulledInputDeliversItsSegmentsAndAMissingOneCostsOnlyItself is the
// session end to end, on both anchors that admit hls-pull: joined at the
// newest listed segment, every later segment delivered, a segment the origin
// answers 404 retried, counted per request and given up, with no loss
// reported and the segments after it delivered. On the PDT anchor each
// segment is placed on its PDT by a fixed offset; on the arrival anchor (the
// #1247 lead's case) its tfdt is left as the origin wrote it. The session and
// the origin run on a session clock (#1874), so the silence the missing
// segment costs is the session's own retries and loads, whatever the runner's
// round trips take, and is measured against the 3·T idle bound.
func TestAPulledInputDeliversItsSegmentsAndAMissingOneCostsOnlyItself(t *testing.T) {
	for _, inherited := range []bool{true, false} {
		t.Run(map[bool]string{true: "hls-program-date-time", false: "arrival-time"}[inherited], func(t *testing.T) {
			clock := newSessionClock(t)
			origin := newPullOriginOn(t, clock.Now)
			origin.missing = origin.edge() + 2
			server := httptest.NewServer(origin)
			defer server.Close()

			reporter := &recordingReporter{}
			options := CompositeOptions{
				Channel: "pulled", Clock: clock, Heartbeat: time.Hour, Report: reporter,
				Inputs: []InputSpec{pulledInput(server.URL)},
			}
			if inherited {
				options.SegmentDuration, options.Timescale = time.Second, timing.VideoTimescale
				options.DeadlineBackstop = packager.DeadlineBackstop(60*time.Second, time.Second)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			units, events, err := Composite(options)(ctx)
			if err != nil {
				t.Fatal(err)
			}

			shift := int64(0)
			if inherited {
				shift = origin.base * 90000
			}
			firsts := map[int64]time.Time{} // each IDR's DTS → its arrival
			deadline := time.After(testsupport.WaitCap(t))
			for firsts[shift+(origin.missing+2)*90000].IsZero() {
				select {
				case unit := <-units:
					if unit.RandomAccess {
						firsts[unit.DTS] = unit.ArrivalTS
					}
				case event := <-events:
					if event.Kind == api.SourceLost {
						t.Fatalf("a missing segment ended the session: %v", event.Err)
					}
				case <-deadline:
					t.Fatalf("segment %d never arrived; IDRs at %v", origin.missing+2, firsts)
				}
			}
			for _, n := range []int64{origin.missing - 1, origin.missing + 1, origin.missing + 2} {
				if firsts[shift+n*90000].IsZero() {
					t.Errorf("segment %d's IDR is not at %d: got %v", n, shift+n*90000, firsts)
				}
			}
			if !firsts[shift+origin.missing*90000].IsZero() {
				t.Errorf("the missing segment %d delivered", origin.missing)
			}
			// From the segment before the missing one to the one after it, on the
			// session clock: at least the 2·T two segments take, so the clock
			// moved through the session's waits, and inside the 3·T idle bound.
			const target = time.Second // the origin's EXT-X-TARGETDURATION
			before, after := firsts[shift+(origin.missing-1)*90000], firsts[shift+(origin.missing+1)*90000]
			if silence := after.Sub(before); silence < 2*target || silence >= 3*target {
				t.Errorf("the missing segment cost %v of silence, want at least 2·T and less than the 3·T idle "+
					"bound, T = %v", silence, target)
			}
			reporter.mu.Lock()
			failed := reporter.fetchFailures["origin segment http-4xx"]
			reporter.mu.Unlock()
			if served := origin.served(fmt.Sprintf("/v4000/%d.m4s", origin.missing)); failed < 1 || failed != served {
				t.Errorf("the missing segment was requested %d times and counted %d", served, failed)
			}
		})
	}
}

// TestASegmentPastItsDeadlineIsRequestedOnceAndNeverBlamedOnTheOrigin is #1286:
// a segment whose deadline has passed before its first request is requested
// once, its headers within T/2, and a failure of that request is counted; no
// failure is counted for a request never sent.
func TestASegmentPastItsDeadlineIsRequestedOnceAndNeverBlamedOnTheOrigin(t *testing.T) {
	const target = 400 * time.Millisecond
	var mu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/served":
			_, _ = io.WriteString(w, "served")
		case "/late-headers":
			// Past T/2 and inside T: only the headers bound cuts it (N3 of #1326's review).
			time.Sleep(3 * target / 4)
			_, _ = io.WriteString(w, "late")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	f := &follower{s: testPullSession(t, server.URL, &logged, reporter), track: "v", target: target}
	past := time.Now().Add(-time.Minute)

	served, _ := url.Parse(server.URL + "/served")
	if body, ok := f.fetch(t.Context(), served, past, false); !ok || string(body) != "served" {
		t.Errorf("a segment past its deadline on an origin that serves it: %q, %t", body, ok)
	}
	for _, path := range []string{"/missing", "/late-headers"} {
		at, _ := url.Parse(server.URL + path)
		if _, ok := f.fetch(t.Context(), at, past, false); ok {
			t.Errorf("%s was taken", path)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	want := map[string]int{"origin segment http-4xx": 1, "origin segment timeout": 1}
	if fmt.Sprint(reporter.fetchFailures) != fmt.Sprint(want) {
		t.Errorf("fetch failures %v, want %v", reporter.fetchFailures, want)
	}
	if want := map[string]int{"/served": 1, "/missing": 1, "/late-headers": 1}; fmt.Sprint(requests) != fmt.Sprint(want) {
		t.Errorf("requests %v, want each segment past its deadline requested once: %v", requests, want)
	}
}

// TestOnThePDTAnchorASegmentListedPastItsDeadlineIsCountedLateOnTheEdge is
// #1286 end to end, the PDT-anchor version of #1284's review r1 B1 probe: an
// origin whose PDT runs a minute behind the node's clock lists every segment
// past its position's deadline. Each is fetched once and its units counted on
// the hls-pull edge as offered late, never offered, and the origin, which
// served every request, is counted no failure.
func TestOnThePDTAnchorASegmentListedPastItsDeadlineIsCountedLateOnTheEdge(t *testing.T) {
	origin := newPullOrigin(t)
	origin.skew = 60
	server := httptest.NewServer(origin)
	defer server.Close()
	reporter := &recordingReporter{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, _, err := Composite(CompositeOptions{Channel: "pulled", Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Report: reporter, Inputs: []InputSpec{pulledInput(server.URL)},
		SegmentDuration: time.Second, Timescale: timing.VideoTimescale,
		// A window that holds the origin's minute: with no Frontier the bound is
		// measured on the wall clock, and past it the segments are refused
		// tfdt-not-wallclock (wallclockPositions) instead of counted late.
		DeadlineBackstop: packager.DeadlineBackstop(2*time.Minute, time.Second)})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	joined := origin.edge()
	select {
	case unit := <-units:
		t.Errorf("a segment past its deadline offered a unit at %d", unit.DTS)
	case <-time.After(2500 * time.Millisecond):
	}
	cancel()
	if got := reporter.dropped(HLSPullEdge); got < 25 || got%25 != 0 {
		t.Errorf("segments of 25 samples past their deadline counted %d on the hls-pull edge", got)
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	t.Logf("in 2.5 s: hls-pull edge %d, fetch failures %v, joined segment requested %d times",
		reporter.drops[HLSPullEdge], reporter.fetchFailures, origin.served(fmt.Sprintf("/v4000/%d.m4s", joined)))
	if len(reporter.fetchFailures) != 0 {
		t.Errorf("an origin that served every request was counted %v", reporter.fetchFailures)
	}
	if got := origin.served(fmt.Sprintf("/v4000/%d.m4s", joined)); got != 1 {
		t.Errorf("the joined segment, past its deadline, was requested %d times, want once", got)
	}
}

// TestALoadsSegmentsStillInTimeAreFetchedBeforeOnesPastTheirDeadline is #1286's
// revised order (review r1 of #1288, B1): one PDT-anchor load lists segment 1
// past its deadline and segment 2 with about 250 ms left. Segment 2 is fetched
// first and delivered; segment 1 after it, counted late on the hls-pull edge.
// Fetched in listed order, a slow origin's answer to segment 1 spent segment 2's
// slack and lost it as a timeout. The order is the origin's record of the
// requests, not a race of its latency against the slack (#1826).
func TestALoadsSegmentsStillInTimeAreFetchedBeforeOnesPastTheirDeadline(t *testing.T) {
	const grid = 900 // 10 ms in delivered ticks, so a deadline sits within 10 ms of where it is put
	origin := newPullOrigin(t)
	var mu sync.Mutex
	var requested []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media.m3u8":
			// Segment 2's deadline is its PDT's grid position + 3·grid: about 250 ms from now.
			now := time.Now()
			pdt := func(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.000Z") }
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n"+
				"#EXT-X-MAP:URI=\"init.mp4\"\n"+
				"#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n1.m4s\n#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n2.m4s\n",
				pdt(now.Add(-10*time.Second)), pdt(now.Add(250*time.Millisecond-30*time.Millisecond)))
		case "/init.mp4":
			_, _ = w.Write(origin.init)
		case "/1.m4s", "/2.m4s":
			mu.Lock()
			requested = append(requested, r.URL.Path)
			mu.Unlock()
			_, _ = w.Write(origin.segment(int64(r.URL.Path[1] - '0')))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	s := testPullSession(t, server.URL, &logged, reporter)
	s.grid = grid
	playlist, _ := url.Parse(server.URL + "/media.m3u8")
	f := &follower{s: s, track: "v", playlist: playlist, joined: true, next: 1}
	f.step(t.Context())

	mu.Lock()
	order := fmt.Sprint(requested)
	mu.Unlock()
	if want := "[/2.m4s /1.m4s]"; order != want {
		t.Errorf("segments requested in the order %s, want %s: the one still in time first", order, want)
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if len(reporter.fetchFailures) != 0 {
		t.Errorf("an origin that served every request was counted %v", reporter.fetchFailures)
	}
	if got := len(s.units); got != 25 {
		t.Errorf("segment 2, in time, offered %d units, want its 25", got)
	}
	if got := reporter.drops[HLSPullEdge]; got != 25 {
		t.Errorf("segment 1, past its deadline, counted %d on the hls-pull edge, want its 25", got)
	}
	// Segment 1 lies behind what segment 2 offered because it was fetched
	// after it, not because the origin repeated it: it is told as late (#2410).
	if log := logged.String(); !strings.Contains(log, "an hls-pull segment completed after its position's deadline") ||
		strings.Contains(log, "repeats media") {
		t.Errorf("segment 1, fetched late after segment 2, was not told as late alone; the log holds:\n%s", log)
	}
}

// pdtSession is a follower on the PDT anchor at d = 1 s with its track's header
// delivered, for the tests that place segments by hand (#1249). Segment n is
// one second of video at tfdt n·90000 and is placed by the PDT it is handed.
type pdtSession struct {
	t        *testing.T
	f        *follower
	origin   *pullOrigin
	reporter *recordingReporter
	refusals *recordingRefusals
	facts    *PDTFacts
	logged   *bytes.Buffer
	base     time.Time // segment 0's PDT before any step
}

func newPDTSession(t *testing.T) *pdtSession {
	p := &pdtSession{t: t, origin: newPullOrigin(t), reporter: &recordingReporter{}, refusals: &recordingRefusals{},
		facts: &PDTFacts{}, logged: &bytes.Buffer{}, base: time.Now().Add(-100 * time.Second).Truncate(time.Second)}
	s := testPullSession(t, "http://origin.example", p.logged, p.reporter)
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.branch.options.Refusals, s.branch.options.Pull.PDT = p.refusals, p.facts
	s.grid = deliveredTimescale
	p.f = &follower{s: s, track: "v"}
	if !p.f.deliver(p.origin.init, pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the header was refused")
	}
	return p
}

// segment delivers segment n under a PDT stepped by step and late by off,
// written to digits fractional digits, and returns the DTS of the units it
// offered.
func (p *pdtSession) segment(n int64, step, off time.Duration, digits int) []int64 {
	p.t.Helper()
	return p.fragment(n, uint64(n)*90000, p.base.Add(time.Duration(n)*time.Second+step+off), digits)
}

// fragment delivers media sequence n as one second of video at tfdt under pdt,
// written to digits fractional digits, and returns the DTS of the units it
// offered.
func (p *pdtSession) fragment(n int64, tfdt uint64, pdt time.Time, digits int) []int64 {
	p.t.Helper()
	body := testFragment(p.t, uint32(n+1), tfdt, testVideoSamples(25, 3600), 64)
	p.f.deliver(body, pulled{sequence: uint64(n), pdt: pdt, pdtDigits: digits}, time.Now().Add(time.Hour))
	var offered []int64
	for len(p.f.s.units) > 0 {
		offered = append(offered, (<-p.f.s.units).DTS)
	}
	return offered
}

// at is where segment n's first unit lands under a step: its PDT in ticks.
func (p *pdtSession) at(n int64, step time.Duration) int64 {
	return (p.base.Unix() + n + int64(step/time.Second)) * deliveredTimescale
}

// TestAPulledSegmentBehindTheWallClockIsNotWarnedAbout: an origin may stand any
// distance behind this node's clock, and its channel is judged on the origin's
// own edge (#1342). So a segment 100 s behind the wall clock and inside its
// deadline is delivered without the warning the CMAF-Ingest door gives a
// fragment that far behind (itemCaller.judgesLateness).
func TestAPulledSegmentBehindTheWallClockIsNotWarnedAbout(t *testing.T) {
	p := newPDTSession(t)
	if got := p.segment(0, 0, 0, 3); len(got) != 25 {
		t.Fatalf("the segment offered %d units, want its 25; log:\n%s", len(got), p.logged)
	}
	if log := p.logged.String(); strings.Contains(log, "further behind the wall clock") {
		t.Errorf("a pulled segment inside its deadline was warned about as late:\n%s", log)
	}
}

// TestEverySegmentsOffsetIsJudgedAndMediaFollowsAStepOfWholeSegments is #1249's
// behaviour 1 below the live lanes (criteria 1 and 2): each segment's offset,
// PDT − tfdt, is judged against the track's. A forward step of two segments
// places the media two positions on, leaving them to the filler, and a
// backward step of one places it over media the track already offered, whose
// units are dropped and counted on the hls-pull edge until the media passes it.
// Each step is told once, with its size and its first position, and the
// segments after it at the same offset tell nothing.
func TestEverySegmentsOffsetIsJudgedAndMediaFollowsAStepOfWholeSegments(t *testing.T) {
	p := newPDTSession(t)
	for n := range int64(2) {
		if got := p.segment(n, 0, 0, 3); len(got) != 25 || got[0] != p.at(n, 0) {
			t.Fatalf("segment %d offered %d units from %v, want 25 from %d", n, len(got), got, p.at(n, 0))
		}
	}
	for n := int64(2); n < 4; n++ {
		if got := p.segment(n, 2*time.Second, 0, 3); len(got) != 25 || got[0] != p.at(n, 2*time.Second) {
			t.Errorf("segment %d after a forward step of 2 offered %d units from %v, want 25 from %d",
				n, len(got), got, p.at(n, 2*time.Second))
		}
	}
	if got := p.segment(4, time.Second, 0, 3); len(got) != 0 {
		t.Errorf("segment 4, stepped back one position onto media already offered, offered %d units", len(got))
	}
	if got := p.reporter.dropped(HLSPullEdge); got != 25 {
		t.Errorf("the backward step's repeated segment counted %d on the hls-pull edge, want its 25", got)
	}
	if got := p.segment(5, time.Second, 0, 3); len(got) != 25 || got[0] != p.at(5, time.Second) {
		t.Errorf("segment 5, past what was offered, offered %d units from %v, want 25 from %d",
			len(got), got, p.at(5, time.Second))
	}

	position := func(n int64, step time.Duration) int64 { return p.at(n, step) / deliveredTimescale }
	want := []PDTFact{
		{Track: "v", Position: position(2, 2*time.Second), Step: 2 * time.Second},
		{Track: "v", Position: position(4, time.Second), Step: -time.Second},
	}
	got := p.facts.Take()
	for i := range got {
		got[i].At = time.Time{}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the steps told %v, want %v", got, want)
	}
	if refused := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); refused != 0 {
		t.Errorf("steps of whole segments were refused pdt-off-grid %d times", refused)
	}
}

// TestASegmentThatPanicsTheDecoderIsCountedMalformedAndLoggedAtError is #1617:
// a segment whose box decoder panics is contained by deliver's guard, counted
// fragment-malformed on hls-pull each time, and logged at ERROR once for its
// route, as the CMAF-Ingest door answers the same panic; the next good segment
// is offered. A truncated segment before it, refused fragment-malformed at
// WARN, does not mute that ERROR: a panic speaks under a refusal-log key of
// its own.
//
// mp4ff's decoder table is process-global, as in
// TestABoxDecoderPanicIsNamedAndCountedAtTheDoor.
func TestASegmentThatPanicsTheDecoderIsCountedMalformedAndLoggedAtError(t *testing.T) {
	mp4.SetBoxDecoder("zpnc",
		func(mp4.BoxHeader, uint64, io.Reader) (mp4.Box, error) { panic("a decoder defect") },
		func(mp4.BoxHeader, uint64, bits.SliceReader) (mp4.Box, error) { panic("a decoder defect") })
	t.Cleanup(func() { mp4.RemoveBoxDecoder("zpnc") })
	p := newPDTSession(t)

	p.f.deliver([]byte("\x00\x00\x00\x0czp"), pulled{sequence: 0}, time.Now().Add(time.Hour))
	for n := range uint64(2) {
		if p.f.deliver([]byte("\x00\x00\x00\x0czpnc\x00\x00\x00\x00"), pulled{sequence: 1 + n},
			time.Now().Add(time.Hour)) {
			t.Errorf("segment %d, which panicked the decoder, was delivered", 1+n)
		}
	}
	if got := p.segment(3, 0, 0, 3); len(got) != 25 {
		t.Errorf("the good segment after the panics offered %d units, want 25", len(got))
	}
	if got := p.refusals.count(TransportHLSPull, RefusedFragmentMalformed); got != 3 {
		t.Errorf("%s on %s = %d, want 3 (one truncation, two panics)", RefusedFragmentMalformed,
			TransportHLSPull, got)
	}
	logged := p.logged.String()
	if got := strings.Count(logged, "level=ERROR"); got != 1 {
		t.Errorf("two panics on one route logged %d ERROR lines, want 1:\n%s", got, logged)
	}
	if !strings.Contains(logged, "level=ERROR msg=\"an hls-pull object panicked under guard") {
		t.Errorf("the panic was not logged at ERROR:\n%s", logged)
	}
	if strings.Contains(logged, "could not be used") {
		t.Errorf("the panic was logged as an object that could not be used:\n%s", logged)
	}
}

// TestAnOffsetOffTheGridIsRefusedAndMovesNothing is #1249's criterion 3 for
// pdt-off-grid, as the user's (b) words it: an offset that is not a whole number
// of the track's ticks, or a step that is not a whole number of d, each beyond
// the PDT text's printed resolution, is refused and the track's offset does
// not move. The fixture's half-segment fault is the second; a PDT a fraction
// of a tick off, printed to the microsecond, is the first; the same fraction
// under a PDT printed to the millisecond is within its resolution and taken.
func TestAnOffsetOffTheGridIsRefusedAndMovesNothing(t *testing.T) {
	p := newPDTSession(t)
	p.segment(0, 0, 0, 3)
	if got := p.segment(1, 0, 500*time.Millisecond, 3); len(got) != 0 {
		t.Errorf("a PDT half a segment late offered %d units", len(got))
	}
	if got := p.segment(2, 0, 0, 3); len(got) != 25 || got[0] != p.at(2, 0) {
		t.Errorf("the segment after the refused one offered %d units from %v, want 25 from %d: the "+
			"refused offset moved the track's", len(got), got, p.at(2, 0))
	}
	if refused := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); refused != 1 {
		t.Errorf("a half-segment step was refused pdt-off-grid %d times, want once", refused)
	}
	if facts := p.facts.Take(); len(facts) != 0 {
		t.Errorf("a refused step was told: %v", facts)
	}

	// 5 µs is 0.45 of a 90 kHz tick: beyond a microsecond's resolution, and
	// within a millisecond's.
	ticked := newPDTSession(t)
	if got := ticked.segment(0, 0, 5*time.Microsecond, 6); len(got) != 0 {
		t.Errorf("an offset 0.45 of a tick off a whole one, printed to the microsecond, offered %d units", len(got))
	}
	if refused := ticked.refusals.count(TransportHLSPull, RefusedPDTOffGrid); refused != 1 {
		t.Errorf("an offset off the track's ticks was refused pdt-off-grid %d times, want once", refused)
	}
	if got := ticked.segment(1, 0, 5*time.Microsecond, 3); len(got) != 25 {
		t.Errorf("the same fraction under a PDT printed to the millisecond offered %d units, want 25", len(got))
	}
}

// TestAStepIsJudgedInMediaSequenceOrder: a segment fetched after a later one
// (#1286 fetches a load's late segments last) tells nothing, so the order the
// origin served the load in tells no step.
func TestAStepIsJudgedInMediaSequenceOrder(t *testing.T) {
	p := newPDTSession(t)
	p.segment(0, 0, 0, 3)
	p.segment(2, time.Second, 0, 3)
	p.segment(1, 0, 0, 3)
	if facts := p.facts.Take(); len(facts) != 1 || facts[0].Step != time.Second {
		t.Errorf("the steps told were %v, want the one forward step at sequence 2", facts)
	}
}

// TestAVideoPDTWithinRCountsAsAWholeD is the user's decision of 2026-10-23 on
// #1314, replacing #1249's lead decision 1: a video segment whose PDT is within
// R, the PDT text's printed resolution plus one tick, of a whole d is placed on
// that d, decided by the segment alone. The first segment of a session is
// judged the same way, and text rounding tells nothing.
func TestAVideoPDTWithinRCountsAsAWholeD(t *testing.T) {
	p := newPDTSession(t)
	// 0.4 ms is 36 ticks: within a millisecond's printed resolution.
	for n, off := range []time.Duration{400 * time.Microsecond, 0, -400 * time.Microsecond} {
		if got := p.segment(int64(n), 0, off, 3); len(got) != 25 || got[0] != p.at(int64(n), 0) {
			t.Errorf("segment %d, its PDT %v off and printed to the millisecond, offered %d units from %v, "+
				"want 25 from %d", n, off, len(got), got, p.at(int64(n), 0))
		}
	}
	// 11 µs is 0.99 of a 90 kHz tick, so it rounds to one tick off the grid:
	// within R by the tick R adds to the microsecond's printed resolution.
	if got := p.segment(3, 0, 11*time.Microsecond, 6); len(got) != 25 || got[0] != p.at(3, 0) {
		t.Errorf("segment 3, its PDT one tick off and printed to the microsecond, offered %d units from %v, "+
			"want 25 from %d", len(got), got, p.at(3, 0))
	}
	if facts := p.facts.Take(); len(facts) != 0 {
		t.Errorf("text rounding was told as a step: %v", facts)
	}
}

// TestAStepOfWholeSegmentsPlacesVideoOnExactlyThem is the lead's decision 2 on
// #1249 under #1314's rule: a step whose PDT is printed to the millisecond
// places the video on the whole d nearest its PDT, not on the PDT the text
// gives, so it stays on the grid the door judges, and is told as exactly k·d.
func TestAStepOfWholeSegmentsPlacesVideoOnExactlyThem(t *testing.T) {
	p := newPDTSession(t)
	p.segment(0, 0, 0, 3)
	// A step of one d, its PDT printed 0.4 ms early.
	if got := p.segment(1, time.Second, -400*time.Microsecond, 3); len(got) != 25 || got[0] != p.at(1, time.Second) {
		t.Errorf("a step of one segment printed 0.4 ms early offered %d units from %v, want 25 from %d",
			len(got), got, p.at(1, time.Second))
	}
	if facts := p.facts.Take(); len(facts) != 1 || facts[0].Step != time.Second {
		t.Errorf("the step told %v, want one of exactly 1s", facts)
	}
}

// scripted puts the session on a scripted clock with T = 1 s, so idle's 3·T
// can be stepped through, and returns the clock.
func (p *pdtSession) scripted() *timing.ScriptedClock {
	clock := timing.NewScriptedClock(time.Now())
	p.f.s.branch.options.Clock, p.f.target = clock, time.Second
	p.f.s.tracks[p.f.track].lastItem = clock.Now()
	return clock
}

// TestAnOffDFaultIsRefusedForExactlyAsLongAsItLasts is #1314's off-d fault: the
// origin's PDT is half a segment late for five segments, longer than the
// track's 3·T idle bound, then right again. Each faulted segment is refused
// pdt-off-grid, a refusal is something the origin served, so the track is
// never idle, and the first corrected segment is offered at its PDT: no state
// is left for a refusal to lock in. Counted idle, the track would have joined
// its playlist again (#1249's B3, which #1314 supersedes).
func TestAnOffDFaultIsRefusedForExactlyAsLongAsItLasts(t *testing.T) {
	p := newPDTSession(t)
	clock := p.scripted()
	p.f.joined = true
	const from, until = 5, 10
	for n := range int64(15) {
		p.f.idle()
		off, want := time.Duration(0), 25
		if n >= from && n < until {
			off, want = 500*time.Millisecond, 0
		}
		if got := p.segment(n, 0, off, 3); len(got) != want || (want > 0 && got[0] != p.at(n, 0)) {
			t.Errorf("segment %d offered %d units from %v, want %d from %d", n, len(got), got, want, p.at(n, 0))
		}
		clock.Advance(time.Second)
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != until-from {
		t.Errorf("the fault was refused pdt-off-grid %d times, want once for each of its %d segments", got, until-from)
	}
	if got := p.refusals.count(TransportHLSPull, RefusedIdle); got != 0 {
		t.Errorf("a track refused pdt-off-grid was counted idle %d times, want never", got)
	}
	if !p.f.joined {
		t.Error("a track refused pdt-off-grid joined its playlist again")
	}
	if facts := p.facts.Take(); len(facts) != 0 {
		t.Errorf("a refused fault was told: %v", facts)
	}
}

// TestATfdtResetUnderAContinuousPDTPlaysAtOnce is #1314's tfdt reset: a
// packager restarts its tfdt half a segment off under a PDT that runs on. Every
// segment's PDT is still on the grid, so the segment after the reset is offered
// at its PDT at once, with no refusal and no idle, and the offset it moved by
// is told once. Under #1308's rule it was refused pdt-off-grid for 3·T.
func TestATfdtResetUnderAContinuousPDTPlaysAtOnce(t *testing.T) {
	p := newPDTSession(t)
	clock := p.scripted()
	const reset = 5
	for n := range int64(15) {
		p.f.idle()
		tfdt := uint64(n) * 90000
		if n >= reset {
			tfdt = uint64(n-reset)*90000 + 45000
		}
		if got := p.fragment(n, tfdt, p.base.Add(time.Duration(n)*time.Second), 3); len(got) != 25 ||
			got[0] != p.at(n, 0) {
			t.Errorf("segment %d offered %d units from %v, want 25 from its PDT, %d", n, len(got), got, p.at(n, 0))
		}
		clock.Advance(time.Second)
	}
	if len(p.refusals.byWho) != 0 {
		t.Errorf("a tfdt reset under a continuous PDT was refused: %v", p.refusals.byWho)
	}
	want := []PDTFact{{Track: "v", Position: p.at(reset, 0) / deliveredTimescale,
		Step: time.Duration(reset)*time.Second - 500*time.Millisecond}}
	got := p.facts.Take()
	for i := range got {
		got[i].At = time.Time{}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the reset told %v, want %v", got, want)
	}
}

// probeDrift is review r2's probe B of #1307: 0.2 ms a second of PDT drift at
// segment n, printed to the millisecond.
func probeDrift(n int64) time.Duration {
	return (time.Duration(n) * 200 * time.Microsecond).Round(time.Millisecond)
}

// TestUnderADriftVideoIsOutUntilTheDriftAddsUpToAWholeD is #1314's drift, the
// edge case the user accepted: the origin's PDT drifts 0.2 ms a second against
// tfdt, printed to the millisecond, at d = 1 s, so R is 1 ms and one 90 kHz
// tick. Video is placed while the printed drift is within R: segments 0 to 7
// (1.4 ms rounds to 1 ms). From segment 8 (1.6 ms rounds to 2 ms) every video
// segment is refused pdt-off-grid, until the drift is within R of a whole d:
// segment 4993, whose 998.6 ms rounds to 999 ms. It is placed on the next whole
// d and told as a step of +d. Audio is placed at its own PDT moved by the
// latest placed video's move (#2354), and never refused. Nothing is moved onto
// the grid but video within R. Only the segments around the two edges are
// delivered: no state between them decides a video position, so the ones
// between change nothing.
func TestUnderADriftVideoIsOutUntilTheDriftAddsUpToAWholeD(t *testing.T) {
	p := newPDTSession(t)
	video := p.f
	p.audio(48000)
	audio := p.f
	var moved int64 // the latest placed video's move off its PDT, in delivered ticks
	deliver := func(from, to int64) {
		for n := from; n < to; n++ {
			pdt := p.base.Add(time.Duration(n)*time.Second + probeDrift(n))
			at := pdt.Unix()*deliveredTimescale + int64(pdt.Nanosecond())*deliveredTimescale/int64(time.Second)
			p.f = video
			got := p.fragment(n, uint64(n)*90000, pdt, 3)
			if len(got) > 0 {
				moved = got[0] - at
			}
			switch {
			case n <= 7 && (len(got) != 25 || got[0] != p.at(n, 0)):
				t.Errorf("video segment %d, %v of drift, offered %d units from %v, want 25 from %d",
					n, probeDrift(n), len(got), got, p.at(n, 0))
			case n > 7 && n < 4993 && len(got) != 0:
				t.Errorf("video segment %d, %v of drift, offered %d units, want it refused", n, probeDrift(n), len(got))
			case n >= 4993 && (len(got) != 25 || got[0] != p.at(n, time.Second)):
				t.Errorf("video segment %d, %v of drift, offered %d units from %v, want 25 from the next d, %d",
					n, probeDrift(n), len(got), got, p.at(n, time.Second))
			}
			p.f = audio
			if got := p.audioUnits(n, uint64(n)*48000, pdt, 48000); len(got) != 48 || got[0] != at+moved {
				t.Errorf("audio segment %d offered %d units from %v, want 48 from its PDT moved as its video, %d",
					n, len(got), got, at+moved)
			}
		}
	}
	deliver(0, 12)
	if facts := p.facts.Take(); len(facts) != 0 {
		t.Errorf("the drift's first 12 segments told %v, want nothing", facts)
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != 4 {
		t.Errorf("video segments 8 to 11 were refused pdt-off-grid %d times, want 4", got)
	}
	deliver(4985, 5000)
	var told []PDTFact
	for _, fact := range p.facts.Take() {
		if fact.Track == "v" {
			fact.At = time.Time{}
			told = append(told, fact)
		}
	}
	want := []PDTFact{{Track: "v", Position: p.at(4993, time.Second) / deliveredTimescale, Step: time.Second}}
	if fmt.Sprint(told) != fmt.Sprint(want) {
		t.Errorf("the video's return told %v, want %v", told, want)
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != 4+8 {
		t.Errorf("video was refused pdt-off-grid %d times, want 4 then 8 (4985 to 4992)", got)
	}
}

// TestTwoNodesStartedAtDifferentSequencesPlaceEverySegmentAlike is #1314's key
// row: two followers of the same playlist, one from media sequence 0 and one
// from 25, place every segment both see at the same positions, through a PDT
// drift, a tfdt reset under a PDT corrected back onto the grid, a forward step
// of two segments and a backward step of one, on video and on audio. A segment
// one refuses the other refuses. Only what is told may differ: a node tells a
// step against the segment it placed before, which the later one never saw.
// Both nodes join before both steps. A node that joins after a backward step
// offers the overlap that a node which saw the media before the step drops.
// That is behaviour 1's decided drop, not a position decided by history. Audio
// is moved by its session's latest placed video (#2354), the one thing carried:
// while the drift refuses every video both nodes see (25 to 29), the node from
// 0 moves its audio by the move it holds from before 25 and the node from 25,
// which has placed no video, leaves its audio on its PDT. That is #2354's
// decided cost, asserted as such; everywhere else the nodes agree.
func TestTwoNodesStartedAtDifferentSequencesPlaceEverySegmentAlike(t *testing.T) {
	// script is segment n's video and audio tfdt and its PDT from the base.
	script := func(n int64) (video, audio uint64, pdt time.Duration) {
		video, audio, pdt = uint64(n)*90000, uint64(n)*48000, time.Duration(n)*time.Second
		switch {
		case n >= 10 && n < 30: // a drift of 0.2 ms a second from segment 10
			pdt += probeDrift(n - 10)
		case n >= 30: // the packager restarts its tfdt half a segment off, its PDT back on the grid
			video, audio = uint64(n-30)*90000+45000, uint64(n-30)*48000+24000
		}
		if n >= 40 {
			pdt += 2 * time.Second
		}
		if n >= 50 {
			pdt -= time.Second
		}
		return video, audio, pdt
	}
	type node struct {
		p            *pdtSession
		video, audio *follower
	}
	start := func() node {
		p := newPDTSession(t)
		video := p.f
		p.audio(48000)
		return node{p: p, video: video, audio: p.f}
	}
	early, late := start(), start()
	late.p.base = early.p.base
	placed := map[string]map[int64][]int64{}
	for i, each := range []node{early, late} {
		from := []int64{0, 25}[i]
		for n := from; n < 60; n++ {
			video, audio, step := script(n)
			pdt := each.p.base.Add(step)
			each.p.f = each.video
			v := each.p.fragment(n, video, pdt, 3)
			each.p.f = each.audio
			a := each.p.audioUnits(n, audio, pdt, 48000)
			for track, units := range map[string][]int64{"v": v, "a": a} {
				key := fmt.Sprint(i, track)
				if placed[key] == nil {
					placed[key] = map[int64][]int64{}
				}
				placed[key][n] = units
			}
		}
	}
	pdtTicks := func(n int64) int64 { // segment n's PDT in ticks, while the drift runs
		return early.p.at(n, 0) + probeDrift(n-10).Nanoseconds()*deliveredTimescale/int64(time.Second)
	}
	held := int64(24) // the early node's latest placed video before 25
	for len(placed["0v"][held]) == 0 {
		held--
	}
	move := placed["0v"][held][0] - pdtTicks(held)
	if move == 0 {
		t.Fatalf("the early node's video at %d was not moved, so the held move asserts nothing", held)
	}
	refused, offered := 0, 0
	for _, track := range []string{"v", "a"} {
		for n := int64(25); n < 60; n++ {
			a, b := placed["0"+track][n], placed["1"+track][n]
			if track == "a" && n < 30 {
				if len(a) == 0 || len(b) == 0 || b[0] != pdtTicks(n) || a[0] != b[0]+move {
					t.Errorf("audio segment %d: the node from 0 placed %v, the node from 25 %v; want the second on "+
						"its PDT %d and the first moved by the %d ticks it holds from video %d", n, a, b,
						pdtTicks(n), move, held)
				}
				continue
			}
			if fmt.Sprint(a) != fmt.Sprint(b) {
				t.Errorf("track %s segment %d: the node from 0 placed %v, the node from 25 %v", track, n, a, b)
			}
			if len(a) == 0 {
				refused++
			} else {
				offered++
			}
		}
	}
	if refused == 0 || offered == 0 {
		t.Errorf("the script refused %d and offered %d segments both nodes saw, so it asserts too little",
			refused, offered)
	}
}

// audio makes the session's follower an audio track's at timescale, its
// header delivered.
func (p *pdtSession) audio(timescale uint32) {
	p.t.Helper()
	p.f = &follower{s: p.f.s, track: "a"}
	p.f.s.tracks["a"] = &cmafTrack{id: "a"}
	if !p.f.deliver(encodeInit(p.t, testAACInit(p.t, timescale)), pulled{}, time.Now().Add(time.Hour)) {
		p.t.Fatal("the audio header was refused")
	}
}

// audioFragment delivers media sequence n as one second of the audio track's
// samples, 48 of them, at tfdt under pdt printed to the millisecond, and
// returns how many units it offered.
func (p *pdtSession) audioFragment(n int64, tfdt uint64, pdt time.Time, timescale uint32) int {
	p.t.Helper()
	return len(p.audioUnits(n, tfdt, pdt, timescale))
}

// audioUnits is audioFragment returning the DTS of the units it offered.
func (p *pdtSession) audioUnits(n int64, tfdt uint64, pdt time.Time, timescale uint32) []int64 {
	p.t.Helper()
	samples := make([]mp4.Sample, 48)
	for i := range samples {
		samples[i] = mp4.Sample{Flags: syncSample, Dur: timescale / 48}
	}
	samples[0].Dur += timescale % 48
	p.f.deliver(testFragment(p.t, uint32(n+1), tfdt, samples, 8),
		pulled{sequence: uint64(n), pdt: pdt, pdtDigits: 3}, time.Now().Add(time.Hour))
	var offered []int64
	for len(p.f.s.units) > 0 {
		offered = append(offered, (<-p.f.s.units).DTS)
	}
	return offered
}

// TestAudioIsJudgedAgainstNoD is #1314's audio rule: an audio segment is
// placed at its own PDT, judged against no d, so at d = 1.001 s, which is no
// whole number of 44.1 kHz ticks, neither a PDT drifting 0.2 ms a second nor a
// step of one d is refused, and the step is told at its size.
func TestAudioIsJudgedAgainstNoD(t *testing.T) {
	p := newPDTSession(t)
	p.audio(44100)
	p.f.s.branch.options.SegmentDuration = 1001 * time.Millisecond
	if _, err := p.f.s.branch.options.gridTicks(44100); err == nil {
		t.Fatal("1.001 s is a whole number of 44.1 kHz ticks here, so this asserts nothing")
	}
	for n := range int64(30) {
		step := time.Duration(0)
		if n >= 20 {
			step = 1001 * time.Millisecond
		}
		if got := p.audioFragment(n, uint64(n)*44100, p.base.Add(time.Duration(n)*time.Second+probeDrift(n)+step),
			44100); got != 48 {
			t.Errorf("segment %d offered %d units, want 48", n, got)
		}
	}
	if len(p.refusals.byWho) != 0 {
		t.Errorf("audio was refused: %v", p.refusals.byWho)
	}
	if facts := p.facts.Take(); len(facts) != 1 || facts[0].Step.Round(time.Millisecond) != 1001*time.Millisecond {
		t.Errorf("the audio step told %v, want one of about 1.001s", facts)
	}
}

// TestAnAudioStepPrintedToTheMillisecondIsToldAsWholeSegments: audio placed at
// its own PDT carries the text's rounding, so a step of one d whose PDT is
// printed 0.4 ms off moves its offset by d and 19 ticks; it is told as exactly
// one d, as the video's is, which is the step the channel fills by.
func TestAnAudioStepPrintedToTheMillisecondIsToldAsWholeSegments(t *testing.T) {
	p := newPDTSession(t)
	p.audio(48000)
	p.audioFragment(0, 0, p.base, 48000)
	p.audioFragment(1, 48000, p.base.Add(2*time.Second+400*time.Microsecond), 48000)
	if facts := p.facts.Take(); len(facts) != 1 || facts[0].Step != time.Second {
		t.Errorf("the audio step told %v, want one of exactly 1s", facts)
	}
}

// TestAVideoTrackWhoseDIsNoWholeNumberOfItsTicksIsRefused: at d = 1.001 s a
// 25 Hz video track's d is 25.025 ticks, so no PDT of it can be placed on a
// whole d, and every segment is refused pdt-off-grid rather than placed off the
// grid the door judges.
func TestAVideoTrackWhoseDIsNoWholeNumberOfItsTicksIsRefused(t *testing.T) {
	p := newPDTSession(t)
	p.f = &follower{s: p.f.s, track: "w"}
	p.f.s.tracks["w"] = &cmafTrack{id: "w"}
	if !p.f.deliver(encodeInit(t, testAVCInit(t, 25)), pulled{}, time.Now().Add(time.Hour)) {
		t.Fatal("the header was refused")
	}
	p.f.s.branch.options.SegmentDuration = 1001 * time.Millisecond
	if got := p.fragment(0, 0, p.base, 3); len(got) != 0 {
		t.Errorf("a video segment whose d is no whole number of its ticks offered %d units", len(got))
	}
	if got := p.refusals.count(TransportHLSPull, RefusedPDTOffGrid); got != 1 {
		t.Errorf("it was refused pdt-off-grid %d times, want once", got)
	}
}

// TestASegmentWithNoPDTIsRefusedUnfetchedAndToldOncePerTransition is #1249's
// criterion 3 for pdt-missing: on the PDT anchor a segment listed with no PDT is
// refused before any request, counted per segment, and pdt.missing is told
// once when the PDT goes missing and again only after it has come back.
func TestASegmentWithNoPDTIsRefusedUnfetchedAndToldOncePerTransition(t *testing.T) {
	p := newPDTSession(t)
	list := func(pdt time.Time) {
		p.f.segment(t.Context(), &m3u8.MediaSegment{URI: "n.m4s", ProgramDateTime: pdt}, listed{extinf: "1.000"},
			"", time.Now(), 1)
	}
	list(time.Time{})
	list(time.Time{})
	list(p.base)
	list(time.Time{})
	if refused := p.refusals.count(TransportHLSPull, RefusedPDTMissing); refused != 3 {
		t.Errorf("three segments with no PDT were refused pdt-missing %d times", refused)
	}
	var missing int
	for _, fact := range p.facts.Take() {
		if fact.Missing && fact.Track == "v" {
			missing++
		}
	}
	if missing != 2 {
		t.Errorf("pdt.missing was told %d times, want twice: once going missing, once again after it returned",
			missing)
	}
	p.reporter.mu.Lock()
	defer p.reporter.mu.Unlock()
	if len(p.reporter.fetchFailures) != 0 {
		t.Errorf("a refused segment was requested: %v", p.reporter.fetchFailures)
	}
}

// TestATrackIdleForThreeTargetDurationsIsCountedAndTheInputIsLostOnlyWhenEveryTrackIs
// is ADR-0015's idle and loss for hls-pull (#1249's criterion 5 below its
// lane): a track the origin served nothing for 3·T is counted idle once per
// silence and joins its playlist again; the input is reported SourceLost,
// "playlist.unreachable", only when every track is, once; and a track that
// delivers again reports SourceReconnected, "playlist.recovered".
func TestATrackIdleForThreeTargetDurationsIsCountedAndTheInputIsLostOnlyWhenEveryTrackIs(t *testing.T) {
	clock := timing.NewScriptedClock(time.Unix(1_800_000_000, 0))
	var logged bytes.Buffer
	refusals := &recordingRefusals{}
	s := testPullSession(t, "http://origin.example", &logged, &recordingReporter{})
	s.branch.options.Clock, s.branch.options.Refusals = clock, refusals
	s.branch.events = make(chan api.SourceEvent, eventBuffer)
	s.tracks["a"] = &cmafTrack{id: "a"}
	s.opened = clock.Now()
	video := &follower{s: s, track: "v", target: time.Second, joined: true}
	audio := &follower{s: s, track: "a", target: time.Second, joined: true}
	events := func() (kinds []string) {
		for len(s.branch.events) > 0 {
			event := <-s.branch.events
			kinds = append(kinds, string(event.Kind)+" "+event.Detail+" "+event.Input)
		}
		return kinds
	}

	clock.Advance(2900 * time.Millisecond)
	video.idle()
	audio.idle()
	if got := refusals.count(TransportHLSPull, RefusedIdle); got != 0 {
		t.Errorf("tracks 2.9 s silent under a 1 s target were counted idle %d times", got)
	}
	clock.Advance(100 * time.Millisecond)
	video.idle()
	if got := events(); len(got) != 0 {
		t.Errorf("one idle track of two reported %v", got)
	}
	audio.idle()
	video.idle()
	audio.idle()
	if got := refusals.count(TransportHLSPull, RefusedIdle); got != 2 {
		t.Errorf("two tracks idle for one silence each were counted idle %d times, want 2", got)
	}
	if got, want := events(), []string{"lost playlist.unreachable origin"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("every track idle reported %v, want %v", got, want)
	}
	if video.joined || audio.joined {
		t.Error("an idle track did not join its playlist again")
	}

	origin := newPullOrigin(t)
	video.deliver(origin.init, pulled{}, clock.Now().Add(time.Hour))
	video.deliver(origin.segment(1), pulled{}, clock.Now().Add(time.Hour))
	video.deliver(origin.segment(2), pulled{}, clock.Now().Add(time.Hour))
	if got, want := events(), []string{"reconnected playlist.recovered origin"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("a track delivering again reported %v, want %v", got, want)
	}
}

// TestAnIdleRejoinOnAFrozenPlaylistFetchesNothingAgain is #1614 (ING-1 of
// milestone #4's self-review): a playlist frozen at segment 7 for 16 s at
// T = 1 s. The track fetches 7 once, is counted idle once, and its rejoin
// keeps what it fetched, so 7's IDR is offered once on arrival-time and none
// of its units repeats on the PDT anchor (ADR-0015, counted once per silence).
// An origin that restarts its sequence below what was fetched is still joined
// again at its newest (hlspull.go's hls-sequence-back rule), and fetches that
// newest once.
func TestAnIdleRejoinOnAFrozenPlaylistFetchesNothingAgain(t *testing.T) {
	frozen := func(int) (int64, int64) { return 3, 7 }
	for _, pdt := range []bool{false, true} {
		r := followForSixteenSeconds(t, pdt, frozen)
		if got := r.served("/7.m4s"); got != 1 {
			t.Errorf("pdt %v: segment 7 of a frozen playlist was requested %d times, want once", pdt, got)
		}
		if got := r.refusals.count(TransportHLSPull, RefusedIdle); got != 1 {
			t.Errorf("pdt %v: one silence was counted idle %d times, want once", pdt, got)
		}
		if r.lost != 1 {
			t.Errorf("pdt %v: one silence told the input lost %d times, want once", pdt, r.lost)
		}
		if !pdt && r.idrs != 1 {
			t.Errorf("arrival-time: a frozen playlist's newest IDR was offered %d times, want once", r.idrs)
		}
		if got := r.reporter.dropped(HLSPullEdge); pdt && got != 0 {
			t.Errorf("pdt anchor: a frozen playlist counted %d units on the hls-pull edge, want none", got)
		}
		if strings.Contains(r.logged.String(), "repeats media") {
			t.Errorf("pdt %v: a frozen playlist said a repeat:\n%s", pdt, r.logged.String())
		}
		for line := range strings.Lines(r.logged.String()) { // the join at 7, the rejoin past it
			if strings.Contains(line, "joining an hls-pull") && !strings.HasSuffix(line, " newest=7 sequence=7\n") &&
				!strings.HasSuffix(line, " newest=7 sequence=8\n") {
				t.Errorf("pdt %v: a join on a playlist frozen at 7 said %s", pdt, line)
			}
		}
	}

	// A playlist that moved past what was fetched during the silence is
	// joined again at its newest, skipping what it listed between (ADR-0015's
	// accepted limit), not caught up through it.
	moved := func(second int) (int64, int64) {
		if second < 3 {
			return 3, 7
		}
		return 6, 12
	}
	r := followForSixteenSeconds(t, false, moved)
	for n := 8; n <= 11; n++ {
		if got := r.served(fmt.Sprintf("/%d.m4s", n)); got != 0 {
			t.Errorf("segment %d, listed between what was fetched and a moved playlist's newest, was requested %d "+
				"times, want none", n, got)
		}
	}
	if got := r.served("/12.m4s"); got != 1 {
		t.Errorf("a moved playlist's newest was requested %d times, want once", got)
	}

	restarted := func(second int) (int64, int64) {
		if second == 0 {
			return 3, 7
		}
		return 0, 2
	}
	r = followForSixteenSeconds(t, false, restarted)
	if got := r.served("/2.m4s"); got != 1 {
		t.Errorf("the newest of a sequence restarted below what was fetched was requested %d times, want once", got)
	}
	if r.idrs != 2 {
		t.Errorf("a sequence restarted below what was fetched offered %d IDRs, want 7's and then 2's", r.idrs)
	}
}

// TestAnIdleRejoinDuringACatchUpJoinsAtTheNewest is SM7.C11 (#2666): on a
// resumed hls-program-date-time channel whose catch-up still runs, a track's
// join after idle is at the newest listed, as on any channel (ADR-0015's
// accepted limit), not at the catch-up's start: only a session's first join
// catches up (#2520). The first join on the same origin is the control, which
// starts behind the newest. The idle track had fetched to newest − 21.
func TestAnIdleRejoinDuringACatchUpJoinsAtTheNewest(t *testing.T) {
	const newest = 600_000_000
	const window = 60 * time.Second
	for _, rejoin := range []bool{false, true} {
		origin := &catchUpOrigin{t: t, oldest: newest - 39, newest: newest}
		server := httptest.NewServer(origin)
		s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
		s.grid = int64(catchUpD/time.Millisecond) * deliveredTimescale / 1000
		s.branch.options.SegmentDuration, s.branch.options.Timescale = catchUpD, timing.VideoTimescale
		s.branch.options.DeadlineBackstop = packager.DeadlineBackstop(window, catchUpD)
		clock := timing.NewScriptedClock(time.Unix(0, 0).Add((newest+2)*catchUpD + 500*time.Millisecond))
		s.branch.options.Clock, s.opened = clock, clock.Now()
		frontier := inputclock.NewFrontier(window, catchUpD)
		frontier.Resume(newest-30, nil, 0, nil)
		s.branch.options.Frontier = frontier
		playlist, _ := url.Parse(server.URL + "/v/media.m3u8")
		f := &follower{s: s, track: "v", playlist: playlist}
		if rejoin {
			f.rejoin, f.next = true, newest-20
		}
		f.step(t.Context())
		server.Close()

		if len(origin.requested) == 0 {
			t.Fatalf("rejoin %v: the track fetched nothing", rejoin)
		}
		switch first := origin.requested[0]; {
		case !rejoin && first >= newest:
			t.Fatalf("the first join fetched from %d, the newest: no catch-up runs, so this proves nothing", first)
		case rejoin && first != newest:
			t.Errorf("the idle rejoin fetched from %d, want the newest listed, %d", first, int64(newest))
		}
	}
}

// idleRun is what followForSixteenSeconds saw.
type idleRun struct {
	reporter *recordingReporter
	refusals *recordingRefusals
	logged   bytes.Buffer
	idrs     int // units offered at random access
	lost     int // SourceLost events

	mu       sync.Mutex
	second   int
	requests map[string]int
}

func (r *idleRun) served(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.requests[path]
}

// followForSixteenSeconds loads a media playlist once a second for 16 s of a
// scripted clock, from a first load at its join, on the PDT anchor at d = 1 s
// when pdt and on arrival-time otherwise. At each load the origin lists the
// sequences listed returns for the seconds since the first, each a second of
// video at T = 1 s whose PDT puts segment 7's end at the wall clock's last
// whole second.
func followForSixteenSeconds(t *testing.T, pdt bool, listed func(second int) (first, newest int64)) *idleRun {
	t.Helper()
	origin := newPullOrigin(t)
	edge := time.Now().Truncate(time.Second).Add(-time.Second)
	r := &idleRun{reporter: &recordingReporter{}, refusals: &recordingRefusals{}, requests: map[string]int{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		r.requests[req.URL.Path]++
		first, newest := listed(r.second)
		r.mu.Unlock()
		var n int64
		switch _, err := fmt.Sscanf(req.URL.Path, "/%d.m4s", &n); {
		case req.URL.Path == "/media.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n"+
				"#EXT-X-MAP:URI=\"init.mp4\"\n", first)
			for i := first; i <= newest; i++ {
				_, _ = fmt.Fprintf(w, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n%d.m4s\n",
					edge.Add(time.Duration(i-7)*time.Second).UTC().Format("2006-01-02T15:04:05.000Z"), i)
			}
		case req.URL.Path == "/init.mp4":
			_, _ = w.Write(origin.init)
		case err == nil && n >= first && n <= newest:
			_, _ = w.Write(origin.segment(n))
		default:
			http.NotFound(w, req)
		}
	}))
	defer server.Close()
	s := testPullSession(t, server.URL, &r.logged, r.reporter)
	clock := timing.NewScriptedClock(time.Now())
	s.branch.options.Clock, s.branch.options.Refusals = clock, r.refusals
	s.branch.events = make(chan api.SourceEvent, eventBuffer)
	s.opened = clock.Now()
	if pdt {
		s.grid = deliveredTimescale
		s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	}
	playlist, _ := url.Parse(server.URL + "/media.m3u8")
	f := &follower{s: s, track: "v", playlist: playlist}
	for second := 0; second <= 16; second++ {
		if second > 0 {
			clock.Advance(time.Second)
		}
		r.mu.Lock()
		r.second = second
		r.mu.Unlock()
		f.step(t.Context())
		for len(s.units) > 0 {
			if (<-s.units).RandomAccess {
				r.idrs++
			}
		}
		for len(s.branch.events) > 0 {
			if (<-s.branch.events).Kind == api.SourceLost {
				r.lost++
			}
		}
	}
	return r
}

// TestAnHLSPullInputsLossAndRecoveryAreNamedByTheirEvents: the branch's own
// SourceLost and SourceReconnected, a bind that failed and the one after it,
// carry the user's event names on an hls-pull input and the address elsewhere.
func TestAnHLSPullInputsLossAndRecoveryAreNamedByTheirEvents(t *testing.T) {
	pull := Address{Transport: TransportHLSPull, URL: "http://origin.example/master.m3u8?token=SECRET"}
	for kind, want := range map[api.SourceEventKind]string{
		api.SourceLost: PlaylistUnreachable, api.SourceReconnected: PlaylistRecovered,
		api.SourceConnected: "hls-pull://origin.example/master.m3u8",
	} {
		if got := eventDetail(pull, kind); got != want {
			t.Errorf("an hls-pull %s carries %q, want %q", kind, got, want)
		}
	}
	srt := Address{Transport: TransportSRT, Mode: "listener", StreamID: "s"}
	if got := eventDetail(srt, api.SourceLost); got != srt.String() {
		t.Errorf("an srt loss carries %q, want its address %q", got, srt.String())
	}
}

// TestAnHLSPullBranchShowsItsMasterWithNoQueryOrUserPart is #2538 through the
// real composite: a master whose URL carries a token in its query and a user
// part reaches neither the branch's log lines, whose "address" every line of the
// branch carries, nor the SourceConnected's Detail (OPS-5, the user's #2405
// decisions on how a URI is shown), and its description is its host alone.
func TestAnHLSPullBranchShowsItsMasterWithNoQueryOrUserPart(t *testing.T) {
	const token, password = "secret-token", "secret-password"
	server := httptest.NewServer(newPullOrigin(t))
	defer server.Close()
	input := pulledInput(strings.Replace(server.URL, "://", "://operator:"+password+"@", 1))
	input.Address.URL += "?token=" + token
	shown := "hls-pull://" + strings.TrimPrefix(server.URL, "http://") + "/master.m3u8"

	logged := &safeBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, events, err := Composite(CompositeOptions{Channel: "pulled", Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Report: &recordingReporter{}, Logger: slog.New(slog.NewTextHandler(logged, nil)),
		Inputs: []InputSpec{input}})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-units:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("no unit came from the origin; log:\n%s", logged)
	}
	var connected *api.SourceEvent
	for connected == nil {
		select {
		case event := <-events:
			if event.Kind == api.SourceConnected {
				connected = &event
			}
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatal("the branch never said SourceConnected")
		}
	}
	cancel()
	for range units {
	}

	if connected.Detail != shown {
		t.Errorf("SourceConnected carries %q, want %q", connected.Detail, shown)
	}
	bound := ""
	for line := range strings.Lines(logged.String()) {
		if strings.Contains(line, `msg="bound the input"`) {
			bound = line
		}
		if strings.Contains(line, token) || strings.Contains(line, password) {
			t.Errorf("a branch line carries the master's token or password: %s", line)
		}
	}
	if !strings.Contains(bound, " address="+shown+"\n") {
		t.Fatalf("the bound line is %q, want its address %s", bound, shown)
	}
	t.Logf("bound: %s", bound[strings.Index(bound, "level="):])
	t.Logf("SourceConnected Detail: %s", connected.Detail)

	// /api/streams' endpoint is the master's host alone (the user's D-2538-1).
	info, err := Describe(CompositeOptions{}, input)
	if want := "hls-pull://" + strings.TrimPrefix(server.URL, "http://"); err != nil || info.Endpoint != want {
		t.Errorf("the input describes its endpoint as %q (%v), want %q", info.Endpoint, err, want)
	}
}

// TestAReasonShowsEachPulledMasterAsItsHost is the user's D-2538-1 on #2538 for
// /api/streams' reason: each master, as an address or as a URI, is its host
// alone, one whose path extends another's included, and the rest of the text is
// kept.
func TestAReasonShowsEachPulledMasterAsItsHost(t *testing.T) {
	text := "no input at hls-pull://origin.example:8080/a/master.m3u8.v2 after 10s; " +
		"GET https://origin.example:8080/a/master.m3u8 answered 404; udp://239.1.2.3:5000 kept"
	got := MastersAsHosts(text, "https://origin.example:8080/a/master.m3u8?token=q",
		"https://origin.example:8080/a/master.m3u8.v2")
	if want := "no input at hls-pull://origin.example:8080 after 10s; " +
		"GET https://origin.example:8080 answered 404; udp://239.1.2.3:5000 kept"; got != want {
		t.Errorf("MastersAsHosts = %q, want %q", got, want)
	}
}

// TestABackwardStepsRepeatGivenUpAtItsDeadlineIsExpected is #1361 below the
// live lane: on the PDT anchor at d = 1 s, a track offered media up to its edge
// E, and its next segment's PDT steps 2·d back, to E − 2 s, so all of it
// repeats what the track offered. Its position's deadline is E − 2 s + d + 2·d
// = E + 1 s, and a sibling track that has not listed the step yet holds the
// channel's Frontier on E, so the lag moves it by no more than the sibling's
// listing delay. An origin that answers 1.5 s later has the request given up
// at that deadline (#1325). That is expected: the segment's units would be
// dropped as overlap anyway, so no fetch failure is counted, no WARN line is
// said and nothing is dropped or offered (the user's decision of 2026-10-26).
func TestABackwardStepsRepeatGivenUpAtItsDeadlineIsExpected(t *testing.T) {
	s, reporter, logged := backwardStepRepeat(t, 2*time.Second, 4, answerAfter(1500*time.Millisecond))
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if len(reporter.fetchFailures) != 0 {
		t.Errorf("the step's repeat, given up at its deadline, counted fetch failures %v, want none",
			reporter.fetchFailures)
	}
	if warned := strings.Count(logged, "level=WARN"); warned != 0 {
		t.Errorf("the step's repeat, given up at its deadline, said %d WARN lines, want none:\n%s", warned, logged)
	}
	if got := reporter.drops[HLSPullEdge]; got != 0 {
		t.Errorf("the step's repeat, never fetched, counted %d on the hls-pull edge, want none", got)
	}
	if got := len(s.units); got != 0 {
		t.Errorf("the step's repeat offered %d units, want none", got)
	}
}

// TestABackwardStepsRepeatInTimeOnASlowOriginIsWaitedFor is review r1's probe
// on #1363: a step of one d on #1325's slow origin (answers at 3/4·T, past T/2,
// T = d = 1 s). The repeat is in time by about d, so it is waited for until
// its deadline like any segment, and its units are dropped as overlap.
func TestABackwardStepsRepeatInTimeOnASlowOriginIsWaitedFor(t *testing.T) {
	_, reporter, logged := backwardStepRepeat(t, time.Second, 1, answerAfter(750*time.Millisecond))
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if len(reporter.fetchFailures) != 0 || strings.Contains(logged, "given up") {
		t.Errorf("an in-time repeat on a slow origin was not waited for: failures %v", reporter.fetchFailures)
	}
	if got := reporter.drops[HLSPullEdge]; got != 25 {
		t.Errorf("an in-time repeat on a slow origin counted %d on the hls-pull edge, want its 25", got)
	}
}

// TestABackwardStepsRepeatDeliveredPastItsDeadlineIsToldAsARepeat is review
// r1's B1 on #2438: a step of 4·d at T = 4 s moves the repeat's deadline into
// the past before its first request, so it is fetched on the late path and
// delivered late. No later sequence was offered before it: it is a repeat, and
// told as one, whatever its deadline (#1342), not as late (#2410 tells only a
// segment behind a later one so). Its 25 units are counted on the edge as before.
func TestABackwardStepsRepeatDeliveredPastItsDeadlineIsToldAsARepeat(t *testing.T) {
	s, reporter, logged := backwardStepRepeat(t, 4*time.Second, 4, answerAfter(0))
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if got := reporter.drops[HLSPullEdge]; got != 25 || len(s.units) != 0 {
		t.Errorf("the late repeat counted %d on the hls-pull edge and offered %d, want its 25 and none",
			got, len(s.units))
	}
	if !strings.Contains(logged, "repeats media") || strings.Contains(logged, "completed after its position's deadline") {
		t.Errorf("the step's repeat, delivered past its deadline, was not told as a repeat alone:\n%s", logged)
	}
}

// TestABackwardStepsRepeatsEarlierFailedAttemptsAreCounted is the audit's gap
// 6 on #1361 (probe P5): only the attempt that gives a repeat up at its
// deadline is silent. On a step of 2·d at T = d = 1 s the repeat's deadline is
// about E + 1.1 s. The origin answers its first attempt, at about E + 0.1 s,
// with a 503: a real fault with a retry still in time, so it is counted and
// said. The retry, T/2 later, hangs until the deadline and is the one given up:
// no second failure and no "given up" line.
func TestABackwardStepsRepeatsEarlierFailedAttemptsAreCounted(t *testing.T) {
	var attempts atomic.Int32
	s, reporter, logged := backwardStepRepeat(t, 2*time.Second, 1, func(w http.ResponseWriter, r *http.Request) bool {
		if attempts.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}
		<-r.Context().Done()
		return true
	})
	if got := attempts.Load(); got != 2 {
		t.Errorf("the repeat was requested %d times, want 2: a 503 and a retry T/2 later", got)
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if want := "map[origin segment http-5xx:1]"; fmt.Sprint(reporter.fetchFailures) != want {
		t.Errorf("a repeat's failed attempt before its deadline counted %v, want %v", reporter.fetchFailures, want)
	}
	if got := strings.Count(logged, "not served by the origin"); got != 1 {
		t.Errorf("a repeat's failed attempt before its deadline was said %d times, want once:\n%s", got, logged)
	}
	if strings.Contains(logged, "given up") {
		t.Errorf("the repeat's attempt given up at its deadline was said:\n%s", logged)
	}
	if got := len(s.units); got != 0 {
		t.Errorf("the step's repeat offered %d units, want none", got)
	}
}

// TestARepeatAfterAnIdleRejoinOnARestartedSequenceIsToldAsARepeat is #2462's
// item 3: a track that offered up to sequence 10 goes idle, and its origin
// restarts its sequence at 7, listing one segment stepped back 4·d from what
// was offered, at T = 4 s, so it is fetched and delivered past its deadline.
// The rejoin lands below what the track offered, so nothing it offered is a
// later sequence fetched first (#2410): the segment is a repeat, told as one
// whatever its deadline (#1342), not as late. Its 25 units are counted on the
// edge either way.
func TestARepeatAfterAnIdleRejoinOnARestartedSequenceIsToldAsARepeat(t *testing.T) {
	s, reporter, logged := backwardStepRepeat(t, 4*time.Second, 4, answerAfter(0), func(f *follower) {
		f.joined, f.rejoin, f.next, f.offered = false, true, 11, 10
	})
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if got := reporter.drops[HLSPullEdge]; got != 25 || len(s.units) != 0 {
		t.Errorf("the restarted sequence's repeat counted %d on the hls-pull edge and offered %d, want its 25 "+
			"and none", got, len(s.units))
	}
	if !strings.Contains(logged, "joining an hls-pull media playlist") {
		t.Fatalf("the idle track did not join the restarted sequence again:\n%s", logged)
	}
	if !strings.Contains(logged, "repeats media") || strings.Contains(logged, "completed after its position's deadline") {
		t.Errorf("a repeat after a rejoin on a restarted sequence was not told as a repeat alone:\n%s", logged)
	}
}

// answerAfter is a backwardStepRepeat origin that serves the segment after
// delay.
func answerAfter(delay time.Duration) func(http.ResponseWriter, *http.Request) bool {
	return func(http.ResponseWriter, *http.Request) bool {
		time.Sleep(delay)
		return false
	}
}

// backwardStepRepeat runs one load of a follower on the PDT anchor at d = 1 s
// that offered media up to its edge E, a tenth of a second ago, beside a
// sibling holding the channel's Frontier on E. The load lists one segment
// stepped back from E by step, on a playlist of target duration target
// seconds, whose origin answers each request for it with answer, and then
// serves the segment unless answer reports it answered the request itself.
// shape, if given, changes the follower before its load.
func backwardStepRepeat(t *testing.T, step time.Duration, target int,
	answer func(http.ResponseWriter, *http.Request) bool, shape ...func(*follower)) (*hlsSession, *recordingReporter, string) {
	t.Helper()
	time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1100 * time.Millisecond)))
	edge := time.Now().Truncate(time.Second)
	origin := newPullOrigin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:7\n"+
				"#EXT-X-MAP:URI=\"init.mp4\"\n#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n7.m4s\n",
				target, edge.Add(-step).UTC().Format("2006-01-02T15:04:05.000Z"))
		case "/init.mp4":
			_, _ = w.Write(origin.init)
		case "/7.m4s":
			if !answer(w, r) {
				_, _ = w.Write(origin.segment(7))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	s := testPullSession(t, server.URL, &logged, reporter)
	s.grid = deliveredTimescale
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.branch.options.Frontier = inputclock.NewFrontier(60*time.Second, time.Second)
	s.branch.options.Frontier.Listed("a", edge, time.Duration(target)*time.Second, time.Now())
	playlist, _ := url.Parse(server.URL + "/media.m3u8")
	f := &follower{s: s, track: "v", playlist: playlist, joined: true, next: 7,
		through: edge.Unix() * deliveredTimescale}
	for _, change := range shape {
		change(f)
	}
	f.step(t.Context())
	return s, reporter, logged.String()
}

// TestTheRunbookTellsEveryReasonAnHLSPullInputIsRefusedFor is #1336's gap 13
// for the runbook, as the lead's decision on its criterion 7 scopes it: every
// Refused* reason hlspull.go names, the ten it declares and the door's it
// passes, has a row in the runbook's hls-pull reason table.
func TestTheRunbookTellsEveryReasonAnHLSPullInputIsRefusedFor(t *testing.T) {
	declared, _ := refusalReasonsDeclaredHere(t)
	file, err := parser.ParseFile(token.NewFileSet(), "hlspull.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	named := map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if ident, ok := n.(*ast.Ident); ok && declared[ident.Name] != "" {
			named[declared[ident.Name]] = true
		}
		return true
	})
	if !named[RefusedFragmentTooLarge] || !named[RefusedFragmentMalformed] || len(named) < 12 {
		t.Fatalf("hlspull.go names %d reasons, %v: fewer than the ten it declares and the door's two it passes",
			len(named), named)
	}

	runbook, err := os.ReadFile("../../docs/runbook.md")
	if err != nil {
		t.Fatal(err)
	}
	const heading = "### Reading an hls-pull input's refusals and failed requests\n"
	_, section, found := strings.Cut(string(runbook), heading)
	if !found {
		t.Fatalf("the runbook has no %q", strings.TrimSpace(heading))
	}
	section, _, _ = strings.Cut(section, "\n#")
	rows := map[string]bool{}
	for line := range strings.Lines(section) {
		if first, _, ok := strings.Cut(strings.TrimPrefix(line, "|"), "|"); ok && strings.HasPrefix(line, "| `") {
			for _, reason := range strings.Split(first, ",") {
				rows[strings.Trim(strings.TrimSpace(reason), "`")] = true
			}
		}
	}
	var missing []string
	for reason := range named {
		if !rows[reason] {
			missing = append(missing, reason)
		}
	}
	slices.Sort(missing)
	if len(missing) > 0 {
		t.Errorf("the runbook's hls-pull reason table has no row for %v", missing)
	}
}

// TestASegmentWithNoPDTTakesTheStampBeforeItInTheSameRead is #2360's criteria 1
// and 2: on the PDT anchor a playlist stamping one segment of six places every
// segment after the stamp at stamp + ΣEXTINF, and the two listed before it,
// with no stamp before them in the read, are refused pdt-missing unfetched.
func TestASegmentWithNoPDTTakesTheStampBeforeItInTheSameRead(t *testing.T) {
	base := time.Now().Truncate(time.Second).Add(-10 * time.Second) // segment n's PDT is base + n s
	origin := newPullOrigin(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n"+
				"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.000,\n10.m4s\n#EXTINF:1.000,\n11.m4s\n"+
				"#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n12.m4s\n#EXTINF:1.000,\n13.m4s\n"+
				"#EXTINF:1.000,\n14.m4s\n#EXTINF:1.000,\n15.m4s\n",
				base.Add(12*time.Second).UTC().Format("2006-01-02T15:04:05.000Z"))
		case "/init.mp4":
			_, _ = w.Write(origin.init)
		default:
			var n int64
			if _, err := fmt.Sscanf(r.URL.Path, "/%d.m4s", &n); err != nil {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(origin.segment(n))
		}
	}))
	defer server.Close()
	refusals := &recordingRefusals{}
	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	s.branch.options.SegmentDuration, s.branch.options.Timescale = time.Second, timing.VideoTimescale
	s.branch.options.Refusals, s.branch.options.Pull.PDT = refusals, &PDTFacts{}
	s.grid = deliveredTimescale
	playlist, _ := url.Parse(server.URL + "/media.m3u8")
	f := &follower{s: s, track: "v", playlist: playlist, joined: true, next: 10}
	f.step(t.Context())

	if got := refusals.count(TransportHLSPull, RefusedPDTMissing); got != 2 {
		t.Errorf("%d segments were refused pdt-missing, want the 2 listed before the stamp", got)
	}
	var offered, want []int64
	for len(s.units) > 0 {
		offered = append(offered, (<-s.units).DTS)
	}
	for n := int64(12); n <= 15; n++ {
		for k := range int64(25) {
			want = append(want, (base.Unix()+n)*deliveredTimescale+k*3600)
		}
	}
	slices.Sort(offered)
	if !slices.Equal(offered, want) {
		t.Errorf("segments 12 to 15 offered %d units from %v, want %d at stamp + ΣEXTINF from %v",
			len(offered), offered[:min(len(offered), 1)], len(want), want[0])
	}
}

// TestTwoReadsOfOnePlaylistDeriveTheSamePDT is #2360's criterion 3: a PDT is
// derived from its read alone, so two reads of a well-behaved origin at
// different moments, stamped on different segments, derive the same PDT for
// each segment both list.
func TestTwoReadsOfOnePlaylistDeriveTheSamePDT(t *testing.T) {
	base := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	read := func(first, stamp int) (*m3u8.MediaPlaylist, map[string]listed) {
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n"+
			"#EXT-X-MAP:URI=\"i.mp4\"\n", first)
		for n := first; n < first+6; n++ {
			if n == stamp {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n",
					base.Add(time.Duration(n)*1920*time.Millisecond).Format("2006-01-02T15:04:05.000Z"))
			}
			fmt.Fprintf(&b, "#EXTINF:1.920,\n%d.m4s\n", n)
		}
		playlist, texts, err := parseMedia([]byte(b.String()), 0, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		derivePDTs(playlist.Segments[:6], texts)
		return playlist, texts
	}
	earlier, earlierTexts := read(10, 10)
	later, laterTexts := read(13, 13)
	for i := range 3 {
		a, b := earlier.Segments[3+i], later.Segments[i]
		if !a.ProgramDateTime.Equal(b.ProgramDateTime) || a.ProgramDateTime.IsZero() {
			t.Errorf("%s was derived %v by one read and %v by the other", a.URI, a.ProgramDateTime,
				b.ProgramDateTime)
		}
	}
	if got := earlierTexts["15.m4s"].slack; got != 2500*time.Microsecond {
		t.Errorf("five EXTINFs printed to the ms past the stamp gave a slack of %v, want 2.5ms", got)
	}
	if got := laterTexts["13.m4s"].slack; got != 0 {
		t.Errorf("a stamped segment has a slack of %v, want none", got)
	}
}

// TestADerivedAudioRunTellsNoStepAtTheNextStamp is the user's option (a) on
// #2360: AAC cut at the frame nearest each 2 s, its EXTINFs printed to the ms
// and so rounded, stamped exactly once every few segments, to the ms or to
// the µs (TV5Monde's origin). Each derived PDT carries the rounding of the
// EXTINFs summed into it, which returns at once at the next stamp, and sits off
// the track's ticks by up to that sum; R grown by half each EXTINF's printed
// resolution, in the tick check and in tell, judged as the larger of the two
// segments', refuses nothing and tells no step there.
func TestADerivedAudioRunTellsNoStepAtTheNextStamp(t *testing.T) {
	for _, each := range []struct {
		rate, every int64
		stamp       time.Duration // what the stamps are printed to
	}{
		{48000, 4, time.Millisecond}, {48000, 8, time.Millisecond}, {48000, 16, time.Millisecond},
		{44100, 4, time.Millisecond}, {44100, 15, time.Millisecond},
		{44100, 4, time.Microsecond}, {44100, 8, time.Microsecond}, {48000, 8, time.Microsecond},
	} {
		layout := "2006-01-02T15:04:05.000Z"
		if each.stamp == time.Microsecond {
			layout = "2006-01-02T15:04:05.000000Z"
		}
		p := newPDTSession(t)
		p.audio(uint32(each.rate))
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" +
			"#EXT-X-MAP:URI=\"i.mp4\"\n")
		var frames, tfdts []int64
		for k, cut, at := int64(1), int64(0), int64(0); k <= 48; k++ {
			end := (2*k*each.rate + 512) / 1024
			if (k-1)%each.every == 0 {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", p.base.Add(time.Duration(at*int64(time.Second)/
					each.rate)).Round(each.stamp).UTC().Format(layout))
			}
			fmt.Fprintf(&b, "#EXTINF:%.3f,\n%d.m4s\n", float64((end-cut)*1024)/float64(each.rate), k-1)
			frames, tfdts = append(frames, end-cut), append(tfdts, at)
			at += (end - cut) * 1024
			cut = end
		}
		playlist, texts, err := parseMedia([]byte(b.String()), 0, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		derivePDTs(playlist.Segments[:len(frames)], texts)
		for k, n := range frames {
			segment := playlist.Segments[k]
			samples := make([]mp4.Sample, n)
			for i := range samples {
				samples[i] = mp4.Sample{Flags: syncSample, Dur: 1024}
			}
			text := texts[segment.URI]
			p.f.deliver(testFragment(t, uint32(k+1), uint64(tfdts[k]), samples, 8),
				pulled{sequence: uint64(k), pdt: segment.ProgramDateTime, pdtDigits: pdtDigits(text.pdt),
					pdtSlack: text.slack}, time.Now().Add(time.Hour))
			for len(p.f.s.units) > 0 {
				<-p.f.s.units
			}
		}
		if len(p.refusals.byWho) != 0 {
			t.Errorf("%d Hz stamped every %d to %v: refused %v", each.rate, each.every, each.stamp,
				p.refusals.byWho)
		}
		if facts := p.facts.Take(); len(facts) != 0 {
			t.Errorf("%d Hz stamped every %d to %v: a well-behaved feed told %d steps: %v", each.rate,
				each.every, each.stamp, len(facts), facts)
		}
	}
}

// TestAOneSegmentStepUnderWholeSecondExtinfsIsToldWithTheRCappedAtHalfD is the
// user's cap on #2360: EXTINFs printed to the whole second (#EXTINF:1,) add
// half a second of slack each, so after a few derived segments R would pass d
// and a forward step of one d at the next stamp would be told as none. A
// derived R is capped at d/2, so that step is told as one d, which the channel
// fills.
func TestAOneSegmentStepUnderWholeSecondExtinfsIsToldWithTheRCappedAtHalfD(t *testing.T) {
	p := newPDTSession(t)
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-MAP:URI=\"i.mp4\"\n")
	for n := range int64(8) {
		if n == 0 || n == 6 {
			step := time.Duration(0)
			if n == 6 {
				step = time.Second // the origin's PDT steps forward by one d at the second stamp
			}
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n",
				p.base.Add(time.Duration(n)*time.Second+step).UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		fmt.Fprintf(&b, "#EXTINF:1,\n%d.m4s\n", n)
	}
	playlist, texts, err := parseMedia([]byte(b.String()), 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	derivePDTs(playlist.Segments[:8], texts)
	var offered []int64
	for n := range int64(8) {
		segment := playlist.Segments[n]
		text := texts[segment.URI]
		p.f.deliver(testFragment(t, uint32(n+1), uint64(n)*90000, testVideoSamples(25, 3600), 64),
			pulled{sequence: uint64(n), pdt: segment.ProgramDateTime, pdtDigits: pdtDigits(text.pdt),
				pdtSlack: text.slack}, time.Now().Add(time.Hour))
		for len(p.f.s.units) > 0 {
			if unit := <-p.f.s.units; n == 6 {
				offered = append(offered, unit.DTS)
			}
		}
	}
	if len(p.refusals.byWho) != 0 {
		t.Errorf("refused %v", p.refusals.byWho)
	}
	facts := p.facts.Take()
	if len(facts) != 1 || facts[0].Step != time.Second {
		t.Errorf("a forward step of one d after five derived segments told %v, want one step of 1s", facts)
	}
	if len(offered) == 0 || offered[0] != p.at(7, 0) {
		t.Errorf("the stepped segment's first unit is at %v, want its PDT's %d", offered[:min(len(offered), 1)],
			p.at(7, 0))
	}
}

// TestADerivationStopsAtAnExtinfThatDoesNotReadExactly is the user's N4 on
// #2360: an EXTINF that seconds cannot read exactly (here written with an
// exponent) ends the derivation, so the segments after it keep no PDT, and are
// refused pdt-missing, until the next stamp, rather than taking the parser's
// float with half a second of slack.
func TestADerivationStopsAtAnExtinfThatDoesNotReadExactly(t *testing.T) {
	base := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-MAP:URI=\"i.mp4\"\n")
	for n := range 6 {
		if n == 0 || n == 5 {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n",
				base.Add(time.Duration(n)*1920*time.Millisecond).Format("2006-01-02T15:04:05.000Z"))
		}
		extinf := "1.920"
		if n == 2 {
			extinf = "1.92e0"
		}
		fmt.Fprintf(&b, "#EXTINF:%s,\n%d.m4s\n", extinf, n)
	}
	playlist, texts, err := parseMedia([]byte(b.String()), 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	derivePDTs(playlist.Segments[:6], texts)
	for n, segment := range playlist.Segments[:6] {
		want := base.Add(time.Duration(n) * 1920 * time.Millisecond)
		if n == 3 || n == 4 {
			want = time.Time{}
		}
		if got := segment.ProgramDateTime; !got.Equal(want) {
			t.Errorf("%s has PDT %v, want %v", segment.URI, got, want)
		}
	}
}

// TestADerivedRIsCappedAtHalfDSoAStepUnderItIsNotToldAndOnePastItIsAWholeD pins
// the cap's value on #2360 (#2390's coverage gap 4, probe A2): at d = 2 s,
// after five segments derived across whole-second EXTINFs (half a second of
// slack each), R is capped at d/2, one second. An audio stamp stepped 0.8 s
// against its derivation is within it and told as nothing; one stepped 1.2 s
// is past it, and within R of one d, so it is told as one d.
func TestADerivedRIsCappedAtHalfDSoAStepUnderItIsNotToldAndOnePastItIsAWholeD(t *testing.T) {
	const rate = 48000
	p := newPDTSession(t)
	p.audio(rate)
	p.f.s.branch.options.SegmentDuration = 2 * time.Second
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" +
		"#EXT-X-MAP:URI=\"i.mp4\"\n")
	stamps := map[int64]time.Duration{0: 0, 6: 800 * time.Millisecond, 12: 2 * time.Second} // 0.8 s, then 1.2 s more
	for n := range int64(14) {
		if step, ok := stamps[n]; ok {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n",
				p.base.Add(time.Duration(n)*2*time.Second+step).UTC().Format("2006-01-02T15:04:05.000Z"))
		}
		fmt.Fprintf(&b, "#EXTINF:2,\n%d.m4s\n", n)
	}
	playlist, texts, err := parseMedia([]byte(b.String()), 0, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	derivePDTs(playlist.Segments[:14], texts)
	samples := make([]mp4.Sample, 96)
	for i := range samples {
		samples[i] = mp4.Sample{Flags: syncSample, Dur: 2 * rate / 96}
	}
	for n := range int64(14) {
		segment := playlist.Segments[n]
		text := texts[segment.URI]
		p.f.deliver(testFragment(t, uint32(n+1), uint64(n)*2*rate, samples, 8),
			pulled{sequence: uint64(n), pdt: segment.ProgramDateTime, pdtDigits: pdtDigits(text.pdt),
				pdtSlack: text.slack}, time.Now().Add(time.Hour))
		for len(p.f.s.units) > 0 {
			<-p.f.s.units
		}
	}
	if len(p.refusals.byWho) != 0 {
		t.Errorf("refused %v", p.refusals.byWho)
	}
	var steps []time.Duration
	for _, fact := range p.facts.Take() {
		steps = append(steps, fact.Step)
	}
	if fmt.Sprint(steps) != fmt.Sprint([]time.Duration{2 * time.Second}) {
		t.Errorf("stamps stepped 0.8 s and 1.2 s after five derived segments told %v, want one step of 2s, the 1.2 s "+
			"one as a whole d", steps)
	}
}

// TestAChangeOfTheVideoMoveIsToldOnTheAudioAndAudioAheadOfItsVideoTakesTheLatest
// is #2354's two rules on a move that changes (#2390's coverage gap 6): the
// audio follows its session's latest placed video move, so a change of that
// move moves the audio against its own PDT and is told as an audio step; and an
// audio segment placed before its video takes the move placed latest, not its
// own position's nor the session's first. On #2354's shape (d = 4 s, video
// PDT in whole seconds): the video moves 1 s, 1 s, then 0 s at segment 2 and
// 1 s again from 3, whose audio is delivered before its video.
func TestAChangeOfTheVideoMoveIsToldOnTheAudioAndAudioAheadOfItsVideoTakesTheLatest(t *testing.T) {
	p := newPDTSession(t)
	pdt := onTheGridShape(p, p.f.s, &trackMoves{})
	video := p.f
	p.audio(48000)
	audio := p.f
	moved := map[int64]time.Duration{0: time.Second, 1: time.Second, 2: 0, 3: time.Second, 4: time.Second}
	placeVideo := func(n int64) {
		p.f = video
		if got := p.fragment(n, uint64(n)*4*90000, pdt(n).Add(time.Second-moved[n]), 0); len(got) != 25 {
			t.Fatalf("video segment %d offered %d units, want 25", n, len(got))
		}
	}
	placeAudio := func(n int64, move time.Duration) {
		p.f = audio
		want := pdt(n).Add(move).Unix() * deliveredTimescale
		if got := p.audioUnits(n, uint64(n)*4*48000, pdt(n), 48000); len(got) != 48 || got[0] != want {
			t.Errorf("audio segment %d offered %d units from %v, want 48 from its PDT moved %v, %d", n, len(got),
				got[:min(len(got), 1)], move, want)
		}
	}
	for n := range int64(3) {
		placeVideo(n)
		placeAudio(n, moved[n])
	}
	placeAudio(3, moved[2]) // ahead of its video: the latest placed move, 0 s
	placeVideo(3)
	placeVideo(4)
	placeAudio(4, moved[4])

	position := func(at time.Time) int64 { return at.Unix() / 4 }
	want := []PDTFact{
		{Track: "a", Position: position(pdt(2)), Step: -time.Second},
		{Track: "a", Position: position(pdt(4).Add(time.Second)), Step: time.Second},
	}
	got := p.facts.Take()
	for i := range got {
		got[i].At = time.Time{}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the video's move changing 1 s to 0 s and back told %v, want %v", got, want)
	}
}
