package monitor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// SM1.I1 (docs/contracts/state-machines.md): content other than STOPPED implies
// lifecycle running or stopping. The two words are written by different code
// (internal/hub supervises, internal/channel's sink reports) and meet only in
// /api/streams, so that is where these tests hold the pair (#1722; the user's
// decision of 2026-11-09: a unit test, no new metric or log line).
//
// The node is serve's wiring cut to one channel: a real hub over the real
// channel stages, one monitor.Health shared by the sink and the control
// handler. Only the source is scripted, so the units are known and the sink is
// the one a served node runs. /api/streams is read at every lifecycle
// transition, on the goroutine that wrote it, and whenever the sink opens a
// Configuration's write session, on the sink's goroutine; each read checks
// every row.
//
// The source holds its units until its chain is traced running, so no
// Configuration opens while the lifecycle still says admitted or restarting.
// That window (SM1 table P) is not driven here: Pipeline.Started closes once
// the sink goroutine is started, before runOnce writes running
// (internal/hub/supervise.go:141-149), nothing orders the sink's first report
// after that write, and nothing outside the supervisor can hold it open.

// axesBackoff is the restart delay. Scripted, so the test advances past it.
const axesBackoff = 7 * time.Minute

// TestAFailedReconfigureOpenNeverPairsOpenContentWithRestartingOrFailed drives
// a channel through admitted, running, restarting, running and failed: each
// chain opens Configuration 1 and the store refuses the next, so the
// reconfiguration's open fails (#1720), the first time into the backoff and the
// second past the storm limit (maxIn 1).
func TestAFailedReconfigureOpenNeverPairsOpenContentWithRestartingOrFailed(t *testing.T) {
	node := newAxesNode(t, 2)
	node.start()
	node.awaitLifecycle(hub.Lifecycle("restarting"))
	node.clock.Advance(axesBackoff)
	node.awaitLifecycle(hub.LifecycleFailed)
	node.check("failed")

	node.assertReached("running/LIVE", "restarting", "failed")
	node.assertHeld()
}

// TestADrainedChannelPairsOpenContentOnlyWithRunningOrStopping drives a channel
// through admitted, running, a reconfiguration that opens, stopping and
// stopped: a graceful stop while a Configuration is open.
func TestADrainedChannelPairsOpenContentOnlyWithRunningOrStopping(t *testing.T) {
	node := newAxesNode(t, 0)
	node.start()
	node.awaitOpened()

	stop, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer cancel()
	if err := node.channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	node.check("stopped")

	node.assertReached("running/LIVE", "stopping/LIVE", "stopped")
	node.assertHeld()
}

// The three tests below are #2663: a reapply whose stop of ch-a is cut by its
// deadline leaves the old pipeline running under the id, as a write stuck on a
// stalled volume does (internal/hub's leftover, #771). Its sink last reported
// LIVE, and nothing reports STOPPED until that write returns, so the content
// the id reads is the old pipeline's while the hub's record under the id is
// already the reapply's: SM1 table P rows P2, P4 and P12. Each test waits on
// the hub's own trace for the record it puts beside the leftover, and asks that
// the read after it saw the leftover's open content under the id, or, for a
// rejected record, no row at all (the user's decision on #2663), so the
// invariant is not held over a window that never opened. The window lasts until
// the leftover's pipeline ends, which nothing bounds.

// TestARejectedChannelNeverPairsWithItsLeftoversContent is P2: a reapply that
// rejects ch-a, whose stop overruns. ch-a has no row while its leftover runs.
func TestARejectedChannelNeverPairsWithItsLeftoversContent(t *testing.T) {
	node := newAxesNode(t, 0)
	node.start()
	node.awaitOpened()

	node.reapplyOverrunning(`node: role: "view"`)
	node.awaitLifecycle(hub.LifecycleRejected)
	node.check("after the reject")

	node.assertReached("after the reject/no row")
	node.assertHeld()
}

// TestAReplacementWaitingOnALeftoverNeverPairsWithItsContent is P4: a reapply
// that restarts ch-a, whose stop overruns, so the replacement waits admitted
// for the leftover's end or one more drain timeout.
func TestAReplacementWaitingOnALeftoverNeverPairsWithItsContent(t *testing.T) {
	node := newAxesNode(t, 0)
	node.start()
	node.awaitOpened()

	node.reapplyOverrunning(`channels: "ch-a": heartbeatInterval: "30m"`)
	node.awaitLifecycle(hub.LifecycleAdmitted)
	node.check("after the restart")

	node.assertReached("after the restart/LIVE")
	node.assertHeld()
}

