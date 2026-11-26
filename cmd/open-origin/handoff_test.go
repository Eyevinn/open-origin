//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: serve --takeover end to end against a running node (ADR-0017,
// #2263, #2264): the sockets and anchors a taker takes, the seal and the answer,
// and each way a taker or a running node leaves a takeover. internal/ingest's
// handoff_test.go holds the sequence's wire half under the same basename.

// handoffConfig is a node on a segdir under a short /tmp directory, which
// sun_path holds (user, 2026-11-22), with the pair on loopback.
func handoffConfig(t *testing.T, ids ...api.ChannelID) *config.Config {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fxsv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	cfg := configWithChannels(ids...)
	for _, id := range ids {
		cfg.Channels[id] = config.ChannelConfig{Inputs: map[string]config.Input{"in": {
			Address: config.Address{Transport: ingest.TransportUDP, Host: "127.0.0.1"},
			Tracks:  []config.Track{{Name: string(newsTrack.Track)}},
		}}}
	}
	cfg.Node.SegDir, cfg.Node.SegDirQuota = dir, 1<<30
	cfg.Listeners.Public = config.ListenerConfig{Host: "127.0.0.1"}
	cfg.Listeners.Control = config.ListenerConfig{Host: "127.0.0.1"}
	cfg.Listeners.DrainTimeout = config.Duration(testsupport.WaitCap(t))
	return cfg
}

// heldTier is a spill tier as a takeover uses it: it records what it was
// asked, seals with sealErr once sealing has run, and tells its observer each
// pack packaged. Its SealBound answers bound when that is above the floor, and
// Seal records how long its context gave it.
type heldTier struct {
	sealErr  error
	bound    time.Duration
	sealing  func()              // what happens while the node seals; nil is nothing
	terms    *timeline.InProcess // where its terms are taken, the database both processes share; nil takes none
	observed chan struct{}       // closed at the first observer installed

	mu      sync.Mutex
	asked   []string
	observe func(api.TrackRef, int64, []byte)
	given   time.Duration // what the seal's context left when Seal began
}

func newHeldTier() *heldTier { return &heldTier{observed: make(chan struct{})} }

func (h *heldTier) ask(what string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.asked = append(h.asked, what)
}

func (h *heldTier) Hold() { h.ask("hold") }

func (h *heldTier) Observe(fn func(api.TrackRef, int64, []byte)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	select {
	case <-h.observed:
	default:
		if fn != nil {
			close(h.observed)
		}
	}
	h.observe = fn
}

func (h *heldTier) Seal(ctx context.Context) error {
	if deadline, ok := ctx.Deadline(); ok {
		h.mu.Lock()
		h.given = time.Until(deadline)
		h.mu.Unlock()
	}
	h.ask("seal")
	if h.sealing != nil {
		h.sealing()
	}
	return h.sealErr
}

func (h *heldTier) SealBound(floor time.Duration) (time.Duration, time.Duration, int) {
	return max(floor, h.bound), 0, 0
}

func (h *heldTier) Release() error { h.ask("release"); return nil }
func (h *heldTier) Drop()          { h.ask("drop") }
func (h *heldTier) TakeTerm(channel api.ChannelID) error {
	h.ask("term")
	if h.terms == nil {
		return nil
	}
	_, err := h.terms.TakeTerm(channel)
	return err
}

func (h *heldTier) TakeTermFrom(channel api.ChannelID, from api.Term) error {
	h.ask("term")
	if h.terms == nil {
		return nil
	}
	_, err := h.terms.TakeTermFrom(channel, from)
	return err
}

// packaged is a pack this node's channel cut, as the spill tells its observer.
func (h *heldTier) packaged(track api.TrackRef, seg int64, data []byte) {
	h.mu.Lock()
	observe := h.observe
	h.mu.Unlock()
	if observe != nil {
		observe(track, seg, data)
	}
}

func (h *heldTier) askedFor() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.asked)
}

// newsTrack is the one track the hand-off tests' channels cut.
var newsTrack = api.TrackRef{Channel: "news", ConfigID: 1, Track: "v720"}

// cutAlike has both processes cut position 1 of newsTrack as theirs and ours
// say, once the running node observes: the taker's first cut, which began
// before the forwarding did, is not compared.
func cutAlike(t *testing.T, tier *heldTier, taking *ingest.Taking, ours, theirs string) {
	t.Helper()
	select {
	case <-tier.observed:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node never observed its packs for the same-cut gate")
	}
	taking.Cut(newsTrack, 0, nil)
	taking.Cut(newsTrack, 1, []byte(theirs))
	tier.packaged(newsTrack, 1, []byte(ours))
}

// sealOutcome is the taker's Outcome once the running node sealed or ended the
// takeover.
func sealOutcome(t *testing.T, taking *ingest.Taking) error {
	t.Helper()
	select {
	case <-taking.Sealed():
		return taking.Outcome()
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node neither sealed nor ended the takeover")
		return nil
	}
}

// TestServeTakeoverTakesTheRunningNodesListenersAndAnchors is #2263's
// wiring: a running node answers on <segdir>/.state/handoff.sock with its
// listeners and the anchor of each channel with an Interval open, and
// serve --takeover's half installs the listeners for its bind to take.
func TestServeTakeoverTakesTheRunningNodesListenersAndAnchors(t *testing.T) {
	cfg := handoffConfig(t, "news", "idle")
	listeners, err := output.Bind(output.BindOptions{
		Listeners: cfg.Listeners, Control: http.NewServeMux(), Public: http.NewServeMux(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listeners.CloseIngest() }()
	events := timeline.New()
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "news", ConfigID: 1})
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-time.Minute)
	for _, event := range []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Grid: api.GridConfig{Timescale: timing.VideoTimescale,
			SegmentDuration: 2 * timing.VideoTimescale}, Tracks: []api.TrackID{"v720"}, Opened: at},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{PTS: 900, At: at}, Opened: at},
	} {
		if err := appender.Append(event); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	logger, logged := captureLog(t)

	stop := serveHandoff(cfg, slog.New(slog.DiscardHandler), listeners, events, config.NewStore(cfg),
		timing.SystemClock{}, nil, newHeldTier(), make(chan handing))
	defer stop()
	if info, err := os.Stat(store.HandoffSocket(cfg.Node.SegDir)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("no 0600 hand-off socket at %s: %v", store.HandoffSocket(cfg.Node.SegDir), err)
	}
	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	for _, name := range []string{"control", "public"} {
		key := output.SocketKey(name, config.ListenerConfig{Host: "127.0.0.1"}.Address())
		file := ingest.TakeInherited(key)
		if file == nil {
			t.Errorf("the %s listener was not passed under %q", name, key)
			continue
		}
		_ = file.Close()
	}
	if !strings.Contains(logged.String(), "anchors=1") {
		t.Errorf("the takeover did not receive the one open Interval's anchor:\n%s", logged)
	}
}

