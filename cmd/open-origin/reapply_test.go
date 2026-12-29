package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is about supervision.reapply's two debts to the control plane: the
// line that hands it the document a reload just re-opened (dev-143), and the lock
// that keeps a reload from running beside one of its transactions (dev-451).
//
// It is tested here, at the composition root, because that is where the wire
// is. internal/monitor can prove that adopting a document works and that a
// refused reload changes nothing; only this package can prove that a SIGHUP
// actually adopts one, because config.OpenDocument is called here and the
// precedence chain it is called over is this package's knowledge (ADR-0011).
//
// The node these tests build starts with no channels on purpose. What the dev-143
// tests are about is the document, and a hub with nothing to converge is the
// smallest thing the reapply will run against — the same reason drain_test.go's
// fixtures have none. The dev-451 test adds one, because what it is about is which
// generation the hub converges on.
const reapplyDocument = `// The operator's own document.
templates: {
	fast: heartbeatInterval: "1h"
}

// Loopback, and ports nothing in this file ever binds: no listener is built
// here, and MON-10 leaves a loopback control listener with no token unguarded,
// which is what lets these requests carry no credential.
listeners: {
	public: {host: "127.0.0.1", port: 39521}
	control: {host: "127.0.0.1", port: 39522}
}
`

// TestAReloadAdoptsTheFileTheOperatorEdited is the defect, end to end through
// the composition root: an edit made behind the node's back, the SIGHUP the
// refusal tells the operator to send, and the transaction that must then commit.
//
// Before dev-143 the reapply moved the generation and left the control plane
// holding the document it opened at startup and the bytes that file had then,
// so this node answered 409 to every transaction for the rest of its life — and
// the refusal that said so named SIGHUP as the remedy.
func TestAReloadAdoptsTheFileTheOperatorEdited(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{})

	handEdited := reapplyDocument + `
templates: slow: heartbeatInterval: "6h"
`
	if err := os.WriteFile(node.path, []byte(handEdited), 0o600); err != nil {
		t.Fatalf("editing the document behind the node's back: %v", err)
	}

	refused := node.put(t, `{heartbeatInterval: "2h"}`)
	if refused.Code != http.StatusConflict {
		t.Fatalf("a transaction over a hand-edited file = %d, want %d: %s",
			refused.Code, http.StatusConflict, refused.Body)
	}
	if !strings.Contains(refused.Body.String(), "SIGHUP") {
		t.Fatalf("the refusal does not name the remedy this test is about:\n%s", refused.Body)
	}

	// The remedy. supervision.reapply is what the signal loop calls on SIGHUP.
	node.supervision.reapply()

	applied := node.put(t, `{heartbeatInterval: "2h"}`)
	if applied.Code != http.StatusOK {
		t.Fatalf("a transaction after the reload = %d, want %d: %s\n"+
			"the reload did not adopt the file, so the refusal above names a remedy that does nothing",
			applied.Code, http.StatusOK, applied.Body)
	}

	written := string(node.file(t))
	if !strings.Contains(written, "slow") {
		t.Errorf("the transaction rendered the document opened at startup over the operator's edit; "+
			"the template they added is gone from their own file:\n%s", written)
	}
	if !strings.Contains(written, `"2h"`) {
		t.Errorf("the transaction's own edit is not in the file:\n%s", written)
	}
}

// TestAReloadThatDoesNotLoadAdoptsNothing. The document follows the
// validate-then-swap discipline the generation follows: reapply adopts only on
// the path config.Load accepted, so a file that does not load leaves the node
// running what it was running, document included.
func TestAReloadThatDoesNotLoadAdoptsNothing(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{})

	broken := reapplyDocument + "\ntemplates: fast: heartbeatInterval: \"every other tuesday\"\n"
	if err := os.WriteFile(node.path, []byte(broken), 0o600); err != nil {
		t.Fatalf("writing the document that does not load: %v", err)
	}
	node.supervision.reapply()

	if generation := node.configs.Generation(); generation != 1 {
		t.Errorf("a refused reload advanced the generation to %d", generation)
	}
	if !strings.Contains(node.log.String(), "keeping the current configuration") {
		t.Errorf("the refused reload did not say it was keeping what it had:\n%s", node.log)
	}

	// The operator undoes it, which puts the file back where the node last left
	// it. A node that had adopted the document it refused would now find the
	// file no longer matching the bytes it believes it holds, and refuse this.
	if err := os.WriteFile(node.path, []byte(reapplyDocument), 0o600); err != nil {
		t.Fatalf("undoing the edit: %v", err)
	}
	applied := node.put(t, `{heartbeatInterval: "2h"}`)
	if applied.Code != http.StatusOK {
		t.Fatalf("a transaction after a refused reload = %d, want %d: %s",
			applied.Code, http.StatusOK, applied.Body)
	}
}

