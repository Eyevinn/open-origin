package ingest

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The guard's blast radius, measured on a two-leg channel (NFR-4, ING-12,
// m3-contribution AD-9).
//
// Each of the three doors already proves that a panic costs one *connection* and
// the door goes on accepting: TestAPanicInTheStreamIDParserCostsOneConnection…
// (srt_test.go), TestAPanicInOneConnectionLeavesTheDoorAccepting
// (ertmp_test.go), TestAFragmentThatPanicsTheDecoderCostsOneRequest…
// (cmafdoor_test.go). None of them says anything about the *channel* the
// connection was feeding, and that is the half AD-9 asks for: two inputs of one
// ladder, a defect in one of them, and the other still producing.
//
// The guard that contains a depacketizer panic is one implementation —
// `branch.run`'s call at composite.go:534, which wraps everything downstream of
// the transport — so what differs per door is not the containment but what the
// session's close() releases on the way out: an SRT connection, an RTMP publish,
// a CMAF-Ingest POST. The table drives each door's address through that one
// guard and asserts the release happened, which is the door-specific half.
//
// The M1 UDP path proved the same claim from the trunk edge and left an
// obligation behind: `merge` wraps `forwardBranch` in `guarded` and, on a panic,
// **drains the branch's channel rather than abandoning it** (composite.go's
// forwarder) — "the one way to turn a contained panic back into the wedged
// channel it was contained to avoid". So the last assertion here is the one that
// would catch that: no goroutine is left blocked on a send nobody takes, held to
// the 4N+1 budget composite.go's header states (it was 3N+2 before the branch
// became an api.IngestSource).

// guardedSession is a session that panics on a chosen call.
//
// A panic and not an error, because the two are different facts and the guard
// exists for exactly one of them: a malformed datagram is a stream condition and
// the parsers return those in quantity, while a panic is a defect. There is no
// input that reliably panics a depacketizer — if there were, it would be a bug
// with a fix rather than a bug with a guard — so the only way to measure the
// blast radius is to substitute one that does.
type guardedSession struct {
	mu       sync.Mutex
	produced int
	panicAt  int
	closes   int

	// track is what a healthy call delivers, so the other leg's production is
	// observable as units on the trunk rather than as the absence of an error.
	track api.TrackID

	// paced holds a healthy session back to one unit per send, so a leg that is
	// meant to keep producing does not spin a core for the length of the test.
	paced chan struct{}
}

func (s *guardedSession) produce(ctx context.Context, units *[]api.MediaUnit) error {
	if s.paced != nil {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, open := <-s.paced:
			if !open {
				<-ctx.Done()
				return ctx.Err()
			}
		}
	}

	s.mu.Lock()
	s.produced++
	at := s.produced
	s.mu.Unlock()

	if s.panicAt > 0 && at >= s.panicAt {
		panic("a defect in the depacketizer")
	}
	*units = append(*units, api.MediaUnit{TrackID: s.track, ArrivalTS: epoch})
	return nil
}

func (s *guardedSession) depth() int { return 0 }

func (s *guardedSession) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	return nil
}

func (s *guardedSession) closed() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closes
}

var _ session = (*guardedSession)(nil)

