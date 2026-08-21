package output

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// SEC-1 is the negative test that has to exist from the first commit. Added
// later — once the public port has a history and a route set — it can only
// assert that nothing leaked *so far*; added now, it asserts that nothing can.

func TestControlRoutesAreNotReachableOnThePublicListener(t *testing.T) {
	listeners := start(t, controlRoutes(), http.NewServeMux())

	for _, path := range []string{"/metrics", "/api/streams", "/api/config", "/healthz"} {
		t.Run(path, func(t *testing.T) {
			if got := status(t, listeners.ControlAddr(), path); got != http.StatusOK {
				t.Errorf("control %s = %d, want %d — the fixture is not testing what it thinks",
					path, got, http.StatusOK)
			}
			if got := status(t, listeners.PublicAddr(), path); got != http.StatusNotFound {
				t.Errorf("public %s = %d, want %d: the control surface is reachable on the delivery port (SEC-1)",
					path, got, http.StatusNotFound)
			}
		})
	}
}

// TestThePublicListenerServesMediaRoutesOnly is the other half of the promise. The
// delivery port now has routes, so the negative claim narrows rather than
// disappears: what is reachable there is a manifest, an init and a segment, and a
// path that is none of those is a 404 rather than something that answers.
//
// The control half above is what SEC-1 is actually about, and it is unchanged: a
// route only reaches a port by being passed as that port's handler.
func TestThePublicListenerServesMediaRoutesOnly(t *testing.T) {
	origin := mediaRoutes(t)
	listeners := start(t, controlRoutes(), origin)

	for _, path := range []string{
		"/",
		"/index.mpd",
		"/channels/ch-a",
		"/channels/ch-a/dash/timeline.mpd",
		"/channels/ch-a/hls/index.m3u",
		"/channel/1/video/42.m4s",
	} {
		if got := status(t, listeners.PublicAddr(), path); got != http.StatusNotFound {
			t.Errorf("public %s = %d, want %d — the delivery port answers for media routes only",
				path, got, http.StatusNotFound)
		}
	}

	// A mounted route with nothing behind it also answers 404 — there is no
	// Configuration for this channel — so the two are told apart by who wrote the
	// body. The origin says why; an unmounted path is the router's own empty 404.
	// Without this the negative test above would pass just as well against a
	// handler with no routes at all.
	for _, path := range []string{
		"/channels/ch-a/dash/manifest.mpd",
		"/channels/ch-a/hls/index.m3u8",
		"/channels/ch-a/hls/v720.m3u8",
	} {
		code, mounted := response(t, listeners.PublicAddr(), path)
		if code != http.StatusNotFound {
			t.Fatalf("%s over an empty timeline = %d, want 404", path, code)
		}
		if !strings.Contains(mounted, "configuration") {
			t.Errorf("%s answered %q; the route is not mounted at all", path, mounted)
		}
	}

	// timeline.mpd is Phase 4's second DASH addressing mode, and until it is a route
	// it is the negative control: an unmounted path is answered by the router with
	// nothing to say.
	_, unmounted := response(t, listeners.PublicAddr(), "/channels/ch-a/dash/timeline.mpd")
	if strings.Contains(unmounted, "configuration") {
		t.Errorf("an unmounted path answered %q; this build serves one DASH mode", unmounted)
	}
}

func TestBindReportsTheAddressesItActuallyTook(t *testing.T) {
	listeners := start(t, http.NewServeMux(), http.NewServeMux())

	if listeners.ControlAddr() == listeners.PublicAddr() {
		t.Fatalf("both listeners report %s", listeners.ControlAddr())
	}
	for _, addr := range []string{listeners.ControlAddr(), listeners.PublicAddr()} {
		port(t, addr)
	}
}

func TestBindFailsWhenAPortIsTaken(t *testing.T) {
	taken := start(t, http.NewServeMux(), http.NewServeMux())

	cfg := loopback(t)
	cfg.Control.Port = port(t, taken.ControlAddr())

	_, err := Bind(cfg, http.NewServeMux(), http.NewServeMux())
	if err == nil {
		t.Fatal("binding an occupied port succeeded")
	}
	if !strings.Contains(err.Error(), "control") {
		t.Errorf("the error does not say which listener failed: %v", err)
	}
}

