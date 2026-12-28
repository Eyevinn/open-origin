//go:build unix

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	"github.com/Eyevinn/open-origin/internal/ingest/handoff"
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
	dir := testsupport.ShortTempDir(t)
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
	sameCutIn(cfg, testsupport.WaitCap(t))
	return cfg
}

// sameCutIn gives every channel of cfg the d whose same-cut bound is bound
// (sameCutBound).
func sameCutIn(cfg *config.Config, bound time.Duration) {
	for id, channel := range cfg.Channels {
		channel.SegmentDuration = config.Duration(bound / sameCutPositions)
		cfg.Channels[id] = channel
	}
}

// pulled feeds the news channel's input over transport; an hls-pull one pulls
// an origin and has its first read applied.
func pulled(cfg *config.Config, transport string) {
	channel := cfg.Channels["news"]
	in := channel.Inputs["in"]
	in.Address.Transport = transport
	if transport == ingest.TransportHLSPull || strings.HasPrefix(transport, ingest.TransportHLSPull+" ") {
		in.Address = config.Address{Transport: ingest.TransportHLSPull, URL: "http://127.0.0.1/master.m3u8"}
		channel.FirstRead = true
	}
	channel.Inputs["in"] = in
	cfg.Channels["news"] = channel
}

// heldTier is a spill tier as a takeover uses it: it records what it was
// asked, seals with sealErr once sealing has run, and tells its observer each
// pack packaged. Its SealBound answers bound when that is above the floor, and
// Seal records how long its context gave it.
type heldTier struct {
	sealErr  error
	bound    time.Duration
	sealing  func()              // what happens while the node seals; nil is nothing
	releases func()              // what happens as the node releases, before it does; nil is nothing
	terms    *timeline.InProcess // where its terms are taken, the database both processes share; nil takes none
	observed chan struct{}       // closed at the first observer installed

	mu        sync.Mutex
	unwritten []store.Unwritten // what Unwritten hands over, once
	asked     []string
	observe   func(api.TrackRef, int64, []byte)
	given     time.Duration // what the seal's context left when Seal began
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

func (h *heldTier) Release() ([]store.Unwritten, error) {
	if h.releases != nil {
		h.releases()
	}
	h.ask("release")
	return nil, nil
}
func (h *heldTier) Drop() { h.ask("drop") }

// Unwritten hands over h.unwritten once, as store.Spill's does.
func (h *heldTier) Unwritten() []store.Unwritten {
	h.mu.Lock()
	defer h.mu.Unlock()
	runs := h.unwritten
	h.unwritten = nil
	return runs
}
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
func cutAlike(t *testing.T, tier *heldTier, taking *handoff.Taking, ours, theirs string) {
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
func sealOutcome(t *testing.T, taking *handoff.Taking) error {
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
		timing.SystemClock{}, nil, nil, newHeldTier(), make(chan answeredTakeover), nil)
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
		file := handoff.TakeInherited(key)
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

	serveHandoff(cfg, logger, nil, timeline.New(), config.NewStore(cfg), timing.SystemClock{}, nil, nil, nil, nil, nil)()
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
		Public: answering(name), Inherited: handoff.TakeInherited})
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
// input carries each channel, and the logger it logs on. A node whose channels
// start on stages gates only those its hub runs, as serve's does; one with
// none started gates every configured channel.
func runningNodeWith(t *testing.T, cfg *config.Config, tier *heldTier, stages hub.Stages, health *monitor.Health,
	logger *slog.Logger) (*output.Listeners, <-chan error) {
	t.Helper()
	return runningNodeTraced(t, cfg, tier, stages, health, logger, nil)
}

// runningNodeTraced is runningNodeWith with its hub's trace, each lifecycle
// transition of its channels, given to trace; nil traces nothing.
func runningNodeTraced(t *testing.T, cfg *config.Config, tier *heldTier, stages hub.Stages, health *monitor.Health,
	logger *slog.Logger, trace func(hub.TraceEvent)) (*output.Listeners, <-chan error) {
	t.Helper()
	listeners, served := bindAnswering(t, cfg, "running")
	answers := make(chan answeredTakeover)
	events := tier.terms // the database the seal reads the terms from
	if events == nil {
		events = timeline.New()
	}
	channels := hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: logger, Stages: noStages})
	var runs func() []hub.State
	if stages != nil {
		channels = hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: logger, Stages: stages,
			Trace: trace})
		channels.Start(t.Context())
		runs = channels.Snapshot
	}
	t.Cleanup(serveHandoff(cfg, logger, listeners, events, config.NewStore(cfg), timing.SystemClock{},
		health, runs, tier, answers, nil))
	node := supervision{
		logger: logger, clock: timing.SystemClock{}, configs: config.NewStore(cfg),
		readiness: &monitor.Readiness{}, listeners: listeners, served: served, answers: answers,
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
		if file := handoff.TakeInherited(key); file != nil {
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
		wrote <- takeOverWrites(start, taking, cfg, logger, taker, ringless(), events, &atomic.Bool{}, nil)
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

// missingRows counts the closed missing spans the log's file holds for
// newsTrack that the volume did not keep, as a third process reading it sees
// them: each span to its rows.
func missingRows(t *testing.T, path string) map[[2]int64]int {
	t.Helper()
	reader, err := timeline.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	return unkeptRows(t, reader)
}

// unkeptRows is missingRows over one process's view of the log.
func unkeptRows(t *testing.T, log *timeline.InProcess) map[[2]int64]int {
	t.Helper()
	rows, err := log.QueryChannel(newsTrack.Channel, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	out := map[[2]int64]int{}
	for _, row := range rows {
		if row, ok := row.(api.SegmentsMissing); ok && row.Unkept && row.ConfigID == newsTrack.ConfigID &&
			row.Track == newsTrack.Track {
			out[[2]int64{row.From, row.To}]++
		}
	}
	return out
}

// TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered is #2576's
// first case at a takeover: a refused position the running node's ring still
// holds is never let go, so it would reach no mark. Once the taker answered,
// and before the drop and the 'E', the running node marks it through its held
// log (D-2576-3), and the taker adopts the mark at its release (D-2576-2): the
// taker's view and a later process's read it as a closed span the volume did
// not keep. A takeover the seal refuses, or one taken back after the seal
// because the taker went away before it answered, marks nothing, in the file or
// in the running node's view, so the node runs on with no gap over media its
// ring serves, and the ring marks the position as it lets it go.
func TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered(t *testing.T) {
	for _, c := range []struct {
		name    string
		sealErr error
		gone    bool // the taker goes away after the seal, never answering
		want    map[[2]int64]int
	}{
		{name: "answered", want: map[[2]int64]int{{4, 6}: 2}},
		{name: "refused at the seal", sealErr: errors.New("one pack of 2 not committed"), want: map[[2]int64]int{}},
		{name: "taken back, the taker gone after the seal", gone: true, want: map[[2]int64]int{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			path := filepath.Join(cfg.Node.SegDir, "timeline.db")
			open := func() *timeline.InProcess {
				log, err := timeline.Open(path, nil) // the segdir's database, as each process opens it
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = log.Close() })
				return log
			}
			running, mine := open(), open()
			mine.Hold()
			tier := newHeldTier()
			tier.terms, tier.sealErr = running, c.sealErr
			tier.unwritten = []store.Unwritten{{Track: newsTrack, From: 4, To: 6}}
			logs := &lockedLog{}
			_, done := runningNodeWith(t, cfg, tier, nil, nil, slog.New(slog.NewTextHandler(logs, nil)))
			logger := slog.New(slog.DiscardHandler)
			taking, err := takeOver(t.Context(), cfg, logger)
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			takerSockets()
			start := watchStart(make(chan os.Signal), &monitor.Readiness{})
			defer start.end()
			wrote := make(chan error, 1)
			if !c.gone {
				go func() {
					wrote <- takeOverWrites(start, taking, cfg, logger, newHeldTier(), ringless(), mine, &atomic.Bool{},
						nil)
				}()
			}
			cutAlike(t, tier, taking, "pack", "pack")
			if err := sealOutcome(t, taking); (err == nil) != (c.sealErr == nil) {
				t.Fatalf("the taker's outcome is %v, want a refusal exactly when the seal fails", err)
			}
			if c.gone {
				taking.Close() // gone without answering
				const tookBack = "went away before it answered; this node takes its writer terms back and runs on"
				for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(),
					tookBack); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("the running node never took the takeover back:\n%s", logs)
					}
				}
			} else {
				select {
				case err := <-wrote:
					if (err == nil) != (c.sealErr == nil) {
						t.Fatalf("takeOverWrites: %v", err)
					}
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("the taker still waits")
				}
			}
			if c.sealErr == nil && !c.gone {
				if err := loopResult(t, done); err != nil {
					t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
				}
				if got := unkeptRows(t, mine); !maps.Equal(got, c.want) {
					t.Errorf("the taker's view holds the spans %v the volume did not keep, want %v: the running "+
						"node's mark, adopted at its release", got, c.want)
				}
			} else {
				stillRuns(t, done)
				if got := unkeptRows(t, running); len(got) != 0 {
					t.Errorf("the running node's view holds the spans %v the volume did not keep, want none: it "+
						"runs on, its ring serving them", got)
				}
			}
			if got := missingRows(t, path); !maps.Equal(got, c.want) {
				t.Errorf("the log's file holds the spans %v the volume did not keep, want %v", got, c.want)
			}
		})
	}
}

