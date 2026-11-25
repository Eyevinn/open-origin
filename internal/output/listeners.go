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
	"sync"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
)

// ErrDrainDeadline reports that graceful shutdown ran out of time with
// connections still open. NFR-13 asks for a deadline-bounded drain, and the
// distinction between "everything finished" and "time ran out" is the whole
// value of the deadline — a process that exits the same way in both cases has
// told an operator nothing.
var ErrDrainDeadline = errors.New("output: drain deadline expired with requests still in flight")

// Listeners is the bound set: a public delivery listener, a control listener,
// and the contribution doors the document declared — each with its own handler
// or accept loop and its own timeouts.
//
// SEC-1 ("/metrics is never on the public port") is enforced here by
// construction rather than by convention. Bind takes one handler per listener
// and gives each server exactly that one; there is no router any two of them
// share and no method that registers a route on "the server", so putting a
// control route on the public port requires passing it as the public handler —
// which is a visible act at the composition root, not a one-line mistake inside
// a handler package.
//
// At M0 the public handler has no routes at all. Binding it anyway is what makes
// the negative test possible from the first commit, and it means operators'
// probes, deployment manifests, and CDN origin configuration work unchanged when
// delivery routes arrive.
//
// The contribution doors are the node-level ingest listeners listeners.rtmp and
// listeners.cmafIngest declare (m3-contribution AD-4). They are bound here
// because the socket and its TLS termination are this package's; what answers on
// them is internal/ingest's, and the composition root is what connects the two.
// A node whose document declares none has none, and every rule below then reads
// exactly as it did when this was a pair. What is *not* the same as the pair is
// the failure coupling: see Serve.
type Listeners struct {
	public  *boundServer
	control *boundServer

	// ingest holds the contribution doors in the order Bind was given them,
	// which is the order the start line reports them in. Nothing observes the
	// order of the binds themselves (see Bind); it is kept so that a start line
	// reads the same way twice.
	ingest []*boundServer

	// logger is how a contribution door's mid-run death is reported. The pair
	// has no use for it — a failure there is returned from Serve, which is the
	// caller's to log — but a door's failure is returned to nobody on purpose
	// (see Serve), and a failure nobody can read is not a rule, it is a silence.
	logger *slog.Logger
}

type boundServer struct {
	name     string
	server   *http.Server
	listener net.Listener

	// socket is listener's TCP socket under any termination, and key what it
	// is passed under to a process taking this node over (Sockets).
	socket net.Listener
	key    string

	// accept is the non-HTTP shape of a contribution door: eRTMP speaks its own
	// protocol over TCP, so there is no http.Server to hand the socket to and
	// internal/ingest supplies the loop instead. At most one of server and
	// accept is set, and on a door for a transport this build has registered
	// nothing for neither of them is — which is bound anyway, deliberately
	// (see IngestDoor).
	accept AcceptLoop

	// stopTLS ends the certificate maintenance behind an ACME listener, and is
	// nil for the two configurations that have none. A renewal loop that
	// outlives its listener would go on asking a CA for a certificate nothing
	// can serve, which is a rate limit spent on a socket that is closed.
	stopTLS func()

	// draining closes when drain begins, and every request on this listener
	// carries it (drainingOf). It is nil on a door, which is closed, not drained.
	draining chan struct{}
}

// drainingKey carries a listener's draining channel in its requests' contexts.
type drainingKey struct{}

// drainingOf is the channel that closes when the listener serving ctx's request
// begins its drain, and nil (never closing) outside one. A handler that waits
// on its own clock selects on it to end the wait when the drain begins
// (holdEndRefusal, #1932): http.Server.Shutdown waits for active handlers and
// leaves their contexts alone.
func drainingOf(ctx context.Context) <-chan struct{} {
	draining, _ := ctx.Value(drainingKey{}).(chan struct{})
	return draining
}

func (s *boundServer) stopTermination() {
	if s.stopTLS != nil {
		s.stopTLS()
	}
}

// served reports whether anything answers on this listener. The pair always
// does; a declared door with no registered transport does not, and the
// difference is one goroutine Serve does not start.
func (s *boundServer) served() bool { return s.server != nil || s.accept != nil }

