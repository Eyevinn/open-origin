package ingest

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// The route-takeover clauses on every door with a routing table (#730 item 1,
// #452, #495, #556): eRTMP, SRT and CMAF-Ingest each run one table through an
// adapter. internal/hub's successor_test.go holds the hub-side property clause 3
// rests on, and internal/live's channelrestart_live_test.go is the same takeover
// end to end.

// The route-takeover rule, once for every door that keeps a routing table
// (#730 item 1). eRTMP keys its table by app and key, SRT by streamid and
// CMAF-Ingest by path prefix, and all three answer the same question when a
// channel restarts: what becomes of an entry whose owner is on its way out
// while the successor already asks for it. Three review waves found the answer
// missing one door at a time (#452, #495, #556), so the clauses are written
// here as one table and every door runs it through a small adapter:
//
//  1. The context that registered an entry reuses it.
//  2. An entry whose owner has ended is taken over.
//  3. An entry whose owner is still live is refused.
//  4. Cleanup removes only its own entry.
//
// CMAF-Ingest is exempt from clause 1: its route lives for one session, and the
// rebinding mark covers the gap until the branch attaches again (#232).
//
// Clause 3 is safe to hold only because the hub never starts a channel's source
// while its previous run's context is live; internal/hub's
// TestASourceNeverStartsBesideItsPredecessorsLiveRun holds that.
//
// Every owner is a heldContext (ertmproute_test.go), so a door's cleanup, which
// eRTMP and SRT register as a context.AfterFunc, runs only when the test fires
// it: a cancelled predecessor's entry is still in the table when its successor
// arrives, which is the instant the race leaves behind. A fired registration
// still runs on a goroutine of its own, so those two adapters wait for the
// cleanup to hang up a connection parked on the entry, which it does after its
// table delete.
//
// A fourth door with a routing table adds an adapter here.
func TestTheRouteTakeoverClausesHoldOnEveryDoor(t *testing.T) {
	clauses := []struct {
		name string
		// reuse marks clause 1, from which CMAF-Ingest is exempt.
		reuse bool
		run   func(t *testing.T, door routeTable)
	}{{
		name:  "the context that registered an entry reuses it",
		reuse: true,
		run: func(t *testing.T, door routeTable) {
			owner := newHeldContext(t)
			first := door.mustClaim(t, owner)
			again, err := door.claim(owner)
			if err != nil || again != first {
				t.Errorf("a second claim on the same context was not handed its own entry (err %v)", err)
			}
		},
	}, {
		name: "an entry whose owner has ended is taken over",
		run: func(t *testing.T, door routeTable) {
			predecessorCtx := newHeldContext(t)
			predecessor := door.mustClaim(t, predecessorCtx)
			predecessorCtx.cancel()

			successor, err := door.claim(newHeldContext(t))
			if err != nil {
				t.Fatalf("a successor was refused an entry whose owner has ended: %v", err)
			}
			if successor == predecessor || door.holder() != successor {
				t.Error("after the takeover the table does not hold the successor's own entry")
			}
		},
	}, {
		name: "an entry whose owner is still live is refused",
		run: func(t *testing.T, door routeTable) {
			incumbent := door.mustClaim(t, newHeldContext(t))
			if _, err := door.claim(newHeldContext(t)); err == nil {
				t.Error("a second live context was handed an entry a live owner holds")
			}
			if door.holder() != incumbent {
				t.Error("after the refusal the table no longer holds the incumbent's entry")
			}
		},
	}, {
		name: "cleanup removes only its own entry",
		run: func(t *testing.T, door routeTable) {
			predecessorCtx := newHeldContext(t)
			predecessor := door.mustClaim(t, predecessorCtx)
			predecessorCtx.cancel()
			successorCtx := newHeldContext(t)
			successor := door.mustClaim(t, successorCtx)

			door.cleanup(t, predecessorCtx, predecessor)
			if door.holder() != successor {
				t.Fatal("the predecessor's late cleanup removed the successor's entry")
			}
			successorCtx.cancel()
			door.cleanup(t, successorCtx, successor)
			if door.holder() != nil {
				t.Error("the successor's own cleanup left its entry in the table")
			}
		},
	}}

	doors := []struct {
		name string
		// reuses is whether clause 1 applies to the door.
		reuses bool
		open   func(t *testing.T) routeTable
	}{
		{"ertmp", true, ertmpRouteTable},
		{"srt", true, srtRouteTable},
		{"cmaf-ingest", false, cmafRouteTable},
	}

	for _, door := range doors {
		t.Run(door.name, func(t *testing.T) {
			for _, clause := range clauses {
				if clause.reuse && !door.reuses {
					continue
				}
				t.Run(clause.name, func(t *testing.T) { clause.run(t, door.open(t)) })
			}
		})
	}
}

