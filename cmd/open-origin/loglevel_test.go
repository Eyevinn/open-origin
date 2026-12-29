package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
)

// These are dev-532. logging.level is applied by every generation's install, so a
// reload or a transaction that sets it changes what the node's logger writes
// from then on, and is not named as taking effect on restart. logging.handler,
// logging.utc, node.segdir and node.segdirQuota are read once, when serve
// builds the logger and opens the spill tier, so an edit to them is named.

const debugLevelEdit = reapplyDocument + "\nlogging: level: \"debug\"\n"

// debugProbe is a debug line said through the node's own logger after the
// generation under test, and whether the log holds it.
func debugProbe(t *testing.T, node *reapplyNode, name string) bool {
	t.Helper()
	node.supervision.logger.Debug(name)
	return strings.Contains(node.log.String(), "msg="+name)
}

func assertNoRestartWarning(t *testing.T, node *reapplyNode) {
	t.Helper()
	if warnings := restartWarnings(node.log.String()); len(warnings) != 0 {
		t.Errorf("setting logging.level logged a restart warning:\n%s", strings.Join(warnings, ""))
	}
}

func TestASIGHUPThatSetsTheLevelToDebugAppliesIt(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{logger: true})
	if debugProbe(t, node, "before-the-reload") {
		t.Fatalf("the fixture's node logs at debug before any reload:\n%s", node.log)
	}

	if err := os.WriteFile(node.path, []byte(debugLevelEdit), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}
	node.supervision.reapply()

	if generation := node.configs.Generation(); generation != 2 {
		t.Fatalf("the reload did not apply: generation %d\n%s", generation, node.log)
	}
	if !debugProbe(t, node, "after-the-reload") {
		t.Errorf("a reload set logging.level to debug and a later debug line was not written:\n%s", node.log)
	}
	assertNoRestartWarning(t, node)
}

func TestAPUTThatSetsTheLevelToDebugAppliesIt(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{logger: true})
	response := httptest.NewRecorder()
	node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", debugLevelEdit))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/config = %d: %s", response.Code, response.Body)
	}

	if !debugProbe(t, node, "after-the-put") {
		t.Errorf("a PUT set logging.level to debug and a later debug line was not written:\n%s", node.log)
	}
	if strings.Contains(response.Body.String(), "takes_effect_on_restart") {
		t.Errorf("setting logging.level is listed as taking effect on restart:\n%s", response.Body)
	}
	assertNoRestartWarning(t, node)
}

// TestARefusedGenerationLeavesTheLevelAsItWas: a document that sets the level
// and fails to load installs nothing, by SIGHUP or by PUT; and a dry run, which
// resolves a valid one and installs nothing, leaves the level too.
func TestARefusedGenerationLeavesTheLevelAsItWas(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{logger: true})

	dryRun := httptest.NewRecorder()
	node.control.ServeHTTP(dryRun, httptest.NewRequest(http.MethodPost, "/api/config/validate",
		strings.NewReader(debugLevelEdit)))
	if dryRun.Code != http.StatusOK {
		t.Fatalf("POST /api/config/validate = %d: %s", dryRun.Code, dryRun.Body)
	}
	if debugProbe(t, node, "after-the-dry-run") {
		t.Errorf("a dry run changed the level:\n%s", node.log)
	}

	broken := debugLevelEdit + "\ntemplates: fast: heartbeatInterval: \"every other tuesday\"\n"

	if err := os.WriteFile(node.path, []byte(broken), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}
	node.supervision.reapply()
	if debugProbe(t, node, "after-the-refused-reload") {
		t.Errorf("a refused reload changed the level:\n%s", node.log)
	}

	if err := os.WriteFile(node.path, []byte(reapplyDocument), 0o600); err != nil {
		t.Fatalf("restoring the document: %v", err)
	}
	response := httptest.NewRecorder()
	node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", broken))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("PUT /api/config of an invalid document = %d: %s", response.Code, response.Body)
	}
	if debugProbe(t, node, "after-the-refused-put") {
		t.Errorf("a refused PUT changed the level:\n%s", node.log)
	}
	if generation := node.configs.Generation(); generation != 1 {
		t.Errorf("a refused generation was applied: generation %d", generation)
	}
}

// startupOnlyEdit changes every logging.* and node.* field serve reads only at
// startup, and the level beside them, which it does not.
const startupOnlyEdit = reapplyDocument + `
logging: {level: "debug", utc: false, handler: "json"}
node: {segdir: "/var/lib/open-origin-532", segdirQuota: "1GiB"}
`

var startupOnlyFields = []string{"logging.handler", "logging.utc", "node.segdir", "node.segdirQuota"}

func assertStartupOnlyWarning(t *testing.T, node *reapplyNode) {
	t.Helper()
	warnings := restartWarnings(node.log.String())
	if len(warnings) != 1 {
		t.Fatalf("want one takes-effect-on-restart WARN, got %d:\n%s", len(warnings), node.log)
	}
	for _, field := range startupOnlyFields {
		if !strings.Contains(warnings[0], field) {
			t.Errorf("the WARN does not name %s:\n%s", field, warnings[0])
		}
	}
	if strings.Contains(warnings[0], "logging.level") {
		t.Errorf("the WARN names logging.level, which a reload applies:\n%s", warnings[0])
	}
}

func TestASIGHUPThatChangesTheLoggerOrTheSpillSaysItTakesEffectOnRestart(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{logger: true})
	if err := os.WriteFile(node.path, []byte(startupOnlyEdit), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}
	node.supervision.reapply()

	if generation := node.configs.Generation(); generation != 2 {
		t.Fatalf("the reload did not apply: generation %d\n%s", generation, node.log)
	}
	assertStartupOnlyWarning(t, node)
}

func TestAPUTThatChangesTheLoggerOrTheSpillSaysItTakesEffectOnRestart(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{logger: true})
	response := httptest.NewRecorder()
	node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", startupOnlyEdit))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/config = %d: %s", response.Code, response.Body)
	}

	var answer struct {
		TakesEffectOnRestart []string `json:"takes_effect_on_restart"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decoding the PUT's answer: %v\n%s", err, response.Body)
	}
	if !slices.Equal(answer.TakesEffectOnRestart, startupOnlyFields) {
		t.Errorf("takes_effect_on_restart = %q, want %q:\n%s",
			answer.TakesEffectOnRestart, startupOnlyFields, response.Body)
	}
	assertStartupOnlyWarning(t, node)
}