// TestADrainedReplacementNeverPairsWithALeftoversContent is P12: the node
// drains while P4's replacement waits, so the replacement goes straight to
// stopped beside the leftover.
func TestADrainedReplacementNeverPairsWithALeftoversContent(t *testing.T) {
	node := newAxesNode(t, 0)
	node.start()
	node.awaitOpened()

	node.reapplyOverrunning(`channels: "ch-a": heartbeatInterval: "30m"`)
	drain, cancel := context.WithCancel(t.Context())
	cancel() // the leftover cannot end before the stall is released
	if err := node.channels.Stop(drain); err == nil {
		t.Fatal("Stop: nil, though the leftover is still running")
	}
	node.awaitLifecycle(hub.LifecycleStopped)
	node.check("after the drain")

	node.assertReached("after the drain/LIVE")
	node.assertHeld()
}

// TestAStartedReplacementPairsItsRecordWithALeftoversContent is the edge of the
// three above, and SM1's one allowed break of I1 (the user's decision on
// #2715): once the replacement P4 holds back has started, at the bound of one
// more drain timeout, its record is its own, restarting and failed with their
// reasons, while the content under the id is still the leftover's LIVE. The
// store refuses nothing here, as store.Memory opens the replacement's
// Configuration as it opens any. On a node the replacement's chain fails
// before its sink opens its first Configuration: for one, the strict start
// policy refuses a declared track its input does not carry
// (internal/channel/sink.go:1377, :1488), which fails it at once. Here its
// scripted source fails to start instead, which no shipped input does: a
// stand-in for that class, retryable, so restarting is read before failed.
// Its sink reports nothing, and the one content word an id has
// (monitor.Health.Channel) stays the leftover's until that pipeline ends.
func TestAStartedReplacementPairsItsRecordWithALeftoversContent(t *testing.T) {
	node := newAxesNode(t, 0)
	node.start()
	node.awaitOpened()

	next := node.reapplyOverrunning(`channels: "ch-a": heartbeatInterval: "30m"`)
	node.awaitLifecycle(hub.LifecycleAdmitted)
	node.sourcesFail.Store(true)
	node.clock.Advance(next.Listeners.DrainTimeout.Duration())
	node.awaitLifecycle(hub.Lifecycle("restarting"))
	if row := node.row(); row.Lifecycle != "restarting" || row.Reason == "" {
		t.Errorf("the started replacement reads %+v, not restarting with its reason", row)
	}

	node.clock.Advance(axesBackoff)
	node.awaitLifecycle(hub.LifecycleFailed)
	if row := node.row(); row.Lifecycle != string(hub.LifecycleFailed) || row.Reason == "" || row.Restarts != 1 {
		t.Errorf("the failed replacement reads %+v, not failed with its reason and one restart", row)
	}

	node.assertReached("restarting/LIVE", "failed/LIVE")
}

// reapplyOverrunning stalls every write session's calls, as a stalled volume
// does, and reapplies axesDocument with edit under a deadline that has already
// passed, so the reapply's stop of ch-a overruns and leaves its pipeline
// running. The stall is released at cleanup. It returns the edited document.
func (n *axesNode) reapplyOverrunning(edit string) *config.Config {
	n.t.Helper()
	next, err := config.Load(config.FromBytes("config.cue", []byte(axesDocument+edit)))
	if err != nil {
		n.t.Fatalf("loading the edited document: %v", err)
	}
	n.stalled.Store(true)
	n.t.Cleanup(func() { n.release.Do(func() { close(n.stall) }) })
	// The lifecycles traced so far are the first pipeline's, so a wait after
	// this one is for the reapply's record.
	for len(n.traced) > 0 {
		<-n.traced
	}

	deadline, cancel := context.WithCancel(n.t.Context())
	cancel()
	plan := n.channels.Reconcile(deadline, next)
	if len(plan) != 1 || !plan[0].Unfinished {
		n.t.Fatalf("the reapply's plan is %+v, not one step whose stop overran", plan)
	}
	return next
}

