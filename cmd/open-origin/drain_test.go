package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
	srt "github.com/datarhei/gosrt"
)

// The drain's phases are four things that have to happen, not four things to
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
// footerless pack as a run that was killed or crashed (dev-57), which is not what a
// busy shutdown is. An operator would have been told their node had died, every
// deploy, by a node that drained exactly as asked.
//
// The seal is the observable because it is the one thing downstream of the stop
// that survives the process: it runs only after the channels have stopped, and
// only if they stopped.
func TestEveryDrainPhaseRunsEvenWhenTheOneBeforeItOverran(t *testing.T) {
	cfg := drainOnly(t, 50*time.Millisecond)
	listeners, served := overrunDelivery(t, cfg)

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

	if err := drain.drain(nil); err != nil {
		t.Errorf("an overrunning drain returned %v; the overrun is a log line and an exit status of "+
			"zero, because a busy shutdown must not look like a crash to a supervisor (NFR-13)", err)
	}

	if got := spill.calls.Load(); got != 1 {
		t.Errorf("the open spill packs were sealed %d times after a delivery drain that overran, want 1: "+
			"the channels are stopped whatever the phase before them did with the deadline, and their "+
			"packs are sealed when they stop — a run that skipped it would have the next start "+
			"reclaim this window's media and report a crash that did not happen (dev-57, NFR-13)", got)
	}

	logged := log.String()
	if !strings.Contains(logged, `msg="drain deadline expired" phase=delivery`) {
		t.Errorf("the overrun did not name the phase that spent the deadline; with three of the four phases able "+
			"to spend one, an unattributed overrun sends an operator to lengthen a deadline that was "+
			"not the problem\n%s", logged)
	}
	if !strings.Contains(logged, "the public listener") {
		t.Errorf("the overrun did not say which listener held the deadline open\n%s", logged)
	}
}

// TestADrainSealsEveryOpenPackAfterTheOtherPhasesSpentTheDeadline is dev-2359: a
// five-channel node of three tracks each stopped with a 5 s drainTimeout, its
// channels spent 4.92 s finishing their positions, and the seal, on what was
// left, sealed 5 of its 15 packs. The seal has a bound of its own, derived from
// the commits this run timed and never below drainTimeout, so a delivery phase
// that spends the whole deadline leaves it every pack still to seal.
func TestADrainSealsEveryOpenPackAfterTheOtherPhasesSpentTheDeadline(t *testing.T) {
	cfg := drainOnly(t, 50*time.Millisecond)
	listeners, served := overrunDelivery(t, cfg)

	spill, err := store.NewSpill(store.SpillOptions{Dir: t.TempDir(), Retention: func(api.ChannelID) store.Retention {
		return store.Retention{Window: time.Hour, SegmentDuration: 2 * time.Second}
	}})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	// Five channels of three tracks, each a rolled partition (the commit this
	// run times) and an open pack behind it.
	var tracks int
	for c := range 5 {
		for _, track := range []api.TrackID{"v720", "v360", "a"} {
			ref := api.TrackRef{Channel: api.ChannelID(fmt.Sprintf("ch%d", c)), ConfigID: 1, Track: track}
			for seg := range int64(8) {
				if err := spill.Put(ref, seg, []byte{byte(seg)}); err != nil {
					t.Fatalf("Put(%v, %d): %v", ref, seg, err)
				}
			}
			tracks++
		}
	}
	spill.Settle()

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
	if err := drain.drain(nil); err != nil {
		t.Errorf("drain: %v", err)
	}

	logged := log.String()
	if want := fmt.Sprintf("packs=%d", tracks); !strings.Contains(logged, "sealed this run's open spill packs") ||
		!strings.Contains(logged, want) {
		t.Fatalf("the drain did not seal all %d open packs after the delivery phase spent its deadline: the "+
			"seal ran on what the phases before it left, which was nothing\n%s", tracks, logged)
	}
	if want := fmt.Sprintf("packs_to_seal=%d drain_timeout=50ms", tracks); !strings.Contains(logged, want) {
		t.Errorf("the seal's line does not say where its bound came from (%q)\n%s", want, logged)
	}
}

