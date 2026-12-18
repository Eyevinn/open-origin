package output

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// The contribution doors (m3-contribution AD-4). A door is a node-level ingest
// listener a document declared: listeners.cmafIngest is HTTP and takes one
// handler, listeners.rtmp is TCP and takes one accept loop. This package binds
// them and terminates their TLS because the socket is its; what answers on them
// is internal/ingest's, and today nothing does.
//
// The tests here are about the three properties that are this package's and
// that no test in internal/ingest could see: a declared door holds its port and
// answers nothing, a door binds and unwinds exactly like the pair, and a door
// is placed in the run and the drain so that it stops accepting with delivery
// and can never take delivery down by dying (NFR-4).

// TestADeclaredDoorIsBoundAndAnswersNothing is what this epic actually ships:
// a document may declare a door for a transport no constructor has registered
// for, and the port is taken anyway. Binding it is what makes a port conflict a
// startup failure instead of a surprise arriving when the first encoder
// connects, and it is what lets an operator see the door they configured in the
// start line.
//
// "Answers nothing" is the half that has to be asserted rather than assumed. An
// http.Server built with a nil Handler serves http.DefaultServeMux — a route set
// this package does not control and whose contents are a function of what the
// binary happens to import — so an engineless door must get no server at all,
// not a server with no handler. The subject here is that difference: a door that
// answered 404 would be a door answering.
func TestADeclaredDoorIsBoundAndAnswersNothing(t *testing.T) {
	listeners, served := startWithDoors(t, loopback(t),
		IngestDoor{Name: "rtmp", Listener: doorListener(t)})
	defer stop(t, listeners, served)

	doors := listeners.IngestAddrs()
	if len(doors) != 1 || doors[0].Name != "rtmp" {
		t.Fatalf("IngestAddrs() = %+v, want one door named rtmp", doors)
	}
	if listener, err := net.Listen("tcp", doors[0].Addr); err == nil {
		_ = listener.Close()
		t.Fatalf("the declared door reports %s and does not hold it; a declared door binds, "+
			"so that a port conflict fails the start rather than the first encoder", doors[0].Addr)
	}

	conn, err := net.DialTimeout("tcp", doors[0].Addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dialling the declared door: %v — the port is bound, so the kernel accepts", err)
	}
	defer func() { _ = conn.Close() }()

	if _, err := conn.Write([]byte("GET / HTTP/1.0\r\n\r\n")); err != nil {
		t.Fatalf("writing to the declared door: %v", err)
	}
	if err := conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		t.Fatalf("setting a read deadline: %v", err)
	}
	answer := make([]byte, 64)
	if n, err := conn.Read(answer); err == nil || n > 0 {
		t.Errorf("the declared door answered %q; nothing has registered a transport for it, so "+
			"nothing should be serving it — an http.Server with a nil handler would answer "+
			"http.DefaultServeMux here", answer[:n])
	}
}

// TestADoorCarryingTwoEnginesIsRefused. Which engine wins is not a thing a
// composition root should have to know, so Bind refuses the question instead of
// answering it — and refuses it before taking any port.
func TestADoorCarryingTwoEnginesIsRefused(t *testing.T) {
	cfg := loopback(t)
	door := doorListener(t)
	door.Port = freePort(t)

	_, err := Bind(BindOptions{
		Listeners: cfg, Control: http.NewServeMux(), Public: http.NewServeMux(),
		Ingest: []IngestDoor{{
			Name:     "rtmp",
			Listener: door,
			Handler:  http.NewServeMux(),
			Accept:   func(net.Listener) error { return nil },
		}},
	})
	if err == nil {
		t.Fatal("a door carrying both an HTTP handler and an accept loop bound")
	}
	if !strings.Contains(err.Error(), "one engine") {
		t.Errorf("Bind failed with %v, which is not the refusal under test", err)
	}
	requirePortIsFree(t, "rtmp", door.Port)
}

