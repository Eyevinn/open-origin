package ingest

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// SH2 (docs/contracts): a source ends its chain only when its context ends.
// The supervisor reads a chain that ends with nil as a deliberate end and
// enters `stopped` with no reason and no restart (internal/hub/supervise.go),
// and no alert pages `stopped`, so a source that closes its media while its
// context is live takes a configured channel off air unseen.
//
// No transport has a give-up path of its own to hold: every door is a branch
// (seam.go's branchSource), and a branch turns every session end, nil
// included, into a SourceLost and a rebind until its context ends. The one exit
// the composite had that closed the source's media with a live context was a
// panic contained on a trunk-edge forwarder: it closed that leg's source, and
// when that leg was the last one forwarding, the merge returned and the
// composite closed its output with nothing said (dev-1989). The forwarder now ends
// the branch's session instead, so the branch reports the panic and rebinds,
// and this test holds that. The merge's own guard adds no exit of its own with
// a live context: the only code it covers outside the forwarders runs after
// every leg has already ended.
//
// So the test is at the composite, through the real Composite and not a copy
// of its goroutine, because that goroutine is where the close was. The dial
// seam is reached by swapping each registered transport's constructor for a
// branch around a test dial for the length of the test, which adds no
// transport (TestThisBuildImplementsTheTransportsWhoseReadersHaveLanded holds
// the registry's keys, and they do not change).

// giveUpExpectedRed is every transport whose chain ends while its context is
// live after a contained trunk-edge panic, each with the issue that owns the
// defect. It is exact, as timingshapes.ExpectedRed is: a transport listed here
// whose chain holds fails the test, so a fix removes its entry in the same
// change. Every row runs the same branch, so the rows go red and green
// together; dev-1989 removed the six it held.
var giveUpExpectedRed = map[string]string{}

// liveSession is a healthy input: it produces one unit when it opens and one
// more each time the test offers one on more, and otherwise holds the
// connection until its context ends. A fix that rebinds the leg brings a new
// session's first unit to the trunk, and one that forwards again on the same
// session brings an offered one, so the holding arm judges neither shape. Its
// units take their DTS from next, shared by every session in a test, because a
// pair's leg skips a unit whose DTS the trunk already carried.
type liveSession struct {
	opened bool
	more   <-chan struct{}
	next   *atomic.Int64
}

func (s *liveSession) produce(ctx context.Context, units *[]api.MediaUnit) error {
	if s.opened {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.more:
		}
	}
	s.opened = true
	*units = append(*units, api.MediaUnit{TrackID: "v1", ArrivalTS: epoch, DTS: s.next.Add(3000)})
	return nil
}

func (s *liveSession) depth() int   { return 0 }
func (s *liveSession) close() error { return nil }

// trunkPanicReporter panics on the first unit the trunk edge forwards, before
// the unit reaches the output (legForwarder.send reports the depth first): the
// defect the forwarder's guard contains is the injected Reporter's (merge's
// doc comment), and the trunk edge calls it with each unit.
type trunkPanicReporter struct {
	*recordingReporter
	once     sync.Once
	panicked chan struct{}
}

func (r *trunkPanicReporter) QueueDepth(edge string, depth int) {
	if edge == trunkEdge && depth > 0 {
		fire := false
		r.once.Do(func() { fire = true })
		if fire {
			close(r.panicked)
			panic("a defect in the trunk edge's reporter")
		}
	}
	r.recordingReporter.QueueDepth(edge, depth)
}

// swapDials makes every registered transport a branch around dial for the
// length of the test.
func swapDials(t *testing.T, dial func() session) {
	t.Helper()
	saved := map[string]constructor{}
	for transport, build := range transports {
		saved[transport] = build
		transports[transport] = branchSource(func(context.Context, *branch) (session, error) {
			return dial(), nil
		})
	}
	t.Cleanup(func() {
		for transport, build := range saved {
			transports[transport] = build
		}
	})
}

