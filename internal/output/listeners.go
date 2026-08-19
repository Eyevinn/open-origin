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

// Shutdown stops accepting connections and waits for in-flight requests to
// finish, bounded by ctx's deadline (NFR-13). It returns ErrDrainDeadline when
// the deadline expired first, so the caller can log the two outcomes apart.
//
// Readiness must already be failing when this is called: the ordering — fail
// readiness, then drain — is what lets a load balancer stop sending work before
// the process stops accepting it.
func (l *Listeners) Shutdown(ctx context.Context) error {
	// Both are shut down even if the first one overruns: a listener left
	// accepting connections after a drain is worse than a slow exit.
	publicErr := l.public.server.Shutdown(ctx)
	controlErr := l.control.server.Shutdown(ctx)

	err := errors.Join(publicErr, controlErr)
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) {
		// Force the sockets closed; Shutdown left them alive when it gave up.
		return errors.Join(ErrDrainDeadline, l.close())
	}
	return fmt.Errorf("output: draining the listeners: %w", err)
}

// close drops both listeners immediately, in-flight requests and all.
func (l *Listeners) close() error {
	return errors.Join(l.public.server.Close(), l.control.server.Close())
}