// axesNode is one channel, ch-a, on a hub, with /api/streams read at each
// checkpoint.
type axesNode struct {
	t        *testing.T
	clock    *timing.ScriptedClock
	channels *hub.Hub
	control  http.Handler

	// traced carries each lifecycle the channel enters; running releases one
	// chain's source per running transition.
	traced  chan hub.Lifecycle
	running chan struct{}
	// reconfigured is sent to once the sink opens Configuration 2.
	reconfigured chan struct{}

	// stall holds every write session call while stalled is set, until
	// released.
	stall   chan struct{}
	stalled atomic.Bool
	release sync.Once

	// sourcesFail makes every chain's source from then on fail to start.
	sourcesFail atomic.Bool

	mu      sync.Mutex
	reached map[string]bool // each lifecycle, "lifecycle/STATE" pair and "checkpoint/STATE" or "checkpoint/no row" read
	broken  []string        // reads that broke SM1.I1
}

// newAxesNode builds the node. refuseFrom, when not zero, is the first
// ConfigID whose write session the store refuses.
func newAxesNode(t *testing.T, refuseFrom api.ConfigID) *axesNode {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(axesDocument)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	n := &axesNode{
		t:       t,
		clock:   timing.NewScriptedClock(axesEpoch),
		traced:  make(chan hub.Lifecycle, 16),
		running: make(chan struct{}, 4),
		reached: map[string]bool{},
		stall:   make(chan struct{}),

		reconfigured: make(chan struct{}, 1),
	}
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	health := monitor.NewHealth(n.clock)
	built := channel.Stages(channel.Options{
		Store:    axesStore{Memory: store.NewMemory(store.Options{}), node: n, refuseFrom: refuseFrom},
		Timeline: events,
		Health:   health,
		Logger:   logger,
	})
	n.channels = hub.New(hub.Options{
		Config: cfg,
		Clock:  n.clock,
		Logger: logger,
		Stages: func(o hub.StageOptions) (hub.Source, hub.Sink) {
			_, sink := built(o)
			return n.source(o), sink
		},
		Trace: n.trace,
	})

	auth, err := monitor.NewAuth(cfg.Listeners.Control, logger)
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	n.control = monitor.NewControlHandler(monitor.Options{
		Store:     config.NewStore(cfg),
		Channels:  n.channels,
		Health:    health,
		Readiness: &monitor.Readiness{},
		Metrics:   monitor.NewMetrics(),
		Clock:     n.clock,
		Logger:    logger,
		Auth:      auth,
		Reconcile: func(context.Context, *config.Config) []hub.ReconcileStep { return nil },
	})
	return n
}

func (n *axesNode) start() {
	ctx, cancel := context.WithCancel(n.t.Context())
	n.t.Cleanup(cancel)
	n.channels.Start(ctx)
}

// trace reads /api/streams at each lifecycle transition, on the goroutine
// that made it, before anything else can move either word.
func (n *axesNode) trace(event hub.TraceEvent) {
	if event.Kind != "lifecycle" {
		return
	}
	lifecycle := hub.Lifecycle(strings.SplitN(event.Detail, " (", 2)[0])
	n.check("entered " + string(lifecycle))
	if lifecycle == hub.LifecycleRunning {
		n.running <- struct{}{}
	}
	n.traced <- lifecycle
}

// axesRow is ch-a's row in /api/streams, the fields these tests read.
type axesRow struct {
	ID        string `json:"id"`
	Lifecycle string `json:"lifecycle"`
	State     string `json:"state"`
	Reason    string `json:"reason"`
	Restarts  int    `json:"restarts"`
}

