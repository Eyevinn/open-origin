package output

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/Eyevinn/fluxpackr/internal/config"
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
func Bind(cfg config.ListenersConfig, control, public http.Handler) (*Listeners, error) {
	controlServer, err := bind("control", cfg.Control, control)
	if err != nil {
		return nil, err
	}
	publicServer, err := bind("public", cfg.Public, public)
	if err != nil {
		// The control listener is already holding a port; releasing it keeps a
		// failed start from looking like a running node to anything that probes.
		_ = controlServer.listener.Close()
		return nil, err
	}
	return &Listeners{public: publicServer, control: controlServer}, nil
}

func bind(name string, cfg config.ListenerConfig, handler http.Handler) (*boundServer, error) {
	listener, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		return nil, fmt.Errorf("output: binding the %s listener on %s: %w", name, cfg.Address(), err)
	}
	return &boundServer{
		name:     name,
		listener: listener,
		server: &http.Server{
			Handler:           handler,
			ReadHeaderTimeout: cfg.ReadHeaderTimeout.Duration(),
			ReadTimeout:       cfg.ReadTimeout.Duration(),
			WriteTimeout:      cfg.WriteTimeout.Duration(),
			IdleTimeout:       cfg.IdleTimeout.Duration(),
		},
	}, nil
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
	return errors.Join(l.public.server.Close(), l.control.server.Close())
}
