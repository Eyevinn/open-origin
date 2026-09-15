package output

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
)

// ErrDrainDeadline reports that graceful shutdown ran out of time with
// connections still open. NFR-13 asks for a deadline-bounded drain, and the
// distinction between "everything finished" and "time ran out" is the whole
// value of the deadline — a process that exits the same way in both cases has
// told an operator nothing.
var ErrDrainDeadline = errors.New("output: drain deadline expired with requests still in flight")

// Listeners is the bound pair: a public delivery listener and a control
// listener, each with its own handler and its own timeouts.
//
// SEC-1 ("/metrics is never on the public port") is enforced here by
// construction rather than by convention. Bind takes two handlers and gives each
// server exactly one; there is no router both of them share and no method that
// registers a route on "the server", so putting a control route on the public
// port requires passing it as the public handler — which is a visible act at the
// composition root, not a one-line mistake inside a handler package.
//
// At M0 the public handler has no routes at all. Binding it anyway is what makes
// the negative test possible from the first commit, and it means operators'
// probes, deployment manifests, and CDN origin configuration work unchanged when
// delivery routes arrive.
type Listeners struct {
	public  *boundServer
	control *boundServer
}

type boundServer struct {
	name     string
	server   *http.Server
	listener net.Listener

	// stopTLS ends the certificate maintenance behind an ACME listener, and is
	// nil for the two configurations that have none. A renewal loop that
	// outlives its listener would go on asking a CA for a certificate nothing
	// can serve, which is a rate limit spent on a socket that is closed.
	stopTLS func()
}

func (s *boundServer) stopTermination() {
	if s.stopTLS != nil {
		s.stopTLS()
	}
}

// Bind binds both listeners and returns before serving, so a caller — or a
// test — knows the ports are taken and can read the resolved addresses. A port
// conflict is therefore a startup failure rather than a surprise arriving
// milliseconds into the run.
//
// The two may be bound in either order. Nothing observes a port in between: a
// bound socket accepts from the moment Listen returns, so both are equally
// reachable and equally unanswered until Serve, and which one got there first
// is not a fact anybody outside this function can read.
//
// What is not arbitrary is that a Bind returning an error holds no port at all.
// A port held by a process that is not running looks like a running node to
// anything that probes it, and the node a supervisor starts in its place cannot
// have it — so the unwind releases exactly what the calls above it acquired,
// which makes it the one piece of this function that has to be read together
// with the order rather than beside it. Swapping the binds means swapping which
// listener the unwind closes; keeping the invariant is the requirement, keeping
// the order is not.
//
// TestAFailedBindHoldsNeitherPort therefore asserts it from both directions, on
// a port it chose rather than an ephemeral one, so that the assertion cannot
// slide off the live path when the order moves — which is what the test it
// replaced did, by its own admission, from the day it was written.
func Bind(o BindOptions) (*Listeners, error) {
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// One registration for both listeners, made here because MustRegister
	// panics on a duplicate family and bind runs twice — and made only for a
	// node that terminates something, so a plaintext node's /metrics is what it
	// always was. See monitor.TLS.
	var series *monitor.TLS
	if o.Metrics != nil && (o.Listeners.Public.TLS != nil || o.Listeners.Control.TLS != nil) {
		series = o.Metrics.RegisterTLS()
	}

	controlServer, err := bind("control", o.Listeners.Control, o.Control, logger, series)
	if err != nil {
		return nil, err
	}
	publicServer, err := bind("public", o.Listeners.Public, o.Public, logger, series)
	if err != nil {
		// The control listener is already holding a port; releasing it keeps a
		// failed start from looking like a running node to anything that probes.
		_ = controlServer.listener.Close()
		controlServer.stopTermination()
		return nil, err
	}
	return &Listeners{public: publicServer, control: controlServer}, nil
}

// BindOptions is what Bind binds. The two handlers are fields rather than
// positional arguments for NewOrigin's reason — a composition root that hands
// the wrong one to the wrong listener should have to misspell a name — and
// SEC-1 is unchanged by the shape: there is still one handler per server and no
// router they share.
//
// Metrics and Logger are both optional and both mean "no". Nil Metrics is a
// node that exports no TLS series, which is what a test fixture wants; nil
// Logger discards, which is what the same fixture wants of certmagic's
// outcomes.
type BindOptions struct {
	Listeners config.ListenersConfig
	Control   http.Handler
	Public    http.Handler
	Metrics   *monitor.Metrics
	Logger    *slog.Logger
}

