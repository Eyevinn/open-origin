package output

import (
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testroutes"
)

// SEC-1 over five listeners (m3-contribution AD-4, #163).
//
// `listeners.cue` opens with "SEC-1 expressed as a type: a open-origin node has a
// public delivery listener and a control listener, and there is no way to write
// a configuration that gives them one port." Three contribution doors arrived
// with this epic, and the sentence has to stay true of five.
//
// The two walks above are SEC-1 read over a route tree, and they can only be
// written where there is one. Two of the three new listeners have none — the
// RTMP door is TCP with one accept loop and the SRT door is UDP with one socket
// — so what they get is the assertion the walk is a proxy for: one engine each,
// and an address disjoint from every other listener's. That is the property that
// makes "give them one port" unwritable, and it is a property of the sockets,
// which is this package's half.

// TestTheFiveListenersTakeFivePairwiseDistinctAddresses is the whole of "there
// is no way to write a configuration that gives them one port", asserted from a
// document that declares all five.
//
// Ports are allocated by the kernel here (Port: 0), which is deliberate: a test
// that named five ports would be asserting that five numbers a test author chose
// are different. What has to hold is that five *bound* listeners report five
// addresses — that Bind takes a socket per listener and never reuses one.
func TestTheFiveListenersTakeFivePairwiseDistinctAddresses(t *testing.T) {
	listeners, served := bindDoors(t, loopback(t), controlRoutes(), mediaRoutes(t),
		// The CMAF-Ingest door is the HTTP shape: one handler.
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: doorRoutes()},
		// The RTMP and SRT doors are the protocol shape: one accept loop each.
		IngestDoor{Name: "rtmp", Listener: doorListener(t), Accept: idleAcceptLoop()},
		IngestDoor{Name: "srt", Listener: doorListener(t), Accept: idleAcceptLoop()},
	)
	defer stop(t, listeners, served)

	doors := listeners.IngestAddrs()
	if len(doors) != 3 {
		t.Fatalf("IngestAddrs() = %+v, want the three contribution doors", doors)
	}

	addresses := []string{listeners.PublicAddr(), listeners.ControlAddr()}
	for _, door := range doors {
		addresses = append(addresses, door.Addr)
	}
	if len(addresses) != 5 {
		t.Fatalf("this node reports %d listeners, want five", len(addresses))
	}

	ports := map[int]string{}
	for i, addr := range addresses {
		bound := port(t, addr)
		if already, taken := ports[bound]; taken {
			t.Errorf("listener %d reports %s, which is the port %s already holds — SEC-1's whole "+
				"claim is that this configuration cannot be written", i, addr, already)
		}
		ports[bound] = addr
	}
	if len(ports) != 5 {
		t.Errorf("five listeners bound %d distinct ports", len(ports))
	}

	// And the addresses themselves, not only the ports: two listeners on one
	// port of two interfaces would be a legitimate configuration, and two on
	// one address would not be.
	distinct := slices.Clone(addresses)
	slices.Sort(distinct)
	if compacted := slices.Compact(distinct); len(compacted) != 5 {
		t.Errorf("five listeners bound %d distinct addresses: %v", len(compacted), addresses)
	}
}

// TestEachListenerHasExactlyOneEngineAndSharesNoneOfIt is the structural half.
//
// There is no router any two listeners share and no method that registers a
// route on "the server", so putting a control route on a delivery port requires
// passing it as the public handler — a visible act at the composition root
// rather than a one-line mistake inside a handler package. This asserts that
// over the five servers Bind actually built.
func TestEachListenerHasExactlyOneEngineAndSharesNoneOfIt(t *testing.T) {
	control, public := controlRoutes(), mediaRoutes(t)
	ingest := doorRoutes()

	listeners, served := bindDoors(t, loopback(t), control, public,
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: ingest},
		IngestDoor{Name: "rtmp", Listener: doorListener(t), Accept: idleAcceptLoop()},
		IngestDoor{Name: "srt", Listener: doorListener(t), Accept: idleAcceptLoop()},
	)
	defer stop(t, listeners, served)

	// The pair and the one HTTP door each got exactly the handler they were
	// given, and no two got the same one. Compared by identity, because two
	// handlers that are equal by value are still two route sets and one
	// handler shared is the failure SEC-1 names.
	engines := map[string]http.Handler{
		"public":     listeners.public.server.Handler,
		"control":    listeners.control.server.Handler,
		"cmafIngest": handlerOfDoor(t, listeners, "cmafIngest"),
	}
	if engines["public"] != public {
		t.Error("the public listener serves a handler other than the one Bind was given")
	}
	if engines["control"] != control {
		t.Error("the control listener serves a handler other than the one Bind was given")
	}
	if engines["cmafIngest"] != ingest {
		t.Error("the cmaf-ingest door serves a handler other than the one Bind was given")
	}
	for one, first := range engines {
		for other, second := range engines {
			if one < other && first == second {
				t.Errorf("%s and %s serve the same handler", one, other)
			}
		}
	}

	// And the two protocol doors got a server each with no HTTP handler at all
	// — not a server with a nil handler, which would serve
	// http.DefaultServeMux, whose contents are a function of what the binary
	// imports.
	for _, name := range []string{"rtmp", "srt"} {
		door := doorNamed(t, listeners, name)
		if door.server != nil {
			t.Errorf("the %s door has an http.Server; a door served by an accept loop must have "+
				"none, or a nil Handler serves http.DefaultServeMux", name)
		}
		if door.accept == nil {
			t.Errorf("the %s door has neither a server nor an accept loop, so nothing serves it", name)
		}
	}
}

