//go:build live

package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is MON-9's negative, and it is the one assertion the unit tests
// cannot make: that the control API and SIGHUP move one document rather than
// being two sources of truth.
//
// The harness is exactly the shape a transaction assumes — a real node started
// with a single -config file (newHarnessWith), which is ADR-0011's "exactly one file
// source" — so the node under test here resolves a writable document the same
// way a deployed one does, rather than being handed one by a fixture.

// TestAControlTransactionIsWhatTheNextSIGHUPReads writes through the API,
// signals the node, and requires the reapply to find nothing left to do.
//
// The all-unchanged plan is the whole point. A transaction converges the running
// channel set itself, on the snapshot it validated, so by the time SIGHUP
// re-reads the sources the node is already running what the file says: the
// generation advances, because a reapply always installs a snapshot, and no
// channel moves. A plan with anything else in it would mean the document the API
// wrote and the document the loader reads are not the same document — which is
// the failure ADR-0011's single-source rule exists to make impossible.
func TestAControlTransactionIsWhatTheNextSIGHUPReads(t *testing.T) {
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "a-main")

	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	if !bytes.Contains(before, []byte(`window: "20s"`)) {
		t.Fatalf("the ladder scenario no longer declares a 20s window; this test edits that field:\n%s", before)
	}

	// What an operator does: read the configuration, take the tag off it, and
	// send the edit back under it.
	generation, tag, writable := controlConfig(t, h)
	if writable == "" {
		t.Fatalf("the node reports no writable document, so nothing here can be written: generation %d", generation)
	}
	if !strings.HasSuffix(writable, "scenario.cue") {
		t.Errorf("the node reports %q as its writable document, want the -config file it was started with", writable)
	}

	edited := bytes.ReplaceAll(before, []byte(`window: "20s"`), []byte(`window: "30s"`))
	status, body := controlPut(t, h, "/api/config", tag, edited)
	if status != http.StatusOK {
		t.Fatalf("PUT /api/config = %d, want %d: %s", status, http.StatusOK, body)
	}

	var applied struct {
		Generation uint64 `json:"generation"`
		Plan       []struct {
			Channel string `json:"channel"`
			Action  string `json:"action"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(body, &applied); err != nil {
		t.Fatalf("decoding the transaction's answer: %v\n%s", err, body)
	}
	if applied.Generation != generation+1 {
		t.Errorf("the transaction reports generation %d, want %d", applied.Generation, generation+1)
	}
	if len(applied.Plan) != 1 || applied.Plan[0].Channel != "ladder" || applied.Plan[0].Action != "update" {
		t.Errorf("plan = %+v, want ladder updated — window is a live field, so the channel stays up",
			applied.Plan)
	}

	// The file is the operator's own document with one field changed, not the
	// effective rendering. The comment at the top of the ladder template is the
	// cheapest evidence of that, and maxChannels is the cheapest evidence of the
	// opposite.
	written, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the written document: %v", err)
	}
	// The value rather than the line: cueformat aligns the colons in a struct,
	// so the field the operator wrote as `window: "20s"` comes back as
	// `window:          "30s"`. That realignment is the formatter's, it is
	// idempotent, and it is the price of rendering the document's own syntax
	// tree rather than splicing text.
	if !bytes.Contains(written, []byte(`"30s"`)) || bytes.Contains(written, []byte(`"20s"`)) {
		t.Errorf("the edit is not in the written document:\n%s", written)
	}
	if !bytes.Contains(written, []byte("Runtime media scratch")) {
		t.Errorf("the save deleted the operator's comments:\n%s", written)
	}
	for _, absent := range []string{"maxChannels", "readHeaderTimeout"} {
		if bytes.Contains(written, []byte(absent)) {
			t.Errorf("the written document carries %q, which nobody wrote: this is the effective "+
				"rendering and not the document:\n%s", absent, written)
		}
	}

	// The audit line, in a real node's log. The actor is "none" because every
	// template here binds the control plane to loopback with no token, which is
	// the case MON-10 allows and the one an audit line still has to record
	// rather than leave blank.
	log := processText(h.node)
	if !strings.Contains(log, `msg="control transaction"`) {
		t.Errorf("the node logged no audit line for the transaction:\n%s", tail(log))
	}
	if !strings.Contains(log, "outcome=applied") || !strings.Contains(log, "ladder=update") {
		t.Errorf("the audit line does not record what was applied:\n%s", tail(log))
	}

	// And now the signal. The reapply re-reads the sources, loads the file the
	// transaction wrote, installs it as the next generation, and finds every
	// channel already where it should be.
	if err := h.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	h.WaitFor(15*time.Second, "a reapply that finds nothing to do", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, "rebuilt=0 updated=0 untouched=1"), tail(log), nil
	})

	reloaded, _, _ := controlConfig(t, h)
	if reloaded != applied.Generation+1 {
		t.Errorf("after SIGHUP the node is at generation %d, want %d", reloaded, applied.Generation+1)
	}
}

// TestARemovedRenditionOrChannelLeavesNoSeriesBehind is dev-572 on a real node: a
// PUT that drops a rendition restarts the channel, and the dropped track used to
// keep its last freshness reading for the life of the process — climbing past
// the readiness bound, so /readyz answered 503 for a channel producing every
// track it declares, and past A5's line, which then paged for it. A PUT that
// removes the channel left every one of its series frozen in the scrape.
//
// The rendition half waits one freshness bound past the edit, because before
// that the stale reading is still inside the bound and the defect is invisible.
func TestARemovedRenditionOrChannelLeavesNoSeriesBehind(t *testing.T) {
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	var kept []string
	for _, line := range strings.Split(string(before), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "lo: {") {
			kept = append(kept, line)
		}
	}
	if len(kept) == len(strings.Split(string(before), "\n")) {
		t.Fatalf("the ladder scenario no longer declares its lo input on one line; this test drops it:\n%s", before)
	}

	_, tag, _ := controlConfig(t, h)
	edited := time.Now()
	h.expectsDiscards("timing", "the edit restarts the ladder, so the old pipeline's stage is cancelled with media "+
		"still held and the restarted one starts again on the live feed (dev-658)")
	h.expectsPipelineEndDiscards("the edit restarts the ladder with its feed running")
	status, body := controlPut(t, h, "/api/config", tag, []byte(strings.Join(kept, "\n")))
	if status != http.StatusOK || planAction(t, body) != "restart" {
		t.Fatalf("PUT /api/config without the lo input = %d, want 200 and a restart: %s", status, body)
	}
	waitForLive(t, h, "v1080", "v720", "a-main")

	// The node's own default, which the ladder scenario does not override.
	const freshnessBound = 10 * time.Second
	time.Sleep(time.Until(edited.Add(freshnessBound + 2*time.Second)))
	for range 4 {
		ready, code, err := h.get(h.control, h.controlBase+"/readyz")
		if err != nil || code != http.StatusOK {
			t.Fatalf("%s after dropping v540, /readyz = %d %q (%v), want 200",
				time.Since(edited).Round(time.Second), code, ready, err)
		}
		scraped, err := h.metrics()
		if err != nil {
			t.Fatalf("scraping: %v", err)
		}
		for _, line := range strings.Split(string(scraped), "\n") {
			switch {
			case strings.HasPrefix(line, `open_origin_segment_freshness_seconds{channel="ladder",track="v540"}`):
				t.Fatalf("the dropped rendition still has a freshness series: %s", line)
			case strings.Contains(line, `channel="ladder"`) && strings.Contains(line, `input="lo"`):
				t.Fatalf("the dropped input still has a series: %s", line)
			}
		}
		time.Sleep(time.Second)
	}

	// And the channel itself. Everything after `channels:` is the one channel.
	written, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the written document: %v", err)
	}
	at := bytes.Index(written, []byte("channels:"))
	if at < 0 {
		t.Fatalf("the written document declares no channels:\n%s", written)
	}
	_, tag, _ = controlConfig(t, h)
	status, body = controlPut(t, h, "/api/config", tag, append(written[:at:at], "channels: {}\n"...))
	if status != http.StatusOK || planAction(t, body) != "stop" {
		t.Fatalf("PUT /api/config without the channel = %d, want 200 and a stop: %s", status, body)
	}
	h.WaitFor(5*time.Second, "no series for the removed channel", func() (bool, string, error) {
		scraped, err := h.metrics()
		for _, line := range strings.Split(string(scraped), "\n") {
			if strings.Contains(line, `channel="ladder"`) {
				return false, line, err
			}
		}
		return err == nil, "", err
	})
}

// planAction is the action a one-channel transaction's plan took for the
// ladder, or "" when the answer carries no such step.
func planAction(t *testing.T, body []byte) string {
	t.Helper()
	var applied struct {
		Plan []struct {
			Channel string `json:"channel"`
			Action  string `json:"action"`
		} `json:"plan"`
	}
	if err := json.Unmarshal(body, &applied); err != nil {
		t.Fatalf("decoding the transaction's answer: %v\n%s", err, body)
	}
	for _, step := range applied.Plan {
		if step.Channel == "ladder" {
			return step.Action
		}
	}
	return ""
}

// controlConfig reads the node's configuration surface: the generation, the
// entity tag a transaction has to be pinned against, and the file it says it may
// write.
func controlConfig(t *testing.T, h *Harness) (generation uint64, tag, writable string) {
	t.Helper()
	response, err := h.control.Get(h.controlBase + "/api/config")
	if err != nil {
		t.Fatalf("GET /api/config: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading /api/config: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/config = %d: %s", response.StatusCode, body)
	}
	var decoded struct {
		Generation uint64 `json:"generation"`
		Writable   struct {
			Path    string `json:"path"`
			Refusal string `json:"refusal"`
		} `json:"writable"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("decoding /api/config: %v\n%s", err, body)
	}
	tag = response.Header.Get("ETag")
	if tag == "" {
		t.Fatal("GET /api/config carries no ETag, so If-Match has nothing to be pinned against")
	}
	if decoded.Writable.Refusal != "" {
		t.Logf("the node reports no writable document: %s", decoded.Writable.Refusal)
	}
	return decoded.Generation, tag, decoded.Writable.Path
}

// controlPut submits one transaction.
func controlPut(t *testing.T, h *Harness, path, tag string, document []byte) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut,
		h.controlBase+path, bytes.NewReader(document))
	if err != nil {
		t.Fatalf("building the transaction request: %v", err)
	}
	request.Header.Set("If-Match", tag)
	request.Header.Set("Content-Type", "text/plain; charset=utf-8")

	response, err := h.control.Do(request)
	if err != nil {
		t.Fatalf("PUT %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the transaction's answer: %v", err)
	}
	return response.StatusCode, body
}

// tail is the last part of a node log, for a failure message that has to be
// readable rather than complete.
func tail(log string) string {
	const lines = 40
	split := strings.Split(strings.TrimRight(log, "\n"), "\n")
	if len(split) > lines {
		split = split[len(split)-lines:]
	}
	return fmt.Sprintf("… last %d log lines:\n%s", len(split), strings.Join(split, "\n"))
}