// TestADrainSealCutShortSaysTheNextStartRecoversThePacks is dev-2359's warning,
// read against the recovery path: since dev-2261 the next start keeps every whole
// segment of a footerless pack (store.recoverPack), so the line says that, and
// says what the seal's bound was derived from.
func TestADrainSealCutShortSaysTheNextStartRecoversThePacks(t *testing.T) {
	var log bytes.Buffer
	sealer := &cutSealer{}
	s := supervision{logger: slog.New(slog.NewTextHandler(&log, nil)), spill: sealer}
	s.sealOpenPacks(5 * time.Second)
	if sealer.given <= 5*time.Second {
		t.Errorf("the seal was given %v, want its own bound 7.5s, above drainTimeout 5s", sealer.given)
	}

	logged := log.String()
	for _, want := range []string{
		"the next start recovers what is left unsealed, keeping every whole segment in it",
		"packs_sealed=5",
		"bound=7.5s commit_cost=500ms packs_to_seal=15 drain_timeout=5s",
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("the seal's WARN lacks %q\n%s", want, logged)
		}
	}
	if strings.Contains(logged, "depth goes with it") {
		t.Errorf("the seal's WARN still says the next start loses the partition's depth, which dev-2261 "+
			"recovers\n%s", logged)
	}
}

// cutSealer is a disk tier whose seal the bound cut after 5 of 15 packs, with
// a measured commit cost of 500 ms a pack. It records how long the seal's
// context gave it.
type cutSealer struct {
	sealCounter
	given time.Duration
}

func (*cutSealer) SealBound(floor time.Duration) (time.Duration, time.Duration, int) {
	return max(floor, 15*500*time.Millisecond), 500 * time.Millisecond, 15
}

func (c *cutSealer) CommitOpenPacks(ctx context.Context) (int, error) {
	if deadline, ok := ctx.Deadline(); ok {
		c.given = time.Until(deadline)
	}
	return 5, context.DeadlineExceeded
}

// overrunDelivery binds cfg's listeners with one public request in flight that
// never finishes, so the drain's delivery phase spends the whole deadline.
func overrunDelivery(t *testing.T, cfg *config.Config) (*output.Listeners, chan error) {
	t.Helper()
	held, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	var once sync.Once
	public := http.NewServeMux()
	public.HandleFunc("/segment", func(http.ResponseWriter, *http.Request) {
		once.Do(func() { close(held) })
		<-release
	})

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
	return listeners, served
}

// noStages is a topology that is never built: this file's hub has no channels,
// because what is under test is that the stop is reached and not what it stops.
func noStages(hub.StageOptions) (hub.Source, hub.Sink) { return nil, nil }

// sealCounter is the disk tier as the drain sees it: one narrow assertion
// (openPackSealer) over the store.WriteThrough the composition root holds.
type sealCounter struct{ calls atomic.Int64 }

func (s *sealCounter) Put(api.TrackRef, int64, []byte) error { return nil }

func (s *sealCounter) SealBound(floor time.Duration) (time.Duration, time.Duration, int) {
	return floor, 0, 0
}

func (s *sealCounter) CommitOpenPacks(context.Context) (int, error) {
	s.calls.Add(1)
	return 2, nil
}

// unwrittenSealer is sealCounter with the books store.Spill.Unwritten hands
// over: what it holds already, and a run the quota refuses at the seal.
type unwrittenSealer struct {
	sealCounter
	runs []store.Unwritten
}

// refusedAtSeal is the run unwrittenSealer's seal refuses.
var refusedAtSeal = store.Unwritten{Track: api.TrackRef{Channel: "news", ConfigID: 1, Track: "v720"}, From: 20, To: 25}

func (s *unwrittenSealer) CommitOpenPacks(ctx context.Context) (int, error) {
	s.runs = append(s.runs, refusedAtSeal)
	return s.sealCounter.CommitOpenPacks(ctx)
}

func (s *unwrittenSealer) Unwritten() []store.Unwritten {
	runs := s.runs
	s.runs = nil
	return runs
}