// TestAFirstReadReappliesTheHeldChainNotTheFile is dev-1248 at
// supervision.reapplyHeld, what a resolved first read calls under the control
// plane's lock (serve's reads.start): it applies the chain the running
// generation was loaded from, so an edit of the file nobody has applied does not
// land with it. firstread_test.go's
// TestAReadIsReappliedFromTheChainTheNodeRunsNotFromTheDisk proves the held
// chain keeps the bytes it was loaded from; this proves the re-apply loads it.
func TestAFirstReadReappliesTheHeldChainNotTheFile(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{})
	node.supervision.firstReads = newFirstReads()
	node.control.Reload(node.supervision.reload) // a generation whose chain firstReads holds

	unapplied := reapplyDocument + "\nchannels: unapplied: frameRate: \"25\"\n"
	if err := os.WriteFile(node.path, []byte(unapplied), 0o600); err != nil {
		t.Fatalf("editing the document behind the node's back: %v", err)
	}
	before := node.configs.Generation()
	node.control.Reload(node.supervision.reapplyHeld)

	cfg, generation := node.configs.Current()
	if generation == before {
		t.Fatalf("the re-apply applied no generation, so this proves nothing:\n%s", node.log)
	}
	if _, read := cfg.Channels["unapplied"]; read {
		t.Error("the re-apply loaded the file's unapplied edit, not the chain the node runs")
	}
}

// TestASIGHUPDuringATakeoverAppliesNothing is dev-2684's signal half: the taker
// runs the configuration it loaded at its start, so a SIGHUP this node applied
// during a takeover was undone at the hand-over. While a taker is on the
// hand-off socket the reload applies nothing and says so in a WARN, and once the
// takeover ends with this node running on, the next SIGHUP applies the file.
func TestASIGHUPDuringATakeoverAppliesNothing(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{})
	restart := &restarter{}
	node.supervision.takingOver = restart.takingOver
	edited := reapplyDocument + "\ntemplates: slow: heartbeatInterval: \"6h\"\n"
	if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}

	restart.began()
	node.supervision.reapply()
	if generation := node.configs.Generation(); generation != 1 {
		t.Errorf("a SIGHUP during a takeover applied generation %d; the hand-over undoes it", generation)
	}
	if !strings.Contains(node.log.String(), "reload refused: "+monitor.TakeoverRefusal) {
		t.Errorf("the refused SIGHUP logged no refusal:\n%s", node.log)
	}

	restart.ranOn("the takeover was taken back")
	node.supervision.reapply()
	if generation := node.configs.Generation(); generation != 2 {
		t.Errorf("a SIGHUP once the takeover was taken back left generation %d, want 2", generation)
	}
}

