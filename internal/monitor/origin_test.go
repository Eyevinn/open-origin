package monitor

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/internal/config"
)

// The control port's /origin/ mount (operator console FR-5, #1511): the
// delivery origin routed inside the control router, behind its guard and its
// metrics middleware. Not internal/output's origin_test.go, which tests the
// origin itself: internal/output imports this package, so these tests route to
// a stub of its shape, and cmd/open-origin/originmetrics_test.go builds the real
// one.

// stubOrigin is the delivery origin's shape, not its content: a chi router with
// the origin's own /channels/{channel} tree, answering GET and HEAD with a body
// that names the path it routed on and its parameters, and its own 404 for
// anything else.
// A chi router and not a bare HandlerFunc, because what /origin/ has to get right
// is a router inside a router: it routes on the stripped path and reads its own
// URL parameters, not the control router's.
func stubOrigin() http.Handler {
	router := chi.NewRouter()
	answer := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("X-Stub-Origin", "yes")
		_, _ = io.WriteString(w, r.URL.Path+" channel="+chi.URLParam(r, "channel")+
			" track="+chi.URLParam(r, "track")+" number="+chi.URLParam(r, "number")+"\n")
	}
	router.Route("/channels/{channel}", func(channel chi.Router) {
		for _, pattern := range []string{"/hls/index.m3u8", "/hls/{track}.m3u8", "/{configID}/{track}/{number}.m4s"} {
			channel.Get(pattern, answer)
			channel.Head(pattern, answer)
		}
	})
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "the stub origin has no such resource", http.StatusNotFound)
	})
	return router
}

// TestTheOriginAnswersOnTheControlPortAsOnItsOwn is #1511's first criterion:
// /origin/channels/{ch}/hls/index.m3u8 and its segments answer on the control
// listener as on the public one, behind the control port's guard.
func TestTheOriginAnswersOnTheControlPortAsOnItsOwn(t *testing.T) {
	origin := stubOrigin()
	withOrigin := func(o *Options) { o.Origin = origin }
	guarded, _ := controlWith(t, config.Load, nil, guardedAuth(t, io.Discard), withOrigin)

	for _, path := range []string{
		"/channels/svt1/hls/index.m3u8",
		"/channels/svt1/hls/v720.m3u8",
		"/channels/svt1/hls/v1080-thumbs.m3u8",
		"/channels/svt1/7/v720/59556842.m4s",
		"/channels/svt1/nowhere",
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			public := do(t, origin, method, path, nil)
			console := do(t, guarded, method, "/origin"+path, nil, "Authorization", "Bearer "+theToken)
			if console.Code != public.Code || console.Body.String() != public.Body.String() ||
				console.Header().Get("Content-Type") != public.Header().Get("Content-Type") {
				t.Errorf("%s /origin%s = %d %q %q; the origin itself answers %d %q %q", method, path,
					console.Code, console.Header().Get("Content-Type"), console.Body,
					public.Code, public.Header().Get("Content-Type"), public.Body)
			}
			if public.Code == http.StatusOK && console.Header().Get("X-Stub-Origin") != "yes" {
				t.Errorf("%s /origin%s was not answered by the origin", method, path)
			}

			refused := do(t, guarded, method, "/origin"+path, nil)
			if refused.Code != http.StatusUnauthorized || refused.Header().Get("X-Stub-Origin") != "" {
				t.Errorf("%s /origin%s with no credential = %d, want %d and the origin never reached",
					method, path, refused.Code, http.StatusUnauthorized)
			}
		}
	}

	// GET and HEAD only: the control port is no back door to anything else.
	if got := do(t, guarded, http.MethodPost, "/origin/channels/svt1/hls/index.m3u8", nil,
		"Authorization", "Bearer "+theToken); got.Code != http.StatusMethodNotAllowed || got.Header().Get("X-Stub-Origin") != "" {
		t.Errorf("POST /origin/... = %d, want %d from the control router", got.Code, http.StatusMethodNotAllowed)
	}
}

// TestAnOrigin5xxIsCountedOnTheControlPort is the user guide's claim that an
// origin 5xx served on /origin/* is also in open_origin_control_requests_total,
// so it fires A21: the origin is routed inside the control router, behind its
// metrics middleware, and the status it writes is the status counted.
func TestAnOrigin5xxIsCountedOnTheControlPort(t *testing.T) {
	failing := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "the origin could not read its store", http.StatusInternalServerError)
	})
	handler, _ := control(t, config.Load, nil, func(o *Options) { o.Origin = failing })

	if got := do(t, handler, http.MethodGet, "/origin/channels/svt1/hls/index.m3u8", nil).Code; got != http.StatusInternalServerError {
		t.Fatalf("GET /origin/... = %d, want the origin's %d", got, http.StatusInternalServerError)
	}
	body := do(t, handler, http.MethodGet, "/metrics", nil).Body.String()
	if !strings.Contains(body, `open_origin_control_requests_total{code="500"} 1`) {
		var counted []string
		for _, line := range strings.Split(body, "\n") {
			if strings.HasPrefix(line, "open_origin_control_requests_total") {
				counted = append(counted, line)
			}
		}
		t.Errorf("an origin 500 is not in open_origin_control_requests_total{code=\"500\"}, which A21 reads; it holds %q", counted)
	}
}

// TestNoOriginIsASentence is a control handler built with no origin, as unit
// tests build it: /origin/ says so rather than panicking.
func TestNoOriginIsASentence(t *testing.T) {
	handler, _ := control(t, config.Load, nil)
	got := do(t, handler, http.MethodGet, "/origin/channels/svt1/hls/index.m3u8", nil)
	if got.Code != http.StatusNotFound || got.Body.Len() == 0 {
		t.Errorf("GET /origin/... with no origin = %d %q, want %d and a sentence", got.Code, got.Body, http.StatusNotFound)
	}
}