// TestANodeWhoseHandoffPathIsTooLongStartsWithoutItAndRefusesTakeover is the
// decision of 2026-11-22: one WARN naming the path, a start that goes on, and
// --takeover refused.
func TestANodeWhoseHandoffPathIsTooLongStartsWithoutItAndRefusesTakeover(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Node.SegDir += "/" + strings.Repeat("s", 100)
	path := store.HandoffSocket(cfg.Node.SegDir)
	logger, logged := captureLog(t)

	serveHandoff(cfg, logger, nil, timeline.New(), config.NewStore(cfg), timing.SystemClock{}, nil, nil, nil)()
	if got := strings.Count(logged.String(), "level=WARN"); got != 1 || !strings.Contains(logged.String(), path) {
		t.Errorf("want one WARN naming %s, got %d:\n%s", path, got, logged)
	}
	if _, err := takeOver(t.Context(), cfg, logger); err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("takeOver = %v, want a refusal naming %s", err, path)
	}
}

// TestASignalEndsATakeoverWhoseRunningNodeNeverAnswers is the user's decision
// on #2263 (review F7): serve --takeover connected to a hand-off socket that
// accepts and never writes ends its wait at a SIGTERM, with one ERROR and an
// error that fails the exit, rather than waiting for a SIGKILL.
func TestASignalEndsATakeoverWhoseRunningNodeNeverAnswers(t *testing.T) {
	cfg := handoffConfig(t)
	path := store.HandoffSocket(cfg.Node.SegDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	silent, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = silent.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := silent.Accept(); err == nil {
			accepted <- conn
		}
	}()
	signals := make(chan os.Signal, 1)
	start := watchStart(signals, &monitor.Readiness{})
	defer start.end()
	logger, logged := captureLog(t)

	done := make(chan error, 1)
	go func() { _, err := start.takeOver(cfg, logger); done <- err }()
	select {
	case conn := <-accepted:
		defer func() { _ = conn.Close() }()
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("serve --takeover never connected to the hand-off socket")
	}
	signals <- syscall.SIGTERM
	select {
	case err = <-done:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("serve --takeover still waits on a running node that never answers, after a SIGTERM")
	}
	if !errors.Is(err, errTakeoverInterrupted) || exitFor(err) != exitFailure {
		t.Fatalf("the interrupted takeover returned %v (exit %d), want errTakeoverInterrupted and exit %d",
			err, exitFor(err), exitFailure)
	}
	if got := strings.Count(logged.String(), "level=ERROR"); got != 1 {
		t.Errorf("want one ERROR line, got %d:\n%s", got, logged)
	}
}

// answering is an HTTP handler that answers every request with name.
func answering(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(name)) })
}

// bindAnswering binds cfg's listeners, taking any a takeover installed, with a
// public listener answering name, and serves them.
func bindAnswering(t *testing.T, cfg *config.Config, name string) (*output.Listeners, <-chan error) {
	t.Helper()
	listeners, err := output.Bind(output.BindOptions{Listeners: cfg.Listeners, Control: http.NewServeMux(),
		Public: answering(name), Inherited: ingest.TakeInherited})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	return listeners, served
}

// stopServing drains listeners and waits for their Serve.
func stopServing(t *testing.T, listeners *output.Listeners, served <-chan error) {
	_ = listeners.CloseIngest()
	_ = listeners.DrainDelivery(t.Context())
	_ = listeners.DrainControl(t.Context())
	<-served
}

// runningNode is a node on cfg answering "running", with its loop running and
// its hand-off socket open on tier; the loop's result arrives on the channel
// returned. A node whose loop still runs at the end is drained then.
func runningNode(t *testing.T, cfg *config.Config, tier *heldTier) (*output.Listeners, <-chan error) {
	t.Helper()
	return runningNodeOn(t, cfg, tier, nil)
}

// runningNodeOn is runningNode with its channels started on stages; nil starts
// none.
func runningNodeOn(t *testing.T, cfg *config.Config, tier *heldTier, stages hub.Stages) (*output.Listeners, <-chan error) {
	t.Helper()
	return runningNodeWith(t, cfg, tier, stages, nil, slog.New(slog.DiscardHandler))
}

// runningNodeWith is runningNodeOn with the health its hand-off reads which
// input carries each channel, and the logger it logs on.
func runningNodeWith(t *testing.T, cfg *config.Config, tier *heldTier, stages hub.Stages, health *monitor.Health,
	logger *slog.Logger) (*output.Listeners, <-chan error) {
	t.Helper()
	listeners, served := bindAnswering(t, cfg, "running")
	handovers := make(chan handing)
	events := tier.terms // the database the seal reads the terms from
	if events == nil {
		events = timeline.New()
	}
	t.Cleanup(serveHandoff(cfg, logger, listeners, events, config.NewStore(cfg), timing.SystemClock{},
		health, tier, handovers))
	channels := hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: logger, Stages: noStages})
	if stages != nil {
		channels = hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: logger, Stages: stages})
		channels.Start(t.Context())
	}
	node := supervision{
		logger: logger, clock: timing.SystemClock{}, configs: config.NewStore(cfg),
		readiness: &monitor.Readiness{}, listeners: listeners, served: served, handovers: handovers,
		channels: channels,
	}
	signals := make(chan os.Signal, 1)
	done, returned := make(chan error, 1), make(chan struct{})
	go func() { done <- node.loop(signals); close(returned) }()
	t.Cleanup(func() {
		select {
		case <-returned:
		default:
			signals <- syscall.SIGTERM
			<-returned
		}
	})
	return listeners, done
}

// whoAnswers is the body of a GET on a fresh connection to addr.
func whoAnswers(t *testing.T, addr string) string {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: testsupport.WaitCap(t)}
	response, err := client.Get("http://" + addr + "/")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(response.Body)
	return string(body)
}

// loopResult is the running node's loop's return, which a test waits for.
func loopResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node's loop still runs")
		return nil
	}
}

// stillRuns fails t if the running node's loop has returned.
func stillRuns(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		t.Fatalf("the running node's loop returned %v, want it running on", err)
	default:
	}
}

// takerSockets closes the taker's copies of the pair, which go with it.
func takerSockets() {
	for _, name := range []string{"control", "public"} {
		key := output.SocketKey(name, config.ListenerConfig{Host: "127.0.0.1"}.Address())
		if file := ingest.TakeInherited(key); file != nil {
			_ = file.Close()
		}
	}
}