// AcceptLoop is the engine of a contribution door that is not HTTP. It is
// handed the listener this package bound — already wrapped in its termination,
// so a loop sees a plain net.Listener whether the document asked for RTMPS or
// not — and owns every connection it accepts, including the orderly end of
// each.
//
// It must return once that listener is closed, which is how the drain and Serve
// stop it: a loop returning net.ErrClosed, or nil, has been stopped on purpose
// and is not a failure. Anything else it returns is reported as one.
//
// It is a function rather than an interface because internal/ingest has nothing
// else to say at this seam — one socket in, sessions out — and because the type
// a registry hands over should be the smallest thing that can be registered.
type AcceptLoop func(net.Listener) error

// IngestDoor is one node-level contribution listener: the port a routed
// contribution connection arrives at, saying which channel and input it is for
// once it is inside (m3-contribution AD-4). listeners.cmafIngest is the HTTP
// shape — one handler, the termination for free — and listeners.rtmp is the TCP
// shape, one accept loop.
//
// Either engine may be nil, and both nil is what this epic ships: a document may
// declare a door for a transport no constructor has registered for, and such a
// door is bound anyway. Binding it is what makes a port conflict a startup
// failure rather than a surprise arriving with the first encoder, and what lets
// an operator see in the start line that the door they configured is the one
// that is not answering; what tells them *why* is the composition root, which
// logs once per door that no transport has registered for it.
//
// Serving nothing on the bound port is deliberate rather than lazy. An
// http.Server built with a nil Handler serves http.DefaultServeMux — a route set
// this package does not control and whose contents are a function of what the
// binary imports — and SEC-1's whole argument is that no listener here gets one
// of those. So an engineless door gets no server, not a server with no handler.
type IngestDoor struct {
	// Name is what the bind error, the start line and the logs call this door.
	// It is the document's field name — "rtmp", "cmafIngest" — rather than the
	// transport's, because the operator reading the failure wrote the field.
	Name string

	// Listener is this door's own host, port, timeouts and tls block. It is
	// separate from the pair's so that SEC-1's separation is structural: a
	// contribution door can be bound to an interface neither delivery nor the
	// control plane is reachable on.
	Listener config.ListenerConfig

	// Handler serves the door over HTTP; Accept serves it over its own
	// protocol. At most one is set. A door carrying both is refused at Bind
	// rather than resolved by precedence, because which one wins is not
	// something a composition root should have to know.
	Handler http.Handler
	Accept  AcceptLoop
}

func (d IngestDoor) validate() error {
	switch {
	case d.Name == "":
		return errors.New("output: a contribution door was passed to Bind with no name")
	case d.Name == "public" || d.Name == "control":
		return fmt.Errorf("output: a contribution door is named %q, which is one of the pair's "+
			"names; every error and log line in this package names a listener", d.Name)
	case d.Handler != nil && d.Accept != nil:
		return fmt.Errorf("output: the %s door carries both an HTTP handler and an accept loop; "+
			"a door has one engine", d.Name)
	}
	return nil
}

// Bind binds every listener and returns before serving, so a caller — or a
// test — knows the ports are taken and can read the resolved addresses. A port
// conflict is therefore a startup failure rather than a surprise arriving
// milliseconds into the run, and that holds for a contribution door as much as
// for the pair: a door that fails to bind fails the start.
//
// They may be bound in any order. Nothing observes a port in between: a bound
// socket accepts from the moment Listen returns, so all of them are equally
// reachable and equally unanswered until Serve, and which one got there first
// is not a fact anybody outside this function can read.
//
// What is not arbitrary is that a Bind returning an error holds no port at all.
// A port held by a process that is not running looks like a running node to
// anything that probes it, and the node a supervisor starts in its place cannot
// have it — so the unwind releases exactly what the calls above it acquired.
// That is why the unwind reads a list rather than naming the listeners: with a
// fixed pair, naming both was the same thing; with a set the document decides
// the size of, a named unwind is one that stops covering the set the moment a
// member is added. Keeping the invariant is the requirement, keeping any
// particular order is not.
//
// TestAFailedBindHoldsNeitherPort therefore asserts it from every direction, on
// ports it chose rather than ephemeral ones, so that the assertion cannot slide
// off the live path when the order moves — which is what the test it replaced
// did, by its own admission, from the day it was written.
func Bind(o BindOptions) (*Listeners, error) {
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	// Before any port is taken, so a set a composition root mis-assembled costs
	// nothing to refuse.
	for _, door := range o.Ingest {
		if err := door.validate(); err != nil {
			return nil, err
		}
	}
	// One registration for every listener, made here because MustRegister
	// panics on a duplicate family and bind runs once per listener — and made
	// only for a node that terminates something, so a plaintext node's /metrics
	// is what it always was. See monitor.TLS.
	var series *monitor.TLS
	if o.Metrics != nil && o.terminates() {
		series = o.Metrics.RegisterTLS()
	}

	listeners := &Listeners{logger: logger}
	var bound []*boundServer
	unwind := func() {
		for _, s := range bound {
			_ = s.listener.Close()
			s.stopTermination()
		}
	}

	controlServer, err := bind("control", o.Listeners.Control, o.Control, o.Inherited, logger, series)
	if err != nil {
		return nil, err
	}
	bound = append(bound, controlServer)

	publicServer, err := bind("public", o.Listeners.Public, o.Public, o.Inherited, logger, series)
	if err != nil {
		// The control listener is already holding a port; releasing it keeps a
		// failed start from looking like a running node to anything that probes.
		unwind()
		return nil, err
	}
	bound = append(bound, publicServer)

	// The doors are last, so a node that declares none binds exactly what it
	// always did.
	for _, door := range o.Ingest {
		server, err := bindDoor(door, o.Inherited, logger, series)
		if err != nil {
			unwind()
			return nil, err
		}
		bound = append(bound, server)
		listeners.ingest = append(listeners.ingest, server)
	}
	listeners.public, listeners.control = publicServer, controlServer
	return listeners, nil
}