// TestAChainEndsOnlyWhenItsContextEnds holds SH2 on the trunk-edge path every
// transport shares: the same branch around the same test dial, run under each
// registered transport's name, and once more as a hot/standby pair whose active
// the panic lands on. It does not hold that each transport is a branch; the
// registry's branchSource calls are what say so. Not parallel: the registry is
// package state, and top-level parallel tests start only after every
// sequential one has returned, so no other test reads it while it is swapped.
func TestAChainEndsOnlyWhenItsContextEnds(t *testing.T) {
	more := make(chan struct{})
	var dials atomic.Int32
	var next atomic.Int64
	swapDials(t, func() session {
		dials.Add(1)
		return &liveSession{more: more, next: &next}
	})

	names := ImplementedTransports()
	for _, transport := range names {
		t.Run(transport, func(t *testing.T) {
			dials.Store(0)
			holdsSH2(t, transport, more, &dials, []InputSpec{{
				Name:    "only",
				Address: Address{Transport: transport},
				Tracks:  []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
			}})
		})
	}
	// A pair reports the panic on its active as the arbiter's voice decides:
	// the leg's SourceLost or the switch it causes. Either is a report; what
	// SH2 asks of it is the same, media on the output again with the context
	// live (before the fix the active's leg closed and the standby's units were
	// discarded, so nothing reached the output).
	t.Run("pair", func(t *testing.T) {
		bindings := []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}}
		holdsSH2(t, "pair", more, &dials, []InputSpec{
			{Name: "main", Address: Address{Transport: names[0]}, Tracks: bindings},
			{Name: "backup", Address: Address{Transport: names[0]}, Tracks: bindings, Standby: true},
		})
	})
}

func holdsSH2(t *testing.T, row string, more chan struct{}, dials *atomic.Int32, inputs []InputSpec) {
	t.Helper()
	pair := len(inputs) > 1
	reporter := &trunkPanicReporter{recordingReporter: &recordingReporter{}, panicked: make(chan struct{})}
	clock := timing.NewScriptedClock(epoch)
	options := CompositeOptions{
		Channel:   "single",
		Clock:     clock,
		Heartbeat: time.Hour,
		Report:    reporter,
		Edge:      edge,
		TrunkEdge: trunkEdge,
		Logger:    slog.New(slog.DiscardHandler),
		Inputs:    inputs,
	}
	if pair {
		options.Redundancy = Redundancy{Loss: switchPolicy, SwitchBack: SwitchBackManual}
	}
	start := Composite(options)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, events, err := start(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}

	deadline := time.After(testsupport.WaitCap(t))
	select {
	case <-reporter.panicked:
	case <-deadline:
		t.Fatal("the trunk edge never forwarded the input's first unit")
	}

	// One observer, two arms. With the context live, the source either
	// closes its media (the chain ends, and the supervisor stops the
	// channel with no reason) or reports the contained panic as a lost
	// input carrying it, the door every other loss leaves by, and puts
	// media on its output again. A report alone does not hold: a
	// SourceLost does not end the chain, so a source that reports and
	// then closes still stops the channel with no reason.
	ended, reported := false, false
	for !ended && !reported {
		select {
		case <-deadline:
			t.Fatal("after the trunk edge's panic the source neither ended nor reported it")
		case _, open := <-units:
			ended = !open
		case event, open := <-events:
			if !open {
				events = nil
				continue
			}
			reported = event.Kind == api.SourceLost && errors.Is(event.Err, ErrSourcePanic) ||
				pair && event.Kind == api.SourceSwitched
		}
	}

	// The redial waits on the scripted clock, so it is walked a
	// redialDelay at a time; the hour-long heartbeat may tick, and its
	// events are taken with the rest.
	pump := time.NewTicker(time.Millisecond)
	defer pump.Stop()
	for onAir := false; reported && !ended && !onAir; {
		select {
		case <-deadline:
			t.Fatal("after reporting the trunk edge's panic the source neither ended nor put media on its output again")
		case <-pump.C:
			clock.Advance(redialDelay)
		case more <- struct{}{}:
		case _, open := <-units:
			onAir, ended = open, !open
		case _, open := <-events:
			if !open {
				events = nil
			}
		}
	}

	issue, listed := giveUpExpectedRed[row]
	switch {
	case ended && listed:
		t.Logf("expected-red (%s): the chain ended with its context live after a contained trunk-edge panic", issue)
	case ended:
		t.Errorf("the chain ended with its context live after a contained trunk-edge panic "+
			"(reported first: %v): the supervisor stops this channel with no reason (SH2)", reported)
	case listed:
		t.Errorf("SH2 holds after a contained trunk-edge panic, but giveUpExpectedRed lists it under %s: "+
			"remove the entry", issue)
	default:
		// The leg forwards again with the one unit it was forwarding
		// when the reporter panicked counted off: one leg, one unit at
		// a time, so the trunk's deepest reading is one. And the media
		// is a new session's, the shape decided on dev-1989: a fix that
		// reported and forwarded on the session that fed the panicking
		// unit would dial once. A pair's two legs can both be forwarding
		// at the instant of the switch, and its standby can carry before
		// the active redials, so only the single rows read either.
		if !pair {
			if n := dials.Load(); n < 2 {
				t.Errorf("the media after the report came from the session that fed the panicking unit "+
					"(%d dial): the decided shape ends that session and rebinds (dev-1989)", n)
			}
			reporter.mu.Lock()
			deepest := reporter.depths[trunkEdge]
			reporter.mu.Unlock()
			if deepest != 1 {
				t.Errorf("the trunk edge read a depth of %d after the contained panic, want 1: "+
					"the panicking unit was never counted off", deepest)
			}
		}
		// The other arm: the same observer sees the chain end once the
		// context does.
		cancel()
		for range units {
		}
	}
}

