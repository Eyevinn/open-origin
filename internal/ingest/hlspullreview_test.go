package ingest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// hls-pull's rules that #1284's review found untested or wrong (#1248): the
// arrival-time deadline, the segment-granular delivery, decisions 4, 7 and 8,
// a sequence that goes backwards, and the query an origin's URI carries.

// testPullSession is a session on server with no follower running, for the
// tests that drive one follower's step, fetch or check by hand.
func testPullSession(t *testing.T, server string, logged *bytes.Buffer, reporter *recordingReporter) *hlsSession {
	t.Helper()
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: server + "/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.close)
	return &hlsSession{
		branch: &branch{
			options: CompositeOptions{Clock: timing.SystemClock{}},
			input:   InputSpec{Name: "origin"},
			log:     slog.New(slog.NewTextHandler(logged, nil)),
			report:  report{to: reporter},
			said:    map[string]bool{},
		},
		puller: p,
		tracks: map[api.TrackID]*cmafTrack{"v": {id: "v"}},
		units:  make(chan api.MediaUnit, ingestUnitBuffer),
		closed: make(chan struct{}),
		said:   newRefusalLog(timing.SystemClock{}),
	}
}

// TestAnArrivalTimeInputIsDeliveredWhateverItsOriginsPDTSays is B1 of #1284's
// review: on arrival-time a segment's deadline is on the node's clock alone, so
// an origin whose PDT runs a minute behind it is still fetched and delivered,
// and nothing is counted as timing out (the lead's O3, revised).
func TestAnArrivalTimeInputIsDeliveredWhateverItsOriginsPDTSays(t *testing.T) {
	origin := newPullOrigin(t)
	origin.skew = 60
	server := httptest.NewServer(origin)
	defer server.Close()
	reporter := &recordingReporter{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, _, err := Composite(CompositeOptions{Channel: "pulled", Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Report: reporter, Inputs: []InputSpec{pulledInput(server.URL)}})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-units:
	case <-time.After(testsupport.WaitCap(t)):
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		t.Fatalf("no unit ever came from an origin whose PDT is 60 s behind; fetch failures %v", reporter.fetchFailures)
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if len(reporter.fetchFailures) != 0 {
		t.Errorf("an origin that served every request was counted %v", reporter.fetchFailures)
	}
}

// TestAnHLSPullInputDeliversAWholeSegmentAtATime: a pulled track hands over a
// segment's units at once and is silent between fetches, so the channel's
// silence rules widen for it as they do for CMAF-Ingest (#175's class). The
// missing-segment lane measured a fill that never ended while they did not.
func TestAnHLSPullInputDeliversAWholeSegmentAtATime(t *testing.T) {
	if !SegmentGranular(TransportHLSPull) {
		t.Error("hls-pull is not segment-granular")
	}
}

// TestEachAttemptIsBoundedByItsPositionsDeadlineAlone is decision 4 on #1248 as
// the user's decision on #1325 revises it: a segment still in time is waited
// for until its position's deadline and no shorter. An origin whose headers
// come past T/2, or whose body streams past it, inside the deadline is
// delivered with no failure counted; one that never answers is given up at the
// deadline itself and counted once as a timeout. Headers not come by T/2 draw
// one hedge on a new connection beside the first (the user's decision of
// 2026-10-30), so those two are two requests and the streaming body one.
//
// The deadline is a wall-clock context (#1433 keeps it there), so "no shorter"
// is asserted as a lower bound, which load can only make later, and "at the
// deadline" as the deadline's own word, a timeout (#1826).
func TestEachAttemptIsBoundedByItsPositionsDeadlineAlone(t *testing.T) {
	const target = 400 * time.Millisecond
	var mu sync.Mutex
	requests := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests[r.URL.Path]++
		mu.Unlock()
		switch r.URL.Path {
		case "/late-headers":
			time.Sleep(3 * target / 4) // past T/2, well before the deadline
			_, _ = io.WriteString(w, "late")
		case "/slow-body":
			_, _ = io.WriteString(w, "slow")
			w.(http.Flusher).Flush()
			time.Sleep(target)
			_, _ = io.WriteString(w, " body")
		case "/dead":
			<-r.Context().Done()
		}
	}))
	defer server.Close()
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	f := &follower{s: testPullSession(t, server.URL, &logged, reporter), track: "v", target: target}

	for path, want := range map[string]string{"/late-headers": "late", "/slow-body": "slow body"} {
		at, _ := url.Parse(server.URL + path)
		if body, ok := f.fetch(t.Context(), at, time.Now().Add(testsupport.WaitCap(t)), false); !ok || string(body) != want {
			t.Errorf("%s inside its deadline: %q, %t", path, body, ok)
		}
	}
	dead, _ := url.Parse(server.URL + "/dead")
	deadline := time.Now().Add(3 * target)
	if _, ok := f.fetch(t.Context(), dead, deadline, false); ok {
		t.Error("a segment the origin never answered was taken")
	}
	if early := time.Until(deadline); early > target/10 {
		t.Errorf("a request the origin never answered was given up %v before its position's deadline", early)
	}
	mu.Lock()
	defer mu.Unlock()
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if want := map[string]int{"origin segment timeout": 1}; fmt.Sprint(reporter.fetchFailures) != fmt.Sprint(want) {
		t.Errorf("fetch failures %v, want only the dead request's %v", reporter.fetchFailures, want)
	}
	if want := map[string]int{"/dead": 2, "/late-headers": 2, "/slow-body": 1}; fmt.Sprint(requests) != fmt.Sprint(want) {
		t.Errorf("requests %v, want a hedge for each request with no headers by T/2: %v", requests, want)
	}
	// The late headers answer on the first request before the hedge's own, and
	// the dead request on neither: each hedge is counted under its answer.
	if want := map[string]int{"origin segment neither": 1, "origin segment shared": 1}; fmt.Sprint(reporter.hedges) != fmt.Sprint(want) {
		t.Errorf("hedges %v, want %v", reporter.hedges, want)
	}
}

