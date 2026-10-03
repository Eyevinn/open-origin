package ingest

import (
	"context"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"

	"github.com/Eyevinn/fluxpackr/internal/demux"
)

// The eRTMP door's context registrations: the route's withdraw when a branch's
// context ends (#452), and the producer's hang-up when a publish fails to start
// (#453).
//
// Both are context.AfterFunc registrations, and a registration is invisible
// from outside: it runs on a goroutine nothing waits for, or it never runs and
// nothing says so. So each test here hands the code a context that implements
// AfterFunc itself, which context.AfterFunc defers to, and reads the
// registrations off it: heldContext keeps them until the test fires them, which
// puts a late withdraw exactly where the test wants it, and
// registrationCountingContext counts the ones still live.

// A restarted channel's branch keeps its route when the one it replaced is
// withdrawn late (#452). The hub cancels the old run before it starts the next,
// but the old context's withdraw is a context.AfterFunc on a goroutine nothing
// waits for, so the new branch can dial first. It used to be handed the old
// entry, which the late withdraw then deleted: the branch waited on a route no
// longer in the table and every publish was refused as an unknown route until
// the channel restarted again.
//
// The predecessor's context holds its withdraw until the test fires it, so the
// successor's dial always finds the predecessor's entry still in the table with
// its owner ended — the takeover path — and the withdraw always runs after it.
func TestARestartedChannelsRouteSurvivesItsPredecessorsLateWithdraw(t *testing.T) {
	predecessorCtx := newHeldContext(t)
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse",
		tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		owner:  predecessorCtx,
	})
	predecessor := rig.route

	// A publisher that reached the predecessor and was never taken, which is
	// what tells the test the predecessor's withdraw has run: it hangs this up.
	orphan := &closeSignalConn{closed: make(chan struct{})}
	predecessor.arrivals <- &ertmpPublisher{conn: orphan}

	predecessorCtx.cancel()
	successor, err := rig.router.await(t.Context(), rig.branch)
	if err != nil {
		t.Fatalf("the restarted branch could not register its route: %v", err)
	}
	predecessorCtx.fire()
	select {
	case <-orphan.closed:
	case <-time.After(10 * time.Second):
		t.Fatal("the predecessor's withdraw never ran: the publisher waiting on its route was not hung up")
	}
	rig.route = successor

	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{frames: 100, stepMS: 40})
	}()

	type result struct {
		open session
		err  error
	}
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	opened := make(chan result, 1)
	go func() {
		open, err := rig.open(ctx)
		opened <- result{open, err}
	}()

	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case got := <-opened:
			if got.err != nil {
				t.Fatalf("the restarted branch never took the publish: %v; the door counted %v",
					got.err, rig.refusals.counted())
			}
			drainERTMP(t, got.open, 5)
			_ = got.open.close()

			// And the two rules around it: a redial on the successor's own
			// context reuses its route, and a second live context on the same
			// routing pair is refused rather than handed the successor's.
			if again, err := rig.router.await(t.Context(), rig.branch); err != nil || again != successor {
				t.Errorf("a redial on the same context got (%p, %v), want its own route %p",
					again, err, successor)
			}
			if _, err := rig.router.await(context.WithoutCancel(t.Context()), rig.branch); err == nil {
				t.Error("a second live context was handed a route another live branch owns")
			}
			return
		case <-poll.C:
			if slices.Contains(rig.refusals.counted(), "ertmp/"+RefusedRoute) {
				t.Fatal("the publish was refused as an unknown route: the predecessor's late " +
					"withdraw deleted the restarted branch's route")
			}
		}
	}
}

// A publish that fails to start leaves no hang-up registered on the branch's
// context (#453). The producer registers a context.AfterFunc that closes the
// connection on cancellation, and a failed start returns no producer whose
// release the caller could call — so an encoder that fails the same way every
// second used to leave one registration per attempt, each holding its
// connection, for as long as the channel ran.
//
// One case per error return after the registration: the accept, the reader's
// Initialize, and bind.
func TestAPublishThatFailsToStartLeavesNoHangUpRegistered(t *testing.T) {
	for _, attempt := range []struct {
		name string
		// config is the AAC track the publisher sends, and nil sends none: it
		// leaves as soon as the publish is accepted.
		config *mpeg4audio.AudioSpecificConfig
		// closed closes the door's side of the connection before the producer
		// is built, so the accept is what fails.
		closed bool
		// failsIn is what the start's error names, so each case fails where it
		// says it does.
		failsIn string
	}{
		{"the publish cannot be accepted", nil, true, "accepting the publish"},
		{"the tracks are never sent", nil, false, "reading the tracks"},
		{"the gate refuses the track", ertmpUncarriableASC(), false, "sequence header"},
	} {
		t.Run(attempt.name, func(t *testing.T) {
			rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
				{ID: audioTrack, Kind: demux.KindAudio},
			})
			go publishERTMPAudio(rig.listener.Addr(), attempt.config)

			ctx := newRegistrationCountingContext(t)
			var err error
			if attempt.closed {
				var publisher *ertmpPublisher
				select {
				case publisher = <-rig.route.arrivals:
				case <-time.After(10 * time.Second):
					t.Fatal("the door never routed the publish")
				}
				_ = publisher.conn.Close()
				_, err = newERTMPProducer(ctx, rig.branch, rig.route, publisher)
				publisher.hangUp()
			} else {
				var open session
				if open, err = rig.open(ctx); err == nil {
					_ = open.close()
				}
			}
			if err == nil {
				t.Fatal("a publish that cannot start produced a session")
			}
			if !strings.Contains(err.Error(), attempt.failsIn) {
				t.Fatalf("the start failed with %q, want an error naming %q", err, attempt.failsIn)
			}
			if live := ctx.live.Load(); live != 0 {
				t.Errorf("the failed start (%v) left %d AfterFunc registrations on the branch's "+
					"context, want 0", err, live)
			}
		})
	}
}