// BindOptions is what Bind binds. The handlers are fields rather than positional
// arguments for NewOrigin's reason — a composition root that hands the wrong one
// to the wrong listener should have to misspell a name — and SEC-1 is unchanged
// by the shape: there is still one handler per server and no router they share.
//
// Metrics and Logger are both optional and both mean "no". Nil Metrics is a
// node that exports no TLS series, which is what a test fixture wants; nil
// Logger discards, which is what the same fixture wants of certmagic's
// outcomes — and what a node with a contribution door should not pass, because
// a door's death is reported through it and nowhere else (see Serve).
type BindOptions struct {
	Listeners config.ListenersConfig
	Control   http.Handler
	Public    http.Handler

	// Ingest are the contribution doors, and they are a slice of a type of this
	// package's rather than a second config struct on purpose: the *shape* of
	// listeners.rtmp and listeners.cmafIngest belongs to internal/config, and
	// which of its fields becomes a door — with which engine — is the
	// composition root's reading of the document. This package needs an
	// address, an engine and a name.
	Ingest []IngestDoor

	Metrics *monitor.Metrics
	Logger  *slog.Logger

	// Inherited is the socket a node this one took over passed under a key
	// (SocketKey), which a listener takes in place of binding (ADR-0017, #2263);
	// nil, or a nil file, binds.
	Inherited func(key string) *os.File
}

// SocketKey is what the listener name binds on address is passed under: the
// name too, so two listeners the document puts on port 0 keep a key each.
func SocketKey(name, address string) string { return name + " tcp://" + address }

// terminates reports whether any listener in this set has a tls block. It is
// what decides whether the TLS series is registered at all, and a door counts:
// an RTMPS or HTTPS contribution door terminates as much as the pair does, so a
// node whose only tls block is on a door would otherwise serve a certificate
// whose expiry nothing reports.
func (o BindOptions) terminates() bool {
	if o.Listeners.Public.TLS != nil || o.Listeners.Control.TLS != nil {
		return true
	}
	for _, door := range o.Ingest {
		if door.Listener.TLS != nil {
			return true
		}
	}
	return false
}

func bind(name string, cfg config.ListenerConfig, handler http.Handler, inherited func(string) *os.File,
	logger *slog.Logger, series *monitor.TLS) (*boundServer, error) {
	socket, err := tcpSocket(name, cfg, inherited)
	if err != nil {
		return nil, err
	}
	listener, termination, stopTLS, err := listen(name, socket, cfg, logger, series)
	if err != nil {
		return nil, err
	}
	server := httpServer(handler, termination, cfg)
	draining := make(chan struct{})
	server.BaseContext = func(net.Listener) context.Context {
		return context.WithValue(context.Background(), drainingKey{}, draining)
	}
	return &boundServer{
		name:     name,
		listener: listener,
		socket:   socket,
		key:      SocketKey(name, cfg.Address()),
		stopTLS:  stopTLS,
		server:   server,
		draining: draining,
	}, nil
}

