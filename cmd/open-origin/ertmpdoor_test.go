package main

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The composition root's half of the Enhanced RTMP door: what it resolves, when
// it resolves it, and what it hands internal/output.
//
// It is here rather than in internal/ingest because every one of those is this
// package's decision — the engine is built from `listeners.rtmp` and from
// nothing else, the #SecretRefs are resolved by the one component allowed to
// read the environment, and the door's keys are the keyring this package
// resolves them into, once per applied generation (dev-456). internal/output
// binds the socket and wraps its TLS;
// what answers on it is what these tests are about.

var ertmpDoorEpoch = time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

// ertmpConfig is a document with a declared RTMP door and one eRTMP input on
// it, whose stream key is an environment reference.
func ertmpConfig(t *testing.T, shape func(*config.Config)) *config.Config {
	t.Helper()

	cfg := &config.Config{
		Listeners: config.ListenersConfig{
			Control: config.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
			Public:  config.ListenerConfig{Host: "127.0.0.1", Port: freePort(t)},
			RTMP: &config.RTMPListenerConfig{
				IngestDoorConfig: config.IngestDoorConfig{
					ListenerConfig: config.ListenerConfig{Host: "127.0.0.1", Port: 0},
				},
			},
		},
		Channels: map[api.ChannelID]config.ChannelConfig{
			"ladder": {
				Inputs: map[string]config.Input{
					"hi": {Address: config.Address{
						Transport:    ingest.TransportERTMP,
						App:          "ladder",
						StreamKeyRef: &config.SecretRef{Env: "OPEN_ORIGIN_TEST_RTMP_KEY"},
					}},
				},
			},
		},
	}
	if shape != nil {
		shape(cfg)
	}
	return cfg
}