// TestAContributionDoorTakesTheSameTerminationAsThePair is the CMAF-Ingest shape
// and MON-8 over it. The door is bound through the same listen as the pair, so
// the tls block an operator writes under listeners.cmafIngest buys the same
// termination, the same version floor and the same h2 as the one under
// listeners.public — and the pair is unmoved, which is MON-8's per-listener
// point read from the new direction.
func TestAContributionDoorTakesTheSameTerminationAsThePair(t *testing.T) {
	termination, roots := staticTermination(t)
	door := doorListener(t)
	door.TLS = termination

	listeners, served := startWithDoors(t, loopback(t),
		IngestDoor{Name: "cmafIngest", Listener: door, Handler: doorRoutes()})
	defer stop(t, listeners, served)

	resp, err := httpsClient(roots).Get("https://" + listeners.IngestAddrs()[0].Addr + "/ingest")
	if err != nil {
		t.Fatalf("GET over TLS on a terminating contribution door: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("the door answered %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if resp.TLS == nil {
		t.Error("the response carries no TLS state, so the door served plaintext")
	}
	if code := status(t, listeners.PublicAddr(), "/readyz"); code != http.StatusOK {
		t.Errorf("the public listener answered %d over plaintext; a tls block on a contribution "+
			"door must not move the pair (MON-8)", code)
	}
}

// TestADoorsCertificateExpiryIsExportedUnderTheDoorsOwnName is the series half
// of the same wrap, and the reason Bind asks whether *any* listener terminates
// rather than whether either of the pair does.
//
// The TLS collector is registered once, for a node that terminates something,
// and monitor.TLS.Expires does nothing on the nil handle a node that terminates
// nothing gets. Together those two make the failure silent: ask only the pair
// and a node whose sole tls block is on a contribution door exports no expiry
// gauge at all, so A24 cannot fire on the one certificate nobody is renewing.
// The door needs no new series — the family is labelled by listener — which is
// why this is a question about Bind rather than about internal/monitor.
func TestADoorsCertificateExpiryIsExportedUnderTheDoorsOwnName(t *testing.T) {
	termination, _ := staticTermination(t)
	door := doorListener(t)
	door.TLS = termination

	metrics := monitor.NewMetrics()
	listeners, err := Bind(BindOptions{
		Listeners: loopback(t),
		Control:   controlRoutes(),
		Public:    controlRoutes(),
		Metrics:   metrics,
		Ingest:    []IngestDoor{{Name: "rtmp", Listener: door, Handler: doorRoutes()}},
	})
	if err != nil {
		t.Fatalf("Bind with a terminating contribution door: %v", err)
	}
	t.Cleanup(func() { _ = listeners.close() })

	labels := expiryListeners(t, metrics)
	if labels["rtmp"] == 0 {
		t.Fatalf("open_origin_tls_certificate_expiry_seconds reported %v; the door terminates and "+
			"nothing reports when its certificate stops being valid (MON-8, A24)", labels)
	}

	// And the door gives its port back, which is worth asserting on this
	// fixture in particular: it binds without serving, so the door's
	// http.Server has never been told which listener it has and closing the
	// server alone would leave the socket open for the rest of the binary.
	door.Port = port(t, listeners.IngestAddrs()[0].Addr)
	if err := listeners.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	requirePortIsFree(t, "rtmp", door.Port)
}

// TestATCPDoorsAcceptLoopIsHandedTheBoundListener is the eRTMP shape. The loop
// internal/ingest will register gets the listener this package bound, and the
// TLS subtest is why that is the right seam rather than handing over a
// net.Listener the door built itself: the wrap is already on it, so RTMPS is
// free to a loop that knows nothing about certificates.
func TestATCPDoorsAcceptLoopIsHandedTheBoundListener(t *testing.T) {
	for _, terminates := range []bool{false, true} {
		name := "plaintext"
		if terminates {
			name = "rtmps"
		}
		t.Run(name, func(t *testing.T) {
			door := doorListener(t)
			var roots *x509.CertPool
			if terminates {
				door.TLS, roots = staticTermination(t)
			}

			accepted := make(chan string, 1)
			loop := func(listener net.Listener) error {
				accepted <- listener.Addr().String()
				for {
					conn, err := listener.Accept()
					if err != nil {
						return err
					}
					// The echo is what says the loop owns the connection: a
					// byte written by a test client comes back through it.
					go func() {
						defer func() { _ = conn.Close() }()
						_, _ = io.Copy(conn, io.LimitReader(conn, 5))
					}()
				}
			}

			listeners, served := startWithDoors(t, loopback(t),
				IngestDoor{Name: "rtmp", Listener: door, Accept: loop})
			defer stop(t, listeners, served)

			addr := listeners.IngestAddrs()[0].Addr
			select {
			case got := <-accepted:
				if got != addr {
					t.Errorf("the accept loop was handed %s, want the door's own %s", got, addr)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the accept loop was never called; a registered TCP door is never served")
			}

			conn, err := dialDoor(addr, roots)
			if err != nil {
				t.Fatalf("dialling the door's accept loop: %v", err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := conn.Write([]byte("hello")); err != nil {
				t.Fatalf("writing to the door: %v", err)
			}
			echo := make([]byte, 5)
			if err := conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t))); err != nil {
				t.Fatalf("setting a read deadline: %v", err)
			}
			if _, err := io.ReadFull(conn, echo); err != nil {
				t.Fatalf("reading the accept loop's answer: %v", err)
			}
			if string(echo) != "hello" {
				t.Errorf("the accept loop echoed %q, want %q", echo, "hello")
			}
		})
	}
}

// TestTheContributionDoorsCloseAfterTheChannelPhase is the drain's placement,
// and both halves of it are assertions a reordering fails (NFR-13, SM3, #1724).
//
// After the channel phase: a door closed with delivery, or earlier, would cut
// the feed the position each channel is still writing is made from. A new
// session is refused by the door itself (internal/ingest's Drain), so the
// listener is checked open while the delivery phase is still running and after
// it, and closed only by CloseIngest.
//
// And the control plane still answers across it, which is the guarantee
// TestTheControlPlaneOutlivesDeliveryDuringADrain pins for the pair, read over
// a node that now has a third door: a door closing must not be observable as
// the control plane going dark.
func TestTheContributionDoorsCloseAfterTheChannelPhase(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	public := http.NewServeMux()
	public.HandleFunc("/segment", func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusOK)
	})

	cfg := loopback(t)
	listeners, served := bindDoors(t, cfg, controlRoutes(), public,
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: doorRoutes()})
	addr := listeners.IngestAddrs()[0].Addr

	if code := status(t, addr, "/ingest"); code != http.StatusOK {
		t.Fatalf("the door answered %d before the drain; the fixture is not serving it", code)
	}

	go func() { _, _ = getStatus(listeners.PublicAddr(), "/segment") }()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	delivery := make(chan error, 1)
	go func() { delivery <- listeners.DrainDelivery(ctx) }()

	// The delivery phase is still running, and the door still serves.
	if code, err := getStatus(addr, "/ingest"); err != nil || code != http.StatusOK {
		close(release)
		t.Fatalf("the door answered %d, %v while delivery was draining; a contribution door closes "+
			"after the channel phase, not with delivery", code, err)
	}

	close(release)
	if err := <-delivery; err != nil {
		t.Fatalf("DrainDelivery: %v", err)
	}
	// The channel phase: the door still serves the feeds the channels write from.
	if code := status(t, addr, "/ingest"); code != http.StatusOK {
		t.Fatalf("the door answered %d after DrainDelivery; it closed before the channel phase", code)
	}

	if err := listeners.CloseIngest(); err != nil {
		t.Fatalf("CloseIngest: %v", err)
	}
	requireDoorRefuses(t, addr, nil, "after CloseIngest returned")
	requireControlAnswers(t, listeners, nil,
		"after a contribution door was closed; closing a door must not take the control plane with it")

	if err := listeners.DrainControl(ctx); err != nil {
		t.Errorf("DrainControl: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}

// TestAContributionSessionStillOpenDoesNotSpendDeliverysDeadline is why a door
// is closed rather than drained.
//
// A contribution session has no end of its own: a CMAF-Ingest POST is one
// request for the life of the channel, and an eRTMP connection the same. A door
// that called Shutdown on it would wait for a request that is never going to
// finish and spend the whole of the node's one deadline doing it — after which
// delivery and the control plane get none, and the overrun is reported as
// delivery's. So a door can never return ErrDrainDeadline and can never be the
// reason delivery overran.
func TestAContributionSessionStillOpenDoesNotSpendDeliverysDeadline(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	ingest := http.NewServeMux()
	ingest.HandleFunc("/ingest", func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
	})

	listeners, served := bindDoors(t, loopback(t), controlRoutes(), http.NewServeMux(),
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: ingest})
	go func() { _, _ = getStatus(listeners.IngestAddrs()[0].Addr, "/ingest") }()
	<-entered

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()

	if err := listeners.DrainDelivery(ctx); err != nil {
		t.Errorf("DrainDelivery = %v with a contribution session still open, want nil: a door's "+
			"sessions are internal/ingest's to end, and waiting for one here spends the node's "+
			"only deadline", err)
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Error("the delivery phase used the whole deadline; the door waited for its session")
	}
	// The session is held open until the test is over, so a door that waited
	// for it would spend the deadline: the two checks above, which are orders,
	// not an elapsed time on the wall clock (#1826).

	if err := listeners.CloseIngest(); err != nil {
		t.Errorf("CloseIngest = %v with a contribution session still open, want nil", err)
	}
	if err := listeners.DrainControl(ctx); err != nil {
		t.Errorf("DrainControl: %v", err)
	}
	<-served
}