// TestATakerAnswersWithTheVolumesBytesWhereItCutUnlikeTheRunningNode is
// #2489's wiring: before it answers, takeOverWrites has its ring give up a
// position at or below the volume's newest committed one that it cut otherwise
// than the running node, so it serves the volume's bytes there, and its log
// write no concealment row for it; a position past the seal stays its own. Its
// journal says which concealment rows it withdrew, in one INFO line, since it
// logged them at append (the user, on #2491).
func TestATakerAnswersWithTheVolumesBytesWhereItCutUnlikeTheRunningNode(t *testing.T) {
	cfg := handoffConfig(t, "news")
	tier := newHeldTier()
	_, done := runningNode(t, cfg, tier)
	logs := &lockedLog{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()

	// The volume: the running node committed 0..2 of newsTrack.
	dir := t.TempDir()
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Minute, SegmentDuration: 2 * time.Second}
	}
	volume, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	ref := api.TrackRef{Channel: newsTrack.Channel, ConfigID: 1, Track: newsTrack.Track}
	theirs := func(seg int64) []byte { return []byte{byte(seg), 0xAA} }
	ours := func(seg int64) []byte { return []byte{byte(seg), 0xBB} }
	for seg := range int64(3) {
		if err := volume.Put(ref, seg, theirs(seg)); err != nil {
			t.Fatalf("Put(%d): %v", seg, err)
		}
	}
	if err := volume.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// The taker's ring: its own cut of 2, below the seal, and of 3, past it,
	// each concealed.
	spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	spill.Hold()
	segments := store.NewMemory(store.Options{WriteThrough: spill, Retention: retention})
	session, err := segments.OpenWrite(t.Context(), api.WriteScope{Channel: ref.Channel, ConfigID: ref.ConfigID})
	if err != nil {
		t.Fatalf("OpenWrite: %v", err)
	}
	defer func() { _ = session.Close() }()
	events := timeline.New()
	events.Hold()
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: ref.Channel, ConfigID: ref.ConfigID})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	defer func() { _ = appender.Close() }()
	// Its two rows ruling 0 missing, which the volume holds, and 3, which it
	// does not (#2501).
	for _, from := range []int64{0, 0, 3, 3} {
		if err := appender.Append(api.SegmentsMissing{ConfigID: ref.ConfigID, Track: ref.Track, From: from,
			To: from + 1}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	// And a concealment row for 1, which the taker never held in its ring (one
	// below its first position, as on a PDT-anchored pull).
	if err := appender.Append(api.SegmentConcealed{ConfigID: ref.ConfigID, Track: ref.Track, Position: 1,
		Policy: api.ConcealShort, Shortfall: 20 * time.Millisecond}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	for _, seg := range []int64{2, 3} {
		if err := errors.Join(session.AppendChunk(ref.Track, seg, ours(seg)),
			session.CompleteSegment(ref.Track, seg)); err != nil {
			t.Fatalf("writing %d: %v", seg, err)
		}
		if err := appender.Append(api.SegmentConcealed{ConfigID: ref.ConfigID, Track: ref.Track, Position: seg,
			Policy: api.ConcealShort, Shortfall: 20 * time.Millisecond}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	wrote := make(chan error, 1)
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, logger, newHeldTier(), segments, events, &atomic.Bool{}, nil)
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

	for seg, want := range map[int64][]byte{2: theirs(2), 3: ours(3)} {
		reader, size, err := segments.Read(ref, seg)
		if err != nil {
			t.Fatalf("Read(%d): %v", seg, err)
		}
		got, _ := io.ReadAll(io.NewSectionReader(reader, 0, size))
		if !slices.Equal(got, want) {
			t.Errorf("the answered taker serves %x at %d, want %x", got, seg, want)
		}
	}
	rows, err := events.QueryChannel(ref.Channel, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	var concealed, missing []int64
	for _, row := range rows {
		switch row := row.(type) {
		case api.SegmentConcealed:
			concealed = append(concealed, row.Position)
		case api.SegmentsMissing:
			missing = append(missing, row.From)
		}
	}
	if !slices.Equal(missing, []int64{3, 3}) {
		t.Errorf("the answered taker's log holds missing rows from %v, want 3's two: 0 is the volume's", missing)
	}
	if !slices.Equal(concealed, []int64{3}) {
		t.Errorf("the answered taker's log holds concealment rows for %v, want 3 alone: 1's and 2's bytes are "+
			"the volume's", concealed)
	}
	const withdrew = `level=INFO msg="withdrew the segment.concealed and segments.missing events for positions this node ` +
		`serves as the running node cut them" withdrawn="[news/1/v720/1 news/1/v720/2]" missing_withdrawn=[news/1/v720/0-1]`
	if got := strings.Count(logs.String(), withdrew); got != 1 {
		t.Errorf("the answered taker logged %d lines naming the rows it withdrew, want one: %s\n%s", got, withdrew,
			logs)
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

// TestTheRunningNodeLogsWhatItsGatePassedOnBeforeItSeals is what #2402's lane
// reads (the lead, 2026-11-27): a takeover that seals has passed the same-cut
// gate on digests, so the running node logs, before its seal line, each track
// the gate judged with the position both cut alike and both sha256s. The seal
// line alone is no proof: a gate with no track to judge passes at once.
func TestTheRunningNodeLogsWhatItsGatePassedOnBeforeItSeals(t *testing.T) {
	for _, transport := range []string{ingest.TransportUDP, ingest.TransportHLSPull} {
		t.Run(transport, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			pulled(cfg, transport)
			tier := newHeldTier()
			logs := &lockedLog{}
			runningNodeWith(t, cfg, tier, nil, nil, slog.New(slog.NewTextHandler(logs, nil)))
			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			takerSockets()
			cutAlike(t, tier, taking, "pack", "pack")
			if err := sealOutcome(t, taking); err != nil {
				t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
			}
			sum := sha256.Sum256([]byte("pack"))
			line := fmt.Sprintf("msg=%q channel=news track=%s position=1 sha256=%x taker_sha256=%[3]x",
				"the same-cut gate passed on this track: the taker cut a position as this node did", newsTrack.Track, sum)
			text := logs.String()
			gate, sealed := strings.Index(text, line), strings.Index(text, "sealed for the process taking this node over")
			if gate < 0 || sealed < 0 || gate > sealed || strings.Count(text, "the same-cut gate passed") != 1 {
				t.Errorf("want the one line\n%s\nlogged before the seal line:\n%s", line, text)
			}
		})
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

// TestARunningNodeStoppedBeforeTheAnswerWritesWhatItHeld is #2662 (the user,
// 2026-12-10, "Release + WARN"): a running node stopped (SIGTERM, SIGINT)
// after it sealed and before the taker answered returned with its writes still
// held, so the rows and Puts its drain made after the seal never reached the
// volume, and nothing said so. Its stop now ends the takeover as a take-back
// does, with one WARN, and returns only once what it held is written, so the
// log is closed after the release.
func TestARunningNodeStoppedBeforeTheAnswerWritesWhatItHeld(t *testing.T) {
	cfg := handoffConfig(t, "news")
	// The configured input is not the one carrying, so the gate has no track
	// to compare and agrees at once (#2313).
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	path := filepath.Join(cfg.Node.SegDir, "timeline.db")
	events, err := timeline.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	tier := newHeldTier()
	logs := &lockedLog{}
	listeners, served := bindAnswering(t, cfg, "running")
	defer stopServing(t, listeners, served)
	stop := serveHandoff(cfg, slog.New(slog.NewTextHandler(logs, nil)), listeners, events, config.NewStore(cfg),
		timing.SystemClock{}, health, nil, tier, make(chan answeredTakeover), nil)
	taker := stoppedTaker(t, cfg) // never answers
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(),
		"sealed for the process taking this node over"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never sealed:\n%s", logs)
		}
	}
	// A row the drain writes after the seal, which the log holds.
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "news", ConfigID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := appender.Append(api.ConfigurationOpened{ConfigID: 1, Grid: api.GridConfig{
		Timescale: timing.VideoTimescale, SegmentDuration: 2 * timing.VideoTimescale},
		Tracks: []api.TrackID{newsTrack.Track}, Opened: time.Now()}); err != nil {
		t.Fatal(err)
	}

	// runServe's deferred stop, then its deferred close of the log. The
	// release is held up until the test has seen it begin, so a stop that
	// does not wait for it has closed the log first.
	releasing, letGo := make(chan struct{}), make(chan struct{})
	tier.releases = func() { close(releasing); <-letGo }
	returned := make(chan struct{})
	go func() { stop(); _ = events.Close(); close(returned) }()
	select {
	case <-releasing:
	case <-returned:
		t.Fatalf("stop returned, and the log closed, before the running node released what it held:\n%s", logs)
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the running node never released what it held once stopped:\n%s", logs)
	}
	select { // an absence window: a stop that does not wait returns within it
	case <-returned:
		t.Fatalf("stop returned, and the log closed, while the running node was releasing what it held:\n%s", logs)
	case <-time.After(100 * time.Millisecond):
	}
	close(letGo)
	<-returned
	if got := tier.askedFor(); !slices.Equal(got, []string{"seal", "term", "release"}) {
		t.Errorf("the running node asked its tier %v by the time its stop returned, want to seal, take its "+
			"term back and release", got)
	}
	const line = "this node was stopped before the process taking it over answered; it ends the takeover"
	if text := logs.String(); warnings(text) != 1 || !strings.Contains(text, `level=WARN msg="`+line) ||
		strings.Contains(text, "level=ERROR") {
		t.Errorf("want the one WARN %q and no ERROR:\n%s", line, text)
	}
	ended(t, taker)
	reader, err := timeline.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if rows, err := reader.QueryChannel("news", time.Time{}, time.Time{}); err != nil || len(rows) != 1 {
		t.Errorf("the log's file holds %d rows of news (%v), want the one written after the seal", len(rows), err)
	}
}

// TestARunningNodeStoppedWhileItSealsNeverTellsTheTaker is #2662's review
// (r1 B3, N1): a running node stopped while its tier seals does not tell the
// taker it sealed, so the taker takes no writer term, and its refusal names
// the stop, which the taker's line carries.
func TestARunningNodeStoppedWhileItSealsNeverTellsTheTaker(t *testing.T) {
	cfg := handoffConfig(t, "news")
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	tier := newHeldTier()
	listeners, served := bindAnswering(t, cfg, "running")
	defer stopServing(t, listeners, served)
	stop := serveHandoff(cfg, slog.New(slog.DiscardHandler), listeners, timeline.New(), config.NewStore(cfg),
		timing.SystemClock{}, health, nil, tier, make(chan answeredTakeover), nil)
	returned := make(chan struct{})
	defer func() {
		select {
		case <-returned:
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("the running node's stop never returned, or the node never sealed to be stopped")
		}
	}()
	socket := &net.UnixAddr{Name: store.HandoffSocket(cfg.Node.SegDir), Net: "unix"}
	// The stop lands while the tier seals: the seal returns once the hand-off
	// socket, closed just after quit, refuses a connection.
	tier.sealing = func() {
		go func() { stop(); close(returned) }()
		for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
			conn, err := net.DialUnix("unix", nil, socket)
			if err != nil {
				return
			}
			_ = conn.Close()
			if time.Now().After(deadline) {
				t.Error("the hand-off socket still accepts after the stop")
				return
			}
		}
	}
	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	if err := sealOutcome(t, taking); err == nil {
		t.Error("the running node told the taker it sealed after it was stopped")
	}
	if refused := taking.Refused(); refused == nil || !strings.Contains(refused.Error(), errStoppedBeforeAnswer.Error()) {
		t.Errorf("the taker read the refusal %v, want one naming the stop", refused)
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
	wrote := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(takerLogs, nil)), taker, ringless(), timeline.New(),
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
	go func() {
		_ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), ringless(), events, &atomic.Bool{}, nil)
	}()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("pack")) // the running node packages; the taker cuts nothing
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
}

// TestATakerWhoseSRTDoorCannotBindSaysItServesOnWithNone is #2665 (4) (the
// user, 2026-12-10): a taker whose deferred SRT bind fails does not retry it,
// and its ERROR says it serves on with no srt door. The port is held by a plain
// UDP socket, not a second door: the door sets SO_REUSEADDR, which on Linux lets
// two doors share one port, so only a holder without it refuses the bind on
// every platform (#2808).
func TestATakerWhoseSRTDoorCannotBindSaysItServesOnWithNone(t *testing.T) {
	cfg := handoffConfig(t, "news")
	tier := newHeldTier()
	_, done := runningNode(t, cfg, tier)
	held, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("holding a port: %v", err)
	}
	defer func() { _ = held.Close() }()
	_, port, _ := net.SplitHostPort(held.LocalAddr().String())
	p, _ := strconv.Atoi(port)
	door, err := ingest.NewSRTDoor(ingest.SRTDoorOptions{Host: "127.0.0.1", Port: p, Clock: timing.SystemClock{},
		BindLater: true})
	if err != nil {
		t.Fatalf("building the taker's door: %v", err)
	}
	defer func() { _ = door.Close() }()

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
	logs := &lockedLog{}
	wrote := make(chan error, 1)
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(logs, nil)), newHeldTier(),
			ringless(), events, &atomic.Bool{}, door)
	}()
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
	if err := <-wrote; err != nil {
		t.Errorf("takeOverWrites returned %v, want nil: the taker serves on", err)
	}
	const line = `level=ERROR msg="the srt door could not take the running node's port; this node serves on ` +
		`with no srt door, and does not retry the bind" error=`
	if logged := logs.String(); strings.Count(logged, line) != 1 {
		t.Errorf("a failed deferred srt bind did not say once that the taker serves on with no srt door:\n%s", logged)
	}
}