// TestADrainMarksWhatItsLastCommitLeavesUnwritten is dev-2576 at the drain
// (dev-2576): a refused position the ring still holds when the process ends is
// never let go, so it would reach no mark, and the next process would list it
// and answer it 404. Once the drain's seal has run, its last commit, every
// position the tier holds unwritten, a refusal at that commit included, is
// logged as a closed span the volume did not keep.
func TestADrainMarksWhatItsLastCommitLeavesUnwritten(t *testing.T) {
	cfg := drainOnly(t, 50*time.Millisecond)
	listeners, served := overrunDelivery(t, cfg)
	held := store.Unwritten{Track: refusedAtSeal.Track, From: 15, To: 18}
	spill := &unwrittenSealer{runs: []store.Unwritten{held}}
	events := timeline.New()
	drain := supervision{
		logger:    slog.New(slog.DiscardHandler),
		clock:     timing.SystemClock{},
		configs:   config.NewStore(cfg),
		readiness: &monitor.Readiness{},
		channels:  hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: slog.New(slog.DiscardHandler), Stages: noStages}),
		listeners: listeners,
		spill:     spill,
		events:    events,
		served:    served,
	}
	if err := drain.drain(nil); err != nil {
		t.Errorf("drain: %v", err)
	}

	rows, err := events.QueryChannel("news", time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	got := map[store.Unwritten]int{}
	for _, row := range rows {
		if row, ok := row.(api.SegmentsMissing); ok && row.Unkept && !row.Detected.IsZero() {
			got[store.Unwritten{Track: api.TrackRef{Channel: "news", ConfigID: row.ConfigID, Track: row.Track},
				From: row.From, To: row.To}]++
		}
	}
	if want := map[store.Unwritten]int{held: 2, refusedAtSeal: 2}; !maps.Equal(got, want) {
		t.Errorf("the drain logged the spans %v the volume did not keep, want %v: each run the tier held "+
			"unwritten once its seal had run, as a closed span", got, want)
	}
}

// TestADrainSaysWhenItsLastCommitsMarksDoNotReachTheLog is SM4.W13 at the
// drain: a mark the log refuses is the WARN unmarkedSpans, and the drain goes on.
func TestADrainSaysWhenItsLastCommitsMarksDoNotReachTheLog(t *testing.T) {
	cfg := drainOnly(t, 50*time.Millisecond)
	listeners, served := overrunDelivery(t, cfg)
	logs := &lockedLog{}
	drain := supervision{
		logger:    slog.New(slog.NewTextHandler(logs, nil)),
		clock:     timing.SystemClock{},
		configs:   config.NewStore(cfg),
		readiness: &monitor.Readiness{},
		channels:  hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: slog.New(slog.DiscardHandler), Stages: noStages}),
		listeners: listeners,
		spill:     &unwrittenSealer{},
		events:    fencedLog(t),
		served:    served,
	}
	if err := drain.drain(nil); err != nil {
		t.Errorf("drain: %v", err)
	}
	if got := strings.Count(logs.String(), `level=WARN msg="`+unmarkedSpans+`"`); got != 1 {
		t.Errorf("the drain logged unmarkedSpans %d times for a mark the log refused, want once:\n%s", got, logs)
	}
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

// TestADeclaredContributionDoorBindsAndSaysNobodyIsServingIt is a declared door
// with nothing to serve it, read from the composition root: a document that
// declares listeners.rtmp gets the port held, nothing answering on it, one log
// line saying why, and the port back when the node drains.
//
// The log line is the observable that matters most, because from outside the
// process a bound port nothing serves and a node that is broken look the same.
// One line per door per start is the cadence: per connection would be a line an
// encoder could flood, and once per process would not say which door. It is
// counted rather than merely found, because "logs once" is the claim.
//
// The drain is the other half and is why this test lives in this file. A
// contribution door closes after the channel phase
// (output.Listeners.CloseIngest), so the supervised drain the composition root
// runs is what gives an operator their port back — and a door still held by a
// node that has finished draining is a port the node started in its place
// cannot have.
func TestADeclaredContributionDoorBindsAndSaysNobodyIsServingIt(t *testing.T) {
	var log bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&log, nil))

	// The door this test declares is listeners.cmafIngest and not
	// listeners.rtmp, because the claim below is about a door this build has no
	// *reader* for — and since dev-157 the RTMP door has one, so on that door
	// readerImplemented reads true and the line means the opposite of what this
	// test was written to assert. CMAF-Ingest is the remaining door with no
	// reader; dev-158 inherits this same move when it lands one.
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
	if err := shutdown.drain(nil); err != nil {
		t.Fatalf("drain: %v", err)
	}
	released, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the contribution door still holds %s after the node drained: %v", addr, err)
	}
	_ = released.Close()
}