// TestATakeoverHandsHTTPToTheTakerOnlyOnceItAnswers is #2264's criterion 1 for
// the listeners (rule e): the running node seals once both cut alike, keeps
// answering until the taker answers, then stops accepting and exits, and only
// then does the taker's takeOverWrites return for it to serve, so from then on
// every connection is the taker's. At no instant do both accept.
func TestATakeoverHandsHTTPToTheTakerOnlyOnceItAnswers(t *testing.T) {
	cfg := handoffConfig(t, "news")
	tier := newHeldTier()
	running, done := runningNode(t, cfg, tier)
	addr := running.PublicAddr()
	logger := slog.New(slog.DiscardHandler)

	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	taker, events := newHeldTier(), timeline.New()
	events.Hold()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	wrote := make(chan error, 1)
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, logger, taker, events, &atomic.Bool{}, nil)
	}()
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
	select {
	case err := <-wrote:
		if err != nil {
			t.Fatalf("takeOverWrites: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the taker still waits after the running node exited")
	}
	if got, want := tier.askedFor(), []string{"seal", "drop"}; !slices.Equal(got, want) {
		t.Errorf("the running node asked its tier %v, want %v", got, want)
	}
	if got, want := taker.askedFor(), []string{"term", "release"}; !slices.Equal(got, want) {
		t.Errorf("the taker asked its tier %v, want %v", got, want)
	}
	next, served := bindAnswering(t, cfg, "taker")
	defer stopServing(t, next, served)
	if next.PublicAddr() != addr {
		t.Fatalf("the taker bound %s rather than taking %s", next.PublicAddr(), addr)
	}
	for i := range 20 {
		if got := whoAnswers(t, addr); got != "taker" {
			t.Fatalf("connection %d after the hand-over was answered by %q, want the taker alone", i, got)
		}
	}
}

// TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeWriting is #2264's
// criterion 3 (rule f, B1): a taker that ends after the running node sealed
// and before it answered leaves the running node serving, never having
// stopped, with its writer terms taken back and its held writes written.
func TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeWriting(t *testing.T) {
	cfg := handoffConfig(t, "news")
	tier := newHeldTier()
	running, done := runningNode(t, cfg, tier)
	addr := running.PublicAddr()

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	takerSockets()
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	taking.Close() // gone without answering
	want := []string{"seal", "term", "release"}
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !slices.Equal(tier.askedFor(), want); {
		if time.Now().After(deadline) {
			t.Fatalf("the running node asked its tier %v, want %v", tier.askedFor(), want)
		}
		time.Sleep(time.Millisecond)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, addr); got != "running" {
		t.Errorf("after the taker went away %q answered, want the running node", got)
	}
}

// TestATakerThatNeverAnswersTheSealIsEndedAtTheDrainTimeout is #2331 (the user,
// 2026-11-24): a taker alive but wedged after the seal (SIGSTOP, a debugger,
// swap) neither answers nor closes its connection, and the running node waited
// for it for good. It waits the drain timeout from the seal, then ends the
// takeover as for a gone taker, with one ERROR: it takes its writer terms back,
// closes the connection and serves on.
func TestATakerThatNeverAnswersTheSealIsEndedAtTheDrainTimeout(t *testing.T) {
	cfg := handoffConfig(t, "news")
	drain := time.Second // what the red run waits out, twice
	cfg.Listeners.DrainTimeout = config.Duration(drain)
	// The configured input is not the one carrying, so the gate has no track
	// to compare and agrees at once (#2313).
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	tier := newHeldTier()
	logs := &lockedLog{}
	running, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.NewTextHandler(logs, nil)))
	taker := stoppedTaker(t, cfg) // reads nothing, and never answers

	waitLogged := func(line string, within time.Duration) {
		t.Helper()
		for deadline := time.Now().Add(within); !strings.Contains(logs.String(), line); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the running node never logged %q within %v:\n%s", line, within, logs)
			}
		}
	}
	waitLogged("sealed for the process taking this node over", testsupport.WaitCap(t))
	waitLogged("did not answer within the drain timeout after the seal", 2*drain)
	ended(t, taker)
	if got := strings.Count(logs.String(), "level=ERROR"); got != 1 || warnings(logs.String()) != 0 {
		t.Errorf("want the running node's one ERROR ending the takeover and no WARN, got %d:\n%s", got, logs)
	}
	if got := tier.askedFor(); !slices.Equal(got, []string{"seal", "term", "release"}) {
		t.Errorf("the running node asked its tier %v, want to seal, take its term back and release", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, running.PublicAddr()); got != "running" {
		t.Errorf("after the takeover ended %q answered, want the running node", got)
	}
}

// TestATakerThatResumesAfterTheDrainTimeoutTakesNothing is review-2343-r1 B1
// (the user, 2026-11-24): a taker frozen past the drain timeout resumes, reads
// the seal, and took a newer writer term than the one the running node took
// back, fencing out the node that said it runs on. The seal carries the term
// the running node held, and the taker takes a term only from it, so the
// resumed taker ends its run having taken and written nothing, and logs the
// running node's refusal.
func TestATakerThatResumesAfterTheDrainTimeoutTakesNothing(t *testing.T) {
	cfg := handoffConfig(t, "news")
	drain := time.Second // what the red run waits out, twice
	cfg.Listeners.DrainTimeout = config.Duration(drain)
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	shared := timeline.New() // the segdir's database, as both processes see it
	held, err := shared.TakeTerm("news")
	if err != nil {
		t.Fatal(err)
	}
	tier := newHeldTier()
	tier.terms = shared
	logs := &lockedLog{}
	running, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.NewTextHandler(logs, nil)))

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	// Frozen: the taker runs none of its half until the running node gave up.
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(),
		"did not answer within the drain timeout after the seal"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never gave up on the answer:\n%s", logs)
		}
	}
	<-taking.Gone()
	taker := newHeldTier()
	taker.terms = shared
	takerLogs := &lockedLog{}
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	wrote := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(takerLogs, nil)), taker, timeline.New(),
		&atomic.Bool{}, nil)
	if !errors.Is(wrote, errTakeoverEnded) {
		t.Errorf("the resumed taker's takeOverWrites returned %v, want errTakeoverEnded", wrote)
	}
	if got, _ := shared.WriterTerm("news"); got != held+1 {
		t.Errorf("the writer term is %d, want %d: the running node's take-back, and none by the taker", got, held+1)
	}
	if got := taker.askedFor(); slices.Contains(got, "release") {
		t.Errorf("the resumed taker asked its tier %v: it wrote what it held", got)
	}
	if !strings.Contains(takerLogs.String(), "the running node refused the takeover: the taker did not answer") {
		t.Errorf("the resumed taker's log does not say why it exits:\n%s", takerLogs)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, running.PublicAddr()); got != "running" {
		t.Errorf("after the taker resumed %q answered, want the running node", got)
	}
}

// TestATakeoverOfANodeFedOverAConnectionSealsWithNoCutToCompare: a track fed
// over SRT, eRTMP or CMAF-Ingest reaches the taker only when its sender
// reconnects there, after the answer, so the taker cuts nothing of it before
// the seal. The same-cut gate compares only the tracks the running node
// forwards datagrams of; with none, the running node seals at once and hands
// over, rather than waiting on a cut that never comes (the live takeover arms
// on srt, ertmp and cmaf-ingest, gate of PR #2311 at 5aab051b).
func TestATakeoverOfANodeFedOverAConnectionSealsWithNoCutToCompare(t *testing.T) {
	cfg := handoffConfig(t, "news")
	in := cfg.Channels["news"].Inputs["in"]
	in.Address = config.Address{Transport: ingest.TransportSRT}
	cfg.Channels["news"].Inputs["in"] = in
	tier := newHeldTier()
	_, done := runningNode(t, cfg, tier)
	logger := slog.New(slog.DiscardHandler)

	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	events := timeline.New()
	events.Hold()
	go func() { _ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), events, &atomic.Bool{}, nil) }()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("pack")) // the running node packages; the taker cuts nothing
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
}

