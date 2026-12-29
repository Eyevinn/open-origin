package monitor

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// What a configuration generation could not apply, held at the control
// plane's edge (dev-775, beside dev-671's warnings): window-fit findings and the
// takes_effect_on_restart list, as GET /api/config (which the console's banner
// draws), a PUT and the dry run show them. Options.WindowFit stands in for the composition root's
// check here.
//
// cmd/open-origin/heldfindings_test.go (same basename) runs the real check
// through the composition root.

// TestEverythingAGenerationCouldNotApplyIsHeld is dev-775 at the control plane's
// edge, with Options.WindowFit standing in for the composition root's check
// (cmd/open-origin's heldfindings_test.go runs the real one). Beside dev-671's
// warnings the node holds the running generation's window-fit findings and its
// takes_effect_on_restart list: a save and a reload set them,
// GET /api/config shows them, a PUT and the dry run answer them, a refused
// PUT and the dry run move nothing, and a generation with none of them clears
// them.
func TestEverythingAGenerationCouldNotApplyIsHeld(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	finding := config.FieldError{Path: "channels.sports.window", Msg: "this window does not fit the tier"}
	node.options.WindowFit = func(next *config.Config) []config.FieldError {
		if next.Channels["sports"].Window.Duration() > 100*time.Second {
			return []config.FieldError{finding}
		}
		return nil
	}
	const restartField = "listeners.srt.passphraseRef"
	read := func(when string) (warnings []config.FieldError, restart []string) {
		t.Helper()
		response := node.send(t, http.MethodGet, "/api/config", nil)
		var held struct {
			Warnings             []config.FieldError `json:"warnings"`
			TakesEffectOnRestart []string            `json:"takes_effect_on_restart"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &held); err != nil {
			t.Fatalf("%s: decoding GET /api/config: %v\n%s", when, err, response.Body)
		}
		return held.Warnings, held.TakesEffectOnRestart
	}
	// The console's save: the channel's own text, PUT with the tag it read.
	save := func(window string) {
		t.Helper()
		response := node.send(t, http.MethodPut, "/api/config/channels/sports",
			[]byte(`{heartbeatInterval: "1h", window: "`+window+`"}`), "If-Match", node.etag(t))
		if response.Code != http.StatusOK {
			t.Fatalf("the save = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
		}
	}

	save("600s")
	if warnings, _ := read("after a save past the fit"); !slices.Contains(warnings, finding) {
		t.Errorf("after a save past the fit: GET /api/config warnings = %v", warnings)
	}

	// A refused transaction applies no generation, so it does not move what the
	// running one was applied with: an operator's mistyped save in the console
	// must not empty its banner (dev-671; dev-1512).
	if refused := node.send(t, http.MethodPut, "/api/config/channels/sports",
		[]byte(`{heartbeatInterval: "0s"}`), "If-Match", node.etag(t)); refused.Code != http.StatusUnprocessableEntity {
		t.Fatalf("the refused PUT = %d, want %d: %s", refused.Code, http.StatusUnprocessableEntity, refused.Body)
	}
	if warnings, _ := read("after a refused PUT"); !slices.Contains(warnings, finding) {
		t.Errorf("after a refused PUT: GET /api/config warnings = %v, want %v still held", warnings, finding)
	}

	put := node.send(t, http.MethodPut, "/api/config/channels/sports",
		[]byte(`{heartbeatInterval: "2h", window: "600s"}`), "If-Match", node.etag(t))
	if put.Code != http.StatusOK || !strings.Contains(put.Body.String(), finding.Msg) {
		t.Errorf("the PUT = %d and does not answer the finding:\n%s", put.Code, put.Body)
	}

	dry := node.send(t, http.MethodPost, "/api/config/validate", node.file(t))
	if dry.Code != http.StatusOK || !strings.Contains(dry.Body.String(), finding.Msg) ||
		strings.Contains(dry.Body.String(), `"plan"`) {
		t.Errorf("the dry run = %d, want the finding and no plan:\n%s", dry.Code, dry.Body)
	}
	fits := strings.Replace(string(node.file(t)), `"600s"`, `"60s"`, 1)
	if dry := node.send(t, http.MethodPost, "/api/config/validate", []byte(fits)); strings.Contains(
		dry.Body.String(), finding.Msg) {
		t.Errorf("the dry run of a candidate that fits answers the finding:\n%s", dry.Body)
	}
	if warnings, _ := read("after a dry run that fits"); !slices.Contains(warnings, finding) {
		t.Errorf("a dry run moved what the running generation holds: %v", warnings)
	}

	node.plane(t).Reload(func(adopt func(*config.Document, error)) ([]config.FieldError, []string) {
		next, err := config.Load(node.sources...)
		if err != nil {
			t.Fatalf("the reload did not load the document: %v", err)
		}
		node.store.Swap(next)
		adopt(config.OpenDocument(node.sources...))
		return nil, []string{restartField}
	})
	if warnings, restart := read("after a reload"); !slices.Contains(warnings, finding) ||
		!slices.Equal(restart, []string{restartField}) {
		t.Errorf("after a reload: warnings = %v, takes_effect_on_restart = %q", warnings, restart)
	}

	save("60s")
	if warnings, restart := read("after a save with none"); len(warnings) != 0 || len(restart) != 0 {
		t.Errorf("a generation with none of them did not clear them: warnings = %v, takes_effect_on_restart = %q",
			warnings, restart)
	}
}