func bind(name string, cfg config.ListenerConfig, handler http.Handler,
	logger *slog.Logger, series *monitor.TLS) (*boundServer, error) {
	listener, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		return nil, fmt.Errorf("output: binding the %s listener on %s: %w", name, cfg.Address(), err)
	}
	// MON-8. A listener with no tls block is the line above and nothing else:
	// terminationConfig returns a nil *tls.Config, the wrap below does not
	// happen, and http.Server gets the nil TLSConfig it has always had. That is
	// mode (a) — plaintext behind a CDN or a load balancer that terminates —
	// and it is the common deployment rather than a degraded one.
	//
	// A certificate this process cannot load releases the port before
	// returning, for Bind's reason: a failed start that holds a port looks like
	// a running node to anything that probes it.
	termination, stopTLS, err := terminationConfig(name, cfg.TLS, logger, series)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	if termination != nil {
		// The wrapper is what boundServer.listener holds, and all three readers
		// of that field need it to be: the unwind in Bind closes it,
		// PublicAddr/ControlAddr read Addr() through it, and serve hands it to
		// Serve. tls.Listener forwards Addr and Close to the listener above, so
		// storing the wrapper keeps all three right and keeps the unwind one
		// line.
		listener = tls.NewListener(listener, termination)
	}
	return &boundServer{
		name:     name,
		listener: listener,
		stopTLS:  stopTLS,
		server: &http.Server{
			Handler:           handler,
			TLSConfig:         termination,
			ReadHeaderTimeout: cfg.ReadHeaderTimeout.Duration(),
			ReadTimeout:       cfg.ReadTimeout.Duration(),
			WriteTimeout:      cfg.WriteTimeout.Duration(),
			IdleTimeout:       cfg.IdleTimeout.Duration(),
		},
	}, nil
}

// terminationConfig is the one *tls.Config a static listener terminates with,
// and nil for a listener that speaks plaintext. The same value goes to
// tls.NewListener and to http.Server.TLSConfig, and NextProtos is what makes
// that pair safe rather than merely tidy.
//
// http.Server.Serve — which is what boundServer.serve calls — decides whether
// to configure HTTP/2 in shouldConfigureHTTP2ForServe, and the rule is the
// inverse of what it looks like: a *nil* TLSConfig configures HTTP/2 (the Go
// 1.6 compatibility case, written for exactly the tls.NewListener arrangement
// above), while a non-nil one configures it only if it lists "h2" in
// NextProtos. So handing the server the configuration it is terminating with —
// which it needs, and which is the point of storing it — is the step that makes
// NextProtos load-bearing: leave it out and this listener handshakes, serves,
// passes every test that looks at the certificate, and silently drops the
// HTTP/2 it would have had with no TLSConfig at all. The hermetic test
// therefore asserts the protocol that was negotiated and not the handshake
// alone.
//
// MinVersion is stated for MON-8's "minimum TLS version defined" half. It is
// also the standard library's own server default today, which is exactly why
// writing it down is worth a line: a default is a decision nobody made.
//
// The second return is what stops the certificate maintenance an acme listener
// starts, and is nil for the other two: plaintext and a static pair have
// nothing running behind them.
func terminationConfig(name string, cfg *config.TLSConfig, logger *slog.Logger,
	series *monitor.TLS) (*tls.Config, func(), error) {

	switch {
	case cfg == nil:
		return nil, nil, nil
	case cfg.Mode == config.TLSModeACME:
		// Background, because the composition root has no context to hand down
		// at this point in a start: cmd/fluxpackr installs its signal handling
		// after Bind returns. acmeObtainTimeout is what bounds it.
		return acmeTermination(context.Background(), name, cfg, logger, series)
	case cfg.Mode != config.TLSModeStatic:
		// config.Load refuses every other mode, so reaching here means a
		// hand-built ListenerConfig. Refusing is the only safe answer: the
		// alternative is a node that was asked for TLS and serves plaintext.
		return nil, nil, fmt.Errorf("output: the %s listener asks for tls mode %q, which this build does not terminate",
			name, cfg.Mode)
	}
	if cfg.KeyRef == nil {
		return nil, nil, fmt.Errorf("output: the %s listener asks for static tls with no key reference", name)
	}

	certPEM, err := os.ReadFile(cfg.Cert)
	if err != nil {
		return nil, nil, fmt.Errorf("output: reading the %s listener's certificate: %w", name, err)
	}
	keyPEM, err := readSecret(*cfg.KeyRef)
	if err != nil {
		return nil, nil, fmt.Errorf("output: reading the %s listener's private key: %w", name, err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		// x509KeyPair's errors describe the shape of the input and never quote
		// it, and the reference is named rather than the key (OPS-5, DRM-8).
		return nil, nil, fmt.Errorf("output: the %s listener's certificate %s and key %s are not a pair: %w",
			name, cfg.Cert, cfg.KeyRef, err)
	}
	// A static pair expires too, and the deployment that renews it is not this
	// process — which is exactly why the gauge is worth exporting here: A24
	// fires on a certificate nobody replaced, whoever was supposed to.
	series.Expires(name, pair.Leaf.NotAfter)
	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
	}, nil, nil
}