// TestATakerCatchesUpOnlyOnTheTracksTheRunningNodeForwards is #2337: the
// taker serves its doors only once it has caught up, so a position the running
// node packaged of an eRTMP-fed track during the takeover, which the taker can
// package only once its doors serve, held both until the drain timeout and
// failed the channel. The taker catches up on forwarded tracks only (the user,
// 2026-11-24): with none, it has caught up once the node ends; a udp- or
// rtp-fed track still holds it until it has packaged the node's newest
// position (#2364: an rtp input is forwarded as a udp one is), and so does an
// hls-pull-fed one once its first read is applied: the taker pulls it itself,
// and the gate judges it (#2402); before that read it is not gated.
func TestATakerCatchesUpOnlyOnTheTracksTheRunningNodeForwards(t *testing.T) {
	const awaiting = ingest.TransportHLSPull + " awaiting its first read"
	for _, transport := range []string{ingest.TransportERTMP, ingest.TransportUDP, ingest.TransportRTP,
		ingest.TransportHLSPull, awaiting} {
		t.Run(transport, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			pulled(cfg, transport)
			if transport == awaiting {
				channel := cfg.Channels["news"]
				channel.FirstRead = false
				cfg.Channels["news"] = channel
			}
			tier := newHeldTier()
			_, done := runningNode(t, cfg, tier)
			logger := slog.New(slog.DiscardHandler)

			taking, err := takeOver(t.Context(), cfg, logger)
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			forwarded := transport != ingest.TransportERTMP && transport != awaiting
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
			go func() {
				_ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), ringless(), events, &atomic.Bool{}, nil)
			}()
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
	go func() {
		_ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), ringless(), events, &atomic.Bool{}, nil)
	}()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("srt-fed")) // the running node packages; the taker cuts nothing
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
}