// TestNoProxyIsReadFromTheEnvironment is decision 8 on #1248 (N1): the client
// connects to the host the host rule judged.
func TestNoProxyIsReadFromTheEnvironment(t *testing.T) {
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: "http://origin.example/master.m3u8"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if p.transport.Proxy != nil {
		t.Error("the puller's transport reads a proxy")
	}
}

// TestASegmentsSamplesAreJudgedAgainstItsEXTINFAtItsPrintedResolution is
// decision 7 on #1248 (N1): a difference within the EXTINF's last printed digit
// is not named, one beyond it is.
func TestASegmentsSamplesAreJudgedAgainstItsEXTINFAtItsPrintedResolution(t *testing.T) {
	var logged bytes.Buffer
	s := testPullSession(t, "http://origin.example", &logged, &recordingReporter{})
	second := int64(deliveredTimescale)
	(&follower{s: s, track: "whole"}).checkExtinf(second, 1300*time.Millisecond, 0)
	if strings.Contains(logged.String(), "samples last other") {
		t.Errorf("1.0 s of samples under an EXTINF written to whole seconds, 1.3 s, was named:\n%s", logged.String())
	}
	(&follower{s: s, track: "tenths"}).checkExtinf(second, 1300*time.Millisecond, 1)
	if !strings.Contains(logged.String(), "track=tenths") {
		t.Errorf("1.0 s of samples under an EXTINF written \"1.3\" was not named:\n%s", logged.String())
	}
}

// TestAMediaSequenceThatGoesBackwardsIsNamedOnce is N6 of #1284's review: an
// origin that restarts its sequence leaves a track fetching nothing, and the
// track says so once.
func TestAMediaSequenceThatGoesBackwardsIsNamedOnce(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:5\n"+
			"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.000,\n5.m4s\n#EXTINF:1.000,\n6.m4s\n")
	}))
	defer server.Close()
	var logged bytes.Buffer
	playlist, _ := url.Parse(server.URL + "/v/media.m3u8")
	f := &follower{s: testPullSession(t, server.URL, &logged, &recordingReporter{}), track: "v",
		playlist: playlist, joined: true, next: 100}
	f.step(t.Context())
	f.step(t.Context())
	if got := strings.Count(logged.String(), "sequence went backwards"); got != 1 {
		t.Errorf("a sequence behind the last fetched was named %d times, want once:\n%s", got, logged.String())
	}
}

