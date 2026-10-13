package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
)

// These are #775. A generation applied with a window its tier cannot hold, or
// with a field only a restart applies, said so in a log line and in one
// transaction's answer at most. The node now holds both for the running
// generation, beside #648's warnings, and GET /api/config, the page banner and
// the dry run answer them.
//
// internal/monitor's heldfindings_test.go (same basename) proves the same at the
// control plane's edge, with Options.WindowFit standing in for the real check.

// heldConfig is what GET /api/config says the running generation holds.
type heldConfig struct {
	Warnings             []config.FieldError `json:"warnings"`
	TakesEffectOnRestart []string            `json:"takes_effect_on_restart"`
}

func (n *reapplyNode) held(t *testing.T) (heldConfig, string) {
	t.Helper()
	read := httptest.NewRecorder()
	n.control.ServeHTTP(read, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	var held heldConfig
	if err := json.Unmarshal(read.Body.Bytes(), &held); err != nil {
		t.Fatalf("decoding GET /api/config: %v\n%s", err, read.Body)
	}
	page := httptest.NewRecorder()
	n.control.ServeHTTP(page, httptest.NewRequest(http.MethodGet, "/", nil))
	if page.Code != http.StatusOK {
		t.Fatalf("GET / = %d: %s", page.Code, page.Body)
	}
	return held, page.Body.String()
}

// quotaFinding is the window-fit finding a spilling node's quota earns.
var quotaFinding = config.FieldError{Path: "node.segdirQuota", Msg: quotaShortOfTheWindow}

// applyWindow sets channel a's window on node the way arrival says: a SIGHUP
// over the edited file, an API PUT, or the page's form save. It returns the
// transaction's answer, which a SIGHUP has none of.
func applyWindow(t *testing.T, node *reapplyNode, arrival, window string) string {
	t.Helper()
	switch arrival {
	case "SIGHUP":
		document := windowWarnDocument + `channels: a: window: "` + window + `"` + "\n"
		if err := os.WriteFile(node.path, []byte(document), 0o600); err != nil {
			t.Fatalf("editing the document: %v", err)
		}
		node.supervision.reapply()
		return ""
	case "form":
		etag := node.request(t, http.MethodGet, "/", "").Header.Get("If-Match")
		form := url.Values{"if_match": {etag}, "channel": {"a"}, "document": {windowWarnChannel(window)}}
		request := httptest.NewRequest(http.MethodPost, "/config/channels/a", strings.NewReader(form.Encode()))
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		request.Header.Set("Sec-Fetch-Site", "same-origin")
		saved := httptest.NewRecorder()
		node.control.ServeHTTP(saved, request)
		if saved.Code != http.StatusSeeOther {
			t.Fatalf("the form save = %d, want %d: %s", saved.Code, http.StatusSeeOther, saved.Body)
		}
		return ""
	}
	written := httptest.NewRecorder()
	node.control.ServeHTTP(written, node.request(t, http.MethodPut, "/api/config/channels/a", windowWarnChannel(window)))
	if written.Code != http.StatusOK {
		t.Fatalf("the PUT = %d, want %d: %s", written.Code, http.StatusOK, written.Body)
	}
	return written.Body.String()
}

// A PUT, a form save and a SIGHUP each grow a's window from 60 s to 600 s, past
// the 20 MiB quota. The node holds the quota finding for that generation, on
// GET /api/config and the page, a PUT answers it too, and the next generation,
// which fits, clears it.
func TestAWindowPastTheQuotaIsHeldWhicheverWayItArrives(t *testing.T) {
	for _, arrival := range []string{"PUT", "form", "SIGHUP"} {
		t.Run(arrival, func(t *testing.T) {
			node := newReapplyNode(t, reapplyRig{document: windowWarnDocument})
			answer := applyWindow(t, node, arrival, "600s")
			if generation := node.configs.Generation(); generation != 2 {
				t.Fatalf("the %s left generation %d, want 2:\n%s", arrival, generation, node.log)
			}
			if arrival == "PUT" {
				var result struct {
					Warnings []config.FieldError `json:"warnings"`
				}
				if err := json.Unmarshal([]byte(answer), &result); err != nil {
					t.Fatalf("decoding the PUT's answer: %v\n%s", err, answer)
				}
				if !slices.Contains(result.Warnings, quotaFinding) {
					t.Errorf("the PUT's answer does not carry %v:\n%s", quotaFinding, answer)
				}
			}
			held, page := node.held(t)
			if !slices.Contains(held.Warnings, quotaFinding) {
				t.Errorf("GET /api/config does not hold %v after the %s: %+v", quotaFinding, arrival, held)
			}
			if !strings.Contains(page, quotaFinding.Path) || !strings.Contains(page, quotaFinding.Msg) {
				t.Errorf("the page banner does not show %v after the %s:\n%s", quotaFinding, arrival, page)
			}

			applyWindow(t, node, arrival, "60s")
			if held, page := node.held(t); len(held.Warnings) != 0 || strings.Contains(page, quotaFinding.Path) {
				t.Errorf("a generation that fits did not clear the finding: %+v\n%s", held, page)
			}
		})
	}
}

// A node that starts with a window past its quota holds the finding from its
// first generation, which the startup check only logged.
func TestANodeStartedPastTheQuotaHoldsTheFinding(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: windowWarnDocument + `channels: a: window: "600s"` + "\n"})
	if held, page := node.held(t); !slices.Contains(held.Warnings, quotaFinding) ||
		!strings.Contains(page, quotaFinding.Msg) {
		t.Errorf("a node started past its quota does not hold %v: %+v", quotaFinding, held)
	}
}