// TestTheGateJudgesTheTracksItsStartForwarded is the close-out audit's gap 13
// (#2790): the gate judges the tracks the running node forwarded when it
// started (GateOn, once), and a carrying input that changes while it waits
// changes none of them. Here the udp active carries news at the gate's start
// and fails over to the srt standby mid-gate; the taker, forwarded the udp
// track until then, cuts none of it, and the press is refused at the same-cut
// bound. Re-judged by the input carrying at the bound, it would seal on
// nothing compared.
func TestTheGateJudgesTheTracksItsStartForwarded(t *testing.T) {
	cfg := handoffConfig(t, "news")
	const bound = 500 * time.Millisecond
	sameCutIn(cfg, bound)
	channel := cfg.Channels["news"]
	active := channel.Inputs["in"]
	active.Role = config.InputActive
	channel.Inputs["in"] = active
	channel.Inputs["backup"] = config.Input{Role: config.InputStandby, Tracks: active.Tracks,
		Address: config.Address{Transport: ingest.TransportSRT, Mode: "listener", StreamID: "news"}}
	health := monitor.NewHealth(timing.SystemClock{})
	report := health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false)
	report.InputActive("in", true) // the udp active carries news as the gate starts
	report.InputActive("backup", false)
	tier := newHeldTier()
	_, done := runningNodeWith(t, cfg, tier, nil, health, slog.New(slog.DiscardHandler))
	logger := slog.New(slog.DiscardHandler)

	taking, err := takeOver(t.Context(), cfg, logger)
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	defer start.end()
	go func() {
		_ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), ringless(), timeline.New(), &atomic.Bool{}, nil)
	}()
	<-tier.observed                 // the gate started: it observes once it judges
	report.InputActive("in", false) // the arbiter fails the udp active over mid-gate
	report.InputActive("backup", true)
	tier.packaged(newsTrack, 1, []byte("pack")) // the taker cuts nothing
	const names = "within the same-cut bound of 500ms"
	if err := sealOutcome(t, taking); err == nil || !strings.Contains(err.Error(), names) {
		t.Fatalf("the taker's outcome is %v, want a refusal naming %q: the gate judged the tracks carried "+
			"when it ended, not when it started", err, names)
	}
	stillRuns(t, done)
}

// TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn is the bound of #2313
// (the user, 2026-11-24): a gate not agreed when its bound passes refuses the
// takeover with an ERROR, and the running node serves on. Here the taker cuts
// nothing of a udp-fed track, as of a udp input silent at the takeover; with no
// bound the running node waited with no line, and the taker with it. The bound
// is the same cut's own, from d, and not the drain timeout, which is shorter
// here (#2469): the refusal comes no sooner and names the bound and its d. An
// hls-pull-fed track is judged as well, though forwarded nothing (#2402, the
// user 2026-11-27): a taker that cuts none of what the node pulls is refused,
// where sealing would leave the positions between the two pulls a hole.
func TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn(t *testing.T) {
	for _, transport := range []string{ingest.TransportUDP, ingest.TransportHLSPull} {
		t.Run(transport, func(t *testing.T) { refusedNeverAgreeing(t, transport) })
	}
}