func ertmpDoorFor(t *testing.T, cfg *config.Config) (output.AcceptLoop, error) {
	t.Helper()
	clock := timing.NewScriptedClock(ertmpDoorEpoch)
	accept, _, err := ertmpAccept(config.NewStore(cfg), clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
	return accept, err
}

// A document that declares no RTMP door gets no engine, and the door builder
// says nothing about one.
func TestADocumentWithNoRTMPDoorGetsNoEngine(t *testing.T) {
	cfg := ertmpConfig(t, func(cfg *config.Config) { cfg.Listeners.RTMP = nil })
	accept, err := ertmpDoorFor(t, cfg)
	if err != nil {
		t.Fatalf("building the rtmp engine: %v", err)
	}
	if accept != nil {
		t.Error("a document declaring no listeners.rtmp produced an accept loop")
	}
	if doors := ingestDoors(cfg.Listeners, accept, nil, slog.New(slog.DiscardHandler)); len(doors) != 0 {
		t.Errorf("ingestDoors built %d doors for a document that declares none", len(doors))
	}
}

// A declared door gets an engine, and `announceUnserved` therefore says nothing
// — the line it logs is for a door nothing has registered to serve.
func TestADeclaredRTMPDoorIsServedAndNoLongerAnnouncedAsUnserved(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_KEY", "a-real-stream-key")

	cfg := ertmpConfig(t, nil)
	accept, err := ertmpDoorFor(t, cfg)
	if err != nil {
		t.Fatalf("building the rtmp engine: %v", err)
	}
	if accept == nil {
		t.Fatal("a document declaring listeners.rtmp produced no accept loop")
	}

	var said strings.Builder
	doors := ingestDoors(cfg.Listeners, accept, nil,
		slog.New(slog.NewTextHandler(&said, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if len(doors) != 1 {
		t.Fatalf("ingestDoors built %d doors, want the one the document declares", len(doors))
	}
	if doors[0].Name != "rtmp" {
		t.Errorf("the door is named %q, want rtmp", doors[0].Name)
	}
	if doors[0].Accept == nil {
		t.Fatal("the rtmp door carries no accept loop; dev-157's engine did not reach it")
	}
	if doors[0].Handler != nil {
		t.Error("the rtmp door carries an http.Handler; it is the TCP shape")
	}
	if strings.Contains(said.String(), "nothing has registered to serve") {
		t.Errorf("a served door was still announced as unserved:\n%s", said.String())
	}

	// And it really is an accept loop under dev-155's contract: handed a closed
	// listener it returns nil rather than spinning or erroring.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a listener: %v", err)
	}
	_ = listener.Close()
	if err := doors[0].Accept(listener); err != nil {
		t.Errorf("the accept loop returned %v on a closed listener, want nil", err)
	}
}

// A stream key this node cannot read fails the start. A door that accepted
// connections and refused every publish would be a door whose only symptom is a
// counter nobody is watching yet.
func TestAStreamKeyThatCannotBeReadFailsTheStart(t *testing.T) {
	cfg := ertmpConfig(t, nil)
	// OPEN_ORIGIN_TEST_RTMP_KEY is deliberately not set.
	if _, err := ertmpDoorFor(t, cfg); err == nil {
		t.Fatal("a document naming an unreadable stream key started")
	} else if !strings.Contains(err.Error(), "ladder") || !strings.Contains(err.Error(), "hi") {
		t.Errorf("the refusal is %q and names neither the channel nor the input", err)
	}
}

// An input with no streamKeyRef of its own falls back to the door's, which is
// what the schema says listeners.rtmp.streamKeyRef is for.
//
// It goes through the real loader, because until dev-285 the schema required the
// input's key and this fallback was reachable only from a hand-built Config.
func TestAnInputWithNoKeyOfItsOwnTakesTheDoors(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_DOOR_KEY", "the-door-wide-key")

	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`
listeners: rtmp: {port: 1935, streamKeyRef: env: "OPEN_ORIGIN_TEST_RTMP_DOOR_KEY"}
channels: ladder: inputs: hi: {
	address: {transport: "ertmp", app: "ladder"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`)))
	if err != nil {
		t.Fatalf("loading a document whose only stream key is the door's: %v", err)
	}

	keys, err := ertmpKeys(cfg)
	if err != nil {
		t.Fatalf("resolving the keys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("resolved %d keys, want one", len(keys))
	}
	if string(keys[0].Key) != "the-door-wide-key" {
		t.Error("the input did not fall back to the door's key")
	}
	if keys[0].Channel != "ladder" || keys[0].Input != "hi" || keys[0].App != "ladder" {
		t.Errorf("the key routes to %+v, want channel ladder input hi on app ladder",
			ingest.ERTMPKey{Channel: keys[0].Channel, Input: keys[0].Input, App: keys[0].App})
	}
}

// listeners.rtmp.readHeaderTimeout is the door's handshake deadline, from the
// document to the socket (dev-285): a peer that connects and says nothing is
// closed at the document's number. Until dev-285 the deadline was a fifteen-second
// constant and the field was carried into the effective document and read by
// nothing.
func TestTheRTMPDoorsHandshakeDeadlineIsTheDocumentsReadHeaderTimeout(t *testing.T) {
	const header = 300 * time.Millisecond
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(
		`listeners: rtmp: {port: 1935, readHeaderTimeout: "300ms"}`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	accept, err := ertmpDoorFor(t, cfg)
	if err != nil {
		t.Fatalf("building the rtmp engine: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = accept(listener) }()

	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("connecting to the door: %v", err)
	}
	defer func() { _ = conn.Close() }()
	began := time.Now()
	_ = conn.SetReadDeadline(began.Add(3 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a silent peer is still connected after %s; the document's readHeaderTimeout is %s",
			time.Since(began), header)
	}
}

// listeners.rtmp.idleTimeout is the door's patience with a publisher that has
// stopped sending, from the document to the socket (dev-287). A copy that was
// skipped leaves zero, no bound, which the live lanes see; a copy hard-coded to
// the schema's five seconds passed every gate. So the document says one second,
// and the door that reaps the frozen publisher says it did so at one second. The
// door's deadline is a socket's, on the wall clock (dev-1433), so when is only a
// lower bound, which load can only lengthen; what is the door's own word.
func TestTheRTMPDoorReapsAFrozenPublisherAtTheDocumentsIdleTimeout(t *testing.T) {
	const idle = time.Second
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_KEY", "the-reaped-stream-key")
	// A channel of its own per run: the route a branch registers lives in
	// internal/ingest's package-level table and is withdrawn asynchronously.
	channel := fmt.Sprintf("reaped%d", time.Now().UnixNano())
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(`
listeners: rtmp: {port: 1935, idleTimeout: "1s"}
channels: %[1]s: inputs: hi: {
	address: {transport: "ertmp", app: "%[1]s", streamKeyRef: env: "OPEN_ORIGIN_TEST_RTMP_KEY"}
	tracks: [{name: "v1", kind: "video", bandwidth: 1_000_000}]
}
`, channel))))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	logged := make(logLines, 64)
	clock := timing.NewScriptedClock(ertmpDoorEpoch)
	accept, _, err := ertmpAccept(config.NewStore(cfg), clock, monitor.NewHealth(clock),
		slog.New(slog.NewTextHandler(logged, nil)))
	if err != nil {
		t.Fatalf("building the rtmp engine: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = accept(listener) }()

	// The branch internal/channel would build, whose first dial registers the
	// route the door hands the publish to.
	units, events, err := ingest.Composite(ingest.CompositeOptions{
		Channel: api.ChannelID(channel), Clock: timing.SystemClock{}, Heartbeat: time.Hour,
		Inputs: []ingest.InputSpec{{
			Name:    "hi",
			Address: ingest.Address{Transport: ingest.TransportERTMP, App: channel},
			Tracks:  []demux.TrackBinding{{ID: "v1", Kind: demux.KindVideo}},
			Limits:  demux.DefaultLimits(), Timescale: ingest.ERTMPTimescale,
		}},
	})(t.Context())
	if err != nil {
		t.Fatalf("starting the branch: %v", err)
	}

	frozen := make(chan struct{})
	publishAndFreeze(t, listener.Addr().String()+"/"+channel+"#the-reaped-stream-key", frozen)
	select {
	case <-units:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no media arrived from the publisher")
	}
	close(frozen)
	began := time.Now()
	go func() {
		for range units {
		}
	}()

	capped := time.After(testsupport.WaitCap(t))
	for lost := false; !lost; {
		select {
		case event := <-events:
			if event.Kind != api.SourceLost {
				continue
			}
			lost = true
			if waited := time.Since(began); waited < idle/2 {
				t.Errorf("a publisher frozen under a %s idleTimeout was lost after %s", idle, waited)
			}
			if event.Err == nil || !strings.Contains(event.Err.Error(), "idle timeout") {
				t.Errorf("the frozen publisher was lost with %v, want the door's idle timeout", event.Err)
			}
		case <-capped:
			t.Fatalf("a frozen publisher was never lost; the document's idleTimeout is %s", idle)
		}
	}
	for {
		select {
		case line := <-logged:
			if !strings.Contains(line, "reaped a publisher") {
				continue
			}
			if want := "idleTimeout=" + idle.String(); !strings.Contains(line, want) {
				t.Errorf("the door reaped the frozen publisher saying %q, want %s from the document", line, want)
			}
			return
		case <-capped:
			t.Fatal("the door never said it reaped the frozen publisher")
		}
	}
}

// logLines is a log destination that sends each line it is written on, while
// it has room.
type logLines chan string

func (l logLines) Write(p []byte) (int, error) {
	select {
	case l <- string(p):
	default:
	}
	return len(p), nil
}

// publishAndFreeze publishes AVC to target until frozen is closed, then holds
// the connection open and silent until the test ends. It retries the publish
// while the door has no route for it yet: the branch registers one on its own
// goroutine.
func publishAndFreeze(t *testing.T, target string, frozen <-chan struct{}) {
	t.Helper()
	parsed, err := url.Parse("rtmp://" + target)
	if err != nil {
		t.Fatalf("parsing the publish target: %v", err)
	}
	released, done := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		close(released)
		<-done
	})
	go func() {
		defer close(done)
		var client *gortmplib.Client
		for attempt := 0; client == nil; attempt++ {
			client = &gortmplib.Client{URL: parsed, Publish: true}
			if err := client.Initialize(t.Context()); err != nil {
				client = nil
				if attempt == 50 {
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
		defer client.Close()

		video := &gortmplib.Track{Codec: &codecs.H264{SPS: testSPS, PPS: testPPS}}
		writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{video}}
		if err := writer.Initialize(); err != nil {
			return
		}
		for frame := 0; ; frame++ {
			select {
			case <-frozen:
				<-released
				return
			default:
			}
			at := time.Duration(frame) * 40 * time.Millisecond
			nal := append([]byte{0x41}, bytes.Repeat([]byte{byte(frame)}, 24)...)
			if frame == 0 {
				nal[0] = 0x65
			}
			if err := writer.WriteH264(video, at, at, [][]byte{nal}); err != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
}

// testSPS and testPPS are ffmpeg's own 320x240 libx264 parameter sets, copied
// from internal/ingest's eRTMP fixtures: the door validates them, so a
// synthetic set would be a refused publish.
var (
	testSPS = []byte{
		0x67, 0x42, 0xc0, 0x0d, 0xda, 0x05, 0x07, 0xec, 0x04, 0x40, 0x00, 0x00,
		0x03, 0x00, 0x40, 0x00, 0x00, 0x0c, 0x83, 0xc5, 0x0a, 0xa8,
	}
	testPPS = []byte{0x68, 0xce, 0x0f, 0xc8}
)

// The keys are re-resolved for every applied generation, so a channel added by
// SIGHUP is publishable without a restart. A table built once at bind would
// leave the operator's own fix looking as if it had not worked.
func TestAChannelAddedAfterTheBindIsPublishable(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_KEY", "a-real-stream-key")

	cfg := ertmpConfig(t, nil)
	store := config.NewStore(cfg)
	clock := timing.NewScriptedClock(ertmpDoorEpoch)
	_, keyring, err := ertmpAccept(store, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("building the rtmp engine: %v", err)
	}

	// Before: one route. The door reads the keyring on every publish, so the
	// assertion is on what the keyring now answers.
	if keys := keyring.current(); len(keys) != 1 {
		t.Fatalf("the document starts with %d routes, want one", len(keys))
	}

	next := ertmpConfig(t, func(next *config.Config) {
		next.Channels["second"] = config.ChannelConfig{
			Inputs: map[string]config.Input{
				"hi": {Address: config.Address{
					Transport:    ingest.TransportERTMP,
					App:          "second",
					StreamKeyRef: &config.SecretRef{Env: "OPEN_ORIGIN_TEST_RTMP_KEY"},
				}},
			},
		}
	})
	nextKeys, err := ertmpKeys(next)
	if err != nil {
		t.Fatal(err)
	}
	keyring.installer(nextKeys)()
	keys := keyring.current()
	if len(keys) != 2 {
		t.Fatalf("the reloaded document has %d routes, want two", len(keys))
	}
	// Sorted, so two runs of one document produce one order.
	if keys[0].Channel != "ladder" || keys[1].Channel != "second" {
		t.Errorf("the routes came out as %s then %s, want ladder then second",
			keys[0].Channel, keys[1].Channel)
	}
}

// One broken reference costs its own input and no other. A multi-tenant node
// whose one bad key refused every publish would be a node where one tenant can
// take every other tenant off air.
func TestOneBrokenReferenceCostsOnlyItsOwnInput(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_RTMP_KEY", "a-real-stream-key")

	cfg := ertmpConfig(t, func(cfg *config.Config) {
		cfg.Channels["broken"] = config.ChannelConfig{
			Inputs: map[string]config.Input{
				"hi": {Address: config.Address{
					Transport:    ingest.TransportERTMP,
					App:          "broken",
					StreamKeyRef: &config.SecretRef{Env: "OPEN_ORIGIN_TEST_RTMP_MISSING"},
				}},
			},
		}
	})

	keys, err := ertmpKeys(cfg)
	if err == nil {
		t.Fatal("an unreadable reference resolved")
	}
	if !strings.Contains(err.Error(), "broken") {
		t.Errorf("the failure is %q and does not name the channel it belongs to", err)
	}
	if len(keys) != 1 || keys[0].Channel != "ladder" {
		t.Fatalf("the keys that resolved are %d (%v), want the one good route", len(keys), keys)
	}
}