// routeTable is one door's routing table, seen through the four clauses. Every
// claim is on the same routing key, and an entry is whatever the door hands a
// branch for it, compared by identity.
type routeTable struct {
	// claim registers an entry for owner, the branch's context.
	claim func(owner context.Context) (any, error)
	// cleanup runs the door's removal of entry, whose owner is owner, and
	// returns once it has run.
	cleanup func(t *testing.T, owner *heldContext, entry any)
	// holder is the entry the table holds for the key, or nil.
	holder func() any
}

func (r routeTable) mustClaim(t *testing.T, owner context.Context) any {
	t.Helper()
	entry, err := r.claim(owner)
	if err != nil {
		t.Fatalf("claiming an empty route: %v", err)
	}
	return entry
}

// ertmpRouteTable is eRTMP's table: await registers, and the withdraw it
// registers on the owner's context is the cleanup.
func ertmpRouteTable(*testing.T) routeTable {
	router := newERTMPRouter()
	input := newBranch(CompositeOptions{Channel: "ch1"}, InputSpec{
		Name:    "encoder",
		Address: Address{Transport: TransportERTMP, App: "live", Republish: "refuse"},
	}, nil, nil)
	return routeTable{
		claim: func(owner context.Context) (any, error) {
			route, err := router.await(owner, input)
			if err != nil {
				return nil, err
			}
			return route, nil
		},
		cleanup: func(t *testing.T, owner *heldContext, entry any) {
			parked := &closeSignalConn{closed: make(chan struct{})}
			entry.(*ertmpRoute).arrivals <- &ertmpPublisher{conn: parked}
			owner.fire()
			awaitCleanup(t, parked.closed)
		},
		holder: func() any {
			router.mu.Lock()
			defer router.mu.Unlock()
			if route, held := router.routes[ertmpRouteID{channel: "ch1", input: "encoder"}]; held {
				return route
			}
			return nil
		},
	}
}

// srtRouteTable is SRT's table: register claims, and the deregistration it
// registers on the owner's context is the cleanup. An entry is the channel the
// route's connections arrive on.
func srtRouteTable(t *testing.T) routeTable {
	door := newSRTRig(t, nil).door
	route := SRTRoute{Channel: "ch1", Input: "encoder"}
	log := slog.New(slog.DiscardHandler)
	// queues is each entry's sending side, which register does not return.
	queues := map[<-chan srtConnection]chan srtConnection{}
	return routeTable{
		claim: func(owner context.Context) (any, error) {
			arriving, err := door.register(owner, route, nil, 0, log)
			if err != nil {
				return nil, err
			}
			door.mu.Lock()
			queues[arriving] = door.routes[route].arriving
			door.mu.Unlock()
			return arriving, nil
		},
		cleanup: func(t *testing.T, owner *heldContext, entry any) {
			parked := &srtCloseSignal{closed: make(chan struct{})}
			queues[entry.(<-chan srtConnection)] <- srtConnection{conn: parked}
			owner.fire()
			awaitCleanup(t, parked.closed)
		},
		holder: func() any {
			door.mu.Lock()
			defer door.mu.Unlock()
			if registration, held := door.routes[route]; held {
				return (<-chan srtConnection)(registration.arriving)
			}
			return nil
		},
	}
}

// cmafRouteTable is CMAF-Ingest's table: attach claims a prefix, and detach,
// which the session's own Close calls, is the cleanup.
func cmafRouteTable(t *testing.T) routeTable {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	const prefix = "/live/ch1"
	input := func() *branch {
		return newBranch(CompositeOptions{Channel: "ch1", Clock: clock, Heartbeat: time.Hour}, InputSpec{
			Name:    "encoder",
			Address: Address{Transport: TransportCMAFIngest, Path: prefix},
			Tracks:  []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
		}, nil, dialCMAFIngest)
	}
	return routeTable{
		claim: func(owner context.Context) (any, error) {
			session, err := door.attach(owner, input(), prefix)
			if err != nil {
				return nil, err
			}
			return session, nil
		},
		cleanup: func(_ *testing.T, _ *heldContext, entry any) { door.detach(entry.(*cmafSession)) },
		holder: func() any {
			for _, route := range door.snapshot() {
				if route.Prefix == prefix {
					return route.session
				}
			}
			return nil
		},
	}
}

// awaitCleanup waits for a door's cleanup to hang up the connection parked on
// its entry.
func awaitCleanup(t *testing.T, hungUp <-chan struct{}) {
	t.Helper()
	select {
	case <-hungUp:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the cleanup never ran: the connection parked on its entry was not hung up")
	}
}