// TestATakerCatchesUpOnlyOnTheTracksTheRunningNodeForwards is #2337: the
// taker serves its doors only once it has caught up, so a position the running
// node packaged of an eRTMP-fed track during the takeover, which the taker can
// package only once its doors serve, held both until the drain timeout and
// failed the channel. The taker catches up on forwarded tracks only (the user,
// 2026-11-24): with none, it has caught up once the node ends; a udp- or
// rtp-fed track still holds it until it has packaged the node's newest
// position (#2364: an rtp input is forwarded as a udp one is).
func TestATakerCatchesUpOnlyOnTheTracksTheRunningNodeForwards(t *testing.T) {
	for _, transport := range []string{ingest.TransportERTMP, ingest.TransportUDP, ingest.TransportRTP} {
		t.Run(transport, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			in := cfg.Channels["news"].Inputs["in"]
			in.Address.Transport = transport
			cfg.Channels["news"].Inputs["in"] = in
			tier := newHeldTier()
			_, done := runningNode(t, cfg, tier)
			logger := slog.New(slog.DiscardHandler)

			taking, err := takeOver(t.Context(), cfg, logger)
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			forwarded := transport != ingest.TransportERTMP
			if forwarded {
				cutAlike(t, tier, taking, "pack", "pack")
			} else {
				<-tier.observed
			}
			// Recorded before the answer, so named at the end; the taker has not packaged it.
			tier.packaged(newsTrack, 2, []byte("newest"))
			start := watchStart(make(chan os.Signal), &monitor.Readiness{})
			defer start.end()
			events := timeline.New()
			events.Hold()
			go func() { _ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), events, &atomic.Bool{}, nil) }()
			if err := loopResult(t, done); err != nil {
				t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
			}
			select {
			case <-taking.Ended():
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the running node never ended")
			}
			select {
			case <-taking.CaughtUp():
				if forwarded {
					t.Fatal("the taker caught up on a forwarded track before packaging the node's newest position")
				}
				return
			case <-time.After(time.Second): // the drain timeout is WaitCap: well past this
				if !forwarded {
					t.Fatal("the taker waits to catch up on a track the running node forwards none of")
				}
			}
			taking.Cut(newsTrack, 2, []byte("newest"))
			select {
			case <-taking.CaughtUp():
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the taker packaged the node's newest position and never caught up")
			}
		})
	}
}

// TestATakeoverOfAUDPActiveFailedOverToAnSRTStandbySeals is #2313: the gate
// judges only the tracks the running node forwards when it runs (the user,
// 2026-11-24). A channel whose udp active failed over to an srt standby
// carrying the same track forwards the taker nothing of it, so the taker cuts
// none and the gate has nothing to compare: it seals rather than waiting on a
// cut that never comes. Judged by declaration, it hung with no line.
func TestATakeoverOfAUDPActiveFailedOverToAnSRTStandbySeals(t *testing.T) {
	cfg := handoffConfig(t, "news")
	channel := cfg.Channels["news"]
	active := channel.Inputs["in"]
	active.Role = config.InputActive
	channel.Inputs["in"] = active
	channel.Inputs["backup"] = config.Input{Role: config.InputStandby, Tracks: active.Tracks,
		Address: config.Address{Transport: ingest.TransportSRT, Mode: "listener", StreamID: "news"}}
	health := monitor.NewHealth(timing.SystemClock{})
	report := health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false)
	report.InputActive("in", false) // the arbiter failed the udp active over
	report.InputActive("backup", true)
	tier := newHeldTier()
	_, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.DiscardHandler))
	logger := slog.New(slog.DiscardHandler)

	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	events := timeline.New()
	events.Hold()
	go func() { _ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), events, &atomic.Bool{}, nil) }()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("srt-fed")) // the running node packages; the taker cuts nothing
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
}

// TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn is the bound of #2313
// (the user, 2026-11-24): a gate not agreed when the drain timeout passes
// refuses the takeover with an ERROR, and the running node serves on. Here the
// taker cuts nothing of a udp-fed track, as of a udp input silent at the
// takeover; with no bound the running node waited with no line, and the taker
// with it.
func TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Listeners.DrainTimeout = config.Duration(100 * time.Millisecond)
	tier := newHeldTier()
	logger, logged := captureLog(t)
	running, done := runningNodeWith(t, cfg, tier, nil, nil, logger)
	addr := running.PublicAddr()

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	wrote := make(chan error, 1)
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, slog.New(slog.DiscardHandler), newHeldTier(), timeline.New(),
			&atomic.Bool{}, nil)
	}()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("pack")) // the taker cuts nothing
	if err := sealOutcome(t, taking); err == nil || !strings.Contains(err.Error(), "drain timeout") {
		t.Fatalf("the taker's outcome is %v, want a refusal at the drain timeout", err)
	}
	select {
	case err := <-wrote:
		if !errors.Is(err, errTakeoverEnded) {
			t.Errorf("takeOverWrites returned %v, want errTakeoverEnded", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the refused taker still waits")
	}
	if got := strings.Count(logged.String(), "level=ERROR"); got != 1 ||
		!strings.Contains(logged.String(), "the takeover is refused before the seal") {
		t.Errorf("want the running node's one ERROR refusing the takeover, got %d:\n%s", got, logged)
	}
	if got := tier.askedFor(); len(got) != 0 {
		t.Errorf("the running node asked its tier %v, want nothing: it never sealed", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, addr); got != "running" {
		t.Errorf("after the refusal %q answered, want the running node", got)
	}
}

// TestARunningNodeHandsOverWithoutFinishingAPositionItsClosedInputCannotEnd
// is round 4 of PR #2311's gate: the running node's doors close at the answer,
// so a channel fed through one can never reach the boundary a graceful stop
// asks for, and the node, and with it the taker's doors, waited until the
// channel's fill reached one: 4 s on the live cmaf-ingest takeover arm, where
// the encoder's retry waited in the listening socket's backlog for the taker
// to accept it. The taker writes from the answer on, so the running node stops
// its channels at once.
func TestARunningNodeHandsOverWithoutFinishingAPositionItsClosedInputCannotEnd(t *testing.T) {
	cfg := handoffConfig(t, "news")
	in := cfg.Channels["news"].Inputs["in"]
	in.Address = config.Address{Transport: ingest.TransportSRT}
	cfg.Channels["news"].Inputs["in"] = in
	cfg.Listeners.DrainTimeout = config.Duration(time.Second) // what the red run waits out
	cfg.Node.Role, cfg.Node.MaxChannels, cfg.Node.MaxUnits = "all-in-one", 1, 1000
	var asked atomic.Bool
	running := make(chan struct{})
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			media, events := make(chan api.MediaUnit), make(chan api.SourceEvent)
			go func() { <-ctx.Done(); close(media); close(events) }()
			return media, events, nil
		}
		sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			close(running)
			select {
			case <-o.Graceful: // a position its input will never end
				asked.Store(true)
				<-ctx.Done()
			case <-ctx.Done():
			}
			return nil
		}
		return source, sink
	}
	tier := newHeldTier()
	_, done := runningNodeOn(t, cfg, tier, stages)
	select {
	case <-running:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node's channel never started")
	}
	logger := slog.New(slog.DiscardHandler)

	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	events := timeline.New()
	events.Hold()
	go func() { _ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), events, &atomic.Bool{}, nil) }()
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
	if asked.Load() {
		t.Error("the running node asked its channel to finish its position after the answer, so it " +
			"exited only at its drain deadline, and the taker's doors waited for it")
	}
}

