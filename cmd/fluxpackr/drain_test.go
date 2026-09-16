package main

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The drain's phases are three things that have to happen, not three things to
// try while there is time left. This file is the difference.

// TestEveryDrainPhaseRunsEvenWhenTheOneBeforeItOverran is the unconditional half
// of NFR-13's ordering.
//
// The order is a guarantee and the deadline is one promise about the node, so a
// slow delivery drain can leave the phases behind it nothing — and "nothing" has
// to mean "no time", never "not at all". Skipping the channel stop was the
// tempting reading, because a stop on an expired context cannot wait for
// anything; what it can still do is cancel, which is what actually ends the
// stages, and what leaves the spill packs this run had open in a state the next
// start can keep. Skipped, they stayed footerless — and the next start reads a
// footerless pack as a run that was killed or crashed (#57), which is not what a
// busy shutdown is. An operator would have been told their node had died, every
// deploy, by a node that drained exactly as asked.
//
// The seal is the observable because it is the one thing downstream of the stop
// that survives the process: it runs only after the channels have stopped, and
// only if they stopped.
func TestEveryDrainPhaseRunsEvenWhenTheOneBeforeItOverran(t *testing.T) {
	held, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	var once sync.Once
	public := http.NewServeMux()
	public.HandleFunc("/segment", func(http.ResponseWriter, *http.Request) {
		once.Do(func() { close(held) })
		<-release
	})

	cfg := drainOnly(t, 50*time.Millisecond)
	listeners, err := output.Bind(output.BindOptions{Listeners: cfg.Listeners, Control: http.NewServeMux(), Public: public})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	// In flight when the signal lands, and never finishing: the delivery phase
	// will spend the whole deadline on it.
	go func() {
		response, err := http.Get("http://" + listeners.PublicAddr() + "/segment")
		if err == nil {
			_ = response.Body.Close()
		}
	}()
	<-held

	spill := &sealCounter{}
	var log bytes.Buffer
	drain := supervision{
		logger:    slog.New(slog.NewTextHandler(&log, nil)),
		clock:     timing.SystemClock{},
		configs:   config.NewStore(cfg),
		readiness: &monitor.Readiness{},
		channels:  hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: slog.New(slog.DiscardHandler), Stages: noStages}),
		listeners: listeners,
		spill:     spill,
		served:    served,
	}

	if err := drain.drain(); err != nil {
		t.Errorf("an overrunning drain returned %v; the overrun is a log line and an exit status of "+
			"zero, because a busy shutdown must not look like a crash to a supervisor (NFR-13)", err)
	}

	if got := spill.calls.Load(); got != 1 {
		t.Errorf("the open spill packs were sealed %d times after a delivery drain that overran, want 1: "+
			"the channels are stopped whatever the phase before them did with the deadline, and their "+
			"packs are sealed when they stop — a run that skipped it would have the next start "+
			"reclaim this window's media and report a crash that did not happen (#57, NFR-13)", got)
	}

	logged := log.String()
	if !strings.Contains(logged, `msg="drain deadline expired" phase=delivery`) {
		t.Errorf("the overrun did not name the phase that spent the deadline; with three phases able "+
			"to spend one, an unattributed overrun sends an operator to lengthen a deadline that was "+
			"not the problem\n%s", logged)
	}
	if !strings.Contains(logged, "the public listener") {
		t.Errorf("the overrun did not say which listener held the deadline open\n%s", logged)
	}
}

// noStages is a topology that is never built: this file's hub has no channels,
// because what is under test is that the stop is reached and not what it stops.
func noStages(hub.StageOptions) (hub.Source, hub.Sink) { return nil, nil }

// sealCounter is the disk tier as the drain sees it: one narrow assertion
// (openPackSealer) over the store.WriteThrough the composition root holds.
type sealCounter struct{ calls atomic.Int64 }

func (s *sealCounter) Put(api.TrackRef, int64, []byte) error { return nil }

