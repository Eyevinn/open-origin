package main

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// The console's Restart (user, 2026-11-04): a restart asked for on the control
// listener drains the node as a SIGTERM does, readiness failing first, and ends
// the signal loop with errRestart, which runServe turns into exitRestart for
// the supervisor to start the binary on disk again.
func TestARestartDrainsAsASIGTERMDoesAndExitsForTheSupervisor(t *testing.T) {
	cfg := drainOnly(t, time.Second)
	listeners, err := output.Bind(output.BindOptions{
		Listeners: cfg.Listeners, Control: http.NewServeMux(), Public: http.NewServeMux(),
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()

	restarts := make(chan struct{}, 1)
	restarts <- struct{}{}
	var log bytes.Buffer
	readiness := &monitor.Readiness{}
	node := supervision{
		logger:    slog.New(slog.NewTextHandler(&log, nil)),
		clock:     timing.SystemClock{},
		configs:   config.NewStore(cfg),
		readiness: readiness,
		channels:  hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: slog.New(slog.DiscardHandler), Stages: noStages}),
		listeners: listeners,
		served:    served,
		restarts:  restarts,
	}

	done := make(chan error, 1)
	go func() { done <- node.loop(make(chan os.Signal)) }()
	select {
	case err = <-done:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the loop did not return after a restart was asked for")
	}
	if !errors.Is(err, errRestart) {
		t.Fatalf("the loop returned %v, want errRestart", err)
	}
	if readiness.Ready() {
		t.Error("readiness still passes: the restart did not drain")
	}
	if !strings.Contains(log.String(), "draining") {
		t.Errorf("no drain was logged:\n%s", log.String())
	}
	for _, c := range []struct {
		err  error
		want int
	}{{nil, exitOK}, {errRestart, exitRestart}, {errors.New("bind"), exitFailure}} {
		if got := exitFor(c.err); got != c.want {
			t.Errorf("exitFor(%v) = %d, want %d", c.err, got, c.want)
		}
	}
	if exitRestart != 75 {
		t.Errorf("exitRestart = %d; the rig and the docs name 75 (EX_TEMPFAIL)", exitRestart)
	}
}