// A SIGHUP changes two listener fields only a restart applies. The node holds
// them on GET /api/config and the page, through a later reload that still
// differs from what it started with, until a restart: a node started on the
// edited document holds nothing.
func TestARestartOnlyChangeIsHeldUntilARestart(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: restartWarnDocument})
	reload := func(document string) {
		t.Helper()
		if err := os.WriteFile(node.path, []byte(document), 0o600); err != nil {
			t.Fatalf("editing the document: %v", err)
		}
		node.supervision.reapply()
	}
	assertHeld := func(when string) {
		t.Helper()
		held, page := node.held(t)
		if !slices.Equal(held.TakesEffectOnRestart, restartWarnFields) {
			t.Errorf("%s: GET /api/config takes_effect_on_restart = %q, want %q", when,
				held.TakesEffectOnRestart, restartWarnFields)
		}
		for _, field := range restartWarnFields {
			if !strings.Contains(page, field) {
				t.Errorf("%s: the page banner does not name %s:\n%s", when, field, page)
			}
		}
	}

	reload(restartWarnEdit)
	assertHeld("after the SIGHUP")
	reload(restartWarnEdit + "channels: c: {heartbeatInterval: \"1h\", window: \"60s\"}\n")
	if generation := node.configs.Generation(); generation != 3 {
		t.Fatalf("the two reloads left generation %d, want 3:\n%s", generation, node.log)
	}
	assertHeld("after a later channel-only reload")

	restarted := newReapplyNode(t, reapplyRig{document: restartWarnEdit})
	if held, _ := restarted.held(t); len(held.TakesEffectOnRestart) != 0 {
		t.Errorf("a node started on the edit holds %q", held.TakesEffectOnRestart)
	}
}

// The dry run answers both for its candidate, applies nothing and plans nothing.
func TestTheDryRunSaysWhatTheCandidateCouldNotApply(t *testing.T) {
	validate := func(node *reapplyNode, candidate string) (heldConfig, string) {
		t.Helper()
		answered := httptest.NewRecorder()
		node.control.ServeHTTP(answered, httptest.NewRequest(http.MethodPost, "/api/config/validate",
			strings.NewReader(candidate)))
		if answered.Code != http.StatusOK {
			t.Fatalf("the dry run = %d, want %d: %s", answered.Code, http.StatusOK, answered.Body)
		}
		var result heldConfig
		if err := json.Unmarshal(answered.Body.Bytes(), &result); err != nil {
			t.Fatalf("decoding the dry run: %v\n%s", err, answered.Body)
		}
		if strings.Contains(answered.Body.String(), `"plan"`) {
			t.Errorf("the dry run answered a plan:\n%s", answered.Body)
		}
		if node.configs.Generation() != 1 {
			t.Errorf("the dry run applied a generation")
		}
		return result, answered.Body.String()
	}

	window := newReapplyNode(t, reapplyRig{document: windowWarnDocument})
	if result, body := validate(window, windowWarnDocument+`channels: a: window: "600s"`+"\n"); !slices.Contains(
		result.Warnings, quotaFinding) {
		t.Errorf("the dry run of a window past the quota does not warn %v:\n%s", quotaFinding, body)
	}
	if held, _ := window.held(t); len(held.Warnings) != 0 {
		t.Errorf("the dry run moved what the running generation holds: %+v", held)
	}

	restart := newReapplyNode(t, reapplyRig{document: restartWarnDocument})
	if result, body := validate(restart, restartWarnEdit); !slices.Equal(result.TakesEffectOnRestart, restartWarnFields) {
		t.Errorf("the dry run's takes_effect_on_restart = %q, want %q:\n%s",
			result.TakesEffectOnRestart, restartWarnFields, body)
	}
}