func refusedNeverAgreeing(t *testing.T, transport string) {
	cfg := handoffConfig(t, "news")
	pulled(cfg, transport)
	cfg.Listeners.DrainTimeout = config.Duration(10 * time.Millisecond)
	const bound = 500 * time.Millisecond
	sameCutIn(cfg, bound)
	tier := newHeldTier()
	logged := &lockedLog{} // the node writes while the test reads
	running, done := runningNodeWith(t, cfg, tier, nil, nil, slog.New(slog.NewTextHandler(logged, nil)))
	addr := running.PublicAddr()

	began := time.Now()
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
		wrote <- takeOverWrites(start, taking, cfg, slog.New(slog.DiscardHandler), newHeldTier(), ringless(), timeline.New(),
			&atomic.Bool{}, nil)
	}()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("pack")) // the taker cuts nothing
	err = sealOutcome(t, taking)
	if waited := time.Since(began); waited < bound {
		t.Errorf("the running node refused after %v, before the same-cut bound of %v: it waited the drain "+
			"timeout of %v instead", waited, bound, cfg.Listeners.DrainTimeout.Duration())
	}
	const names = "within the same-cut bound of 500ms (5 positions of d 100ms, the largest segment duration " +
		"among the channels it forwards)"
	if err == nil || !strings.Contains(err.Error(), names) {
		t.Fatalf("the taker's outcome is %v, want a refusal naming %q", err, names)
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
		!strings.Contains(logged.String(), "the takeover is refused before the seal") ||
		!strings.Contains(logged.String(), names) {
		t.Errorf("want the running node's one ERROR refusing the takeover, naming %q, got %d:\n%s", names, got,
			logged)
	}
	if got := tier.askedFor(); len(got) != 0 {
		t.Errorf("the running node asked its tier %v, want nothing: it never sealed", got)
	}
	stillRuns(t, done)
	if got := whoAnswers(t, addr); got != "running" {
		t.Errorf("after the refusal %q answered, want the running node", got)
	}
}

// TestASameCutBoundIsFivePositionsOfTheLargestForwardedD is #2469's
// derivation: five positions of the largest d among the channels whose tracks
// the node forwards, or among all its channels when it forwards none; the
// drain timeout is not read. With no d, no channel or none whose d is read yet
// (an hls-pull channel before its first read), the drain timeout bounds the
// wait for the taker's version alone (the user on PR #2472). The refusal names
// where its bound came from (review r1 of PR #2472).
func TestASameCutBoundIsFivePositionsOfTheLargestForwardedD(t *testing.T) {
	withD := func(ds map[api.ChannelID]time.Duration) *config.Config {
		var ids []api.ChannelID
		for id := range ds {
			ids = append(ids, id)
		}
		cfg := handoffConfig(t, ids...)
		for id, d := range ds {
			channel := cfg.Channels[id]
			channel.SegmentDuration = config.Duration(d)
			cfg.Channels[id] = channel
		}
		cfg.Listeners.DrainTimeout = config.Duration(time.Second)
		return cfg
	}
	three := withD(map[api.ChannelID]time.Duration{"news": 2 * time.Second, "trial": 3200 * time.Millisecond,
		"film": 6 * time.Second})
	for _, c := range []struct {
		cfg       *config.Config
		forwarded map[api.ChannelID][]api.TrackID
		bound     time.Duration
		within    string
	}{
		{three, map[api.ChannelID][]api.TrackID{"news": {newsTrack.Track}}, 10 * time.Second,
			"the same-cut bound of 10s (5 positions of d 2s, the largest segment duration among the channels it forwards)"},
		{three, map[api.ChannelID][]api.TrackID{"news": {newsTrack.Track}, "trial": {newsTrack.Track}}, 16 * time.Second,
			"the same-cut bound of 16s (5 positions of d 3.2s, the largest segment duration among the channels it forwards)"},
		{three, map[api.ChannelID][]api.TrackID{}, 30 * time.Second,
			"the same-cut bound of 30s (5 positions of d 6s, the largest segment duration among all its channels, " +
				"as it forwards none: only the taker's version is waited for)"},
		{withD(map[api.ChannelID]time.Duration{"pull": 0}), map[api.ChannelID][]api.TrackID{}, time.Second,
			"the drain timeout of 1s (no channel has a segment duration yet, as an hls-pull channel has none " +
				"before its first read: only the taker's version is waited for)"},
		// #2475: a forwarded channel with no d yet (hls-pull and udp, before
		// the first read) beside a relay with one.
		{withD(map[api.ChannelID]time.Duration{"news": 0, "trial": 3200 * time.Millisecond}),
			map[api.ChannelID][]api.TrackID{"news": {newsTrack.Track}}, time.Second,
			"the drain timeout of 1s (no channel it forwards has a segment duration yet, as an hls-pull channel " +
				"has none before its first read: the taker's cuts on them and its version are waited for)"},
		{withD(nil), map[api.ChannelID][]api.TrackID{}, time.Second,
			"the drain timeout of 1s (this node has no channel, so no cut to share: only the taker's version is waited for)"},
	} {
		if bound, within := sameCutBound(c.cfg, c.forwarded); bound != c.bound || within != c.within {
			t.Errorf("sameCutBound forwarding %v = %v, %q, want %v, %q", c.forwarded, bound, within, c.bound, c.within)
		}
	}
}

// TestAnEmptyNodeIsTakenOverWithNoCutButNotByAnotherVersion is the user's
// answer on PR #2472 (#2469): a node with no channel has no cut to share, so
// a taker of its version whose frame comes a few milliseconds after the
// hand-off is not refused: the node seals. The version is still checked: a
// silent taker, version 0, is refused at the drain timeout, as before #2469.
func TestAnEmptyNodeIsTakenOverWithNoCutButNotByAnotherVersion(t *testing.T) {
	takeOverEmpty := func(t *testing.T, cfg *config.Config, send []byte) (*heldTier, *lockedLog) {
		t.Helper()
		tier := newHeldTier()
		logged := &lockedLog{} // the node writes while the test reads
		runningNodeWith(t, cfg, tier, nil, nil, slog.New(slog.NewTextHandler(logged, nil)))
		conn, err := net.Dial("unix", store.HandoffSocket(cfg.Node.SegDir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		time.Sleep(20 * time.Millisecond) // the taker's version comes a little after the hand-off
		if _, err := conn.Write(send); err != nil {
			t.Fatalf("the running node ended the hand-off before its taker's version came (%v):\n%s", err, logged)
		}
		return tier, logged
	}
	t.Run("this version", func(t *testing.T) {
		tier, logged := takeOverEmpty(t, handoffConfig(t), versionFrame(handoff.Version))
		for deadline := time.Now().Add(testsupport.WaitCap(t)); !slices.Contains(tier.askedFor(), "seal"); time.Sleep(time.Millisecond) {
			if strings.Contains(logged.String(), "refused") || time.Now().After(deadline) {
				t.Fatalf("an empty node did not seal for a taker of its version; its tier was asked %v:\n%s",
					tier.askedFor(), logged)
			}
		}
	})
	t.Run("no version", func(t *testing.T) {
		cfg := handoffConfig(t)
		cfg.Listeners.DrainTimeout = config.Duration(100 * time.Millisecond)
		tier, logged := takeOverEmpty(t, cfg, nil)
		const names = "the taker version 0 (none sent: a build from before versions), within the drain timeout " +
			"of 100ms (this node has no channel, so no cut to share: only the taker's version is waited for)"
		for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logged.String(), names); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("an empty node did not refuse a taker that sent no version with %q:\n%s", names, logged)
			}
		}
		if got := tier.askedFor(); slices.Contains(got, "seal") {
			t.Errorf("an empty node sealed for a taker that sent no version: its tier was asked %v", got)
		}
	})
}