// TestAnOriginsURIIsShownWithoutItsQuery is N4 of #1284's review: a refusal
// detail or a log line shows an origin's URI as scheme://host/path, since a
// query can carry a signed token.
func TestAnOriginsURIIsShownWithoutItsQuery(t *testing.T) {
	const token = "SIGNED-TOKEN"
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	master, _ := url.Parse(server.URL + "/master.m3u8?" + token)
	var shown []string

	_, err := resolve(master, "%zz/media.m3u8?"+token)
	shown = append(shown, fmt.Sprint(err))
	ladder := []rendition{{uri: "v1/media.m3u8?" + token}, {uri: "v1/other.m3u8?" + token}}
	_, err = bind(shownReference, ladder, []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}},
		map[api.TrackID]string{"v": "v1"})
	shown = append(shown, fmt.Sprint(err))
	p, err := newPuller(Address{Transport: TransportHLSPull, URL: master.String()}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	_, err = p.get(t.Context(), master, FetchedPlaylist, time.Second, time.Now().Add(testsupport.WaitCap(t)), RefusedPlaylistTooLarge)
	shown = append(shown, fmt.Sprint(err))

	for _, line := range shown {
		if strings.Contains(line, token) || !strings.Contains(line, "/") {
			t.Errorf("%q shows the query, or no path", line)
		}
	}
	if want := "GET " + server.URL + "/master.m3u8 answered 404"; !strings.Contains(shown[2], want) {
		t.Errorf("a failed fetch reads %q, want %q", shown[2], want)
	}
}

// TestARedirectedMastersCDNPathIsNeverPrinted is the user's decision on #2405
// (2026-11-25, format of 2026-11-26): a master redirected to a CDN that carries
// its token in the path (NPO's /bpk-token/<token>/) still resolves its
// renditions there (#2357), but a fetch detail and a log line print the URI
// relative to the URL it was read from and the configured master, never the
// CDN's path. The refusals that name a
// rendition or a segment do too, the master's absolute URIs on its own host
// included.
func TestARedirectedMastersCDNPathIsNeverPrinted(t *testing.T) {
	const token = "PATH-TOKEN"
	cdn := "/bpk-token/" + token + "/live/"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			http.Redirect(w, r, cdn+"master.m3u8", http.StatusTemporaryRedirect)
		case cdn + "master.m3u8":
			absolute := "http://" + r.Host + cdn
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nv/media.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000\n"+absolute+"w/a.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000\n"+absolute+"w/b.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000\nx/media.m3u8\n")
		case cdn + "x/media.m3u8": // an EXTINF that is no duration
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n#EXTINF:0,\nseg.m4s\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	var logged bytes.Buffer
	s := testPullSession(t, server.URL, &logged, &recordingReporter{})
	input := InputSpec{Name: "origin", Tracks: []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}},
		Pull: PullSpec{Renditions: map[api.TrackID]string{"v": "v/"}}}
	base, _, bound, err := s.puller.readMaster(t.Context(), input, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	playlist, err := resolve(base, bound["v"].uri)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(playlist.Path, token) {
		t.Fatalf("the rendition resolves to %s, not under the redirected path (#2357)", playlist)
	}
	segment, _ := resolve(playlist, "seg1.m4s")

	_, err = s.puller.get(t.Context(), playlist, FetchedPlaylist, time.Second,
		time.Now().Add(testsupport.WaitCap(t)), RefusedPlaylistTooLarge)
	f := &follower{s: s, track: "v", playlist: playlist, target: time.Second}
	f.hedgeSaid(hedge{sent: true, won: HedgeFresh, took: time.Millisecond}, segment, FetchedSegment)
	f.fetch(t.Context(), segment, time.Now(), false) // given up at once: a fetch WARN and a given-up WARN

	master := server.URL + "/master.m3u8"
	lines := append([]string{fmt.Sprint(err)}, strings.Split(strings.TrimSpace(logged.String()), "\n")...)
	if len(lines) != 4 {
		t.Fatalf("want a detail, a hedge line and two WARN lines, got %d:\n%s", len(lines), strings.Join(lines, "\n"))
	}
	input.Pull.Renditions = map[api.TrackID]string{"v": "w/"}
	_, _, _, err = s.puller.readMaster(t.Context(), input, time.Now())
	if reason, _ := RefusedReason(err); reason != RefusedRenditionAmbiguous {
		t.Fatalf("a rendition matching w/a and w/b: got %v, want %s", err, RefusedRenditionAmbiguous)
	}
	lines = append(lines, fmt.Sprint(err))
	input.Address = Address{Transport: TransportHLSPull, URL: master}
	input.Pull.Renditions = map[api.TrackID]string{"v": "x/"}
	_, err = ReadFirst(t.Context(), []InputSpec{input}, 0, timing.SystemClock{})
	if reason, _ := RefusedReason(err); reason != RefusedPlaylistMalformed {
		t.Fatalf("a segment whose EXTINF is 0: got %v, want %s", err, RefusedPlaylistMalformed)
	}
	lines = append(lines, fmt.Sprint(err))
	for i, want := range []string{
		"GET v/media.m3u8 (master " + master + ") answered 404",
		" url=v/seg1.m4s master=" + master + " ",
		`detail="GET v/seg1.m4s (master ` + master + `) answered 404"`,
		" object=v/seg1.m4s master=" + master,
		"w/b.m3u8 (master " + master + ")",
		"segment x/seg.m4s (master " + master + ")'s EXTINF",
	} {
		if strings.Contains(lines[i], token) || !strings.Contains(lines[i], want) {
			t.Errorf("%q prints the CDN's path, or not %q", lines[i], want)
		}
	}
}