// slowTerm is a taker's tier whose term-taking waits for gate: the sweep and
// the term-taking after the seal, which take seconds on a real volume. It
// gates TakeTermFrom, the call takeOverWrites makes, and TakeTerm beside it.
type slowTerm struct {
	*heldTier
	gate chan struct{}
}

func (s slowTerm) TakeTerm(id api.ChannelID) error { <-s.gate; return s.heldTier.TakeTerm(id) }

func (s slowTerm) TakeTermFrom(id api.ChannelID, from api.Term) error {
	<-s.gate
	return s.heldTier.TakeTermFrom(id, from)
}

// TestASignalToTheTakerAfterTheSealLeavesTheRunningNodeWriting is R2-B1 of
// PR #2311's review: a SIGTERM to the taker after the running node sealed and
// before the taker answered ends the takeover (#2277), so the taker never
// answers, commits what it wrote and exits, and the running node takes its
// writer terms back and serves on. Answering would have taken both down: the
// running node hands over on the answer and the taker drains on the signal.
func TestASignalToTheTakerAfterTheSealLeavesTheRunningNodeWriting(t *testing.T) {
	cfg := handoffConfig(t, "news")
	tier := newHeldTier()
	running, done := runningNode(t, cfg, tier)
	addr := running.PublicAddr()
	logger := slog.New(slog.DiscardHandler)

	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	taker := slowTerm{newHeldTier(), make(chan struct{})}
	events := timeline.New()
	events.Hold()
	signals := make(chan os.Signal, 1)
	start := watchStart(signals, &monitor.Readiness{})
	defer start.end()
	wrote := make(chan error, 1)
	go func() { wrote <- takeOverWrites(start, taking, cfg, logger, taker, events, &atomic.Bool{}, nil) }()
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	signals <- syscall.SIGTERM
	<-start.stopped
	close(taker.gate)
	select {
	case err := <-wrote:
		if !errors.Is(err, errTakeoverEnded) {
			t.Fatalf("takeOverWrites returned %v after a SIGTERM before its answer, want errTakeoverEnded", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the signalled taker still waits")
	}
	if got, want := taker.askedFor(), []string{"term", "release", "seal"}; !slices.Equal(got, want) {
		t.Errorf("the signalled taker asked its tier %v, want %v: what it wrote committed", got, want)
	}
	taking.Close() // the taker exits
	want := []string{"seal", "term", "release"}
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !slices.Equal(tier.askedFor(), want); {
		if time.Now().After(deadline) {
			t.Fatalf("the running node asked its tier %v, want %v: it took its writer terms back",
				tier.askedFor(), want)
		}
		time.Sleep(time.Millisecond)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, addr); got != "running" {
		t.Errorf("after the taker was signalled %q answered, want the running node", got)
	}
}

// TestARunningNodeRefusesATakeoverItCannotSealAlike is the user's decisions
// of 2026-11-24 (the seal's commit and the same-cut gate): a taker that cut a position
// differently, or a running node that could not commit every pack it had
// open, ends the takeover with a refusal before anything is handed over. The
// taker's takeOverWrites exits having written nothing; the running node writes
// again and serves on.
func TestARunningNodeRefusesATakeoverItCannotSealAlike(t *testing.T) {
	for _, c := range []struct {
		name         string
		theirs       string
		sealErr      error
		runningAsked []string
	}{
		{name: "a divergent cut", theirs: "other", runningAsked: nil},
		{name: "a pack left open", theirs: "pack", sealErr: errors.New("one pack of 2 not committed"),
			runningAsked: []string{"seal", "release"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			tier := newHeldTier()
			tier.sealErr = c.sealErr
			// WaitCap is MaxInt64 under -timeout 0, and 2*MaxInt64 overflows.
			cfg.Listeners.DrainTimeout = config.Duration(min(cfg.Listeners.DrainTimeout.Duration(), time.Hour))
			drainTimeout := cfg.Listeners.DrainTimeout.Duration()
			tier.bound = 2 * drainTimeout // the work's bound, above the floor (#2359)
			running, done := runningNode(t, cfg, tier)
			addr := running.PublicAddr()
			logger, logged := captureLog(t)

			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			takerSockets()
			taker := newHeldTier()
			start := watchStart(make(chan os.Signal), &monitor.Readiness{})
			defer start.end()
			wrote := make(chan error, 1)
			go func() {
				wrote <- takeOverWrites(start, taking, cfg, logger, taker, timeline.New(), &atomic.Bool{}, nil)
			}()
			cutAlike(t, tier, taking, "pack", c.theirs)
			if err := sealOutcome(t, taking); err == nil || !strings.Contains(err.Error(), "refused") {
				t.Fatalf("the taker's outcome is %v, want a refusal", err)
			}
			select {
			case err := <-wrote:
				if !errors.Is(err, errTakeoverEnded) || exitFor(err) != exitFailure {
					t.Errorf("takeOverWrites returned %v, want errTakeoverEnded and a failed exit", err)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the refused taker still waits")
			}
			if got := taker.askedFor(); len(got) != 0 {
				t.Errorf("the refused taker asked its tier %v, want nothing written", got)
			}
			if got := strings.Count(logged.String(), "level=ERROR"); got != 1 {
				t.Errorf("want the taker's one ERROR, got %d:\n%s", got, logged)
			}
			if got := tier.askedFor(); !slices.Equal(got, c.runningAsked) {
				t.Errorf("the running node asked its tier %v, want %v", got, c.runningAsked)
			}
			tier.mu.Lock()
			given := tier.given
			tier.mu.Unlock()
			if c.sealErr != nil && given <= drainTimeout {
				t.Errorf("the takeover's seal was given %v, want its own bound %v, above drainTimeout %v",
					given, tier.bound, drainTimeout)
			}
			stillRuns(t, done)
			if got := whoAnswers(t, addr); got != "running" {
				t.Errorf("after the refusal %q answered, want the running node", got)
			}
		})
	}
}

// udpBranches starts n udp inputs' branches on loopback for the rest of the
// test, once each has bound the socket a takeover forwards, and returns a
// sender to each.
func udpBranches(t *testing.T, n int) []*net.UDPConn {
	t.Helper()
	inputs := make([]ingest.InputSpec, n)
	senders := make([]*net.UDPConn, n)
	for i := range inputs {
		probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		port := probe.LocalAddr().(*net.UDPAddr).Port
		_ = probe.Close()
		inputs[i] = ingest.InputSpec{
			Name:      fmt.Sprintf("in%d", i),
			Address:   ingest.Address{Transport: ingest.TransportUDP, Host: "127.0.0.1", Port: port},
			Tracks:    []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
			Limits:    demux.DefaultLimits(),
			Timescale: ingest.SourceTimescale(ingest.TransportUDP),
		}
		if senders[i], err = net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}); err != nil {
			t.Fatal(err)
		}
		sender := senders[i]
		t.Cleanup(func() { _ = sender.Close() })
	}
	units, _, err := ingest.Composite(ingest.CompositeOptions{
		Channel: "news", Clock: timing.SystemClock{}, Heartbeat: time.Hour, Inputs: inputs,
	})(t.Context())
	if err != nil {
		t.Fatalf("starting the branches: %v", err)
	}
	go func() {
		for range units {
		}
	}()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		sockets := ingest.DatagramSockets()
		for _, file := range sockets {
			_ = file.Close()
		}
		if len(sockets) >= n {
			return senders
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d udp inputs bound", len(sockets), n)
		}
	}
}