// row reads ch-a's row from /api/streams.
func (n *axesNode) row() axesRow {
	n.t.Helper()
	recorder := httptest.NewRecorder()
	n.control.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/streams", nil))
	var body struct {
		Channels []axesRow `json:"channels"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); recorder.Code != http.StatusOK || err != nil ||
		len(body.Channels) != 1 {
		n.t.Fatalf("/api/streams = %d (%v): %s", recorder.Code, err, recorder.Body)
	}
	return body.Channels[0]
}

// check reads /api/streams and records every row's pair, the content it read
// at this checkpoint, and each row that breaks SM1.I1.
func (n *axesNode) check(at string) {
	recorder := httptest.NewRecorder()
	n.control.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/api/streams", nil))
	var body struct {
		Channels []axesRow `json:"channels"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); recorder.Code != http.StatusOK || err != nil {
		n.mu.Lock()
		n.broken = append(n.broken, fmt.Sprintf("%s: /api/streams = %d (%v): %s", at, recorder.Code, err, recorder.Body))
		n.mu.Unlock()
		return
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if len(body.Channels) == 0 {
		n.reached[at+"/no row"] = true
	}
	for _, row := range body.Channels {
		n.reached[row.Lifecycle] = true
		n.reached[row.Lifecycle+"/"+row.State] = true
		n.reached[at+"/"+row.State] = true
		if row.State != string(monitor.ChannelStopped) &&
			row.Lifecycle != string(hub.LifecycleRunning) && row.Lifecycle != "stopping" {
			n.broken = append(n.broken, fmt.Sprintf("%s: %s is %s with content %s", at, row.ID, row.Lifecycle, row.State))
		}
	}
}

// awaitLifecycle waits for the channel to enter want.
func (n *axesNode) awaitLifecycle(want hub.Lifecycle) {
	n.t.Helper()
	deadline := time.After(testsupport.WaitCap(n.t))
	for {
		select {
		case got := <-n.traced:
			if got == want {
				return
			}
		case <-deadline:
			n.t.Fatalf("the channel never entered %s", want)
		}
	}
}

// awaitOpened waits for the sink to open Configuration 2.
func (n *axesNode) awaitOpened() {
	n.t.Helper()
	select {
	case <-n.reconfigured:
	case <-time.After(testsupport.WaitCap(n.t)):
		n.t.Fatal("the sink never opened Configuration 2")
	}
}

// assertReached fails unless each lifecycle, "lifecycle/STATE", "checkpoint/STATE" or
// "checkpoint/no row" in want was read: an invariant held over reads that never saw open content, or never
// saw the lifecycles it forbids content in, would hold vacuously. admitted is
// never asked for: the hub enters it before the channel is in its set, so no
// read at a transition can see it.
func (n *axesNode) assertReached(want ...string) {
	n.t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, key := range want {
		if !n.reached[key] {
			n.t.Errorf("/api/streams never read %s; it read %v", key, n.reached)
		}
	}
}

// assertHeld fails on each read that paired open content with a lifecycle
// other than running or stopping.
func (n *axesNode) assertHeld() {
	n.t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, broken := range n.broken {
		n.t.Errorf("SM1.I1: %s; content other than STOPPED is only for running or stopping", broken)
	}
}

// source is one chain's scripted source: it sends axesUnits once the chain is
// running, then holds the input open until the chain stops or is cancelled,
// and closes it on a graceful stop, as a source ending does.
func (n *axesNode) source(o hub.StageOptions) hub.Source {
	return func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		if n.sourcesFail.Load() {
			return nil, nil, errAxesSourceFailed
		}
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			defer close(events)
			defer close(media)
			select {
			case <-n.running:
			case <-ctx.Done():
				return
			case <-o.Graceful:
				return
			}
			for _, unit := range axesUnits() {
				select {
				case media <- unit:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-ctx.Done():
			case <-o.Graceful:
			}
		}()
		return media, events, nil
	}
}

// errAxesSourceFailed is a source's failure to start.
var errAxesSourceFailed = errors.New("the source does not start")

// errAxesRefused is the store's refusal of a Configuration's write session.
var errAxesRefused = errors.New("the store refuses this Configuration's namespace")

// axesStore reads /api/streams each time the sink opens a write session, with
// the Configuration before it still open, and refuses every ConfigID from
// refuseFrom on.
type axesStore struct {
	*store.Memory
	node       *axesNode
	refuseFrom api.ConfigID
}

func (s axesStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	s.node.check(fmt.Sprintf("opening Configuration %d", scope.ConfigID))
	if s.refuseFrom != 0 && scope.ConfigID >= s.refuseFrom {
		return nil, errAxesRefused
	}
	session, err := s.Memory.OpenWrite(ctx, scope)
	if err != nil {
		return nil, err
	}
	if scope.ConfigID == 2 {
		select {
		case s.node.reconfigured <- struct{}{}:
		default:
		}
	}
	return axesSession{SegmentWriteSession: session, node: s.node}, nil
}