// TestAnOverrunBehindAnOverrunIsStillReported is the other half of one deadline
// spent by three of the four phases.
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
	if err := shutdown.drain(nil); err != nil {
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

// drainChannel is the channel the drain-and-transaction tests below run and
// edit, beside a deadline of their own.
const drainChannel = `
listeners: drainTimeout: "%s"
channels: b: {heartbeatInterval: "1h", window: "60s"}
`

// bindForDrain gives a reapplyNode the two listeners its drain shuts down, on
// ports the kernel picks. The control listener serves the node's own control
// plane, though these tests call it directly.
func bindForDrain(t *testing.T, node *reapplyNode) {
	t.Helper()
	listeners, err := output.Bind(output.BindOptions{
		Listeners: drainOnly(t, time.Second).Listeners, Control: node.control, Public: http.NewServeMux(),
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	node.supervision.listeners, node.supervision.served = listeners, served
}

// TestADrainStopsTheChannelsAfterATransactionInFlight is dev-573's second guard.
// The drain stopped the channels without the transaction lock, so a PUT that
// was reconciling when SIGTERM landed went on after the stop and started its
// channels again, past the drain and with nothing left to stop them. Under the
// lock the PUT finishes first, and the drain then stops what it installed: the
// channel ends stopped, at the hash the PUT gave it.
func TestADrainStopsTheChannelsAfterATransactionInFlight(t *testing.T) {
	paused, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	var held atomic.Bool
	node := newReapplyNode(t, reapplyRig{
		document: reapplyDocument + fmt.Sprintf(drainChannel, "5s"),
		trace: func(event hub.TraceEvent) {
			if event.Kind == "reconcile" && held.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		},
	})
	bindForDrain(t, node)

	request := node.request(t, http.MethodPut, "/api/config/channels/b",
		`{heartbeatInterval: "1h", window: "60s", segmentDuration: "4s"}`)
	response := httptest.NewRecorder()
	committed := make(chan struct{})
	go func() {
		defer close(committed)
		node.control.ServeHTTP(response, request)
	}()
	select {
	case <-paused:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the transaction never reached its reconcile:\n%s", node.log)
	}

	drained := make(chan error, 1)
	go func() { drained <- node.supervision.drain(nil) }()
	select {
	case err := <-drained:
		finish()
		t.Fatalf("the drain finished (%v) while a transaction was still reconciling: it stopped the "+
			"channels without waiting for the transaction lock (dev-573)", err)
	case <-time.After(250 * time.Millisecond):
	}
	finish()
	<-committed
	select {
	case err := <-drained:
		if err != nil {
			t.Errorf("drain: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the drain never finished after the transaction did:\n%s", node.log)
	}

	if response.Code != http.StatusOK {
		t.Fatalf("the transaction in flight when the drain began = %d, want %d: %s",
			response.Code, http.StatusOK, response.Body)
	}
	cfg, _ := node.configs.Current()
	want := cfg.Channels["b"].Hash()
	var found bool
	for _, state := range node.channels.Snapshot() {
		if state.ID != "b" {
			continue
		}
		found = true
		if state.Lifecycle != hub.LifecycleStopped || state.ConfigHash != want {
			t.Errorf("after the drain, b is %s at %s; want stopped at %s, the hash the transaction "+
				"installed before the drain stopped it", state.Lifecycle, state.ConfigHash, want)
		}
	}
	if !found {
		t.Errorf("after the drain the hub has no channel b: the transaction's reconcile ran after the "+
			"channels stopped, rather than before (dev-573)\n%s", node.log)
	}
}

// TestAReloadQueuedBehindATransactionIsRefusedOnceTheDrainBegins is dev-606. A
// transaction is refused once readiness has failed (dev-573), but a reload was not:
// a SIGHUP queued on the transaction lock behind a PUT's reconcile when SIGTERM
// landed took the lock before the drain's Quiesce did, then loaded, swapped and
// reconciled — a new generation and a new channel, mid-drain. It is refused the
// way a transaction is, with a log line in place of the 503, and starts nothing.
func TestAReloadQueuedBehindATransactionIsRefusedOnceTheDrainBegins(t *testing.T) {
	paused, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	var held atomic.Bool
	// What the log said each time channel b stopped. The last is the drain's
	// stop, and the reload's refusal is in the log by then only if the reload
	// took the lock before the drain's Quiesce did: the order dev-606 is about.
	var log atomic.Pointer[lockedLog]
	var refusedBeforeTheStop atomic.Bool
	node := newReapplyNode(t, reapplyRig{
		document: reapplyDocument + fmt.Sprintf(drainChannel, "5s"),
		trace: func(event hub.TraceEvent) {
			if event.Kind == "reconcile" && held.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
			if logged := log.Load(); logged != nil && event.Kind == "lifecycle" && event.Channel == "b" &&
				strings.HasPrefix(event.Detail, string(hub.LifecycleStopped)) {
				refusedBeforeTheStop.Store(strings.Contains(logged.String(), "reload refused"))
			}
		},
	})
	log.Store(node.log)
	bindForDrain(t, node)

	request := node.request(t, http.MethodPut, "/api/config/channels/b",
		`{heartbeatInterval: "1h", window: "60s", segmentDuration: "4s"}`)
	response := httptest.NewRecorder()
	committed := make(chan struct{})
	go func() {
		defer close(committed)
		node.control.ServeHTTP(response, request)
	}()
	select {
	case <-paused:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the transaction never reached its reconcile:\n%s", node.log)
	}

	// The PUT has written the file; the operator then adds a channel by hand
	// and sends SIGHUP, which queues on the lock the PUT holds.
	edited := string(node.file(t)) + "\nchannels: c: {heartbeatInterval: \"1h\", window: \"60s\"}\n"
	if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
		t.Fatalf("adding channel c by hand: %v", err)
	}
	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		node.supervision.reapply()
	}()
	// The order the defect needs: the reload waits on the lock, then the drain's
	// Quiesce behind it, and only then does the PUT let go. Both have to be
	// waiting by then: a sync.Mutex wakes the longest waiter and does not hold the
	// lock for it, so a Quiesce that arrived as the PUT unlocked could take it
	// first, however long the reload had waited.
	waitOnMutex(t, "Transactions).Reload(")

	drained := make(chan error, 1)
	go func() { drained <- node.supervision.drain(nil) }()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); node.supervision.readiness.Ready(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			finish()
			t.Fatalf("readiness had not failed by the test's deadline after the drain began:\n%s", node.log)
		}
	}
	waitOnMutex(t, "Transactions).Quiesce.")
	finish()
	<-committed
	select {
	case <-reloaded:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the reload never returned:\n%s", node.log)
	}
	select {
	case err := <-drained:
		if err != nil {
			t.Errorf("drain: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the drain never finished:\n%s", node.log)
	}

	if response.Code != http.StatusOK {
		t.Fatalf("the transaction in flight when the drain began = %d, want %d: %s",
			response.Code, http.StatusOK, response.Body)
	}
	logged := node.log.String()
	if strings.Contains(logged, "configuration applied") {
		t.Errorf("a reload applied a generation after the drain began (dev-606):\n%s", logged)
	}
	if !strings.Contains(logged, "reload refused: this node is draining") {
		t.Errorf("the refused reload logged no refusal (dev-606):\n%s", logged)
	} else if !refusedBeforeTheStop.Load() {
		t.Errorf("the drain stopped channel b before the reload was refused: the reload was not queued on the "+
			"lock ahead of the drain's Quiesce, so this run did not reproduce dev-606's order:\n%s", logged)
	}
	if _, generation := node.configs.Current(); generation != 2 {
		t.Errorf("after the drain the node is at generation %d, want 2: the PUT's, and no reload's", generation)
	}
	for _, state := range node.channels.Snapshot() {
		if state.ID == "c" {
			t.Errorf("the hub has channel c (%s): a reload refused by the drain started it (dev-606)", state.Lifecycle)
		}
	}
}

// waitOnMutex returns once a goroutine with caller on its stack waits for a
// mutex. A blocked Lock has no other observable, and one added to the product
// for a test would be a seam on the transaction lock. The state is the runtime's
// own name for it, in the first line of a goroutine's stack.
func waitOnMutex(t *testing.T, caller string) {
	t.Helper()
	buffer := make([]byte, 1<<20)
	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for stack := range strings.SplitSeq(string(buffer[:runtime.Stack(buffer, true)]), "\n\n") {
			state, frames, _ := strings.Cut(stack, "\n")
			if strings.Contains(state, "[sync.Mutex.Lock") && strings.Contains(frames, caller) {
				return
			}
		}
	}
	t.Fatalf("no goroutine with %q on its stack was waiting for a mutex by the test's deadline", caller)
}