func (s *sealCounter) CommitOpenPacks(context.Context) (int, error) {
	s.calls.Add(1)
	return 2, nil
}

// drainOnly is a node configuration with no channels and a deadline short enough
// to be spent inside a test. Port 0 is built rather than loaded: asking the
// kernel for a port is a test's need and not something the schema accepts.
func drainOnly(t *testing.T, deadline time.Duration) *config.Config {
	t.Helper()

	listener := config.ListenerConfig{
		Host:              "127.0.0.1",
		Port:              0,
		ReadHeaderTimeout: config.Duration(5 * time.Second),
		ReadTimeout:       config.Duration(10 * time.Second),
		IdleTimeout:       config.Duration(10 * time.Second),
	}
	return &config.Config{
		Listeners: config.ListenersConfig{
			Public:       listener,
			Control:      listener,
			DrainTimeout: config.Duration(deadline),
		},
	}
}

// TestADeclaredContributionDoorBindsAndSaysNobodyIsServingIt is the whole of
// what this epic ships for the doors (m3-contribution AD-4), read from the
// composition root: a document that declares listeners.rtmp gets the port held,
// nothing answering on it, one log line saying why, and the port back when the
// node drains.
//
// The log line is the observable that matters most, because from outside the
// process a bound port nothing serves and a node that is broken look the same.
// One line per door per start is the cadence: per connection would be a line an
// encoder could flood, and once per process would not say which door. It is
// counted rather than merely found, because "logs once" is the claim.
//
// The drain is the other half and is why this test lives in this file. A
// contribution door stops accepting in the delivery phase
// (output.Listeners.DrainDelivery), so the supervised drain the composition root
// runs is what gives an operator their port back — and a door still held by a
// node that has finished draining is a port the node started in its place
// cannot have.
func TestADeclaredContributionDoorBindsAndSaysNobodyIsServingIt(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))

	// The door this test declares is listeners.cmafIngest and not
	// listeners.rtmp, because the claim below is about a door this build has no
	// *reader* for — and since #157 the RTMP door has one, so on that door
	// readerImplemented reads true and the line means the opposite of what this
	// test was written to assert. CMAF-Ingest is the remaining door with no
	// reader; #158 inherits this same move when it lands one.
	cfg := drainOnly(t, 5*time.Second)
	cfg.Listeners.CMAFIngest = &config.CMAFIngestListenerConfig{
		IngestDoorConfig: config.IngestDoorConfig{
			ListenerConfig: config.ListenerConfig{
				Host:              "127.0.0.1",
				Port:              0,
				ReadHeaderTimeout: config.Duration(5 * time.Second),
				IdleTimeout:       config.Duration(10 * time.Second),
			},
		},
	}

	// Both engines are nil, because what is being tested is a declared door
	// with nothing serving it. That state is no longer reachable through serve
	// — every transport the schema carries now has a reader and the
	// composition root gives every declared door its engine — so it is reached
	// here by handing ingestDoors nothing, which is exactly what a composition
	// root that forgot a door would do.
	doors := ingestDoors(cfg.Listeners, nil, nil, logger)
	if len(doors) != 1 || doors[0].Name != "cmafIngest" {
		t.Fatalf("ingestDoors() = %+v, want one door named cmafIngest", doors)
	}
	if doors[0].Handler != nil || doors[0].Accept != nil {
		t.Error("the cmafIngest door was handed an engine; no transport has registered one, and a " +
			"door with an engine nothing implements would answer requests from nowhere")
	}
	if got := strings.Count(log.String(), "no transport answers on it"); got != 1 {
		t.Errorf("the start said the door is unserved %d times, want exactly once:\n%s", got, log.String())
	}
	if !strings.Contains(log.String(), "door=cmafIngest") {
		t.Errorf("the line does not name the door, so an operator with two cannot tell which:\n%s", log.String())
	}
	// The registry's answer, which is the fact an operator can act on. It reads
	// true now that CMAF-Ingest's reader has landed, and that is the more
	// useful line of the two: a door with no engine on a build that *does*
	// implement the transport is a composition-root defect rather than a
	// feature that has not shipped, and the two are what an operator has to
	// tell apart.
	if !strings.Contains(log.String(), "readerImplemented=true") {
		t.Errorf("the line does not carry the registry's answer:\n%s", log.String())
	}

	listeners, err := output.Bind(output.BindOptions{
		Listeners: cfg.Listeners,
		Control:   http.NewServeMux(),
		Public:    http.NewServeMux(),
		Ingest:    doors,
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	addr := listeners.IngestAddrs()[0].Addr
	if held, err := net.Listen("tcp", addr); err == nil {
		_ = held.Close()
		t.Fatalf("the declared door reports %s and holds nothing", addr)
	}

	shutdown := supervision{
		logger:    logger,
		clock:     timing.SystemClock{},
		configs:   config.NewStore(cfg),
		readiness: &monitor.Readiness{},
		channels: hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{},
			Logger: slog.New(slog.DiscardHandler), Stages: noStages}),
		listeners: listeners,
		served:    served,
	}
	if err := shutdown.drain(); err != nil {
		t.Fatalf("drain: %v", err)
	}
	released, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the contribution door still holds %s after the node drained: %v", addr, err)
	}
	_ = released.Close()
}

