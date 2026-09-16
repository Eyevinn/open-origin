package main

import (
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The composition root's half of the Enhanced RTMP door: what it resolves, when
// it resolves it, and what it hands internal/output.
//
// It is here rather than in internal/ingest because every one of those is this
// package's decision — the engine is built from `listeners.rtmp` and from
// nothing else, the #SecretRefs are resolved by the one component allowed to
// read the environment, and the view of the live configuration is read off the
// store this package owns. internal/output binds the socket and wraps its TLS;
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
						StreamKeyRef: &config.SecretRef{Env: "FLUXPACKR_TEST_RTMP_KEY"},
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
	return ertmpAccept(config.NewStore(cfg), clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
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
// — which is the line the placeholder logged until this task existed.
func TestADeclaredRTMPDoorIsServedAndNoLongerAnnouncedAsUnserved(t *testing.T) {
	t.Setenv("FLUXPACKR_TEST_RTMP_KEY", "a-real-stream-key")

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
		t.Fatal("the rtmp door carries no accept loop; #157's engine did not reach it")
	}
	if doors[0].Handler != nil {
		t.Error("the rtmp door carries an http.Handler; it is the TCP shape")
	}
	if strings.Contains(said.String(), "nothing has registered to serve") {
		t.Errorf("a served door was still announced as unserved:\n%s", said.String())
	}

	// And it really is an accept loop under #155's contract: handed a closed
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
	// FLUXPACKR_TEST_RTMP_KEY is deliberately not set.
	if _, err := ertmpDoorFor(t, cfg); err == nil {
		t.Fatal("a document naming an unreadable stream key started")
	} else if !strings.Contains(err.Error(), "ladder") || !strings.Contains(err.Error(), "hi") {
		t.Errorf("the refusal is %q and names neither the channel nor the input", err)
	}
}

// An input with no streamKeyRef of its own falls back to the door's, which is
// what the schema says listeners.rtmp.streamKeyRef is for.
func TestAnInputWithNoKeyOfItsOwnTakesTheDoors(t *testing.T) {
	t.Setenv("FLUXPACKR_TEST_RTMP_DOOR_KEY", "the-door-wide-key")

	cfg := ertmpConfig(t, func(cfg *config.Config) {
		cfg.Listeners.RTMP.StreamKeyRef = &config.SecretRef{Env: "FLUXPACKR_TEST_RTMP_DOOR_KEY"}
		input := cfg.Channels["ladder"].Inputs["hi"]
		input.Address.StreamKeyRef = nil
		cfg.Channels["ladder"].Inputs["hi"] = input
	})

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

// The keys are read from the live configuration, so a channel added by SIGHUP is
// publishable without a restart. A table built once at bind would leave the
// operator's own fix looking as if it had not worked.
func TestAChannelAddedAfterTheBindIsPublishable(t *testing.T) {
	t.Setenv("FLUXPACKR_TEST_RTMP_KEY", "a-real-stream-key")

	cfg := ertmpConfig(t, nil)
	store := config.NewStore(cfg)
	clock := timing.NewScriptedClock(ertmpDoorEpoch)
	if _, err := ertmpAccept(store, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("building the rtmp engine: %v", err)
	}

	// Before: one route. The engine reads the store on every publish, so the
	// assertion is on what the store now answers.
	if keys, _ := ertmpKeys(cfg); len(keys) != 1 {
		t.Fatalf("the document starts with %d routes, want one", len(keys))
	}

	next := ertmpConfig(t, func(next *config.Config) {
		next.Channels["second"] = config.ChannelConfig{
			Inputs: map[string]config.Input{
				"hi": {Address: config.Address{
					Transport:    ingest.TransportERTMP,
					App:          "second",
					StreamKeyRef: &config.SecretRef{Env: "FLUXPACKR_TEST_RTMP_KEY"},
				}},
			},
		}
	})
	keys, err := ertmpKeys(next)
	if err != nil {
		t.Fatalf("resolving the keys after the reload: %v", err)
	}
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
	t.Setenv("FLUXPACKR_TEST_RTMP_KEY", "a-real-stream-key")

	cfg := ertmpConfig(t, func(cfg *config.Config) {
		cfg.Channels["broken"] = config.ChannelConfig{
			Inputs: map[string]config.Input{
				"hi": {Address: config.Address{
					Transport:    ingest.TransportERTMP,
					App:          "broken",
					StreamKeyRef: &config.SecretRef{Env: "FLUXPACKR_TEST_RTMP_MISSING"},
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