// hangingStages is a channel whose stop hangs: its sink ends on hang and on
// nothing else, so a stop waits for its whole deadline. It is the reapply dev-577 is
// about, whose stop of the old pipeline does not end inside drainTimeout.
func hangingStages(hang <-chan struct{}) hub.Stages {
	return func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, _ := idleStages(o)
		sink := func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			<-hang
			return nil
		}
		return source, sink
	}
}

// TestASIGTERMDuringAReapplyFailsReadinessAtOnceAndDrainsInsideOneDeadline is
// dev-577. The signal loop ran a SIGHUP's reapply inline, so a SIGTERM that arrived
// while the reapply's reconcile waited on a stop that hangs sat in the signal
// channel: the node answered ready until the reconcile's own drainTimeout ran
// out, and only then began a drain that spent another. drainTimeout is one
// deadline from the signal: readiness fails at once, and the loop returns inside
// it.
//
// Both are orders, not elapsed times, since the deadlines are wall-clock
// contexts (dev-1826). Readiness fails while the reapply's stop is still in flight,
// before it runs out and says so; inline, it failed only after. That the drain
// and the reconcile in flight end at one deadline is
// TestAReconcileNeverRunsPastTheShutdownDeadline's, on the deadlines themselves.
func TestASIGTERMDuringAReapplyFailsReadinessAtOnceAndDrainsInsideOneDeadline(t *testing.T) {
	const deadline = time.Second
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	stopping := make(chan struct{})
	var once atomic.Bool
	node := newReapplyNode(t, reapplyRig{
		document: reapplyDocument + fmt.Sprintf(drainChannel, deadline),
		stages:   hangingStages(hang),
		trace: func(event hub.TraceEvent) {
			if event.Kind == "lifecycle" && event.Channel == "b" && event.Detail == "stopping" &&
				once.CompareAndSwap(false, true) {
				close(stopping)
			}
		},
	})
	bindForDrain(t, node)

	edited := strings.Replace(string(node.file(t)), `channels: b: {heartbeatInterval: "1h", window: "60s"}`,
		`channels: b: {heartbeatInterval: "1h", window: "60s", segmentDuration: "4s"}`, 1)
	if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
		t.Fatalf("editing channel b: %v", err)
	}
	signals := make(chan os.Signal, 1)
	looped := make(chan error, 1)
	go func() { looped <- node.supervision.loop(signals) }()
	signals <- syscall.SIGHUP
	// Inside the reconcile's stop of the old b, which hangs until its deadline.
	select {
	case <-stopping:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the reapply never began its stop of the old b:\n%s", node.log)
	}

	const ranOut = "channel did not finish draining"
	signals <- syscall.SIGTERM
	var readyz string
	for capped := time.After(testsupport.WaitCap(t)); ; time.Sleep(5 * time.Millisecond) {
		answer := httptest.NewRecorder()
		node.control.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/readyz", nil))
		if readyz = fmt.Sprintf("%d %q", answer.Code, answer.Body); answer.Code == http.StatusServiceUnavailable &&
			strings.HasPrefix(answer.Body.String(), "draining") {
			break
		}
		select {
		case <-capped:
			t.Fatalf("/readyz still answered %s long after SIGTERM:\n%s", readyz, node.log)
		default:
		}
	}
	if strings.Contains(node.log.String(), ranOut) {
		t.Errorf("/readyz answered %s only after the reapply's stop ran out: readiness fails at the signal, "+
			"not after the reapply in flight (dev-577, NFR-13):\n%s", readyz, node.log)
	}

	select {
	case <-looped:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the signal loop never returned after SIGTERM:\n%s", node.log)
	}
}

