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

// These are dev-494. A listener is configured when it binds, so a reload or a
// transaction that changes a listener's settings applies the rest of the
// document and not those: the node says which in a WARN line, and the PUT's
// answer lists them beside its plan.

const restartWarnDocument = reapplyDocument + `
listeners: {
	srt: {host: "127.0.0.1", port: 39531, passphraseRef: {env: "OPEN_ORIGIN_TEST_SRT_KEY"}}
	cmafIngest: {host: "127.0.0.1", port: 39532, limits: bytesPerSecond: 1000000}
}
`

// restartWarnEdit changes the SRT door's passphrase and the CMAF-Ingest door's
// rate, and adds a channel so the generation has something that does apply.
const restartWarnEdit = restartWarnDocument + `
listeners: {
	srt: passphraseRef: {env: "OPEN_ORIGIN_TEST_SRT_KEY_ROTATED"}
	cmafIngest: limits: bytesPerSecond: 2000000
}
channels: b: {heartbeatInterval: "1h", window: "60s"}
`

var restartWarnFields = []string{"listeners.srt.passphraseRef", "listeners.cmafIngest.limits.bytesPerSecond"}

// restartWarnings are the node's "takes effect on restart" lines.
func restartWarnings(log string) []string {
	var lines []string
	for line := range strings.Lines(log) {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "takes effect on restart") {
			lines = append(lines, line)
		}
	}
	return lines
}

func assertRestartWarning(t *testing.T, log string) {
	t.Helper()
	warnings := restartWarnings(log)
	if len(warnings) != 1 {
		t.Fatalf("want one takes-effect-on-restart WARN, got %d:\n%s", len(warnings), log)
	}
	for _, field := range restartWarnFields {
		if !strings.Contains(warnings[0], field) {
			t.Errorf("the WARN does not name %s:\n%s", field, warnings[0])
		}
	}
}

func TestASIGHUPThatChangesAListenerSaysItTakesEffectOnRestart(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: restartWarnDocument})
	if err := os.WriteFile(node.path, []byte(restartWarnEdit), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}
	node.supervision.reapply()

	if generation := node.configs.Generation(); generation != 2 {
		t.Fatalf("the reload did not apply: generation %d\n%s", generation, node.log)
	}
	assertRestartWarning(t, node.log.String())
}

func TestAPUTThatChangesAListenerSaysItTakesEffectOnRestart(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: restartWarnDocument})
	response := httptest.NewRecorder()
	node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", restartWarnEdit))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/config = %d: %s", response.Code, response.Body)
	}

	var answer struct {
		Plan                 []json.RawMessage `json:"plan"`
		TakesEffectOnRestart []string          `json:"takes_effect_on_restart"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decoding the PUT's answer: %v\n%s", err, response.Body)
	}
	if !slices.Equal(answer.TakesEffectOnRestart, restartWarnFields) {
		t.Errorf("takes_effect_on_restart = %q, want %q:\n%s",
			answer.TakesEffectOnRestart, restartWarnFields, response.Body)
	}
	if len(answer.Plan) == 0 {
		t.Errorf("the plan is gone from the answer:\n%s", response.Body)
	}
	assertRestartWarning(t, node.log.String())
}

func TestAChannelOnlyEditSaysNothingAboutARestart(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: restartWarnDocument})

	edited := restartWarnDocument + "\nchannels: b: {heartbeatInterval: \"1h\", window: \"60s\"}\n"
	if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}
	node.supervision.reapply()
	response := httptest.NewRecorder()
	node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config/channels/b",
		`{heartbeatInterval: "2h", window: "60s"}`))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT /api/config/channels/b = %d: %s", response.Code, response.Body)
	}

	if generation := node.configs.Generation(); generation != 3 {
		t.Fatalf("the reload and the PUT did not both apply: generation %d\n%s", generation, node.log)
	}
	if warnings := restartWarnings(node.log.String()); len(warnings) != 0 {
		t.Errorf("an edit to channels alone logged a restart warning:\n%s", strings.Join(warnings, ""))
	}
	if strings.Contains(response.Body.String(), "takes_effect_on_restart") {
		t.Errorf("an edit to channels alone lists listener fields:\n%s", response.Body)
	}
}