// axesSession is a write session on a volume that stalls while the node says
// so: each call waits for the stall's release.
type axesSession struct {
	api.SegmentWriteSession
	node *axesNode
}

func (s axesSession) wait() {
	if s.node.stalled.Load() {
		<-s.node.stall
	}
}

func (s axesSession) PutInit(track api.TrackID, version int, data []byte) error {
	s.wait()
	return s.SegmentWriteSession.PutInit(track, version, data)
}

func (s axesSession) AppendChunk(track api.TrackID, seg int64, chunk []byte) error {
	s.wait()
	return s.SegmentWriteSession.AppendChunk(track, seg, chunk)
}

func (s axesSession) CompleteSegment(track api.TrackID, seg int64) error {
	s.wait()
	return s.SegmentWriteSession.CompleteSegment(track, seg)
}

func (s axesSession) RemoveSegment(track api.TrackID, seg int64) error {
	s.wait()
	return s.SegmentWriteSession.RemoveSegment(track, seg)
}

func (s axesSession) Close() error {
	s.wait()
	return s.SegmentWriteSession.Close()
}

var axesEpoch = time.Date(2026, time.November, 13, 9, 0, 0, 0, time.UTC)

// axesDocument is one channel with the fixture's two tracks, and a restart
// policy whose first failure waits axesBackoff and whose second is the storm.
var axesDocument = fmt.Sprintf(`
node: restart: {base: "%[1]s", factor: 1, cap: "%[1]s", maxIn: 1, window: "1h"}
channels: "ch-a": {
	frameRate:       "25"
	segmentDuration: "2s"
	chunkDuration:   "1s"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v720", kind: "video", pid: 256, bandwidth: 2_500_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 96_000, channels: 2, language: "sv"},
		]
	}
}
`, axesBackoff)

const (
	axesVideoStep = 3600 // 25 fps on a 90 kHz clock
	axesAudioStep = 1920 // one 1024-sample AAC frame at 48 kHz, on a 90 kHz clock
	axesGOP       = 50   // 2 s at 25 fps, the segment duration
)

// Two distinct, parseable AVC parameter sets (720p and 1080p), a PPS and an
// AAC-LC 48 kHz stereo ASC: internal/channel's reconfigure fixture's bytes,
// copied, as each package keeps its own literal fixture bytes.
var (
	axes720SPS = []byte{
		0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0x50, 0x05, 0xbb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
		0x19, 0x60,
	}
	axes1080SPS = []byte{
		0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0,
		0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xc8, 0x3c,
		0x60, 0xc6, 0x58,
	}
	axesPPS = []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
	axesASC = []byte{0x11, 0x90}
)

// axesUnits is eight seconds on the document's two tracks, video and audio
// interleaved in arrival order; the third GOP's IDR restates the parameter
// sets at 1080p, which is a reconfiguration.
func axesUnits() []api.MediaUnit {
	var video, audio []api.MediaUnit
	for frame := range 4 * axesGOP {
		pts := int64(frame) * axesVideoStep
		unit := api.MediaUnit{
			TrackID: "v720", Payload: []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS: pts, DTS: pts, ArrivalTS: axesEpoch.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%axesGOP == 0,
		}
		switch frame {
		case 0:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{axes720SPS, axesPPS}}
		case 2 * axesGOP:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{axes1080SPS, axesPPS}}
		}
		video = append(video, unit)
	}
	for frame := range 375 {
		pts := int64(frame) * axesAudioStep
		unit := api.MediaUnit{
			TrackID: "a-main", Payload: []byte{0x21, byte(frame)},
			PTS: pts, DTS: pts, ArrivalTS: axesEpoch.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{axesASC}}
		}
		audio = append(audio, unit)
	}

	units := make([]api.MediaUnit, 0, len(video)+len(audio))
	for len(video) > 0 || len(audio) > 0 {
		if len(audio) == 0 || (len(video) > 0 && !video[0].ArrivalTS.After(audio[0].ArrivalTS)) {
			units, video = append(units, video[0]), video[1:]
		} else {
			units, audio = append(units, audio[0]), audio[1:]
		}
	}
	return units
}
