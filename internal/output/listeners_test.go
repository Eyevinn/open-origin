package output

import (
	"bufio"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testroutes"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
		"/channels/ch-a/hls/index.m3u",
		"/channel/1/video/42.m4s",
		// MON-15's thumbnail is a control-plane surface behind auth, not a
		// delivery URL. Naming it here while it does not exist yet is the
		// point: the assertion is in place on the commit that adds it.
		"/preview.jpg",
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
	//
	// dash/timeline.mpd joined this list in Phase 4: both DASH addressing modes
	// are always mounted, at their own URLs, so a conformance tool can diff them
	// from one running channel.
	for _, path := range []string{
		"/channels/ch-a/dash/manifest.mpd",
		"/channels/ch-a/dash/timeline.mpd",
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

	_, err := Bind(BindOptions{Listeners: cfg, Control: http.NewServeMux(), Public: http.NewServeMux()})
	if err == nil {
		t.Fatal("binding an occupied port succeeded")
	}
	if !strings.Contains(err.Error(), "control") {
		t.Errorf("the error does not say which listener failed: %v", err)
	}
}

// TestAFailedBindHoldsNeitherPort: a half-bound start leaves a port held by a
// process that is not running, which looks like a running node to anything that
// probes the port and which the node started in its place cannot then have.
//
// It replaces a test that could not fail. That one let the control port be
// ephemeral and said so — "a leaked listener would not show up here" — which
// made it a test of the panic-free path wearing the name of the cleanup. Here
// the surviving port is one the test picked, so a listener still holding it is
// something the test can go and look at.
//
// The two subtests are the same claim from both directions, and only one of
// them exercises the unwind: under the order Bind binds in today, the second is
// true because the public listener was never reached. That is deliberate. Which
// subtest carries the weight is a function of the bind order, so swapping the
// order moves the weight from one to the other instead of quietly disarming the
// pair — the failure mode this test exists to have stopped having.
//
// The third is the same claim about a listener that terminates TLS (MON-8).
// bind stores the tls.NewListener wrapper in boundServer.listener rather than
// the socket underneath it, which is what keeps the unwind one line — and which
// is exactly the kind of change that turns "the unwind closes it" into "the
// unwind closes something that forwards Close to it" without anyone checking.
// It is the control listener that terminates and the public port that is taken,
// because under today's order that is the combination where the unwind actually
// runs: reverse the bind order and this subtest stops carrying weight the same
// way the first two trade it.
//
// The last two are the same claim over the contribution doors
// (m3-contribution AD-4), and they are why the name says *neither* rather than
// "the other one": the set is no longer a pair, so the property is that a Bind
// returning an error holds no port at all, whatever the document declared. The
// fourth fails on the door and the pair has to be given back; the fifth binds a
// terminating door and then fails on a second one, which is the only
// arrangement where a *door's* tls.NewListener wrapper is what the unwind has
// to close — the same weight the third subtest carries for the pair, and for
// the same reason: a set the unwind names one member at a time is a set the
// unwind stops covering the moment a member is added.
func TestAFailedBindHoldsNeitherPort(t *testing.T) {
	for _, subtest := range []struct {
		doors     []string
		occupied  string
		terminate string
	}{
		{occupied: "public"},
		{occupied: "control"},
		{occupied: "public", terminate: "control"},
		{doors: []string{"rtmp"}, occupied: "rtmp"},
		{doors: []string{"rtmp", "cmafIngest"}, occupied: "cmafIngest", terminate: "rtmp"},
	} {
		occupied := subtest.occupied
		name := "the " + occupied + " port is taken"
		if subtest.terminate != "" {
			name += " and the " + subtest.terminate + " listener terminates TLS"
		}
		t.Run(name, func(t *testing.T) {
			taken := start(t, http.NewServeMux(), http.NewServeMux())

			terminates := func(listener string) *config.TLSConfig {
				if subtest.terminate != listener {
					return nil
				}
				block, _ := staticTermination(t)
				return block
			}
			cfg := loopback(t)
			cfg.Public.Port, cfg.Control.Port = freePort(t), freePort(t)
			cfg.Public.TLS, cfg.Control.TLS = terminates("public"), terminates("control")
			// ports is every port this Bind is asked for, so the check below is
			// over the whole set rather than over the two the pair used to be.
			// Each is a port the test picked, which is what makes a listener
			// still holding one something the test can go and look at.
			ports := map[string]int{"public": cfg.Public.Port, "control": cfg.Control.Port}

			var doors []IngestDoor
			for _, door := range subtest.doors {
				listener := doorListener(t)
				listener.Port = freePort(t)
				listener.TLS = terminates(door)
				ports[door] = listener.Port
				doors = append(doors, IngestDoor{Name: door, Listener: listener, Handler: http.NewServeMux()})
			}

			// One port in the set is one something else is holding, and which
			// one is what each subtest varies.
			held := port(t, taken.ControlAddr())
			ports[occupied] = held
			switch occupied {
			case "public":
				cfg.Public.Port = held
			case "control":
				cfg.Control.Port = held
			default:
				for i := range doors {
					if doors[i].Name == occupied {
						doors[i].Listener.Port = held
					}
				}
			}

			_, err := Bind(BindOptions{
				Listeners: cfg, Control: http.NewServeMux(), Public: http.NewServeMux(), Ingest: doors,
			})
			if err == nil {
				t.Fatalf("binding an occupied %s port succeeded", occupied)
			}
			if !strings.Contains(err.Error(), occupied) {
				t.Fatalf("Bind failed for some other reason than the port under test: %v", err)
			}

			for name, number := range ports {
				if name == occupied {
					continue
				}
				requirePortIsFree(t, name, number)
			}
			// A leaked listener is what the loop above catches; a leaked
			// goroutine or a panic on the unwind shows up as a start that no
			// longer works, which is the claim the replaced test could make.
			start(t, http.NewServeMux(), http.NewServeMux())
		})
	}
}

// requirePortIsFree binds the port and gives it straight back. A failed Bind
// that kept it would fail here with "address already in use".
func requirePortIsFree(t *testing.T, name string, number int) {
	t.Helper()

	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(number)))
	if err != nil {
		t.Fatalf("the %s port %d is still held after Bind failed: %v — a failed start "+
			"must leave no port behind, or it looks like a running node to anything that probes it",
			name, number, err)
	}
	_ = listener.Close()
}