// A publish whose start panics hangs up and releases its route, as one whose
// start fails does (#610). The branch's guard recovers the panic further up, so
// awaitERTMPPublisher's error path never runs: the connection and its door slot
// stayed open, and route.held kept the dead publisher, so under republish:
// "refuse" every reconnect was refused as a republish until the channel
// restarted.
//
// The panic is AcceptAction's on a ServerConn that was never initialised, which
// is the first of the three places #610 names (AcceptAction, the
// reader's Initialize, bind) and the one a test can reach without a crafted
// stream.
func TestAPublishWhoseStartPanicsReleasesItsConnectionAndRoute(t *testing.T) {
	rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
		{ID: audioTrack, Kind: demux.KindAudio},
	})
	go publishERTMPAudio(rig.listener.Addr(), nil)

	var publisher *ertmpPublisher
	select {
	case publisher = <-rig.route.arrivals:
	case <-time.After(10 * time.Second):
		t.Fatal("the door never routed the publish")
	}
	socket := publisher.conn
	t.Cleanup(func() { _ = socket.Close() })
	conn := &closeSignalConn{Conn: socket, closed: make(chan struct{})}
	publisher.conn = conn
	publisher.server = &gortmplib.ServerConn{}
	rig.route.arrivals <- publisher

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the start did not panic, so this test is not testing a panic")
			}
		}()
		_, _ = awaitERTMPPublisher(t.Context(), rig.branch, rig.route)
	}()

	select {
	case <-conn.closed:
	default:
		t.Error("the publish whose start panicked left its connection open")
	}
	rig.router.mu.Lock()
	held := rig.route.held
	rig.router.mu.Unlock()
	if held != nil {
		t.Error("the publish whose start panicked is still the route's publisher")
	}
	next := &ertmpPublisher{conn: &closeSignalConn{closed: make(chan struct{})}}
	if err := rig.router.deliver(rig.route.id, next); err != nil {
		t.Errorf("the next publish after a start that panicked was refused: %v", err)
	}
}

// heldContext keeps every context.AfterFunc registered on it until fire, so a
// test decides when a registration runs relative to everything else. Value
// answers nothing, so the context package cannot find the cancelCtx underneath
// and go around the AfterFunc method.
type heldContext struct {
	context.Context
	cancel context.CancelFunc

	mu   sync.Mutex
	held map[int]func()
	next int
}

func newHeldContext(t *testing.T) *heldContext {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &heldContext{Context: ctx, cancel: cancel, held: map[int]func(){}}
}

func (c *heldContext) Value(any) any { return nil }

func (c *heldContext) AfterFunc(f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.next
	c.next++
	c.held[id] = f
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, pending := c.held[id]
		delete(c.held, id)
		return pending
	}
}

// fire runs the held registrations, as the context package would have on
// cancel.
func (c *heldContext) fire() {
	c.mu.Lock()
	held := c.held
	c.held = map[int]func(){}
	c.mu.Unlock()
	for _, f := range held {
		f()
	}
}

// closeSignalConn is a connection whose only behaviour is saying it was closed.
type closeSignalConn struct {
	net.Conn
	closed chan struct{}
	once   sync.Once
}

func (c *closeSignalConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// registrationCountingContext counts the context.AfterFunc registrations made
// on it that are neither stopped nor fired. Value answers nothing, for
// heldContext's reason.
type registrationCountingContext struct {
	context.Context
	live atomic.Int64
}

func newRegistrationCountingContext(t *testing.T) *registrationCountingContext {
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &registrationCountingContext{Context: ctx}
}

func (c *registrationCountingContext) Value(any) any { return nil }

func (c *registrationCountingContext) AfterFunc(f func()) func() bool {
	c.live.Add(1)
	stop := context.AfterFunc(c.Context, func() {
		c.live.Add(-1)
		f()
	})
	return func() bool {
		stopped := stop()
		if stopped {
			c.live.Add(-1)
		}
		return stopped
	}
}