// errHungUp is a session that ended of itself, as a sender hanging up does.
var errHungUp = errors.New("the sender hung up")

// hangUpSession produces one unit and then ends, before the forwarder is done
// with that unit.
type hangUpSession struct{ produced bool }

func (s *hangUpSession) produce(_ context.Context, units *[]api.MediaUnit) error {
	if s.produced {
		return errHungUp
	}
	s.produced = true
	*units = append(*units, api.MediaUnit{TrackID: "v1", ArrivalTS: epoch})
	return nil
}

func (s *hangUpSession) depth() int   { return 0 }
func (s *hangUpSession) close() error { return nil }

// heldPanicReporter panics on the trunk edge's first unit, but only once the
// test releases it.
type heldPanicReporter struct {
	*recordingReporter
	once             sync.Once
	reached, release chan struct{}
}

func (r *heldPanicReporter) QueueDepth(edge string, depth int) {
	if edge == trunkEdge && depth > 0 {
		fire := false
		r.once.Do(func() { fire = true })
		if fire {
			close(r.reached)
			<-r.release
			panic("a defect in the trunk edge's reporter")
		}
	}
	r.recordingReporter.QueueDepth(edge, depth)
}

// A panic on a unit whose session has already ended of itself finds no session
// to end, and the SourceLost already sent carries the session's own error. The
// panic is a contained defect all the same, so it is logged with its stack
// (guard.go), and the chain goes on (SH2). Ordered, not raced: the reporter
// holds the unit until the session's own SourceLost is out.
func TestAPanicOnAUnitWhoseSessionHasEndedIsStillLogged(t *testing.T) {
	more := make(chan struct{})
	var next atomic.Int64
	var dials sync.Mutex
	first := true
	swapDials(t, func() session {
		dials.Lock()
		defer dials.Unlock()
		if first {
			first = false
			return &hangUpSession{}
		}
		return &liveSession{more: more, next: &next}
	})

	logs := &ertmpLogCapture{}
	reporter := &heldPanicReporter{recordingReporter: &recordingReporter{},
		reached: make(chan struct{}), release: make(chan struct{})}
	clock := timing.NewScriptedClock(epoch)
	transport := ImplementedTransports()[0]
	start := Composite(CompositeOptions{
		Channel:   "single",
		Clock:     clock,
		Heartbeat: time.Hour,
		Report:    reporter,
		Edge:      edge,
		TrunkEdge: trunkEdge,
		Logger:    slog.New(logs.handler()),
		Inputs: []InputSpec{{
			Name:    "only",
			Address: Address{Transport: transport},
			Tracks:  []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
		}},
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, events, err := start(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}

	deadline := time.After(testsupport.WaitCap(t))
	select {
	case <-reporter.reached:
	case <-deadline:
		t.Fatal("the trunk edge never forwarded the input's first unit")
	}
	for hungUp := false; !hungUp; {
		select {
		case <-deadline:
			t.Fatal("the session that hung up was never reported lost")
		case event := <-events:
			hungUp = event.Kind == api.SourceLost && errors.Is(event.Err, errHungUp)
		}
	}
	close(reporter.release)

	waitForLogLine(t, logs, "the trunk edge panicked between sessions")
	if text := logs.text(); !strings.Contains(text, "level=ERROR") || !strings.Contains(text, ErrSourcePanic.Error()) {
		t.Errorf("the line does not carry the contained panic at ERROR; the log is:\n%s", text)
	}

	pump := time.NewTicker(time.Millisecond)
	defer pump.Stop()
	for onAir := false; !onAir; {
		select {
		case <-deadline:
			t.Fatal("after the panic the source never put media on its output again (SH2)")
		case <-pump.C:
			clock.Advance(redialDelay)
		case more <- struct{}{}:
		case _, open := <-units:
			if !open {
				t.Fatal("the chain ended with its context live (SH2)")
			}
			onAir = true
		case <-events:
		}
	}
	cancel()
	for range units {
	}
}
