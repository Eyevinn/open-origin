package main

import (
	"bytes"
	"context"
	"log/slog"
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