// twoLegChannel is Composite's own structure with the transport seam open: two
// branches, the same merge, the same relays, the same close order.
//
// It is built here rather than through Composite because the transport registry
// is a closed set of five, asserted as an equality by
// TestThisBuildImplementsTheTransportsWhoseReadersHaveLanded — so a test-only
// sixth transport would turn that gate red, and the seam a panicking
// depacketizer needs is `dial`, one layer below the registry.
func twoLegChannel(
	t *testing.T, poisoned, healthy *guardedSession, address Address,
) (<-chan api.MediaUnit, <-chan api.SourceEvent, context.CancelFunc) {
	t.Helper()

	options := CompositeOptions{
		Channel:   "ladder",
		Clock:     timing.NewScriptedClock(epoch),
		Heartbeat: time.Hour,
		Report:    &recordingReporter{},
		Edge:      edge,
		TrunkEdge: trunkEdge,
	}
	log := slog.New(slog.DiscardHandler)

	branches := []*branch{
		newBranch(options, InputSpec{
			Name:    "hi",
			Address: address,
			Tracks:  []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
		}, log, func(context.Context, *branch) (session, error) { return poisoned, nil }),
		newBranch(options, InputSpec{
			Name:    "lo",
			Address: address,
			Tracks:  []demux.TrackBinding{{ID: "v540", Kind: demux.KindVideo}},
		}, log, func(context.Context, *branch) (session, error) { return healthy, nil }),
	}

	ctx, cancel := context.WithCancel(t.Context())
	units := make(chan api.MediaUnit)
	events := make(chan api.SourceEvent, eventBuffer)

	legs := make([]leg, 0, len(branches))
	for _, b := range branches {
		from, err := b.Start(ctx)
		if err != nil {
			cancel()
			t.Fatalf("starting the %s leg: %v", b.input.Name, err)
		}
		legs = append(legs, leg{
			source: b, units: from, events: b.Events(),
			name: b.input.Name, log: log,
		})
	}

	go func() {
		defer close(events)

		var relaying sync.WaitGroup
		for _, each := range legs {
			relaying.Add(1)
			go func(l leg) {
				defer relaying.Done()
				// No arbiter: this scenario declares no standby, which is the
				// shape every pre-ING-13 channel has.
				relayEvents(l, events, nil)
			}(each)
		}
		func() {
			defer close(units)
			if err := guarded("the merge for ladder", func() {
				merge(ctx, legs, units, report{to: options.Report}, options.TrunkEdge, nil)
			}); err != nil {
				t.Errorf("the merge itself panicked: %v", err)
			}
		}()
		relaying.Wait()
	}()

	return units, events, cancel
}

// TestAPanicOnOneLegCostsThatConnectionAndTheOtherLegKeepsProducing is the
// blast-radius measurement, per connection-oriented door.
func TestAPanicOnOneLegCostsThatConnectionAndTheOtherLegKeepsProducing(t *testing.T) {
	for _, door := range []struct {
		transport string
		address   Address
	}{
		{TransportSRT, Address{Transport: TransportSRT, StreamID: "ladder/hi"}},
		{TransportERTMP, Address{Transport: TransportERTMP, App: "live"}},
		{TransportCMAFIngest, Address{Transport: TransportCMAFIngest, Path: "/live/ch1"}},
	} {
		t.Run(door.transport, func(t *testing.T) {
			baseline := goroutineBaseline(t)

			// The poisoned leg panics on its first call, which is the worst
			// case: the session is open, the connection is held, and nothing
			// has been produced from it.
			poisoned := &guardedSession{panicAt: 1, track: "v1080"}
			healthy := &guardedSession{track: "v540", paced: make(chan struct{})}

			units, events, cancel := twoLegChannel(t, poisoned, healthy, door.address)
			defer cancel()

			// One: the panic leaves by the SourceLost door, carrying
			// ErrSourcePanic, and it is emitted exactly once — the scripted
			// clock never fires the redial ticker, so the branch is parked in
			// wait rather than round the loop again.
			lost := 0
			var carried error
			deadline := time.After(testsupport.WaitCap(t))
			for lost == 0 {
				select {
				case <-deadline:
					t.Fatal("no SourceLost arrived from the leg whose depacketizer panicked")
				case event, open := <-events:
					if !open {
						t.Fatal("the event channel closed before the panic was reported")
					}
					if event.Kind != api.SourceLost {
						continue
					}
					lost++
					carried = event.Err
				}
			}
			if !errors.Is(carried, ErrSourcePanic) {
				t.Errorf("the SourceLost carries %v, want it to match %v", carried, ErrSourcePanic)
			}

			// Two: that leg's connection is closed. The session's close is what
			// releases an SRT connection, an RTMP publish or a CMAF-Ingest POST,
			// and a contained panic that skipped it would leak the door's
			// capacity one defect at a time.
			if got := poisoned.closed(); got != 1 {
				t.Errorf("the panicking leg's session was closed %d times, want exactly 1", got)
			}

			// Three: the other leg keeps producing, through the same trunk,
			// after the panic. This is the whole claim — a defect in one input
			// of a ladder is one input's outage and not the channel's.
			produced := make(chan api.MediaUnit, 4)
			go func() {
				for unit := range units {
					select {
					case produced <- unit:
					default:
					}
				}
			}()
			for range 3 {
				select {
				case healthy.paced <- struct{}{}:
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("the healthy leg stopped taking work after the other one panicked")
				}
			}
			for range 3 {
				select {
				case unit := <-produced:
					if unit.TrackID != "v540" {
						t.Errorf("the trunk carried %s after the panic, want the healthy leg's v540",
							unit.TrackID)
					}
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("no unit reached the trunk from the healthy leg after the panic")
				}
			}

			// Four: the healthy leg never saw the defect at all. A guard that
			// contained the panic by tearing the composite down would satisfy
			// every assertion above except this one.
			if got := healthy.closed(); got != 0 {
				t.Errorf("the healthy leg's session was closed %d times by the other leg's panic", got)
			}

			// Five: nothing is blocked on a send nobody takes. This is the
			// obligation the M1 UDP path left behind — a contained panic turned
			// back into the wedged channel it was contained to avoid — held to
			// the 4N+1 budget composite.go's header states.
			cancel()
			assertNoGoroutineGrowth(t, baseline)
		})
	}
}