// TestAReconcileNeverRunsPastTheShutdownDeadline is dev-577's other half, at the
// deadline itself: a reconcile in flight at the signal is cut at the shutdown
// deadline, and one that begins after it carries that deadline rather than a
// fresh drainTimeout. The wait for the transaction lock, which the drain makes
// before it stops the channels (dev-573), is bounded by exactly that.
func TestAReconcileNeverRunsPastTheShutdownDeadline(t *testing.T) {
	shutdown := newShutdownDeadline()
	inFlight, releaseInFlight := shutdown.bound(t.Context(), time.Hour)
	defer releaseInFlight()

	drain, cancel := shutdown.begin(100 * time.Millisecond)
	defer cancel()
	at, _ := drain.Deadline()

	later, releaseLater := shutdown.bound(t.Context(), time.Hour)
	defer releaseLater()
	if got, _ := later.Deadline(); !got.Equal(at) {
		t.Errorf("a reconcile begun after the signal has deadline %s, want the shutdown deadline %s",
			got.Format(time.RFC3339Nano), at.Format(time.RFC3339Nano))
	}
	select {
	case <-inFlight.Done():
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a reconcile in flight at the signal kept its own hour-long deadline past the shutdown one")
	}
	// Its own hour would end it with DeadlineExceeded; the shutdown cuts it.
	if err := inFlight.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("the reconcile in flight ended with %v, want the shutdown's cut (context.Canceled)", err)
	}
	// The deadline is a wall-clock context (dev-1433 keeps it there), so not-early
	// is a lower bound, which load can only make later.
	if early := time.Until(at); early > 0 {
		t.Errorf("the reconcile in flight was cut %s before the shutdown deadline", early)
	}
}