// aloneInAProcess runs t's test alone in a new process of this test binary and
// reports whether t is that run. A takeover's end stops its process's socket
// reads for good, and an earlier test's takeover in this process ended so.
func aloneInAProcess(t *testing.T) bool {
	t.Helper()
	const alone = "OPEN_ORIGIN_TEST_ALONE"
	if os.Getenv(alone) == t.Name() {
		return true
	}
	args := []string{"-test.run=^" + t.Name() + "$", "-test.v"}
	if deadline, ok := t.Deadline(); ok {
		args = append(args, "-test.timeout="+time.Until(deadline).String())
	}
	run := exec.CommandContext(t.Context(), os.Args[0], args...) //nolint:gosec // this test binary
	run.Env = append(os.Environ(), alone+"="+t.Name())
	if out, err := run.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Errorf("%s alone in a process: %v\n%s", t.Name(), err, out)
	}
	return false
}

// warnings is how many WARN lines logs holds besides the short send buffer's,
// which the host's net.core.wmem_max decides: Linux's default grants less
// than one forwarded input asks (#2314).
func warnings(logs string) int {
	return strings.Count(logs, "level=WARN") -
		strings.Count(logs, `level=WARN msg="hand-off send buffer smaller than requested"`)
}

// stoppedTaker is a process that connects to the running node's hand-off
// socket and reads nothing from it, having sent its hand-off protocol version
// as a taker does inside Takeover (#2348).
func stoppedTaker(t *testing.T, cfg *config.Config) *net.UnixConn {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: store.HandoffSocket(cfg.Node.SegDir), Net: "unix"})
	if err != nil {
		t.Fatalf("dialling the hand-off socket: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write(versionFrame(ingest.HandoffVersion)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// ended fails t unless the running node closed conn: what it sent then ends.
func ended(t *testing.T, conn *net.UnixConn) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	if _, err := io.Copy(io.Discard, conn); err != nil {
		t.Errorf("the running node left the hand-off connection open: %v", err)
	}
}

// TestATakerThatStopsReadingBeforeTheGateAgreesIsTakenBackFrom is #2314 at the
// node (N3 of PR #2335's review): a taker that reads nothing the running node
// forwards stalls the hand-off connection before the gate agrees, and the
// running node takes the takeover back with one WARN, never asking its tier to
// seal, and serves on.
func TestATakerThatStopsReadingBeforeTheGateAgreesIsTakenBackFrom(t *testing.T) {
	if !aloneInAProcess(t) {
		return
	}
	cfg := handoffConfig(t, "news")
	senders := udpBranches(t, 1)
	tier := newHeldTier()
	logs := &lockedLog{}
	running, done := runningNodeWith(t, cfg, tier, nil, nil, slog.New(slog.NewTextHandler(logs, nil)))
	taker := stoppedTaker(t, cfg)

	const stalled = "stopped reading what this node forwards before it sealed"
	payload := nullPackets()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(), stalled); {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never took back a takeover whose taker reads nothing:\n%s", logs)
		}
		for range 64 {
			_, _ = senders[0].Write(payload)
		}
		time.Sleep(time.Millisecond)
	}
	ended(t, taker)
	if got := warnings(logs.String()); got != 1 || strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("want the running node's one WARN taking the takeover back, got %d:\n%s", got, logs)
	}
	if got := tier.askedFor(); len(got) != 0 {
		t.Errorf("the running node asked its tier %v, want nothing: it never sealed", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, running.PublicAddr()); got != "running" {
		t.Errorf("after the take-back %q answered, want the running node", got)
	}
}

// queuedOn is how many bytes conn has received and not read, peeked into
// buffer, which holds more than conn can.
func queuedOn(t *testing.T, conn *net.UnixConn, buffer []byte) int {
	t.Helper()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Error(err) // on the node's goroutine: Fatal would not stop the test
	}
	queued := 0
	if err := raw.Read(func(fd uintptr) bool {
		queued, _, _ = syscall.Recvfrom(int(fd), buffer, syscall.MSG_PEEK|syscall.MSG_DONTWAIT)
		return true
	}); err != nil {
		t.Error(err) // on the node's goroutine: Fatal would not stop the test
	}
	return max(queued, 0)
}