// TestTheGateJudgesOnlyTheChannelsTheNodeRuns is review r4's B5 on PR #2482:
// the gate is built from the configuration, and must every track it names be
// cut alike (#2402), a configured channel the hub refused admission packages
// nothing on either process and would hold every press until the same-cut
// bound refused it, where base sealed. The node here really refuses one: its
// maxChannels is 1, so of news and other, other is refused at_capacity. Its
// tracks are not gated, and the press seals once news is cut alike. The other
// way round still refuses the press at the bound (#2402's B4): a declared track
// of a channel it runs that the taker never cuts, and a whole channel it runs
// (maxChannels 2 here) that a taker refusing it at its own capacity never cuts
// a position of, this node having packaged none of it yet either. A channel
// the hub admitted that then failed terminally packages nothing either, so is
// not gated (the close-out audit's gap 5, #2790): judged, one failed udp
// channel would have had every press refused.
func TestTheGateJudgesOnlyTheChannelsTheNodeRuns(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxChannels int
		uncut       bool // news declares a second track the taker never cuts
		fails       bool // other's source fails it terminally before the press
		refused     bool // the press is refused at the bound
	}{
		{name: "a refused channel is not gated", maxChannels: 1},
		{name: "a failed channel is not gated", maxChannels: 2, fails: true},
		{name: "a running channel's uncut track still is", maxChannels: 1, uncut: true, refused: true},
		{name: "a running channel the taker does not run still is", maxChannels: 2, refused: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := handoffConfig(t, "news", "other")
			cfg.Node.Role, cfg.Node.MaxChannels, cfg.Node.MaxUnits = "all-in-one", tc.maxChannels, 1000
			const bound = 2 * time.Second // what the red run waits out
			sameCutIn(cfg, bound)
			if tc.uncut {
				in := cfg.Channels["news"].Inputs["in"]
				in.Tracks = append(slices.Clone(in.Tracks), config.Track{Name: "audio"})
				cfg.Channels["news"].Inputs["in"] = in
			}
			idle := func(o hub.StageOptions) (hub.Source, hub.Sink) {
				source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
					if tc.fails && o.ID == "other" {
						return nil, nil, fmt.Errorf("other cannot be packaged: %w", hub.ErrPermanentDefect)
					}
					media, events := make(chan api.MediaUnit), make(chan api.SourceEvent)
					go func() { <-ctx.Done(); close(media); close(events) }()
					return media, events, nil
				}
				sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
					<-ctx.Done()
					return nil
				}
				return source, sink
			}
			tier := newHeldTier()
			logs := &lockedLog{}
			failed := make(chan struct{}, 1)
			trace := func(e hub.TraceEvent) {
				if e.Channel == "other" && e.Fatal {
					failed <- struct{}{}
				}
			}
			runningNodeTraced(t, cfg, tier, idle, nil, slog.New(slog.NewTextHandler(logs, nil)), trace)
			if tc.fails {
				select { // the press after other failed, so the gate's snapshot reads it failed
				case <-failed:
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("other never failed, so the test judges nothing")
				}
			}
			const notAdmitted = `msg="channel not admitted" channel=other reason=at_capacity`
			if runsOther := !strings.Contains(logs.String(), notAdmitted); runsOther != (tc.maxChannels > 1) {
				t.Fatalf("the running node runs other: %v, want %v, so the test judges nothing:\n%s", runsOther,
					tc.maxChannels > 1, logs)
			}
			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			takerSockets()
			cutAlike(t, tier, taking, "pack", "pack")
			err = sealOutcome(t, taking)
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "within the same-cut bound of 2s") {
					t.Errorf("the taker's outcome is %v, want a refusal at the same-cut bound: a track this node "+
						"runs was never cut", err)
				}
				return
			}
			if err != nil {
				t.Errorf("the running node refused (%v) although every channel it runs was cut alike: it "+
					"gated other, which it refused at capacity or which failed", err)
			}
		})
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
	go func() {
		_ = takeOverWrites(start, taking, cfg, logger, newHeldTier(), ringless(), events, &atomic.Bool{}, nil)
	}()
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
// answers and exits having written nothing (#2516), and the running node takes
// its writer terms back and serves on. Answering would have taken both down:
// the running node hands over on the answer and the taker drains on the signal.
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
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, logger, taker, ringless(), events, &atomic.Bool{}, nil)
	}()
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
	if got, want := taker.askedFor(), []string{"term"}; !slices.Equal(got, want) {
		t.Errorf("the signalled taker asked its tier %v, want %v: it writes nothing before the running node "+
			"acknowledged its answer", got, want)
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
// again and serves on. A divergent cut's refusal names the track cut
// differently, on a udp-fed channel and an hls-pull one alike (OUT-8, the
// close-out audit's gap 13, #2790).
func TestARunningNodeRefusesATakeoverItCannotSealAlike(t *testing.T) {
	for _, c := range []struct {
		name         string
		transport    string // news's input's; empty is udp
		theirs       string
		sealErr      error
		runningAsked []string
		names        string // what the refusal names, beside "refused"
	}{
		{name: "a divergent cut", theirs: "other", runningAsked: nil, names: string(newsTrack.Track)},
		{name: "a divergent cut of a pulled track", transport: ingest.TransportHLSPull, theirs: "other",
			runningAsked: nil, names: string(newsTrack.Track)},
		{name: "a pack left open", theirs: "pack", sealErr: errors.New("one pack of 2 not committed"),
			runningAsked: []string{"seal", "release"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			if c.transport != "" {
				pulled(cfg, c.transport)
			}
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
				wrote <- takeOverWrites(start, taking, cfg, logger, taker, ringless(), timeline.New(), &atomic.Bool{}, nil)
			}()
			cutAlike(t, tier, taking, "pack", c.theirs)
			if err := sealOutcome(t, taking); err == nil || !strings.Contains(err.Error(), "refused") ||
				!strings.Contains(err.Error(), c.names) {
				t.Fatalf("the taker's outcome is %v, want a refusal naming %q", err, c.names)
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
		sockets := handoff.DatagramSockets()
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
	if _, err := conn.Write(versionFrame(handoff.Version)); err != nil {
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

// TestATakeBackBeforeTheSealWarnsOnceThatTheTakerMarkedTheTimeline is #2686's
// pre-seal take-back: a taker whose Open failed marks the timeline file both
// share (openTimeline) and goes away before the gate agrees. The running node
// held nothing, so no Release reads the marker; its take-back says once that
// the next start sets the file aside, and its later rows go on in memory.
func TestATakeBackBeforeTheSealWarnsOnceThatTheTakerMarkedTheTimeline(t *testing.T) {
	cfg := handoffConfig(t, "news")
	listeners, served := bindAnswering(t, cfg, "running")
	t.Cleanup(func() { stopServing(t, listeners, served) })
	logs := &lockedLog{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	path := store.TimelineDatabase(cfg.Node.SegDir)
	events, err := timeline.Open(path, logger)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = events.Close() })
	t.Cleanup(serveHandoff(cfg, logger, listeners, events, config.NewStore(cfg), timing.SystemClock{}, nil, nil,
		newHeldTier(), make(chan answeredTakeover), nil))
	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	takerSockets()
	if err := timeline.MarkUntrusted(path); err != nil { // the taker's failed Open
		t.Fatal(err)
	}
	taking.Close()

	const gone = "went away before it sealed; this node runs on"
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(), gone); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never took back a takeover whose taker went away:\n%s", logs)
		}
	}
	const marker = `level=WARN msg="another process sharing the timeline database`
	if got := strings.Count(logs.String(), marker); got != 1 || warnings(logs.String()) != 2 {
		t.Errorf("the take-back logged %d WARN lines naming the taker's marker, want 1 beside its own:\n%s", got, logs)
	}
	events.Hold() // a later takeover's seal and take-back: the file is gone, so it says nothing more
	if err := events.Release(nil); err != nil {
		t.Fatalf("a later Release: %v", err)
	}
	if got := strings.Count(logs.String(), marker); got != 1 {
		t.Errorf("after a later Release the node logged the taker's marker %d times, want once:\n%s", got, logs)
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

// sendUntilStalled sends a datagram on sender, one at a time, until the
// running node's hand-off connection to taker stalls. Each wait is on the
// datagram queued on taker or on the stall (handoff.Stalls), never on a timed
// silence, and gives up at WaitCap (#2386).
func sendUntilStalled(t *testing.T, sender *net.UDPConn, taker *net.UnixConn, buffer []byte) error {
	t.Helper()
	payload, before, last := nullPackets(), handoff.Stalls(), queuedOn(t, taker, buffer)
	for sent := 0; sent < 1<<16; sent++ {
		_, _ = sender.Write(payload)
		deadline := time.Now().Add(testsupport.WaitCap(t))
		for handoff.Stalls() == before && queuedOn(t, taker, buffer) == last {
			if time.Now().After(deadline) {
				return fmt.Errorf("the running node neither forwarded datagram %d nor stalled", sent)
			}
			time.Sleep(50 * time.Microsecond)
		}
		if handoff.Stalls() != before {
			return nil
		}
		last = queuedOn(t, taker, buffer)
	}
	return fmt.Errorf("the hand-off connection took %d datagrams and never stalled", 1<<16)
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
		if err := sendUntilStalled(t, senders[0], taker, buffer); err != nil {
			t.Error(err) // on the node's goroutine: Fatal would not stop the test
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
	// The connection stalls after the seal, and the node's reads pause.
	if err := sendUntilStalled(t, senders[0], taker, buffer); err != nil {
		t.Fatalf("%v:\n%s", err, logs)
	}
	if _, err := taker.Write([]byte{'A'}); err != nil { // the answer, as Taking.Answer writes it
		t.Fatal(err)
	}

	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil:\n%s", err, logs)
	}
	const untakeable = "answered but had not read what this node forwarded"
	// The pause is told as it starts and as End ends it (#2665 (2), the user
	// 2026-12-10), and nothing else warns.
	const paused = `level=WARN msg="the process taking this node over stopped reading what this node forwards after the seal`
	const ends = `level=WARN msg="this node's udp socket reads, paused since a stall after the seal, end here`
	logged := logs.String()
	if got := strings.Count(logged, "level=ERROR"); got != 1 ||
		!strings.Contains(logged, `level=ERROR msg="the process taking this node over `+untakeable) ||
		warnings(logged) != 2 || strings.Count(logged, paused) != 1 || strings.Count(logged, ends) != 1 {
		t.Errorf("want the running node's one ERROR saying the taker that answered could not take its end, "+
			"and only the pause's two WARNs; got %d ERROR:\n%s", got, logged)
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

// wedgedAfterTerm is a taker's tier that wedges once it has taken its term,
// until the running node has taken the takeover back.
type wedgedAfterTerm struct {
	*heldTier
	took  chan struct{}
	until <-chan struct{}
}

func (w wedgedAfterTerm) TakeTermFrom(channel api.ChannelID, from api.Term) error {
	err := w.heldTier.TakeTermFrom(channel, from)
	close(w.took)
	<-w.until
	return err
}

// TestATakerWhoseAnswerCameLateWritesNothingAndExits is #2347 (R2-2 of the
// #2343 review) under D-2516-1 (the user, 2026-12-03): a taker whose answer
// reaches the running node after its drain timeout finds the takeover taken
// back. Whether the running node's refusal reached it or was kept behind a full
// connection, or the taker wedged after taking its term so that the take-back
// came before its answer was sent, it exits with one ERROR, and it wrote
// nothing: it writes only once the running node has acknowledged its answer
// (#2516).
func TestATakerWhoseAnswerCameLateWritesNothingAndExits(t *testing.T) {
	for _, row := range []struct {
		name            string
		arrived, wedged bool
	}{
		{"refusal arrived false", false, false},
		{"refusal arrived true", true, false},
		{"taken back before the answer was sent", true, true},
	} {
		arrived := row.arrived
		t.Run(row.name, func(t *testing.T) {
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

			// The running node's half as serveHandoff's runs once the answer
			// came after its timer: it refuses, or its refusal is kept behind a
			// full connection, then takes its term back, and only then closes.
			socket := store.HandoffSocket(cfg.Node.SegDir)
			if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
				t.Fatal(err)
			}
			listener, err := handoff.Listen(socket)
			if err != nil {
				t.Fatal(err)
			}
			exited, tookBack, took := make(chan struct{}), make(chan struct{}), make(chan struct{})
			served := make(chan error, 1)
			go func() {
				served <- handoff.Serve(listener, func() handoff.Offer { return handoff.Offer{} },
					func(h *handoff.Handoff) {
						defer close(tookBack)
						if err := h.Seal(map[api.ChannelID]api.Term{"news": held}); err != nil {
							t.Error(err)
							return
						}
						if row.wedged { // the taker took its term and wedged: the timer falls first
							<-took
						} else {
							<-h.Answered() // late: the drain timeout fell first
						}
						if arrived { // the taker reads the refusal before the take-back
							h.Refuse(errors.New("the taker did not answer"))
							if !row.wedged {
								<-exited
							}
						}
						if _, err := running.TakeTerm("news"); err != nil {
							t.Error(err)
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
			tier := newHeldTier()
			tier.terms = mine
			var asTier takeoverTier = tier
			if row.wedged {
				asTier = wedgedAfterTerm{heldTier: tier, took: took, until: tookBack}
			}
			logs := &lockedLog{}
			start := watchStart(make(chan os.Signal), &monitor.Readiness{})
			defer start.end()
			wrote := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(logs, nil)), asTier, ringless(),
				mine, &atomic.Bool{}, nil)
			close(exited)
			if !errors.Is(wrote, errTakeoverEnded) {
				t.Errorf("the late taker's takeOverWrites returned %v, want errTakeoverEnded", wrote)
			}
			if got := tier.askedFor(); !slices.Equal(got, []string{"term"}) {
				t.Errorf("the late taker asked its tier %v, want its term alone: it wrote what it held", got)
			}
			if got := strings.Count(logs.String(), "level=ERROR"); got != 1 ||
				!strings.Contains(logs.String(), "took the takeover back before this node's answer reached it") {
				t.Errorf("want the late taker's one ERROR saying it exits, got %d:\n%s", got, logs)
			}
			if strings.Contains(logs.String(), "it writes from here on") {
				t.Errorf("the late taker said it writes from here on, want its ERROR alone:\n%s", logs)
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

	// The running node's half as takenOver's runs when its End finds the
	// connection full: sealed, answered, then closed with no 'E' and its
	// terms left to the taker.
	socket := store.HandoffSocket(cfg.Node.SegDir)
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := handoff.Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- handoff.Serve(listener,
			func() handoff.Offer { return handoff.Offer{Sockets: map[string]*os.File{input.Address.String(): file}} },
			func(h *handoff.Handoff) {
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
	if err := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(logs, nil)), newHeldTier(), ringless(), events,
		&atomic.Bool{}, nil); err != nil {
		t.Fatalf("takeOverWrites returned %v after the running node handed over, want nil:\n%s", err, logs)
	}
	if strings.Contains(logs.String(), "level=ERROR") ||
		!strings.Contains(logs.String(), "this node answered: it writes from here on") {
		t.Errorf("want a taker the running node handed over to to say it writes from here on, and no ERROR:\n%s",
			logs)
	}
	// A press that withdrew no concealment row has nothing to explain (#2491).
	if strings.Contains(logs.String(), "withdrew the segment.concealed and segments.missing events") {
		t.Errorf("a taker that withdrew no row logged that it did:\n%s", logs)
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

// TestATakerResolvesItsPulledChannelBeforeTheSeal is #2402's ordering (the user,
// 2026-11-27, T=1): the same-cut gate judges a pulled channel's tracks once the
// running node's first read is applied, and seals only once the taker has cut
// them too, so a taker must make its own first read, and the re-apply that
// starts the channel, while it waits for the seal. Begun after the seal, as
// serve did when the gate judged no pulled track, the read waited on a seal
// that waited on it, and every press on an hls-pull channel was refused. This
// serve --takeover is the real one, and its channel is resolved by its own read
// of the origin, never set by hand; the running node's gate waits for a cut it
// never gets here, so it has not sealed while the taker reads. Its d is the
// one a first read of this origin resolves, its target duration, so it gives
// up on the taker within the same-cut bound a node pulling this origin has
// (sameCutBound): a taker that waits for the seal before it reads is refused
// within it, having read nothing, which is the red this test shows.
func TestATakerResolvesItsPulledChannelBeforeTheSeal(t *testing.T) {
	const target = 2 // the origin's EXT-X-TARGETDURATION, in seconds
	origin, masters := firstReadOrigin(t, target, "2.000")
	cfg := handoffConfig(t, "news")
	pulled(cfg, ingest.TransportHLSPull) // the running node's read is applied
	sameCutIn(cfg, sameCutPositions*target*time.Second)
	tier := newHeldTier()
	_, done := runningNode(t, cfg, tier)
	t.Cleanup(takerSockets)

	log := &lockedLog{}
	flags := &serveFlags{
		configPath: writeConfig(t, fmt.Sprintf(`
channels: news: {
	anchorSource: "arrival-time"
	frameRate:    "25"
	inputs: origin: {
		address: {transport: "hls-pull", url: "%s/master.m3u8"}
		tracks: [{name: "v1000", kind: "video", bandwidth: 1_000_000, resolution: "640x360", rendition: "v1000"}]
	}
}
node: {segdir: %q, segdirQuota: "1GiB"}
`, origin.URL, cfg.Node.SegDir)),
		controlAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		publicAddr:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		takeover:    true,
	}
	served := make(chan error, 1)
	go func() { served <- serve(io.Discard, log, flags) }()
	returned := false
	t.Cleanup(func() {
		// A serve that returned has no signal loop left to take the SIGTERM,
		// which would then end the test binary.
		select {
		case <-served:
			returned = true
		default:
		}
		if returned {
			return
		}
		// The taker's own signal ends its wait for a seal this test never gives.
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Error(err)
			return
		}
		select {
		case err := <-served:
			if !errors.Is(err, errTakeoverEnded) {
				t.Errorf("serve --takeover = %v, want errTakeoverEnded", err)
			}
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("serve --takeover still waits for the seal after a SIGTERM")
		}
	})

	const resolved, applied = "the first read of an hls-pull channel resolved it", "configuration applied"
	deadline := time.After(testsupport.WaitCap(t))
	for !strings.Contains(log.String(), applied) {
		select {
		case err := <-served:
			returned = true
			t.Fatalf("serve --takeover returned %v before re-applying its pulled channel's first read "+
				"(%d reads of the origin's master)\n%s", err, masters.Load(), log)
		case <-deadline:
			t.Fatalf("serve --takeover made no first read and re-apply while the running node waited for its "+
				"cut (%d reads of the origin's master; the running node asked its tier %v)\n%s",
				masters.Load(), tier.askedFor(), log)
		default:
			time.Sleep(time.Millisecond)
		}
	}
	if asked := tier.askedFor(); slices.Contains(asked, "seal") {
		t.Fatalf("the running node asked its tier %v: it sealed before the taker's first read, so the "+
			"test judges nothing", asked)
	}
	stillRuns(t, done)
	text := log.String()
	if read, reapplied := strings.Index(text, resolved), strings.Index(text, applied); read < 0 || read > reapplied {
		t.Errorf("want the taker's first read logged before its re-apply, both before the seal:\n%s", text)
	}
}

// ringless is a hot tier with no spill under it: one whose ring gives up nothing
// at a takeover's release.
func ringless() *store.Memory { return store.NewMemory(store.Options{}) }