// TestAPlaylistIsBoundedByItsWholeWithinTAlone is the user's P1 on #1327: a
// media playlist whose headers come past T/2 and whose whole arrives within T
// is loaded and counts no failure; one that never answers ends at T, is
// counted once as a timeout, and is loaded again T/2 later, at T + T/2, so the
// idle check runs at most T/2 past it (ADR-0015, the audit's gap 9 on #1369).
//
// T is a wall-clock context's deadline (#1433 keeps it there), so "ends at T"
// is asserted as a lower bound, which load can only make later, and as the
// deadline's own word, a timeout (#1826).
func TestAPlaylistIsBoundedByItsWholeWithinTAlone(t *testing.T) {
	const target = 400 * time.Millisecond
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dead.m3u8" {
			<-r.Context().Done()
			return
		}
		time.Sleep(3 * target / 4) // past T/2, inside T
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:5\n"+
			"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:1.000,\n5.m4s\n")
	}))
	defer server.Close()
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	at := func(path string) *follower {
		playlist, _ := url.Parse(server.URL + path)
		return &follower{s: testPullSession(t, server.URL, &logged, reporter), track: "v",
			target: target, playlist: playlist, joined: true, next: 100}
	}

	slow := at("/slow.m3u8")
	slow.step(t.Context())
	if slow.target != time.Second {
		t.Errorf("a playlist answered after T/2 and within T was not loaded: target %v", slow.target)
	}
	reporter.mu.Lock()
	failures := fmt.Sprint(reporter.fetchFailures)
	reporter.mu.Unlock()
	if failures != "map[]" {
		t.Errorf("fetch failures %v, want none for a playlist answered within T", failures)
	}

	began := time.Now()
	wait := at("/dead.m3u8").step(t.Context())
	if took := time.Since(began); took < 9*target/10 {
		t.Errorf("a playlist never answered was given up after %v, before T = %v", took, target)
	}
	if wait != target/2 {
		t.Errorf("a playlist never answered is loaded again %v after T, want T/2 = %v", wait, target/2)
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if want := "map[origin playlist timeout:1]"; fmt.Sprint(reporter.fetchFailures) != want {
		t.Errorf("fetch failures %v, want %v", reporter.fetchFailures, want)
	}
}