// readSecret resolves a config.SecretRef to the bytes it points at. A key is
// read once, here, at bind — never per connection — and no error it returns
// carries the value, only the reference.
func readSecret(ref config.SecretRef) ([]byte, error) {
	switch {
	case ref.Env != "":
		value, ok := os.LookupEnv(ref.Env)
		if !ok {
			return nil, fmt.Errorf("the reference %s names a variable this process's environment does not set", ref)
		}
		return []byte(value), nil
	case ref.File != "":
		raw, err := os.ReadFile(ref.File)
		if err != nil {
			// err carries the path, which is the reference; it cannot carry the
			// contents, which is the secret.
			return nil, fmt.Errorf("reading %s: %w", ref, err)
		}
		return raw, nil
	}
	return nil, fmt.Errorf("the reference is %s; config.Load should have refused this", ref)
}

// PublicAddr and ControlAddr report the addresses actually bound, which is not
// always the configured one: port 0 asks the kernel to choose.
func (l *Listeners) PublicAddr() string  { return l.public.listener.Addr().String() }
func (l *Listeners) ControlAddr() string { return l.control.listener.Addr().String() }

// Serve serves both listeners until Shutdown is called or one of them fails.
//
// A failure on either listener brings the other down: a node serving control
// endpoints but not delivery, or the reverse, is a half-running node that
// monitoring would report as healthy.
//
// The two may be started in either order, and this one is arbitrary rather than
// merely undocumented. It is tempting to read []*boundServer{l.control,
// l.public} as the drain's order mirrored — the control plane bracketing
// delivery at both ends of the process — but it is not, and reading it that way
// puts weight on a line that cannot carry any. Nothing comes up here: Bind
// already took both ports, and a bound socket accepts whether or not anything
// has called Serve on it, so the goroutine that loses the race does not refuse a
// request, it answers one the kernel queued for it a few microseconds earlier.
// There is no window in which one listener is reachable and the other is not,
// which is exactly what a start order would have to produce to be worth
// preserving. Shutdown is the opposite case — closing a listener really does
// stop it accepting, so there the order is the whole point (see DrainDelivery).
// TestBothPortsAnswerRequestsMadeBeforeServeWasCalled is what makes that
// checkable rather than merely plausible.
//
// The order does not interact with the failure path below either, and the
// reason is the standard library's rather than ours: close() shuts the
// http.Servers down and not merely their listeners, and a Serve entered after
// its server was closed returns ErrServerClosed instead of blocking on Accept.
// So the second receive below cannot hang on a goroutine that had not reached
// Serve yet when the first one failed, whichever of the two that was
// (TestOneListenerFailingStopsTheOther).
func (l *Listeners) Serve() error {
	stopped := make(chan error, 2)
	for _, s := range []*boundServer{l.control, l.public} {
		go func() { stopped <- s.serve() }()
	}

	first := <-stopped
	if first != nil {
		// Bring the other one down too, without waiting on in-flight requests:
		// this is a failure path, not a drain.
		_ = l.close()
	}
	second := <-stopped
	return errors.Join(first, second)
}

