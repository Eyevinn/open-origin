package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// This file is about one line of supervision.reapply: the one that hands the
// control plane the document a reload just re-opened (#143).
//
// It is tested here, at the composition root, because that is where the wire
// is. internal/monitor can prove that adopting a document works and that a
// refused reload changes nothing; only this package can prove that a SIGHUP
// actually adopts one, because config.OpenDocument is called here and the
// precedence chain it is called over is this package's knowledge (ADR-0011).
//
// The node these tests build has no channels on purpose. What is under test is
// the document, and a hub with nothing to converge is the smallest thing the
// reapply will run against — the same reason drain_test.go's fixtures have
// none.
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
// Before #143 the reapply moved the generation and left the control plane
// holding the document it opened at startup and the bytes that file had then,
// so this node answered 409 to every transaction for the rest of its life — and
// the refusal that said so named SIGHUP as the remedy.
func TestAReloadAdoptsTheFileTheOperatorEdited(t *testing.T) {
	node := newReapplyNode(t)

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
	node := newReapplyNode(t)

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

// reapplyNode is a node's configuration halves — the store, the control plane
// and the supervision loop's reapply — over a real file, with no listeners bound
// and no channels running.
type reapplyNode struct {
	supervision supervision
	control     *monitor.ControlPlane
	configs     *config.Store
	path        string
	log         *bytes.Buffer
}

func newReapplyNode(t *testing.T) *reapplyNode {
	t.Helper()

	path := writeConfig(t, reapplyDocument)
	flags := &serveFlags{configPath: path}
	sources, err := flags.sources()
	if err != nil {
		t.Fatalf("resolving the sources: %v", err)
	}
	cfg, err := config.Load(sources...)
	if err != nil {
		t.Fatalf("loading the fixture document: %v", err)
	}

	logged := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logged, nil))

	// Loopback with no token: MON-10's unguarded case, so these requests carry
	// no credential and this file says nothing about authentication.
	auth, err := monitor.NewAuth(cfg.Listeners.Control, logger)
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}

	clock := timing.SystemClock{}
	configs := config.NewStore(cfg)
	channels := hub.New(hub.Options{Config: cfg, Clock: clock, Logger: logger, Stages: noStages})

	document, refusal := config.OpenDocument(sources...)
	if refusal != nil {
		t.Fatalf("the fixture document is not writable: %v", refusal)
	}

	control := monitor.NewControlHandler(monitor.Options{
		Store:     configs,
		Document:  document,
		Channels:  channels,
		Health:    monitor.NewHealth(clock),
		Readiness: &monitor.Readiness{},
		Metrics:   monitor.NewMetrics(),
		Clock:     clock,
		Logger:    logger,
		Auth:      auth,
		Reconcile: func(ctx context.Context, next *config.Config) []hub.ReconcileStep {
			return reconcileGeneration(ctx, channels, logger, next)
		},
	})

	return &reapplyNode{
		supervision: supervision{
			logger:   logger,
			clock:    clock,
			flags:    flags,
			configs:  configs,
			control:  control,
			channels: channels,
		},
		control: control,
		configs: configs,
		path:    path,
		log:     logged,
	}
}

// put is one transaction against the template this fixture edits, with the
// If-Match an operator would have taken off GET /api/config.
func (n *reapplyNode) put(t *testing.T, body string) *httptest.ResponseRecorder {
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

	request := httptest.NewRequest(http.MethodPut, "/api/config/templates/fast", strings.NewReader(body))
	request.Header.Set("If-Match", read.Header().Get("ETag"))
	written := httptest.NewRecorder()
	n.control.ServeHTTP(written, request)
	return written
}

func (n *reapplyNode) file(t *testing.T) []byte {
	t.Helper()
	document, err := os.ReadFile(n.path)
	if err != nil {
		t.Fatalf("reading the writable document: %v", err)
	}
	return document
}