// freePort asks the kernel for a port and hands it back, so a test can name a
// port that was free a moment ago. Nothing can promise it is still free — that
// is why the running fixtures above take their ports from a listener they hold
// — but the tests that need this need a *number*, and an ephemeral port only
// becomes a number once something has already taken it.
func freePort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("asking the kernel for a port: %v", err)
	}
	number := port(t, listener.Addr().String())
	if err := listener.Close(); err != nil {
		t.Fatalf("releasing port %d: %v", number, err)
	}
	return number
}

// TestBothPortsAnswerRequestsMadeBeforeServeWasCalled is why the order Serve
// starts its two listeners in is arbitrary rather than merely undocumented.
//
// Neither listener comes up in Serve. Bind took both ports, and a bound socket
// accepts — the kernel finishes the handshake and queues the connection —
// before anything calls Serve on it. So both requests below are written while
// Serve has not been called at all, and both are answered once it is: the
// listener Serve gets to second does not refuse anything, it answers what was
// waiting for it. There is no window in which one port is reachable and the
// other is not, which is what a start order would have to produce to be worth
// preserving, and reversing the two names in Serve leaves this test green on
// purpose.
//
// The connection is dialled and the request bytes written by this goroutine, in
// order, rather than by a helper racing Serve, because "the request predates
// Serve" is the whole claim and a sleep would only make it likely.
func TestBothPortsAnswerRequestsMadeBeforeServeWasCalled(t *testing.T) {
	listeners, err := Bind(BindOptions{Listeners: loopback(t), Control: controlRoutes(), Public: controlRoutes()})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}

	pending := map[string]*bufio.Reader{}
	for name, addr := range map[string]string{
		"control": listeners.ControlAddr(),
		"public":  listeners.PublicAddr(),
	} {
		conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatalf("dialling the %s listener before Serve was called: %v — a bound socket "+
				"accepts from Bind, so a refusal here means the port only exists once Serve runs", name, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if err := conn.SetDeadline(time.Now().Add(testsupport.WaitCap(t))); err != nil {
			t.Fatalf("setting a deadline on the %s connection: %v", name, err)
		}
		request := "GET /readyz HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n\r\n"
		if _, err := io.WriteString(conn, request); err != nil {
			t.Fatalf("writing to the %s listener before Serve was called: %v", name, err)
		}
		pending[name] = bufio.NewReader(conn)
	}

	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	for name, reader := range pending {
		resp, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("the %s listener never answered a request made before Serve: %v — whichever "+
				"listener Serve reaches second still has to answer what the kernel queued for it", name, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("the %s listener answered %d to a request made before Serve, want %d",
				name, resp.StatusCode, http.StatusOK)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := drainBoth(ctx, listeners); err != nil {
		t.Errorf("draining: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}

// TestOneListenerFailingStopsTheOther is the failure path Serve's comment
// promises, and the other half of why the start order cannot matter.
//
// A listener that stops accepting — an Accept that fails, not a Shutdown — has
// to take the other one with it: a node answering /readyz while delivering
// nothing is a node monitoring reports as healthy. The part worth pinning is
// that Serve then *returns*, and returning means hearing from both goroutines.
// close() shuts the surviving http.Server down rather than only its listener,
// so a Serve entered after that close returns ErrServerClosed instead of
// parking on Accept — which is what makes the failure path indifferent to which
// goroutine had got going first. Take the close away and this test does not
// fail, it hangs, so it carries its own deadline and says what the hang means.
func TestOneListenerFailingStopsTheOther(t *testing.T) {
	listeners, served := startServing(t, controlRoutes(), controlRoutes())

	publicAddr := listeners.PublicAddr()
	if got := status(t, publicAddr, "/readyz"); got != http.StatusOK {
		t.Fatalf("the public listener answered %d before the failure; the fixture is not serving", got)
	}

	// The failure a node actually meets: the socket under a running server goes
	// away and Accept starts returning errors.
	if err := listeners.control.listener.Close(); err != nil {
		t.Fatalf("closing the control listener out from under its server: %v", err)
	}

	select {
	case err := <-served:
		if err == nil {
			t.Fatal("Serve returned nil after the control listener failed; " +
				"a listener that stops accepting is not a deliberate shutdown")
		}
		if !strings.Contains(err.Error(), "control") {
			t.Errorf("Serve returned %v, which does not say which listener failed", err)
		}
		// And it accuses only that one. The public listener was stopped on
		// purpose, so it has no failure to report — which is the visible half of
		// close() shutting the http.Server down rather than pulling its socket
		// away: an operator reading this line should not have to work out which
		// of two named listeners was the cause and which was the consequence.
		if strings.Contains(err.Error(), "public") {
			t.Errorf("Serve returned %v, which reports the listener it shut down deliberately as a failure too", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("Serve never returned after the control listener failed: the surviving listener " +
			"was never brought down, so the node keeps half-running and monitoring calls it healthy")
	}

	if conn, err := net.DialTimeout("tcp", publicAddr, 2*time.Second); err == nil {
		_ = conn.Close()
		t.Error("the public listener still accepts connections after the control listener failed")
	}
}

func TestShutdownReturnsWhenNothingIsInFlight(t *testing.T) {
	listeners, served := startServing(t, controlRoutes(), http.NewServeMux())

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()

	if err := drainBoth(ctx, listeners); err != nil {
		t.Errorf("draining: %v", err)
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

	err := listeners.DrainControl(ctx)
	close(release)

	if !errors.Is(err, ErrDrainDeadline) {
		t.Errorf("DrainControl = %v, want ErrDrainDeadline", err)
	}
	// The delivery listener is drained too, so Serve can return: an overrun in
	// one phase does not excuse the node from stopping the other listener.
	_ = listeners.DrainDelivery(ctx)
	<-served
}

// TestTheControlPlaneOutlivesDeliveryDuringADrain pins the guarantee the drain
// is split in two for, which internal/live's NFR-13 scenario depends on and does
// not test for: under a swap that scenario fails as an unreachable /readyz,
// which reads as a broken harness rather than as a broken guarantee. This is the
// assertion that says which one it is.
//
// The guarantee got stronger when the drain grew a third phase. It used to be
// that the control plane outlived *delivery*; it now outlives everything, and
// the reason is that the middle phase — the channels stopping — is the part of a
// drain worth watching. So the scenario runs the phases the composition root
// runs, and looks at the control listener twice:
//
//   - while a delivery response is still going out, which is the old claim, and
//   - once the whole delivery phase has finished and the public port is gone,
//     which is the new one. That second window is where supervision.drain stops
//     the channels, and a control plane that ended with delivery would leave it
//     dark.
//
// Both are live requests rather than recorded call order, because being *up* is
// the part an operator can observe: a pair of shutdowns issued concurrently
// would keep the calls in order and still fail the second question, and it is
// the second that MON-14 is about.
func TestTheControlPlaneOutlivesDeliveryDuringADrain(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	public := http.NewServeMux()
	public.HandleFunc("/segment", func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	})

	listeners, served := startServing(t, controlRoutes(), public)

	go func() { _, _ = getStatus(listeners.PublicAddr(), "/segment") }()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	delivery := make(chan error, 1)
	go func() { delivery <- listeners.DrainDelivery(ctx) }()

	// (1) With a segment still going out, a load balancer polling readiness
	// still gets an answer.
	requireControlAnswers(t, listeners, release,
		"while delivery was still draining, so nothing could observe this drain (MON-14)")

	close(release)
	if err := <-delivery; err != nil {
		t.Fatalf("DrainDelivery: %v", err)
	}

	// (2) The delivery phase is over — the public port no longer accepts, which
	// is what says phase one really finished rather than merely started — and
	// the control plane is still answering. This is the window supervision.drain
	// stops the channels in, and it exists only because the two halves are two
	// calls: a single Shutdown would have taken the control listener with it.
	if conn, err := net.DialTimeout("tcp", listeners.PublicAddr(), 2*time.Second); err == nil {
		_ = conn.Close()
		t.Error("the public listener still accepts connections after DrainDelivery returned")
	}
	requireControlAnswers(t, listeners, nil,
		"after the delivery phase had finished; the control plane must outlive the whole drain, "+
			"because the phase that follows it — the channels stopping — is the part worth watching (MON-14)")

	if err := listeners.DrainControl(ctx); err != nil {
		t.Errorf("DrainControl: %v", err)
	}
	if _, err := getStatus(listeners.ControlAddr(), "/readyz"); err == nil {
		t.Error("the control listener still answers after DrainControl; the drain never ended")
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}

// TestADeliveryOverrunLeavesTheControlPlaneStanding is the same guarantee on the
// path that used to break it.
//
// A delivery drain that runs out of time gives up on its sockets and closes
// them, and when both listeners were closed together that close took the control
// plane down as a side effect of the *other* listener's overrun — the one moment
// an operator most wants to read /readyz. Each phase now closes only what it
// gave up on.
func TestADeliveryOverrunLeavesTheControlPlaneStanding(t *testing.T) {
	blocked := make(chan struct{})
	release := make(chan struct{})
	public := http.NewServeMux()
	public.HandleFunc("/segment", func(w http.ResponseWriter, r *http.Request) {
		close(blocked)
		<-release
		w.WriteHeader(http.StatusOK)
	})

	listeners, served := startServing(t, controlRoutes(), public)
	go func() { _, _ = getStatus(listeners.PublicAddr(), "/segment") }()
	<-blocked

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	if err := listeners.DrainDelivery(ctx); !errors.Is(err, ErrDrainDeadline) {
		close(release)
		t.Fatalf("DrainDelivery = %v, want ErrDrainDeadline", err)
	}
	requireControlAnswers(t, listeners, release,
		"after the delivery phase overran its deadline; an overrun in one phase must not take "+
			"the control plane down with it (MON-14)")
	close(release)

	// The overrun does not excuse the node from stopping the other listener.
	_ = listeners.DrainControl(ctx)
	<-served
}

// requireControlAnswers holds the control listener to answering /readyz now.
// release, when non-nil, is closed before failing: a fatal that left a handler
// parked would hang the test binary rather than report the failure.
func requireControlAnswers(t *testing.T, listeners *Listeners, release chan struct{}, when string) {
	t.Helper()

	code, err := getStatus(listeners.ControlAddr(), "/readyz")
	if err == nil && code == http.StatusOK {
		return
	}
	if release != nil {
		close(release)
	}
	if err != nil {
		t.Fatalf("GET /readyz on the control listener %s: %v", when, err)
	}
	t.Fatalf("/readyz = %d %s, want %d", code, when, http.StatusOK)
}

// drainBoth runs the two phases in the order supervision.drain runs them, for
// the tests and fixtures whose subject is not the order.
func drainBoth(ctx context.Context, listeners *Listeners) error {
	return errors.Join(listeners.DrainDelivery(ctx), listeners.DrainControl(ctx))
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
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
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
		ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
		defer cancel()
		_ = drainBoth(ctx, listeners)
		<-served
	})
	return listeners
}

// startServing binds and serves without registering a cleanup, for the tests
// that drive shutdown themselves.
func startServing(t *testing.T, control, public http.Handler) (*Listeners, <-chan error) {
	t.Helper()
	listeners, err := Bind(BindOptions{Listeners: loopback(t), Control: control, Public: public})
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

// --- SEC-1, walked rather than listed ------------------------------------
//
// The two tests above name paths, and naming paths is what they are for: they
// pin the four surfaces SEC-1 was written about and the delivery shapes the
// public port answers with. What they cannot do is notice a route nobody
// thought to add to them, and that is the failure mode SEC-1 actually has —
// not a control route deliberately published on the delivery port, but one
// registered on the wrong handler in a commit about something else.
//
// So the two below assert a property over every route each listener ended up
// with, walked out of the router's own tree by internal/testroutes. They are
// deliberately not counts: a colleague adding a legitimate route must not turn
// them red, and a count would. What they say is which listener a route is on.

// deliveryPrefix is the one mount point the delivery origin registers under.
// Every public route lives beneath it, which is not an accident of the current
// route set — a top-level public path would be a URL no channel owns.
const deliveryPrefix = "/channels/"

// channelList is the one public route not beneath deliveryPrefix: the list of
// the channels that own it (OUT-13, #2393). It is named exactly, so the
// property above still refuses any other top-level path.
const channelList = "/channels"

// deliveryDocuments are the extensions OUT-1's four document classes are
// addressed by. A control route ending in one of them is media delivery on the
// control listener however it got there, which is the half of SEC-1 that is
// easy to forget: the requirement is a split, and a split has two sides.
var deliveryDocuments = []string{".mpd", ".m3u8", ".m4s", ".mp4"}

// TestEveryRouteOnThePublicListenerIsADeliveryRoute is SEC-1 read forwards.
//
// A control route reaches the delivery port only by being passed as the public
// handler at the composition root — that is what internal/output buys by taking
// two handlers and sharing no router. This is the assertion that the property
// still holds over the handler Bind was actually given, rather than over the
// one a reader assumes it was given.
func TestEveryRouteOnThePublicListenerIsADeliveryRoute(t *testing.T) {
	listeners := start(t, realControlRoutes(t), mediaRoutes(t))

	for _, route := range routesOn(t, listeners.public.server.Handler) {
		if !strings.HasPrefix(route.Pattern, deliveryPrefix) && route.Pattern != channelList {
			t.Errorf("the public listener registers %s, which is not under %s: "+
				"a non-delivery route is on the delivery port (SEC-1)", route, deliveryPrefix)
		}
	}
}

// TestNoDeliveryRouteIsRegisteredOnTheControlListener is the same split read
// backwards. It is the weaker direction — media on the control port leaks
// nothing — but it is the one that says the two handlers still mean what their
// names say, and a delivery route that answered on the control port would be a
// URL no CDN could ever reach.
func TestNoDeliveryRouteIsRegisteredOnTheControlListener(t *testing.T) {
	listeners := start(t, realControlRoutes(t), mediaRoutes(t))

	for _, route := range routesOn(t, listeners.control.server.Handler) {
		if strings.HasPrefix(route.Pattern, deliveryPrefix) {
			t.Errorf("the control listener registers %s, under the origin's own mount point %s (SEC-1)",
				route, deliveryPrefix)
		}
		for _, extension := range deliveryDocuments {
			if strings.HasSuffix(route.Pattern, extension) {
				t.Errorf("the control listener registers %s, which addresses a %s delivery document (SEC-1)",
					route, extension)
			}
		}
	}
}

// routesOn walks the tree behind the handler a listener was bound with.
//
// *Origin owns a chi router rather than being one — NewOrigin returns a
// finished handler precisely so that nothing can register a route on it later —
// so the walk is handed the router it delegates to. Anything else goes to
// testroutes.Of untouched, which errors rather than reporting an empty list: a
// walk that quietly saw nothing would make both tests above vacuous, which is
// the one way a route-coverage test can be worse than no test.
func routesOn(t *testing.T, handler http.Handler) []testroutes.Route {
	t.Helper()
	if origin, ok := handler.(*Origin); ok {
		handler = origin.handler
	}
	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking a listener's routes: %v", err)
	}
	return routes
}

// realControlRoutes builds the control handler the composition root builds, not
// a stand-in. controlRoutes() above is a ServeMux and answers the question it
// was written for; it has no route tree to walk, and a walk over a fixture
// would only ever prove things about the fixture.
func realControlRoutes(t *testing.T) http.Handler {
	t.Helper()

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("loading the built-in configuration: %v", err)
	}
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Loopback with no token is the one unguarded shape MON-10 allows, and it
	// keeps this fixture from needing a credential to answer a question about
	// route registration.
	auth, err := monitor.NewAuth(config.ListenerConfig{Host: "127.0.0.1", Port: 8080}, discard)
	if err != nil {
		t.Fatalf("monitor.NewAuth: %v", err)
	}

	channels := noChannels{}
	metrics := monitor.NewMetrics()
	metrics.RegisterChannels(channels)

	return monitor.NewControlHandler(monitor.Options{
		Store:     config.NewStore(cfg),
		Channels:  channels,
		Readiness: &monitor.Readiness{},
		Metrics:   metrics,
		Clock:     timing.NewScriptedClock(time.Date(2026, time.September, 3, 11, 0, 0, 0, time.UTC)),
		Logger:    discard,
		Auth:      auth,
		// Required by NewControlHandler since MON-9's transactions landed, and
		// this fixture is built with no writable document, so nothing here can
		// reach it: which routes exist is not a question about what a
		// transaction does.
		Reconcile: func(context.Context, *config.Config) []hub.ReconcileStep { return nil },
	})
}

// noChannels is a node with nothing admitted. Which routes exist does not
// depend on what is running, and a fixture that started a channel would make
// this file's question harder to read than it is.
type noChannels struct{}

func (noChannels) Snapshot() []hub.State { return nil }