// TestATakerThatStopsReadingWhileTheNodeSealsIsTakenBackFrom is #2314's
// other take-back at the node (N3 of PR #2335's review): the gate agreed, the
// taker stops reading while the running node seals, so the hand-off connection
// stalls before 'S' is sent. The node never tells the seal: it writes what it
// held with one WARN and serves on.
func TestATakerThatStopsReadingWhileTheNodeSealsIsTakenBackFrom(t *testing.T) {
	if !aloneInAProcess(t) {
		return
	}
	cfg := handoffConfig(t, "news")
	senders := udpBranches(t, 1)
	// The configured input is not the one carrying, so the gate has no track
	// to compare and agrees at once (#2313).
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	// Sealing, the node's udp reader forwards each datagram sent, one at a
	// time, until the connection takes none: it stalled.
	tier, connected := newHeldTier(), make(chan *net.UnixConn, 1)
	payload := nullPackets()
	tier.sealing = func() {
		taker, buffer := <-connected, make([]byte, 64<<20)
		// The hand-off's header carries the sockets, which a peek stops at:
		// read it, as a taker does before it stops.
		for queuedOn(t, taker, buffer) > 0 {
			oob := make([]byte, syscall.CmsgSpace(64*4))
			_, oobn, _, _, err := taker.ReadMsgUnix(buffer, oob)
			if err != nil {
				t.Error(err)
				return
			}
			messages, _ := syscall.ParseSocketControlMessage(oob[:oobn])
			for _, message := range messages {
				fds, _ := syscall.ParseUnixRights(&message)
				for _, fd := range fds {
					_ = syscall.Close(fd)
				}
			}
		}
		last := 0
		for sent := 0; sent < 1<<16; sent++ {
			_, _ = senders[0].Write(payload)
			deadline := time.Now().Add(time.Second)
			for queuedOn(t, taker, buffer) == last && time.Now().Before(deadline) {
				time.Sleep(50 * time.Microsecond)
			}
			now := queuedOn(t, taker, buffer)
			if now == last {
				return
			}
			last = now
		}
	}
	logs := &lockedLog{}
	running, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.NewTextHandler(logs, nil)))
	taker := stoppedTaker(t, cfg)
	connected <- taker

	waitLogged := func(line string) {
		t.Helper()
		for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(), line); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the running node never logged %q:\n%s", line, logs)
			}
		}
	}
	waitLogged("was told the seal; this node takes the takeover back, writes what it held and runs on")
	ended(t, taker)
	if got := warnings(logs.String()); got != 1 || strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("want the running node's one WARN taking the takeover back, got %d:\n%s", got, logs)
	}
	if got := tier.askedFor(); !slices.Equal(got, []string{"seal", "release"}) {
		t.Errorf("the running node asked its tier %v, want to seal and then release what it held", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, running.PublicAddr()); got != "running" {
		t.Errorf("after the take-back %q answered, want the running node", got)
	}
}

// TestATakerThatStopsReadingAfterItAnswersIsSaidOnceAndTheNodeExits is
// #2364, OUT-8's untakeable end at the node (#2314's decision 3): the taker
// read the seal, stopped reading what this node forwards, then answered. The
// node's End cannot tell it the newest position it packaged, so the node logs
// one ERROR naming the stalled taker and exits all the same.
func TestATakerThatStopsReadingAfterItAnswersIsSaidOnceAndTheNodeExits(t *testing.T) {
	if !aloneInAProcess(t) { // End stops this process's reads for good
		return
	}
	cfg := handoffConfig(t, "news")
	senders := udpBranches(t, 1)
	// The configured input is not the one carrying, so the gate has no track
	// to compare and agrees at once (#2313).
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	// Sealing, the taker reads the hand-off's header, which carries the
	// sockets a peek stops at, so all queued after it is what the node sends.
	tier, connected := newHeldTier(), make(chan *net.UnixConn, 1)
	buffer := make([]byte, 64<<20)
	tier.sealing = func() {
		taker := <-connected
		for queuedOn(t, taker, buffer) > 0 {
			oob := make([]byte, syscall.CmsgSpace(64*4))
			_, oobn, _, _, err := taker.ReadMsgUnix(buffer, oob)
			if err != nil {
				t.Error(err)
				return
			}
			messages, _ := syscall.ParseSocketControlMessage(oob[:oobn])
			for _, message := range messages {
				fds, _ := syscall.ParseUnixRights(&message)
				for _, fd := range fds {
					_ = syscall.Close(fd)
				}
			}
		}
	}
	logs := &lockedLog{}
	_, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.NewTextHandler(logs, nil)))
	taker := stoppedTaker(t, cfg)
	connected <- taker

	// The seal is the first thing queued after the header; the taker reads
	// nothing from here on.
	for deadline := time.Now().Add(testsupport.WaitCap(t)); queuedOn(t, taker, buffer) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never told the seal:\n%s", logs)
		}
	}
	// The node forwards each datagram sent, one at a time, until the
	// connection takes none: it stalled after the seal, and the node's reads
	// paused.
	payload, last := nullPackets(), queuedOn(t, taker, buffer)
	for sent := 0; ; sent++ {
		if sent == 1<<16 {
			t.Fatalf("the hand-off connection took %d datagrams and never stalled", sent)
		}
		_, _ = senders[0].Write(payload)
		deadline := time.Now().Add(time.Second)
		for queuedOn(t, taker, buffer) == last && time.Now().Before(deadline) {
			time.Sleep(50 * time.Microsecond)
		}
		now := queuedOn(t, taker, buffer)
		if now == last {
			break
		}
		last = now
	}
	if _, err := taker.Write([]byte{'A'}); err != nil { // the answer, as Taking.Answer writes it
		t.Fatal(err)
	}

	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil:\n%s", err, logs)
	}
	const untakeable = "answered but had not read what this node forwarded"
	if got := strings.Count(logs.String(), "level=ERROR"); got != 1 ||
		!strings.Contains(logs.String(), `level=ERROR msg="the process taking this node over `+untakeable) ||
		warnings(logs.String()) != 0 {
		t.Errorf("want the running node's one ERROR saying the taker that answered could not take its end, "+
			"and no WARN; got %d ERROR:\n%s", got, logs)
	}
	ended(t, taker)
}

// TestAShortHandoffSendBufferIsSaidOnce is #2314's decision 2 at the node (the
// user, 2026-11-24, as #2266's udp line): a send buffer the kernel grants short
// of the ask is one WARN naming net.core.wmem_max, however many takeovers try.
// Three forwarded sockets ask 12 MiB, past macOS's 8 MiB cap and a default
// Linux wmem_max.
func TestAShortHandoffSendBufferIsSaidOnce(t *testing.T) {
	cfg := handoffConfig(t, "news")
	udpBranches(t, 3)
	logs := &lockedLog{}
	_, done := runningNodeWith(t, cfg, newHeldTier(), nil, nil, slog.New(slog.NewTextHandler(logs, nil)))

	const gone = "went away before it sealed"
	for attempt := 1; attempt <= 2; attempt++ {
		taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatalf("takeOver: %v", err)
		}
		takerSockets()
		taking.Close()
		for deadline := time.Now().Add(testsupport.WaitCap(t)); strings.Count(logs.String(), gone) < attempt; time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("the running node never read attempt %d's taker as gone:\n%s", attempt, logs)
			}
		}
	}
	short := strings.Count(logs.String(), `msg="hand-off send buffer smaller than requested"`)
	if short != 1 || !strings.Contains(logs.String(), "sysctl=net.core.wmem_max") ||
		!strings.Contains(logs.String(), "requested_bytes=12582912") {
		t.Errorf("want one WARN of a short hand-off send buffer, asked 12582912, naming net.core.wmem_max; "+
			"got %d:\n%s", short, logs)
	}
	stillRuns(t, done)
}

// releasing is a taker's tier that wedges once it has released what it held,
// until gate closes: a taker frozen between its Release and its answer.
type releasing struct {
	*heldTier
	released, gate chan struct{}
}

func (r releasing) Release() error {
	err := r.heldTier.Release()
	close(r.released)
	<-r.gate
	return err
}