// TestNoControlOrDeliveryRouteIsReachableOnAnyIngestListener is the negative in
// the direction the requirement is usually read.
//
// /metrics and /api/* are mounted on control and only on control. An ingest
// listener that answered either of them would be a contribution port a scraper
// could read the node's internals from — and the door is the one listener a
// document is most likely to put on a public interface, because an encoder
// somewhere else has to reach it.
func TestNoControlOrDeliveryRouteIsReachableOnAnyIngestListener(t *testing.T) {
	listeners, served := bindDoors(t, loopback(t), controlRoutes(), mediaRoutes(t),
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: doorRoutes()},
	)
	defer stop(t, listeners, served)

	doors := listeners.IngestAddrs()
	if len(doors) == 0 {
		t.Fatal("no door was bound, so this gate has nothing to probe")
	}

	// The control surfaces answer 200 on control, which is what makes the same
	// path answering nothing on a door a fact about the split rather than about
	// the path being wrong.
	for _, path := range []string{"/metrics", "/healthz", "/api/config", "/api/streams"} {
		if got := status(t, listeners.ControlAddr(), path); got != http.StatusOK {
			t.Fatalf("%s answers %d on the control listener, so this test's premise is wrong",
				path, got)
		}
		for _, door := range doors {
			if got := status(t, door.Addr, path); got == http.StatusOK {
				t.Errorf("%s answers 200 on the %s door; /metrics and /api/* are mounted on "+
					"control and only on control", path, door.Name)
			}
		}
	}

	// And the delivery mount, in the same shape: reachable on public, and not
	// on a door.
	for _, path := range []string{deliveryPrefix, deliveryPrefix + "ch1/manifest.mpd"} {
		for _, door := range doors {
			if got := status(t, door.Addr, path); got == http.StatusOK {
				t.Errorf("%s answers 200 on the %s door", path, door.Name)
			}
		}
	}
}

// TestNoIngestRouteIsReachableOnControlOrPublic is the other side of the split.
//
// "The requirement is a split, and a split has two sides": the door's own route
// must not be answerable on either of the pair, or a document that declared no
// door would still have one.
func TestNoIngestRouteIsReachableOnControlOrPublic(t *testing.T) {
	listeners, served := bindDoors(t, loopback(t), controlRoutes(), mediaRoutes(t),
		IngestDoor{Name: "cmafIngest", Listener: doorListener(t), Handler: doorRoutes()},
	)
	defer stop(t, listeners, served)

	// The premise: the door does answer it.
	door := listeners.IngestAddrs()[0]
	if got := status(t, door.Addr, "/ingest"); got != http.StatusOK {
		t.Fatalf("/ingest answers %d on the door, so this test's premise is wrong", got)
	}

	for _, each := range []struct{ name, addr string }{
		{"control", listeners.ControlAddr()},
		{"public", listeners.PublicAddr()},
	} {
		for _, path := range []string{"/ingest", "/live/ch1/v1080/1.cmfv"} {
			if got := status(t, each.addr, path); got == http.StatusOK {
				t.Errorf("%s answers 200 on the %s listener; an ingest route reachable on the "+
					"pair is a door a document never declared", path, each.name)
			}
		}
	}

	// And the pair's route trees carry no ingest route, which is the walk
	// rather than the probe: a path nobody thought to list here would still be
	// caught.
	for _, each := range []struct {
		name    string
		handler http.Handler
	}{
		{"control", listeners.control.server.Handler},
		{"public", listeners.public.server.Handler},
	} {
		routes, err := testroutes.Of(routerOf(each.handler))
		if err != nil {
			// The control stand-in is an http.ServeMux, which has no walkable
			// tree. The real control router is walked by
			// TestEveryRouteOnTheControlListenerIsAControlRoute; the probes
			// above are this test's own reading.
			continue
		}
		for _, route := range routes {
			for _, ingestPrefix := range []string{"/ingest", "/live/"} {
				if strings.HasPrefix(route.Pattern, ingestPrefix) {
					t.Errorf("the %s listener carries the route %s, which is a contribution path",
						each.name, route)
				}
			}
		}
	}
}

// idleAcceptLoop is a door's protocol engine that accepts and drops, which is
// all a socket-shape door needs to be for a test about the socket.
func idleAcceptLoop() AcceptLoop {
	return func(listener net.Listener) error {
		for {
			conn, err := listener.Accept()
			if err != nil {
				// The deliberate stop: Bind's own contract for a closed
				// listener.
				return nil
			}
			_ = conn.Close()
		}
	}
}

// doorNamed finds one bound door by the name the document gave it.
func doorNamed(t *testing.T, listeners *Listeners, name string) *boundServer {
	t.Helper()
	for _, each := range listeners.ingest {
		if each.name == name {
			return each
		}
	}
	t.Fatalf("no door named %q is bound", name)
	return nil
}

func handlerOfDoor(t *testing.T, listeners *Listeners, name string) http.Handler {
	t.Helper()
	door := doorNamed(t, listeners, name)
	if door.server == nil {
		t.Fatalf("the %s door has no http.Server", name)
	}
	return door.server.Handler
}

// routerOf unwraps an Origin to the router inside it, which is what routesOn
// does for the two walks above.
func routerOf(handler http.Handler) http.Handler {
	if origin, ok := handler.(*Origin); ok {
		return origin.handler
	}
	return handler
}