// doorDrain is a drain over the three contribution doors, a channel, and a
// delivery listener the test can hold open: the pieces whose order
// supervision.drain is the only thing that fixes (NFR-13, SM3, dev-1724). The
// order is what is asserted below and not the calls, so a drain that makes every
// call in the wrong order fails them.
type doorDrain struct {
	drain     supervision
	cmaf      *ingest.CMAFIngestDoor
	srt       *ingest.SRTDoor
	keys      *ertmpKeyring
	refused   *refusalCounts
	listeners *output.Listeners

	// running is closed when channel b's sink has begun, so a drain that follows
	// has a stage to end. atChannelStop runs when that sink has ended, which is
	// inside the hub's stop; set before the drain starts.
	running       chan struct{}
	atChannelStop func()
}

// refusalCounts is the DoorReporter the cmaf and srt doors count their
// refusals into.
type refusalCounts struct {
	mu sync.Mutex
	by map[string]int
}

func (r *refusalCounts) DoorRefused(door, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.by[door+"/"+reason]++
}

func (r *refusalCounts) count(door, reason string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.by[door+"/"+reason]
}

func newDoorDrain(t *testing.T, public http.Handler) *doorDrain {
	t.Helper()
	rig := &doorDrain{keys: &ertmpKeyring{}, refused: &refusalCounts{by: map[string]int{}},
		running: make(chan struct{})}
	begun := sync.OnceFunc(func() { close(rig.running) })
	logger := slog.New(slog.DiscardHandler)

	cfg := drainOnly(t, 5*time.Second)
	cfg.Listeners.CMAFIngest = &config.CMAFIngestListenerConfig{
		IngestDoorConfig: config.IngestDoorConfig{ListenerConfig: cfg.Listeners.Public},
	}
	cfg.Node = config.NodeConfig{Role: "all-in-one", MaxChannels: 1, MaxUnits: 1000}
	cfg.Channels = map[api.ChannelID]config.ChannelConfig{"b": {}}

	clock := timing.SystemClock{}
	var err error
	rig.cmaf, err = ingest.NewCMAFIngestDoor(ingest.CMAFIngestOptions{
		Auth: ingest.CMAFIngestAuth{Mode: ingest.CMAFIngestAuthNone}, Clock: clock, Report: rig.refused,
	})
	if err != nil {
		t.Fatalf("NewCMAFIngestDoor: %v", err)
	}
	t.Cleanup(func() { _ = rig.cmaf.Close() })
	rig.srt, err = ingest.NewSRTDoor(ingest.SRTDoorOptions{Host: "127.0.0.1", Clock: clock, Report: rig.refused})
	if err != nil {
		t.Fatalf("NewSRTDoor: %v", err)
	}
	srtServed := make(chan error, 1)
	go func() { srtServed <- rig.srt.Serve() }()
	t.Cleanup(func() {
		_ = rig.srt.Close()
		<-srtServed
	})

	rig.listeners, err = output.Bind(output.BindOptions{
		Listeners: cfg.Listeners, Control: http.NewServeMux(), Public: public,
		Ingest: ingestDoors(cfg.Listeners, nil, rig.cmaf, logger), Logger: logger,
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- rig.listeners.Serve() }()

	channels := hub.New(hub.Options{Config: cfg, Clock: clock, Logger: logger,
		Stages: func(o hub.StageOptions) (hub.Source, hub.Sink) {
			source, sink := idleStages(o)
			return source, func(ctx context.Context, media <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
				begun()
				err := sink(ctx, media, events)
				if rig.atChannelStop != nil {
					rig.atChannelStop()
				}
				return err
			}
		}})
	channels.Start(t.Context())

	rig.drain = supervision{
		logger: logger, clock: clock, configs: config.NewStore(cfg), readiness: &monitor.Readiness{},
		channels: channels, listeners: rig.listeners, served: served,
		cmafIngest: rig.cmaf, srt: rig.srt, rtmpKeys: rig.keys,
	}
	return rig
}

// TestTheDrainClosesTheDoorsOnlyAfterTheChannelsHaveStopped is dev-1997: a
// contribution door that is closed before the channel phase drops the
// sessions whose channels were finishing the position they were writing, which
// is what telling the doors first and closing them last is for (NFR-13, dev-1724).
//
// The observable is whether the door still accepts a connection at the moment a
// channel's stage has ended, which is inside the hub's stop.
func TestTheDrainClosesTheDoorsOnlyAfterTheChannelsHaveStopped(t *testing.T) {
	rig := newDoorDrain(t, http.NewServeMux())
	select {
	case <-rig.running:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("channel b never started")
	}
	addr := rig.listeners.IngestAddrs()[0].Addr

	var stopped, held atomic.Bool
	rig.atChannelStop = func() {
		stopped.Store(true)
		if conn, err := net.DialTimeout("tcp", addr, testsupport.WaitCap(t)); err == nil {
			_ = conn.Close()
			held.Store(true)
		}
	}
	if err := rig.drain.drain(nil); err != nil {
		t.Fatalf("drain: %v", err)
	}

	if !stopped.Load() {
		t.Fatal("channel b never stopped, so this run proved nothing about the doors")
	}
	if !held.Load() {
		t.Errorf("the contribution door at %s was already closed when channel b stopped: the drain closed "+
			"the doors before the channel phase, so every session's channel lost the position it was "+
			"writing (NFR-13, SM3, dev-1724)", addr)
	}
}

// TestTheDrainTellsEveryDoorBeforeItDrainsDelivery is dev-1997: the doors refuse a
// new session from the start of the drain, not from the end of its first phase:
// the delivery phase waits for requests in flight, and a door told only after
// that admits a new session for as long as one slow viewer holds it.
//
// The drain is held inside DrainDelivery by a request in flight, and the test
// reads the doors there. That the phase has begun is told by the delivery
// listener closing a keep-alive connection it holds idle, which is the first
// thing its shutdown does.
func TestTheDrainTellsEveryDoorBeforeItDrainsDelivery(t *testing.T) {
	held, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)
	var once sync.Once
	public := http.NewServeMux()
	public.HandleFunc("/segment", func(http.ResponseWriter, *http.Request) {
		once.Do(func() { close(held) })
		<-release
	})
	rig := newDoorDrain(t, public)

	go func() {
		if response, err := http.Get("http://" + rig.listeners.PublicAddr() + "/segment"); err == nil {
			_ = response.Body.Close()
		}
	}()
	<-held
	idle, err := net.Dial("tcp", rig.listeners.PublicAddr())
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

	drained := make(chan error, 1)
	go func() { drained <- rig.drain.drain(nil) }()

	_ = idle.SetReadDeadline(time.Now().Add(testsupport.WaitCap(t)))
	if _, err := idle.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
		finish()
		t.Fatalf("the delivery listener never closed its idle connection (%v): the drain did not reach "+
			"the delivery phase", err)
	}

	// The drain is inside DrainDelivery, waiting on /segment.
	post := httptest.NewRecorder()
	rig.cmaf.ServeHTTP(post, httptest.NewRequest(http.MethodPost, "/live/b/v1", strings.NewReader("")))
	if post.Code != http.StatusServiceUnavailable || rig.refused.count(ingest.TransportCMAFIngest, ingest.RefusedDraining) != 1 {
		t.Errorf("a POST to the cmaf-ingest door while delivery drains got %d, and %d draining refusals were "+
			"counted: the door was told after the delivery phase, not before it (NFR-13, SM3)",
			post.Code, rig.refused.count(ingest.TransportCMAFIngest, ingest.RefusedDraining))
	}
	dial := srt.DefaultConfig()
	dial.StreamId = "#!::r=b/in"
	if conn, err := srt.Dial("srt", rig.srt.Addr(), dial); err == nil {
		_ = conn.Close()
	}
	if got := rig.refused.count(ingest.TransportSRT, ingest.RefusedDraining); got != 1 {
		t.Errorf("a caller dialling the srt door while delivery drains was refused as draining %d times, "+
			"want 1: the door was told after the delivery phase, not before it (NFR-13, SM3)", got)
	}
	if !rig.keys.draining.Load() {
		t.Error("the eRTMP keyring was not draining while delivery drained: the door was told after the " +
			"delivery phase, not before it (NFR-13, SM3)")
	}

	finish()
	select {
	case err := <-drained:
		if err != nil {
			t.Errorf("drain: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the drain never finished once the request in flight did")
	}
}