// TestAnOverrunBehindAnOverrunIsStillReported is the other half of one deadline
// spent by three phases.
//
// The phase field names the first failure, which is right: the ones behind it
// are usually consequences of it, and lengthening the deadline for the wrong one
// fixes nothing. But naming the first is not the same as keeping only the first.
// Dropping the rest left a control listener that would not shut down invisible
// in exactly the runs where it was most likely — the ones where something ahead
// of it had already spent the time — so an operator read "delivery overran" from
// a node that had also failed to close its control sockets.
func TestAnOverrunBehindAnOverrunIsStillReported(t *testing.T) {
	release := make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	blocking := func(held chan struct{}) http.Handler {
		var once sync.Once
		mux := http.NewServeMux()
		mux.HandleFunc("/hold", func(http.ResponseWriter, *http.Request) {
			once.Do(func() { close(held) })
			<-release
		})
		return mux
	}
	delivery, control := make(chan struct{}), make(chan struct{})

	cfg := drainOnly(t, 50*time.Millisecond)
	listeners, err := output.Bind(output.BindOptions{Listeners: cfg.Listeners, Control: blocking(control), Public: blocking(delivery)})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	for _, addr := range []string{listeners.PublicAddr(), listeners.ControlAddr()} {
		go func() {
			response, err := http.Get("http://" + addr + "/hold")
			if err == nil {
				_ = response.Body.Close()
			}
		}()
	}
	<-delivery
	<-control

	var log bytes.Buffer
	shutdown := supervision{
		logger:    slog.New(slog.NewTextHandler(&log, nil)),
		clock:     timing.SystemClock{},
		configs:   config.NewStore(cfg),
		readiness: &monitor.Readiness{},
		channels:  hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: slog.New(slog.DiscardHandler), Stages: noStages}),
		listeners: listeners,
		served:    served,
	}
	if err := shutdown.drain(); err != nil {
		t.Errorf("a drain in which both listeners overran returned %v, want nil", err)
	}

	logged := log.String()
	if !strings.Contains(logged, "phase=delivery") {
		t.Errorf("the overrun named a phase other than the first to fail\n%s", logged)
	}
	for _, listener := range []string{"the public listener", "the control listener"} {
		if !strings.Contains(logged, listener) {
			t.Errorf("the overrun does not mention %s, so a phase that also ran out of time was "+
				"dropped rather than merely unnamed\n%s", listener, logged)
		}
	}
}