// TestBindReleasesTheFirstPortWhenTheSecondFails: a half-bound start would leave
// a port held by a process that is not running, which looks like a running node
// to anything that probes the port.
func TestBindReleasesTheControlPortWhenThePublicPortIsTaken(t *testing.T) {
	taken := start(t, http.NewServeMux(), http.NewServeMux())

	cfg := loopback(t)
	cfg.Public.Port = port(t, taken.PublicAddr())
	cfg.Control.Port = 0

	if _, err := Bind(cfg, http.NewServeMux(), http.NewServeMux()); err == nil {
		t.Fatal("binding an occupied public port succeeded")
	}
	// The control port was ephemeral, so the only observable is that a second
	// attempt on a fresh pair still works — a leaked listener would not show up
	// here, but a leaked *goroutine* or a panic would.
	start(t, http.NewServeMux(), http.NewServeMux())
}

func TestShutdownReturnsWhenNothingIsInFlight(t *testing.T) {
	listeners, served := startServing(t, controlRoutes(), http.NewServeMux())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := listeners.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown; a deliberate stop is not a failure", err)
	}
	if ctx.Err() != nil {
		t.Error("Shutdown used the whole deadline with nothing in flight")
	}
}

// TestShutdownReportsADeadlineOverrunAsItsOwnOutcome is NFR-13's distinction:
// "everything finished" and "time ran out" must not exit the same way.
func TestShutdownReportsADeadlineOverrunAsItsOwnOutcome(t *testing.T) {
	blocked := make(chan struct{})
	release := make(chan struct{})
	control := http.NewServeMux()
	control.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		close(blocked)
		<-release
		w.WriteHeader(http.StatusOK)
	})

	listeners, served := startServing(t, control, http.NewServeMux())
	go func() { _, _ = getStatus(listeners.ControlAddr(), "/slow") }()
	<-blocked

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	err := listeners.Shutdown(ctx)
	close(release)

	if !errors.Is(err, ErrDrainDeadline) {
		t.Errorf("Shutdown = %v, want ErrDrainDeadline", err)
	}
	<-served
}

// --- fixtures -------------------------------------------------------------

// loopback is a listener configuration on ephemeral loopback ports. It is built
// as a struct rather than loaded, because port 0 is not something the schema
// accepts: asking the kernel for a port is a test's need, not an operator's.
func loopback(t *testing.T) config.ListenersConfig {
	t.Helper()
	listener := config.ListenerConfig{
		Host:              "127.0.0.1",
		Port:              0,
		ReadHeaderTimeout: config.Duration(5 * time.Second),
		ReadTimeout:       config.Duration(10 * time.Second),
		IdleTimeout:       config.Duration(10 * time.Second),
	}
	return config.ListenersConfig{
		Public:       listener,
		Control:      listener,
		DrainTimeout: config.Duration(5 * time.Second),
	}
}

// mediaRoutes is the real delivery origin over an empty store and timeline: enough
// to ask which paths the public listener answers for, with no channel and no media.
func mediaRoutes(t *testing.T) http.Handler {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// controlRoutes is a stand-in for internal/monitor's router: enough paths to ask
// whether the split holds, with no dependency on the real handler.
func controlRoutes() http.Handler {
	mux := http.NewServeMux()
	for _, path := range []string{"/healthz", "/readyz", "/metrics", "/api/config", "/api/streams"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
	}
	return mux
}

// start binds and serves, shutting down when the test ends.
func start(t *testing.T, control, public http.Handler) *Listeners {
	t.Helper()
	listeners, served := startServing(t, control, public)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = listeners.Shutdown(ctx)
		<-served
	})
	return listeners
}

// startServing binds and serves without registering a cleanup, for the tests
// that drive shutdown themselves.
func startServing(t *testing.T, control, public http.Handler) (*Listeners, <-chan error) {
	t.Helper()
	listeners, err := Bind(loopback(t), control, public)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	return listeners, served
}

func status(t *testing.T, addr, path string) int {
	t.Helper()
	code, err := getStatus(addr, path)
	if err != nil {
		t.Fatalf("GET http://%s%s: %v", addr, path, err)
	}
	return code
}

// response performs one request and returns the status and the body, for the tests
// that have to tell "this route is mounted and has nothing to serve" from "this
// route does not exist".
func response(t *testing.T, addr, path string) (int, string) {
	t.Helper()

	resp, err := http.Get("http://" + addr + path)
	if err != nil {
		t.Fatalf("GET http://%s%s: %v", addr, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading the response to %s: %v", path, err)
	}
	return resp.StatusCode, string(body)
}

func getStatus(addr, path string) (int, error) {
	resp, err := http.Get("http://" + addr + path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

// port reports the port an address was bound to.
func port(t *testing.T, addr string) int {
	t.Helper()
	_, text, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("splitting %q: %v", addr, err)
	}
	n, err := strconv.Atoi(text)
	if err != nil {
		t.Fatalf("parsing port %q: %v", text, err)
	}
	if n == 0 {
		t.Fatalf("address %q reports port 0, so nothing was bound", addr)
	}
	return n
}