// TestATakerFencedAfterItsReleaseExits is #2347 (R2-2 of the #2343 review): a
// taker that took its term and released, then wedged past the drain timeout
// before its answer, resumes after the running node took its term back. It
// answered into the closed connection and served on, accepting on the shared
// listeners. Whether the running node's refusal reached it or was kept behind a
// full connection, it exits with one ERROR.
func TestATakerFencedAfterItsReleaseExits(t *testing.T) {
	for _, arrived := range []bool{false, true} {
		t.Run(fmt.Sprintf("refusal arrived %v", arrived), func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			cfg.Listeners.DrainTimeout = config.Duration(time.Second) // what a red run waits out
			path := filepath.Join(cfg.Node.SegDir, "timeline.db")
			running, err := timeline.Open(path, nil) // the segdir's database, as each process opens it
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = running.Close() }()
			mine, err := timeline.Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = mine.Close() }()
			held, err := running.TakeTerm("news")
			if err != nil {
				t.Fatal(err)
			}

			// The running node's half as serveHandoff's runs once the answer did
			// not come: it refuses, or its refusal is kept behind a full
			// connection, then takes its term back, and only then closes.
			socket := store.HandoffSocket(cfg.Node.SegDir)
			if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
				t.Fatal(err)
			}
			listener, err := ingest.ListenHandoff(socket)
			if err != nil {
				t.Fatal(err)
			}
			released, gate, exited := make(chan struct{}), make(chan struct{}), make(chan struct{})
			tookBack := make(chan struct{})
			served := make(chan error, 1)
			go func() {
				served <- ingest.ServeHandoff(listener, func() ingest.Offer { return ingest.Offer{} },
					func(h *ingest.Handover) {
						if err := h.Seal(map[api.ChannelID]api.Term{"news": held}); err != nil {
							t.Error(err)
							close(gate)
							return
						}
						<-released
						if arrived { // the taker reads the refusal before the take-back
							h.Refuse(errors.New("the taker did not answer"))
							close(gate)
							<-exited
						}
						if _, err := running.TakeTerm("news"); err != nil {
							t.Error(err)
						}
						close(tookBack)
						if !arrived {
							close(gate)
						}
					})
			}()
			defer func() { _ = listener.Close(); <-served }()

			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			mine.Hold()
			tier := releasing{heldTier: newHeldTier(), released: released, gate: gate}
			tier.terms = mine
			logs := &lockedLog{}
			start := watchStart(make(chan os.Signal), &monitor.Readiness{})
			defer start.end()
			wrote := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(logs, nil)), tier, mine,
				&atomic.Bool{}, nil)
			close(exited)
			if !errors.Is(wrote, errTakeoverEnded) {
				t.Errorf("the fenced taker's takeOverWrites returned %v, want errTakeoverEnded", wrote)
			}
			if got := strings.Count(logs.String(), "level=ERROR"); got != 1 ||
				!strings.Contains(logs.String(), "took the takeover back before this node's answer reached it") {
				t.Errorf("want the fenced taker's one ERROR saying it exits, got %d:\n%s", got, logs)
			}
			if strings.Contains(logs.String(), "it writes from here on") {
				t.Errorf("the fenced taker said it writes from here on, want its ERROR alone:\n%s", logs)
			}
			<-tookBack
			if got, _ := running.WriterTerm("news"); got != held+2 {
				t.Errorf("the writer term is %d, want %d: the taker's, then the running node's take-back", got, held+2)
			}
		})
	}
}

// rateSeen is a channel's reporter that closes seen at the first arrival rate
// an input reports: its reader has read the socket.
type rateSeen struct {
	monitor.Reporter
	once sync.Once
	seen chan struct{}
}

func (r *rateSeen) IngestRate(string, float64, float64, time.Time) {
	r.once.Do(func() { close(r.seen) })
}

// TestATakerWhoseRunningNodeEndsWithoutAnEndReadsItsSockets is B1 of PR
// #2349's review: a running node that hands over but cannot write 'E' at once
// closes the connection with neither 'E' nor a take-back (#2314). The taker
// that answered and finds every term still its own hands its queues, and its
// readers go on to the sockets. Unhanded, they read nothing for the whole run.
func TestATakerWhoseRunningNodeEndsWithoutAnEndReadsItsSockets(t *testing.T) {
	if !aloneInAProcess(t) { // an earlier test's End stopped this process's reads for good
		return
	}
	cfg := handoffConfig(t, "news")
	cfg.Listeners.DrainTimeout = config.Duration(time.Second) // the catch-up 'E' would have carried
	bound, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	port := bound.LocalAddr().(*net.UDPAddr).Port
	file, err := bound.File()
	_ = bound.Close()
	if err != nil {
		t.Fatal(err)
	}
	input := ingest.InputSpec{
		Name:      "in",
		Address:   ingest.Address{Transport: ingest.TransportUDP, Host: "127.0.0.1", Port: port},
		Tracks:    []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
		Limits:    demux.DefaultLimits(),
		Timescale: ingest.SourceTimescale(ingest.TransportUDP),
	}

	// The running node's half as handOver's runs when its End finds the
	// connection full: sealed, answered, then closed with no 'E' and its
	// terms left to the taker.
	socket := store.HandoffSocket(cfg.Node.SegDir)
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := ingest.ListenHandoff(socket)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- ingest.ServeHandoff(listener,
			func() ingest.Offer { return ingest.Offer{Sockets: map[string]*os.File{input.Address.String(): file}} },
			func(h *ingest.Handover) {
				if err := h.Seal(map[api.ChannelID]api.Term{"news": 0}); err != nil {
					t.Error(err)
					return
				}
				<-h.Answered()
			})
	}()
	defer func() { _ = listener.Close(); <-served }()

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	events := timeline.New()
	events.Hold()
	logs := &lockedLog{}
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	if err := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(logs, nil)), newHeldTier(), events,
		&atomic.Bool{}, nil); err != nil {
		t.Fatalf("takeOverWrites returned %v after the running node handed over, want nil:\n%s", err, logs)
	}
	if strings.Contains(logs.String(), "level=ERROR") ||
		!strings.Contains(logs.String(), "this node answered: it writes from here on") {
		t.Errorf("want a taker the running node handed over to to say it writes from here on, and no ERROR:\n%s",
			logs)
	}

	report := &rateSeen{
		Reporter: monitor.NewHealth(timing.SystemClock{}).Open("news", nil, []string{"in"}, false),
		seen:     make(chan struct{}),
	}
	units, _, err := ingest.Composite(ingest.CompositeOptions{
		Channel: "news", Clock: timing.SystemClock{}, Heartbeat: time.Hour, Inputs: []ingest.InputSpec{input},
		Report: report,
	})(t.Context())
	if err != nil {
		t.Fatalf("starting the input on the inherited socket: %v", err)
	}
	go func() {
		for range units {
		}
	}()
	sender, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	payload := nullPackets()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(10 * time.Millisecond) {
		select {
		case <-report.seen:
			return
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the taker's reader never read the socket the running node handed over: its queue stayed open")
		}
		_, _ = sender.Write(payload)
	}
}