// bindDoor binds a contribution door through the same listen as the pair — the
// same net.Listen, the same tls.NewListener wrap, the same release-the-port-on-
// a-certificate-this-process-cannot-load rule — and differs from bind in one
// thing: what answers. An HTTP door gets the http.Server the pair gets, a TCP
// door gets its accept loop and no server at all, and a door with neither gets
// a bound socket and nothing, which is what "declared, not built" looks like
// from outside the process.
func bindDoor(door IngestDoor, inherited func(string) *os.File, logger *slog.Logger,
	series *monitor.TLS) (*boundServer, error) {
	socket, err := tcpSocket(door.Name, door.Listener, inherited)
	if err != nil {
		return nil, err
	}
	listener, termination, stopTLS, err := listen(door.Name, socket, door.Listener, logger, series)
	if err != nil {
		return nil, err
	}
	server := &boundServer{
		name:     door.Name,
		listener: listener,
		socket:   socket,
		key:      SocketKey(door.Name, door.Listener.Address()),
		stopTLS:  stopTLS,
		accept:   door.Accept,
	}
	if door.Handler != nil {
		server.server = httpServer(door.Handler, termination, door.Listener)
	}
	return server, nil
}

// listen is what every listener in this package has in common: the socket, the
// termination wrapped around it, and the rule that a failure between the two
// gives the port back.
//
// MON-8. A listener with no tls block is the first line and nothing else:
// terminationConfig returns a nil *tls.Config, the wrap below does not happen,
// and http.Server gets the nil TLSConfig it has always had. That is mode (a) —
// plaintext behind a CDN or a load balancer that terminates — and it is the
// common deployment rather than a degraded one.
//
// A certificate this process cannot load releases the port before returning,
// for Bind's reason: a failed start that holds a port looks like a running node
// to anything that probes it.
func listen(name string, listener net.Listener, cfg config.ListenerConfig, logger *slog.Logger,
	series *monitor.TLS) (net.Listener, *tls.Config, func(), error) {
	termination, stopTLS, err := terminationConfig(name, cfg.TLS, logger, series)
	if err != nil {
		_ = listener.Close()
		return nil, nil, nil, err
	}
	if termination != nil {
		// The wrapper is what boundServer.listener holds, and every reader of
		// that field needs it to be: the unwind in Bind closes it,
		// PublicAddr/ControlAddr/IngestAddrs read Addr() through it, and serve
		// hands it to http.Server.Serve or to an accept loop. tls.Listener
		// forwards Addr and Close to the listener above, so storing the wrapper
		// keeps all of them right and keeps the unwind one line.
		listener = tls.NewListener(listener, termination)
	}
	return listener, termination, stopTLS, nil
}

// tcpSocket is a listener's socket: the one a node this one took over passed
// for its address, or one bound now.
func tcpSocket(name string, cfg config.ListenerConfig, inherited func(string) *os.File) (net.Listener, error) {
	if inherited != nil {
		if file := inherited(SocketKey(name, cfg.Address())); file != nil {
			defer func() { _ = file.Close() }()
			listener, err := net.FileListener(file)
			if err != nil {
				return nil, fmt.Errorf("output: taking the passed %s listener on %s: %w", name, cfg.Address(), err)
			}
			return listener, nil
		}
	}
	listener, err := net.Listen("tcp", cfg.Address())
	if err != nil {
		return nil, fmt.Errorf("output: binding the %s listener on %s: %w", name, cfg.Address(), err)
	}
	return listener, nil
}