// TestASIGHUPReloadIsSerialisedWithAControlTransaction is dev-451: a reload and a
// transaction arriving together must leave the hub on the generation
// /api/config reports.
//
// The interleaving is held open at a chosen moment. An operator adds channel b
// by hand and sends SIGHUP; the reload swaps that generation in, and its
// reconcile is paused on its first plan line — after it has decided to start b
// and before it has. A second operator then edits b through the control API,
// against the generation the reload has just swapped. Before the fix the reload
// held nothing a transaction waits for, so that PUT swapped and converged on
// its own b, and the paused reconcile then carried out the plan it had already
// made: it stopped the transaction's b and started the reload's. /api/config
// reported the PUT's generation and the hub ran the one before it.
//
// The wait for the PUT is bounded rather than required, because the fixed node
// is exactly the one where it cannot finish: it waits behind the reload. The
// assertion does not depend on which of the two happened — a serialised node
// ends on the PUT's b either way. The bound only decides whether an unserialised
// node is caught, and a PUT that runs beside the reload finishes in tens of
// milliseconds here (it starts one idle channel), so a quarter of a second is
// several times what it needs.
func TestASIGHUPReloadIsSerialisedWithAControlTransaction(t *testing.T) {
	paused, release := make(chan struct{}), make(chan struct{})
	// A flag rather than a sync.Once: a Once makes every other caller wait for
	// the first to return, which would pause the transaction's reconcile too.
	var held atomic.Bool
	node := newReapplyNode(t, reapplyRig{
		trace: func(event hub.TraceEvent) {
			if event.Kind == "reconcile" && held.CompareAndSwap(false, true) {
				close(paused)
				<-release
			}
		},
	})

	handEdited := reapplyDocument + `
channels: b: {heartbeatInterval: "1h", window: "60s"}
`
	if err := os.WriteFile(node.path, []byte(handEdited), 0o600); err != nil {
		t.Fatalf("adding a channel by hand: %v", err)
	}
	reloaded := make(chan struct{})
	go func() {
		defer close(reloaded)
		node.supervision.reapply()
	}()
	select {
	case <-paused:
	case <-time.After(testsupport.WaitCap(t)):
		close(release)
		t.Fatalf("the reload never reached its reconcile:\n%s", node.log)
	}

	request := node.request(t, http.MethodPut, "/api/config/channels/b",
		`{heartbeatInterval: "2h", window: "60s"}`)
	response := httptest.NewRecorder()
	committed := make(chan struct{})
	go func() {
		defer close(committed)
		node.control.ServeHTTP(response, request)
	}()
	select {
	case <-committed:
	case <-time.After(250 * time.Millisecond):
	}
	close(release)
	<-reloaded
	<-committed

	if response.Code != http.StatusOK {
		t.Fatalf("the transaction = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	cfg, generation := node.configs.Current()
	want := cfg.Channels["b"].Hash()
	var running []string
	for _, state := range node.channels.Snapshot() {
		running = append(running, string(state.ID))
		if state.ID == "b" && state.ConfigHash != want {
			t.Errorf("the hub runs channel b at %s while /api/config reports generation %d, whose b is %s: "+
				"a reload's reconcile ran beside a transaction and finished last, on the generation before it",
				state.ConfigHash, generation, want)
		}
	}
	if len(running) != 1 {
		t.Errorf("the hub runs %v, want exactly channel b", running)
	}
}

// idleStages is a channel that produces nothing and consumes nothing, ending on
// its own context: the smallest topology a reconcile can start and stop. It is
// internal/monitor's fixture of the same name, which lives in a test file there
// and so cannot be imported. It cannot move to internal/testsupport either:
// that package imports nothing from this module (its doc.go), and internal/hub's
// own in-package tests import it, so a testsupport that imported hub for
// hub.StageOptions would be an import cycle in hub's test binary.
func idleStages(o hub.StageOptions) (hub.Source, hub.Sink) {
	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			<-ctx.Done()
			close(media)
			close(events)
		}()
		return media, events, nil
	}
	sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
		select {
		case <-ctx.Done():
		case <-o.Graceful:
		}
		return nil
	}
	return source, sink
}

// reapplyNode is a node's configuration halves — the store, the control plane
// and the supervision loop's reapply — over a real file, with no listeners bound
// and no channels running.
type reapplyNode struct {
	supervision supervision
	control     *monitor.ControlPlane
	configs     *config.Store
	channels    *hub.Hub
	door        *ingest.SRTDoor
	rtmp        string           // the rtmp engine's loopback address, when the rig has one
	rtmpKeys    *ertmpKeyring    // the routing table that engine reads, when the rig has one
	rtmpCounts  *monitor.Metrics // that engine's refusal counter, when the rig has one
	burst       *ingest.Burst
	path        string
	log         *lockedLog

	// preview is the node's decoder, over previews and on previewClock, when
	// the rig has one.
	preview      *preview.Decoder
	previews     *preview.Cells
	previewClock *timing.ScriptedClock
}

// lockedLog is the node's log, safe to read while the node writes it: an SRT
// door logs from its own goroutines.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// reapplyRig is what a test may change about a reapplyNode. Its zero value is
// the node the dev-143 tests were written against.
type reapplyRig struct {
	// document replaces reapplyDocument.
	document string

	// trace is the hub's trace. It is called on the reconcile's own goroutine,
	// which is what lets a test hold a reconcile open.
	trace func(hub.TraceEvent)

	// srt binds the document's listeners.srt through srtDoor and serves it, as
	// serve does, and wires the keyring srtDoor returns into both the reload and
	// the control plane's Resolve (dev-450). The settings it installs are the
	// package's, so they are put back when the test ends.
	srt bool

	// rtmp builds the document's listeners.rtmp engine through ertmpAccept and
	// serves it on a loopback listener of the rig's own, and wires the keyring
	// it returns into the same resolve (dev-456).
	rtmp bool

	// burst sizes the doors' byte-budget burst from the fixture document, as
	// serve does, and wires it into the same resolve (dev-455). The node's burst
	// is reapplyNode.burst.
	burst bool

	// logger builds the node's logger through newLogger from the fixture
	// document, as serve does, and wires the level it returns into the same
	// resolve (dev-532). Without it the log is a text handler at info.
	logger bool

	// preview builds the node's preview decoder through newPreviewer from the
	// fixture document, as serve does, on a scripted clock of its own so a test
	// can step its cadence, and wires it into the same resolve (dev-534).
	preview bool

	// stages replaces idleStages as the channels' topology.
	stages hub.Stages
}