// TestTheTwoLegChannelsGoroutineBudgetIsFourPerInputPlusOne pins the budget the
// leak check above is read against, so a reading of "no growth" cannot be a
// reading of "nothing started".
//
// It was 3N+2 before the branch became an api.IngestSource: Start closes both of
// its channels when it stops for any reason, so a branch owns its event channel
// instead of sharing the source's, which buys a relay per branch and gives back
// the single closer.
func TestTheTwoLegChannelsGoroutineBudgetIsFourPerInputPlusOne(t *testing.T) {
	baseline := goroutineBaseline(t)

	var taking atomic.Int64
	poisoned := &guardedSession{track: "v1080", paced: make(chan struct{})}
	healthy := &guardedSession{track: "v540", paced: make(chan struct{})}
	units, _, cancel := twoLegChannel(t, poisoned, healthy, Address{
		Transport: TransportSRT, StreamID: "ladder/hi",
	})
	defer cancel()
	go func() {
		for range units {
			taking.Add(1)
		}
	}()

	// Both legs producing, so every goroutine the budget counts is running:
	// per input a producer loop and a heartbeat inside the branch, and a unit
	// forwarder and an event relay inside the merge; plus the one that runs
	// the merge and closes both outputs.
	for _, each := range []*guardedSession{poisoned, healthy} {
		select {
		case each.paced <- struct{}{}:
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatal("a leg never took work")
		}
	}

	// 4N+1 for the channel, plus the one this test runs to drain the trunk.
	// Counted rather than folded into the number, because a budget that
	// quietly included the consumer would grow every time a test added a
	// goroutine of its own.
	const (
		inputs    = 2
		consumers = 1
	)
	want := 4*inputs + 1 + consumers
	if got := settledGoroutines(t) - baseline; got > want {
		t.Errorf("a two-leg channel and one consumer run %d goroutines over baseline, and the "+
			"budget is %d (4N+1, plus this test's own drain)", got, want)
	} else if got < inputs {
		t.Errorf("a two-leg channel runs %d goroutines over baseline, which is fewer than one per "+
			"input — this gate is reading a channel that did not start", got)
	}

	cancel()
	assertNoGoroutineGrowth(t, baseline)
}
