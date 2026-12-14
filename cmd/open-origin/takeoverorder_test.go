package main

// Concern file: the order of the running node's steps once the taker has
// answered (OUT-8, ADR-0017; #2789, the milestone #7 close-out audit's gaps 2
// and 11): its SRT door is free for the taker before its channels stop, and its
// channels stop, then delivery drains, then control.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestATakenOverNodeFreesItsSRTPortForTheTakerBeforeItsChannelsStop is OUT-8's
// "the SRT door is not delayed" (gap 2, probe A4) and the order of takenOver's
// steps (gap 11): the running node closes its SRT door before its End, since
// Drain only refuses new connections and leaves the socket bound, then stops
// its channels, drains delivery and drains control last; and the taker binds
// the port once that End has arrived, before it waits for the running node to
// drain. The port is read free at the takenOverStep seam just before End, and
// the running node is held inside its channels' stop, so it has neither drained
// nor exited while the taker binds.
func TestATakenOverNodeFreesItsSRTPortForTheTakerBeforeItsChannelsStop(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Node.Role, cfg.Node.MaxChannels, cfg.Node.MaxUnits = "all-in-one", 1, 1000
	tier := newHeldTier()
	running, release := make(chan struct{}), make(chan struct{})
	begun := sync.OnceFunc(func() { close(running) })
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, _ := idleStages(o)
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			begun()
			<-release // the channels' stop waits here until the taker has tried its bind
			return nil
		}
	}
	srt, err := ingest.NewSRTDoor(ingest.SRTDoorOptions{Host: "127.0.0.1", Clock: timing.SystemClock{}})
	if err != nil {
		t.Fatalf("binding the running node's srt door: %v", err)
	}
	t.Cleanup(func() { _ = srt.Close() })
	_, port, _ := net.SplitHostPort(srt.Addr())
	p, _ := strconv.Atoi(port)
	logs := &lockedLog{}
	takerLog := slog.New(slog.NewTextHandler(logs, nil))
	door, err := ingest.NewSRTDoor(ingest.SRTDoorOptions{Host: "127.0.0.1", Port: p, Clock: timing.SystemClock{},
		BindLater: true, Logger: takerLog})
	if err != nil {
		t.Fatalf("building the taker's srt door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })
	var mu sync.Mutex
	var steps []string
	takenOverStep = func(step string) {
		if step == "end" {
			// Free only if the running node's door has let it go.
			probe, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: p})
			if err != nil {
				step = "end, srt port still bound"
			} else {
				_ = probe.Close()
			}
		}
		mu.Lock()
		defer mu.Unlock()
		steps = append(steps, step)
	}
	t.Cleanup(func() { takenOverStep = nil })
	_, done := runningOver(t, cfg, tier, timeline.New(), stages, nil, slog.New(slog.DiscardHandler),
		func(_ *output.BindOptions, door **ingest.SRTDoor) { *door = srt })
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	select {
	case <-running:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("channel news never started")
	}

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	events := timeline.New()
	events.Hold()
	wrote := make(chan error, 1)
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, takerLog, newHeldTier(), ringless(), events, &atomic.Bool{}, door)
	}()
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}

	const bound, refused = "the srt door bound its socket", "the srt door could not take the running node's port"
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		if logged := logs.String(); strings.Contains(logged, bound) || strings.Contains(logged, refused) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the taker never tried its srt bind while the running node was stopping its channels: it "+
				"binds once the running node's End has arrived, before it waits for that node to drain:\n%s", logs)
		}
	}
	if logged := logs.String(); !strings.Contains(logged, bound) {
		t.Errorf("the taker could not bind the srt port while the running node was stopping its channels: the "+
			"running node closes its srt door before its End, as Drain leaves the socket bound (OUT-8):\n%s", logged)
	}
	finish()
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
	if err := <-wrote; err != nil {
		t.Errorf("takeOverWrites returned %v, want nil", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := []string{"srt closed", "end", "stop", "delivery", "control"}; !slices.Equal(steps, want) {
		t.Errorf("takenOver took its steps as %q, want %q: the SRT door closed and its port free before End, "+
			"then the channels' stop, the delivery drain and the control drain last (OUT-8, ADR-0017)", steps, want)
	}
}

// TestATakenOverNodeStopsItsChannelsThenDrainsDeliveryThenControl is OUT-8's
// accept windows after the answer (gap 11, SM3.T6): the running node stops its
// channels while its delivery listener still accepts, then drains delivery
// while its control listener still accepts, and drains control last.
//
// A viewer's response held in flight keeps the delivery drain open. That the
// drain has begun is told by the delivery listener closing a keep-alive
// connection it holds idle, the first thing its shutdown does.
func TestATakenOverNodeStopsItsChannelsThenDrainsDeliveryThenControl(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Node.Role, cfg.Node.MaxChannels, cfg.Node.MaxUnits = "all-in-one", 1, 1000
	tier := newHeldTier()
	held, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	var holding sync.Once
	public := http.NewServeMux()
	public.Handle("/", answering("running"))
	public.HandleFunc("/held", func(http.ResponseWriter, *http.Request) {
		holding.Do(func() { close(held) })
		<-release
	})
	var atStop atomic.Value // func() error: the delivery listener asked on a new connection
	running, stopped := make(chan struct{}), make(chan error, 1)
	begun := sync.OnceFunc(func() { close(running) })
	var once sync.Once
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, sink := idleStages(o)
		return source, func(ctx context.Context, media <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			begun()
			err := sink(ctx, media, events)
			if ask, ok := atStop.Load().(func() error); ok {
				once.Do(func() { stopped <- ask() })
			}
			return err
		}
	}
	listeners, done := runningOver(t, cfg, tier, timeline.New(), stages, nil, slog.New(slog.DiscardHandler),
		func(bind *output.BindOptions, _ **ingest.SRTDoor) { bind.Public = public })
	select {
	case <-running:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("channel news never started")
	}
	ask := func(addr string) error {
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: testsupport.WaitCap(t)}
		response, err := client.Get("http://" + addr + "/")
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, response.Body)
		return response.Body.Close()
	}
	atStop.Store(func() error { return ask(listeners.PublicAddr()) })

	go func() {
		if response, err := http.Get("http://" + listeners.PublicAddr() + "/held"); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-held
	idle, err := net.Dial("tcp", listeners.PublicAddr())
	if err != nil {
		t.Fatalf("dialling the delivery listener: %v", err)
	}
	defer func() { _ = idle.Close() }()
	if _, err := fmt.Fprint(idle, "GET /idle HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("writing to the delivery listener: %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(idle), nil)
	if err != nil {
		t.Fatalf("reading the delivery listener's answer: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	wrote := answered(t, cfg, taking)
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}

	_ = idle.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	if _, err := idle.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		t.Fatalf("the delivery listener never closed its idle connection (%v): the running node did not "+
			"reach its delivery drain", err)
	}
	// The running node is inside its delivery drain, waiting on /held.
	control := ask(listeners.ControlAddr())
	finish()
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
	<-wrote
	select {
	case err := <-stopped:
		if err != nil {
			t.Errorf("the delivery listener refused a viewer when channel news stopped (%v): the running node "+
				"stops its channels before its delivery drain begins (OUT-8)", err)
		}
	default:
		t.Fatal("channel news never stopped, so this run proved nothing about the order")
	}
	if control != nil {
		t.Errorf("the control listener refused a request while delivery drained (%v): the running node drains "+
			"control last, once its delivery drain has ended (OUT-8)", control)
	}
}