func newReapplyNode(t *testing.T, rig reapplyRig) *reapplyNode {
	t.Helper()

	if rig.document == "" {
		rig.document = reapplyDocument
	}
	path := writeConfig(t, rig.document)
	flags := &serveFlags{configPath: path}
	cfg, sources, err := startLoad(flags, config.Load) // serve's own start load
	if err != nil {
		t.Fatalf("loading the fixture document: %v", err)
	}

	logged := &lockedLog{}
	logger := slog.New(slog.NewTextHandler(logged, nil))
	var level *slog.LevelVar
	if rig.logger {
		logger, level = newLogger(cfg.Logging, logged)
	}

	// Loopback with no token: MON-10's unguarded case, so these requests carry
	// no credential and this file says nothing about authentication.
	auth, err := monitor.NewAuth(cfg.Listeners.Control, logger)
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}

	if rig.stages == nil {
		rig.stages = idleStages
	}
	clock := timing.SystemClock{}
	configs := config.NewStore(cfg)
	channels := hub.New(hub.Options{
		Config: cfg, Clock: clock, Logger: logger, Stages: rig.stages, Trace: rig.trace,
	})
	channels.Start(t.Context())

	var burst *ingest.Burst
	if rig.burst {
		burst = ingest.NewBurst(ingestBurst(cfg))
	}
	var door *ingest.SRTDoor
	var resolve func(*config.Config) (install, settle func(), warnings []config.FieldError, restart []string, err error)
	var srtKeys *srtKeyring
	if rig.srt {
		previous := ingest.InstallSRT(nil)
		t.Cleanup(func() { ingest.InstallSRT(previous) })
		if door, srtKeys, err = srtDoor(configs, clock, monitor.NewHealth(clock), logger, false); err != nil || door == nil {
			t.Fatalf("binding the fixture's srt door: door %v, error %v", door, err)
		}
		served := make(chan error, 1)
		go func() { served <- door.Serve() }()
		t.Cleanup(func() {
			_ = door.Close()
			<-served
		})
	}
	var rtmpAddr string
	var rtmpKeys *ertmpKeyring
	var rtmpCounts *monitor.Metrics
	if rig.rtmp {
		health := monitor.NewHealth(clock)
		rtmpCounts = monitor.NewMetrics()
		rtmpCounts.RegisterHealth(health)
		var accept output.AcceptLoop
		if accept, rtmpKeys, err = ertmpAccept(configs, clock, health, logger); err != nil ||
			accept == nil {
			t.Fatalf("building the fixture's rtmp engine: engine %v, error %v", accept != nil, err)
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("binding the fixture's rtmp listener: %v", err)
		}
		served := make(chan error, 1)
		go func() { served <- accept(listener) }()
		t.Cleanup(func() {
			_ = listener.Close()
			<-served
		})
		rtmpAddr = listener.Addr().String()
	}
	var previewer *preview.Decoder
	var previews *preview.Cells
	var previewClock *timing.ScriptedClock
	if rig.preview {
		previews = preview.NewCells()
		previewClock = timing.NewScriptedClock(time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC))
		previewer = newPreviewer(previews, previewClock, cfg.Preview)
	}
	if rig.srt || rig.rtmp || rig.burst || rig.logger || rig.preview {
		resolve = resolveGeneration(srtKeys, rtmpKeys, burst, level, previewer, configs, startedSecrets(cfg))
	}

	document, refusal := config.OpenDocument(sources...)
	if refusal != nil {
		t.Fatalf("the fixture document is not writable: %v", refusal)
	}

	// One of each, shared by the control plane and the supervision loop, as
	// serve shares them (dev-573, dev-577).
	readiness := &monitor.Readiness{}
	shutdown := newShutdownDeadline()
	control := monitor.NewControlHandler(monitor.Options{
		Store:     configs,
		Document:  document,
		Sources:   sources,
		Channels:  channels,
		Health:    monitor.NewHealth(clock),
		Readiness: readiness,
		Metrics:   monitor.NewMetrics(),
		Clock:     clock,
		Logger:    logger,
		Auth:      auth,
		Reconcile: controlReconcile(shutdown, channels, logger, cfg.Node, configs),
		Resolve:   resolve,
		WindowFit: windowFit(cfg.Node),
	})

	return &reapplyNode{
		supervision: supervision{
			logger:    logger,
			clock:     clock,
			flags:     flags,
			configs:   configs,
			control:   control,
			readiness: readiness,
			channels:  channels,
			node:      cfg.Node,
			resolve:   resolve,
			shutdown:  shutdown,
		},
		control:    control,
		configs:    configs,
		channels:   channels,
		door:       door,
		rtmp:       rtmpAddr,
		rtmpKeys:   rtmpKeys,
		rtmpCounts: rtmpCounts,
		burst:      burst,
		path:       path,
		log:        logged,

		preview:      previewer,
		previews:     previews,
		previewClock: previewClock,
	}
}