func httpServer(handler http.Handler, termination *tls.Config, cfg config.ListenerConfig) *http.Server {
	return &http.Server{
		Handler:           handler,
		TLSConfig:         termination,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout.Duration(),
		ReadTimeout:       cfg.ReadTimeout.Duration(),
		WriteTimeout:      cfg.WriteTimeout.Duration(),
		IdleTimeout:       cfg.IdleTimeout.Duration(),
	}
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
		// at this point in a start: cmd/open-origin installs its signal handling
		// after Bind returns. acmeObtainTimeout is what bounds it.
		return acmeTermination(context.Background(), name, cfg, logger, series)
	case cfg.Mode != config.TLSModeStatic:
		// config.Load refuses every other mode, so reaching here means a
		// hand-built ListenerConfig. Refusing is the only safe answer: the
		// alternative is a node that was asked for TLS and serves plaintext.
		return nil, nil, fmt.Errorf("output: the %s listener asks for tls mode %q, which this build does not terminate",
			name, cfg.Mode)
	}
	// Read once, here, at bind — never per connection — by the function a
	// running node checks every later generation's pair with (#641).
	pair, err := StaticKeyPair("listeners."+name+".tls", cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("output: the %s listener: %w", name, err)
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

// Sockets is every listener's TCP socket by SocketKey, each a duplicate the
// caller closes, for the process taking this node over (ADR-0017, #2263). A
// socket closed since it was bound is left out.
func (l *Listeners) Sockets() map[string]*os.File {
	files := map[string]*os.File{}
	for _, s := range append([]*boundServer{l.control, l.public}, l.ingest...) {
		socket, ok := s.socket.(interface{ File() (*os.File, error) })
		if !ok {
			continue
		}
		if file, err := socket.File(); err == nil {
			files[s.key] = file
		}
	}
	return files
}

// PublicAddr and ControlAddr report the addresses actually bound, which is not
// always the configured one: port 0 asks the kernel to choose.
func (l *Listeners) PublicAddr() string  { return l.public.listener.Addr().String() }
func (l *Listeners) ControlAddr() string { return l.control.listener.Addr().String() }

// IngestAddr is one contribution door's name and the address it actually took.
type IngestAddr struct {
	Name string
	Addr string
}

// IngestAddrs reports the contribution doors in bind order, and is empty on a
// node whose document declared none. It is an ordered slice rather than a map
// because the start line it feeds should read the same way twice.
func (l *Listeners) IngestAddrs() []IngestAddr {
	addrs := make([]IngestAddr, 0, len(l.ingest))
	for _, s := range l.ingest {
		addrs = append(addrs, IngestAddr{Name: s.name, Addr: s.listener.Addr().String()})
	}
	return addrs
}

// Serve serves every listener until Shutdown is called or one of the pair
// fails.
//
// A failure on either of the pair brings the other down: a node serving control
// endpoints but not delivery, or the reverse, is a half-running node that
// monitoring would report as healthy.
//
// A contribution door is the opposite rule, and NFR-4 is why. A door that dies
// mid-run is logged and left dead; delivery and the control plane go on
// running. A door is a way *in*, not half of the node — the segments already
// made are still worth serving and the control plane is still worth answering —
// so a node is better off with a dead door than dead with it. The failure is
// reported through the logger rather than returned because there is nobody to
// return it to: Serve returns when the pair stops, and a door's death is not
// that. A door that fails to *bind* does fail the start, like the pair: a port
// that was configured and is not held is a misconfiguration an operator should
// meet at startup rather than discover later (Bind).
//
// The two of the pair may be started in either order, and this one is arbitrary
// rather than merely undocumented. It is tempting to read
// []*boundServer{l.control, l.public} as the drain's order mirrored — the
// control plane bracketing delivery at both ends of the process — but it is
// not, and reading it that way puts weight on a line that cannot carry any.
// Nothing comes up here: Bind already took every port, and a bound socket
// accepts whether or not anything has called Serve on it, so the goroutine that
// loses the race does not refuse a request, it answers one the kernel queued
// for it a few microseconds earlier. There is no window in which one listener is
// reachable and another is not, which is exactly what a start order would have
// to produce to be worth preserving. Shutdown is the opposite case — closing a
// listener really does stop it accepting, so there the order is the whole point
// (see DrainDelivery). TestBothPortsAnswerRequestsMadeBeforeServeWasCalled is
// what makes that checkable rather than merely plausible.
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
	doors := l.serveIngest()

	first := <-stopped
	if first != nil {
		// Bring the other one down too, without waiting on in-flight requests:
		// this is a failure path, not a drain.
		_ = l.close()
	}
	second := <-stopped
	// Whatever stopped the pair stops the doors: a node that has stopped
	// delivering must not go on admitting contribution. On the drain's path they
	// are closed already (CloseIngest), and closing a closed door is all the
	// second call costs.
	_ = l.closeIngest()
	doors.Wait()
	return errors.Join(first, second)
}

// serveIngest starts every door that has an engine and returns the group to
// wait on. A door's error is logged and goes no further, which is the whole of
// the rule Serve states: there is no path by which a contribution door reaches
// the two receives up there.
func (l *Listeners) serveIngest() *sync.WaitGroup {
	var running sync.WaitGroup
	for _, s := range l.ingest {
		if !s.served() {
			continue
		}
		running.Add(1)
		go func() {
			defer running.Done()
			if err := s.serve(); err != nil {
				l.logger.Error("a contribution door stopped; delivery and the control plane are "+
					"unaffected (NFR-4)", "door", s.name, "error", err)
			}
		}()
	}
	return &running
}