// TestAContributionDoorThatDiesLeavesTheNodeServing is the failure coupling,
// and it is the opposite of the pair's on purpose.
//
// A failure on public or control brings the other down: they are two halves of
// one node, and a node serving control endpoints but not delivery is a
// half-running node monitoring would call healthy. A contribution door is not a
// half of anything — it is a way in — so a node is better off with a dead door
// than dead with it. The segments already made go on being served and the
// control plane goes on answering, which is what NFR-4's isolation means at
// this edge.
//
// The failure is reported through the logger rather than returned, because
// there is no caller to return it to: Serve returns when the pair stops. So the
// log line is the rule's only observable, and this test reads it.
func TestAContributionDoorThatDiesLeavesTheNodeServing(t *testing.T) {
	logs := &safeBuffer{}
	dead := errors.New("the transport gave up")
	entered := make(chan struct{})

	listeners, err := Bind(BindOptions{
		Listeners: loopback(t),
		Control:   controlRoutes(),
		Public:    controlRoutes(),
		Logger:    slog.New(slog.NewTextHandler(logs, nil)),
		Ingest: []IngestDoor{{
			Name:     "rtmp",
			Listener: doorListener(t),
			Accept: func(net.Listener) error {
				close(entered)
				return dead
			},
		}},
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	<-entered

	// Serve is still running. A door reaching the two receives in Serve would
	// show up here as a node that stopped.
	select {
	case err := <-served:
		t.Fatalf("Serve returned %v after a contribution door died; a door must not take "+
			"delivery or the control plane down with it (NFR-4)", err)
	case <-time.After(500 * time.Millisecond):
	}
	if code := status(t, listeners.PublicAddr(), "/readyz"); code != http.StatusOK {
		t.Errorf("the public listener answered %d after a door died, want %d", code, http.StatusOK)
	}
	if code := status(t, listeners.ControlAddr(), "/readyz"); code != http.StatusOK {
		t.Errorf("the control listener answered %d after a door died, want %d", code, http.StatusOK)
	}

	lines := logs.String()
	if !strings.Contains(lines, "rtmp") || !strings.Contains(lines, dead.Error()) {
		t.Errorf("the door's failure is in no log line, so nothing can see it happen:\n%s", lines)
	}

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := drainBoth(ctx, listeners); err != nil {
		t.Errorf("draining after a door died: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v; a dead door is not the node's failure", err)
	}
}

// --- fixtures -------------------------------------------------------------

// doorListener is a contribution door's own address and timeouts on an
// ephemeral loopback port. It is a listener of its own rather than a copy of
// loopback()'s, because a door having its own host and port is the structural
// half of SEC-1: a node can put contribution on an interface neither delivery
// nor the control plane answers on.
func doorListener(t *testing.T) config.ListenerConfig {
	t.Helper()
	return config.ListenerConfig{
		Host:              "127.0.0.1",
		Port:              0,
		ReadHeaderTimeout: config.Duration(5 * time.Second),
		IdleTimeout:       config.Duration(10 * time.Second),
	}
}

// doorRoutes stands in for what internal/ingest will register on the HTTP door.
func doorRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/ingest", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	return mux
}

// bindDoors binds and serves a pair plus doors without registering a cleanup,
// for the tests that drive the drain themselves. It is startServing() with
// doors.
func bindDoors(t *testing.T, cfg config.ListenersConfig, control, public http.Handler,
	doors ...IngestDoor) (*Listeners, <-chan error) {
	t.Helper()

	listeners, err := Bind(BindOptions{
		Listeners: cfg, Control: control, Public: public, Ingest: doors,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	return listeners, served
}

// startWithDoors is bindDoors for the tests whose subject is not the drain.
func startWithDoors(t *testing.T, cfg config.ListenersConfig, doors ...IngestDoor) (*Listeners, <-chan error) {
	t.Helper()
	return bindDoors(t, cfg, controlRoutes(), controlRoutes(), doors...)
}

// stop runs the drain in the order supervision.drain runs it and waits for
// Serve.
func stop(t *testing.T, listeners *Listeners, served <-chan error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := drainBoth(ctx, listeners); err != nil {
		t.Errorf("draining: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}

// dialDoor dials a TCP door, over its termination when it has one.
func dialDoor(addr string, roots *x509.CertPool) (net.Conn, error) {
	if roots == nil {
		return net.DialTimeout("tcp", addr, 20*time.Second)
	}
	return tls.Dial("tcp", addr, &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12})
}

// requireDoorRefuses holds a contribution door to no longer accepting.
//
// It polls, because the phase it asserts inside is asynchronous — the caller
// has a delivery drain running in a goroutine — and a single dial would be a
// test of how fast that goroutine got going. The window it polls in is still
// the delivery phase and cannot be anything else: the caller is holding a
// delivery response open, so the phase has not ended while this is looping.
func requireDoorRefuses(t *testing.T, addr string, release chan struct{}, when string) {
	t.Helper()

	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
		if err != nil {
			return
		}
		_ = conn.Close()
		time.Sleep(10 * time.Millisecond)
	}
	if release != nil {
		close(release)
	}
	t.Fatalf("the contribution door on %s still accepts connections %s", addr, when)
}

// safeBuffer is a log sink a test goroutine may read while a door's goroutine
// is writing to it.
type safeBuffer struct {
	mu    sync.Mutex
	lines bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lines.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.lines.String()
}
