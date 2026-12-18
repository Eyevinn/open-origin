package output

import (
	"errors"
	"net"
	"os"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// The HTTP listeners' timeouts and bind host, from the document to the socket
// (#284). The config audit (#270) replaced each with its zero value, or bound
// every interface in place of the declared host, and every test stayed green:
// the fixtures above set these fields and nothing read them back.

// readHeaderTimeout is the Slowloris defence the schema calls a promise
// (listeners.cue): a client that opens a connection and never finishes its
// headers is closed at the listener's number. Without it net/http falls back to
// readTimeout, ten seconds in this fixture, and the read below outlives its own
// deadline instead.
func TestAClientThatNeverFinishesItsHeadersIsClosedAtReadHeaderTimeout(t *testing.T) {
	const header = 200 * time.Millisecond
	cfg := loopback(t)
	cfg.Public.ReadHeaderTimeout = config.Duration(header)
	cfg.Control.ReadHeaderTimeout = config.Duration(header)
	listeners, served := startWithDoors(t, cfg)
	defer stop(t, listeners, served)

	// The ceiling is the next timeout, not a number (#1433): the fallback arms
	// readTimeout after accept, so a close it makes is seen no sooner than
	// readTimeout after the dial began, and only readHeaderTimeout closes earlier.
	next := cfg.Public.ReadTimeout.Duration()
	if control := cfg.Control.ReadTimeout.Duration(); control != next {
		t.Fatalf("the fixture's readTimeouts differ (%s, %s); the ceiling below assumes one", next, control)
	}
	for name, addr := range map[string]string{"public": listeners.PublicAddr(), "control": listeners.ControlAddr()} {
		began := time.Now()
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("dialling the %s listener: %v", name, err)
		}
		if _, err := conn.Write([]byte("GET /healthz HTTP/1.1\r\nHost: open-origin\r\n")); err != nil {
			t.Fatalf("writing half a header to the %s listener: %v", name, err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
		_, err = conn.Read(make([]byte, 1))
		waited := time.Since(began)
		_ = conn.Close()
		if errors.Is(err, os.ErrDeadlineExceeded) || waited >= next {
			t.Errorf("the %s listener held a half-sent header for %s (%v); its readHeaderTimeout is %s",
				name, waited, err, header)
		}
	}
}

// All four timeouts reach the http.Server of every HTTP listener, read from a
// loaded document rather than a struct, with a value per field and per listener
// so that a copy dropped, zeroed or taken from a sibling each shows.
func TestEveryHTTPListenerServesWithTheDocumentsFourTimeouts(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
listeners: {
	public: {readHeaderTimeout: "1s", readTimeout: "2s", writeTimeout: "3s", idleTimeout: "4s"}
	control: {readHeaderTimeout: "5s", readTimeout: "6s", writeTimeout: "7s", idleTimeout: "8s"}
	cmafIngest: {host: "127.0.0.1", port: 8090, readHeaderTimeout: "9s", readTimeout: "10s", writeTimeout: "11s", idleTimeout: "12s", sourceIdleTimeout: "0s"}
}
`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	// The address is the kernel's, for loopback()'s reason; the timeouts are
	// the document's.
	listenersCfg := cfg.Listeners
	door := cfg.Listeners.CMAFIngest.ListenerConfig
	for _, l := range []*config.ListenerConfig{&listenersCfg.Public, &listenersCfg.Control, &door} {
		l.Host, l.Port = "127.0.0.1", 0
	}
	listeners, served := bindDoors(t, listenersCfg, controlRoutes(), controlRoutes(),
		IngestDoor{Name: "cmafIngest", Listener: door, Handler: doorRoutes()})
	defer stop(t, listeners, served)

	for i, s := range []*boundServer{listeners.public, listeners.control, listeners.ingest[0]} {
		base := time.Duration(4*i) * time.Second
		got := [4]time.Duration{s.server.ReadHeaderTimeout, s.server.ReadTimeout,
			s.server.WriteTimeout, s.server.IdleTimeout}
		want := [4]time.Duration{base + time.Second, base + 2*time.Second,
			base + 3*time.Second, base + 4*time.Second}
		if got != want {
			t.Errorf("the %s listener serves with readHeader/read/write/idle %v, want the document's %v",
				s.name, got, want)
		}
	}
}

// Every listener binds the host it declares and no other (SEC-1: the control
// plane's unauthenticated default is defensible only on loopback). The reported
// address says which interface was bound, and a declared address this machine
// does not have is a bind failure, not a wider bind.
func TestEveryListenerBindsTheHostItDeclares(t *testing.T) {
	listeners, served := startWithDoors(t, loopback(t),
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: doorRoutes()})
	defer stop(t, listeners, served)

	addrs := []string{listeners.PublicAddr(), listeners.ControlAddr(), listeners.IngestAddrs()[0].Addr}
	for _, addr := range addrs {
		if host, _, _ := net.SplitHostPort(addr); host != "127.0.0.1" {
			t.Errorf("a listener declared on 127.0.0.1 is bound on %s", addr)
		}
	}

	// 192.0.2.1 is TEST-NET-1 (RFC 5737): non-loopback, and on no machine.
	cfg := loopback(t)
	cfg.Control.Host = "192.0.2.1"
	if refused, err := Bind(BindOptions{Listeners: cfg, Control: controlRoutes(), Public: controlRoutes()}); err == nil {
		t.Errorf("a control listener declared on 192.0.2.1 was bound on %s", refused.ControlAddr())
		_ = refused.close()
	}
}