// put is one transaction against the template this fixture edits, with the
// If-Match an operator would have taken off GET /api/config.
func (n *reapplyNode) put(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	written := httptest.NewRecorder()
	n.control.ServeHTTP(written, n.request(t, http.MethodPut, "/api/config/templates/fast", body))
	return written
}

// request is a mutating request carrying the If-Match of the generation
// GET /api/config reports now. It is built here and served by the caller, so a
// test can serve it from a goroutine of its own.
func (n *reapplyNode) request(t *testing.T, method, route, body string) *http.Request {
	t.Helper()

	read := httptest.NewRecorder()
	n.control.ServeHTTP(read, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if read.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d: %s", read.Code, read.Body)
	}
	var decoded struct {
		Writable struct {
			Path    string `json:"path"`
			Refusal string `json:"refusal"`
		} `json:"writable"`
	}
	if err := json.Unmarshal(read.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decoding GET /api/config: %v", err)
	}
	if decoded.Writable.Refusal != "" {
		t.Fatalf("this node reports it cannot be edited: %s", decoded.Writable.Refusal)
	}

	request := httptest.NewRequest(method, route, strings.NewReader(body))
	request.Header.Set("If-Match", read.Header().Get("ETag"))
	return request
}

func (n *reapplyNode) file(t *testing.T) []byte {
	t.Helper()
	document, err := os.ReadFile(n.path)
	if err != nil {
		t.Fatalf("reading the writable document: %v", err)
	}
	return document
}

// TestAnInputBehindADoorTheNodeDidNotBindIsRefused is dev-776's live half: a node
// started without listeners.rtmp takes a generation that adds the door and an
// eRTMP input behind it. The door block is restart-only, so the generation
// declares a door the node has not opened, and Load, which judges the document
// alone, passes it. Applied, the channel would wait out its input timeout for a
// publish nothing can deliver and go failed, which is terminal. The generation
// is refused instead, by every arrival, saying the door takes effect on restart,
// and no channel is started.
func TestAnInputBehindADoorTheNodeDidNotBindIsRefused(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_776_KEY", "news-stream-key-776")
	const field = "channels.news.inputs.main.address.transport"
	edited := reapplyDocument + `
listeners: rtmp: {host: "127.0.0.1", port: 39523}
channels: news: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: "OPEN_ORIGIN_776_KEY"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`
	for _, arrival := range strictSecretArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			// burst wires resolve, as serve always does; the rig binds no rtmp
			// door because the document declares none.
			node := newReapplyNode(t, reapplyRig{burst: true})

			response := httptest.NewRecorder()
			switch arrival {
			case "SIGHUP":
				if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
					t.Fatalf("editing the document: %v", err)
				}
				node.supervision.reapply()
			case "dry run":
				node.control.ServeHTTP(response, node.request(t, http.MethodPost, "/api/config/validate", edited))
			default:
				node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", edited))
			}
			said := node.log.String() + response.Body.String()

			if generation := node.configs.Generation(); generation != 1 {
				t.Errorf("a %s adding an eRTMP input behind a door the node did not bind was applied: "+
					"generation %d\n%s", arrival, generation, said)
			}
			if channels := node.channels.Snapshot(); len(channels) != 0 {
				t.Errorf("the %s started %d channels, want none: %+v", arrival, len(channels), channels)
			}
			if arrival != "SIGHUP" && response.Code != http.StatusUnprocessableEntity {
				t.Errorf("the %s = %d, want %d: %s", arrival, response.Code, http.StatusUnprocessableEntity, said)
			}
			for _, want := range []string{field, "listeners.rtmp", "takes effect only on restart"} {
				if !strings.Contains(said, want) {
					t.Errorf("the %s's refusal does not name %q:\n%s", arrival, want, said)
				}
			}
		})
	}
}