func (s *boundServer) serve() error {
	if s.accept != nil {
		err := s.accept(s.listener)
		if err == nil || errors.Is(err, net.ErrClosed) {
			// Closing the listener is how the drain stops an accept loop, so
			// net.ErrClosed is this shape's ErrServerClosed: a deliberate stop
			// rather than a failure.
			return nil
		}
		return fmt.Errorf("output: the %s door's accept loop stopped: %w", s.name, err)
	}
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
// drain has four phases rather than two:
//
//	readiness fails       the contribution doors refuse new sessions
//	  -> DrainDelivery    the responses already going out finish
//	  -> channels stop    the segment being produced finishes, on the feeds
//	                      the doors kept
//	  -> CloseIngest      the contribution doors close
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
// Reordering them breaks nothing loudly — the drain still finishes, the
// process still exits zero, and the only casualty is anyone's ability to see it
// happen — which is why TestTheControlPlaneOutlivesDeliveryDuringADrain exists
// to make the swap fail, and why supervision.drain in cmd/open-origin is the one
// place that names the order.
//
// A contribution door refuses new sessions from the start of the drain and is
// closed after the channel phase (NFR-13, SM3, #1724). Neither half of that is
// arbitrary. The refusal is internal/ingest's, each door's Drain answering
// `draining`, because a door still accepting would admit a new encoder to a
// node that is leaving. The close comes after the channels stop, because a
// door closed earlier would cut the feed the position each channel is still
// writing is made from. Closed rather than drained, because a contribution
// session has no end of its own — a CMAF-Ingest POST is one request for the
// life of the channel, and an eRTMP connection the same — so a door that
// waited for its sessions would spend the whole of the node's one deadline. A
// channel's stop ends its sessions instead, and CloseIngest drops what is left
// and spends none of the deadline, so a door never returns ErrDrainDeadline
// (NFR-4, the same isolation Serve states for a door that dies).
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

// CloseIngest closes every contribution door and drops what it had open. See
// DrainDelivery: it runs after the channel phase and before DrainControl.
func (l *Listeners) CloseIngest() error { return l.closeIngest() }

// DrainControl drains the control listener. See DrainDelivery: it is the last
// of the drain's phases, and calling it earlier is the one reordering
// that costs an operator something.
func (l *Listeners) DrainControl(ctx context.Context) error { return l.control.drain(ctx) }

func (s *boundServer) drain(ctx context.Context) error {
	// This listener is going away, so what renews its certificate goes with it.
	defer s.stopTermination()

	// Before Shutdown, which waits on them: a held past-end refusal is answered
	// its 404 now, not at To + 3·d (#1932).
	close(s.draining)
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
		// One deadline is spent by three of the four phases, so more than one of them can
		// come back holding this error, and the phase field names the first —
		// which leaves "did the others overrun too, or did they merely have no
		// time left" a question only the joined errors can answer.
		return errors.Join(fmt.Errorf("the %s listener: %w", s.name, ErrDrainDeadline), s.server.Close())
	}
	return fmt.Errorf("output: draining the %s listener: %w", s.name, err)
}

// close drops every listener immediately, in-flight requests and all.
func (l *Listeners) close() error {
	l.public.stopTermination()
	l.control.stopTermination()
	return errors.Join(l.public.server.Close(), l.control.server.Close(), l.closeIngest())
}

// closeIngest stops every contribution door accepting and drops what it had
// open, spending none of any deadline (see DrainDelivery). It is called twice on
// every path that drains — once by CloseIngest after the channel phase and once
// by Serve on its way out — so it is idempotent: a door closed already is a net.ErrClosed this
// ignores rather than an error to report.
func (l *Listeners) closeIngest() error {
	var errs []error
	for _, s := range l.ingest {
		s.stopTermination()
		if s.server != nil {
			// http.Server.Close drops the connections as well as the listener,
			// which is what "closed rather than drained" means for the HTTP
			// shape.
			errs = append(errs, s.server.Close())
		}
		// And the socket itself, whatever the shape: an accept loop's door has
		// no server to close it, and an HTTP door that Serve never reached is
		// not among the listeners its server knows about — which is the case
		// every fixture that binds without serving is in. A door already closed
		// is the net.ErrClosed this ignores.
		if err := s.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