func (s *boundServer) serve() error {
	err := s.server.Serve(s.listener)
	if errors.Is(err, http.ErrServerClosed) {
		// An intentional shutdown is not a failure.
		return nil
	}
	return fmt.Errorf("output: the %s listener stopped: %w", s.name, err)
}

// DrainDelivery and DrainControl are NFR-13's drain, and they are two calls
// rather than one because something belongs between them.
//
// Each stops its own listener accepting and waits for the requests already in
// flight on it to finish, bounded by ctx's deadline. Each returns
// ErrDrainDeadline when the deadline expired first, so the caller can log the
// two outcomes apart — a process that exits the same way whether it finished or
// ran out of time has told an operator nothing.
//
// Readiness must already be failing when the first of them is called: the
// ordering — fail readiness, then drain — is what lets a load balancer stop
// sending work before the process stops accepting it.
//
// The order they are called in is a guarantee and not an accident, and the
// drain has three phases rather than two:
//
//	readiness fails
//	  -> DrainDelivery    the responses already going out finish
//	  -> channels stop    the segment being produced finishes
//	  -> DrainControl     last, so all of the above can be watched
//
// The control plane therefore outlives *everything*, not merely delivery.
// /readyz, /metrics and /api/streams keep answering for as long as there is a
// segment still going out and for as long as a channel is still finishing the
// position it was writing, which is now the interesting part of a drain rather
// than a detail of it. That window is the only one there is: a drain with
// nothing in flight is over in about five milliseconds, so a load balancer that
// polls readiness rather than subscribing to it is racing a node that has
// already gone. Hold one response and the same poll reads "draining" for the
// whole deadline instead (MON-14).
//
// Reordering the three breaks nothing loudly — the drain still finishes, the
// process still exits zero, and the only casualty is anyone's ability to see it
// happen — which is why TestTheControlPlaneOutlivesDeliveryDuringADrain exists
// to make the swap fail, and why supervision.drain in cmd/fluxpackr is the one
// place that names the order.
//
// ctx is one deadline for the node rather than one per phase, and that follows
// from the same order: a delivery drain that spends the whole deadline leaves
// the channels and the control shutdown none. That is the right priority —
// finishing what a live player is already reading matters more than the control
// plane's last few milliseconds — and the overrun costs no more than that
// listener's own sockets, because a phase that gives up closes what it gave up
// on and leaves the other listener alone. That last part is what keeps a
// delivery overrun from taking the control plane down early, which would lose
// the observability the order exists to buy.
func (l *Listeners) DrainDelivery(ctx context.Context) error { return l.public.drain(ctx) }

// DrainControl drains the control listener. See DrainDelivery: it is the last
// of the drain's three phases, and calling it earlier is the one reordering
// that costs an operator something.
func (l *Listeners) DrainControl(ctx context.Context) error { return l.control.drain(ctx) }

func (s *boundServer) drain(ctx context.Context) error {
	// This listener is going away, so what renews its certificate goes with it.
	defer s.stopTermination()

	err := s.server.Shutdown(ctx)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// Force this listener's sockets closed; Shutdown left them alive when it
		// gave up. A listener left accepting connections after a drain is worse
		// than a slow exit.
		//
		// The listener is named here and not only in the caller's phase field.
		// One deadline is spent by three phases, so more than one of them can
		// come back holding this error, and the phase field names the first —
		// which leaves "did the others overrun too, or did they merely have no
		// time left" a question only the joined errors can answer.
		return errors.Join(fmt.Errorf("the %s listener: %w", s.name, ErrDrainDeadline), s.server.Close())
	}
	return fmt.Errorf("output: draining the %s listener: %w", s.name, err)
}

// close drops both listeners immediately, in-flight requests and all.
func (l *Listeners) close() error {
	l.public.stopTermination()
	l.control.stopTermination()
	return errors.Join(l.public.server.Close(), l.control.server.Close())
}
