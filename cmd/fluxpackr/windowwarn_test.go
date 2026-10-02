package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// These are #576. window is the one field a running channel takes live, so a
// reapply that grows it past what segdirQuota can hold is an update with no
// restart. The quota warning used to run only at startup, so the node that
// needed it most — one an operator had just retuned — never printed it.
//
// The node spills, so the warning in play is the quota one. Its quota is 20 MiB
// and each channel declares 2 Mbit/s: a 60 s window projects to 15 MB, which
// fits, and two of them, or one at 600 s, do not.
const windowWarnDocument = reapplyDocument + `
node: {segdir: "/var/lib/fluxpackr/segments", segdirQuota: "20MiB"}
channels: a: {
	window: "60s"
	inputs: hi: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
	}
}
`

// windowWarnChannel is channel a's member as a PUT carries it, at window.
func windowWarnChannel(window string) string {
	return `{
	window: "` + window + `"
	inputs: hi: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
	}
}`
}

// quotaWarnings are the node's spill-quota lines.
func quotaWarnings(log string) []string {
	var lines []string
	for line := range strings.Lines(log) {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "the spill quota is smaller") {
			lines = append(lines, line)
		}
	}
	return lines
}

// assertOneQuotaWarning wants exactly one quota line, naming generation.
func assertOneQuotaWarning(t *testing.T, log, generation string) {
	t.Helper()
	warnings := quotaWarnings(log)
	if len(warnings) != 1 {
		t.Fatalf("want one spill-quota WARN, got %d:\n%s", len(warnings), log)
	}
	if !strings.Contains(warnings[0], "generation="+generation+" ") {
		t.Errorf("the WARN does not name generation %s, the one that caused it:\n%s", generation, warnings[0])
	}
}

func reloadWindowWarnNode(t *testing.T, document string) *reapplyNode {
	t.Helper()
	node := newReapplyNode(t, reapplyRig{document: windowWarnDocument})
	if err := os.WriteFile(node.path, []byte(document), 0o600); err != nil {
		t.Fatalf("editing the document: %v", err)
	}
	node.supervision.reapply()
	if generation := node.configs.Generation(); generation != 2 {
		t.Fatalf("the reload left generation %d, want 2:\n%s", generation, node.log)
	}
	return node
}

func TestAReloadThatGrowsAWindowPastTheQuotaWarns(t *testing.T) {
	node := reloadWindowWarnNode(t, windowWarnDocument+`channels: a: window: "600s"`+"\n")
	assertOneQuotaWarning(t, node.log.String(), "2")
}

// The node-wide half: neither channel is over the quota on its own.
func TestAReloadThatAddsAChannelPastTheNodeWideQuotaWarns(t *testing.T) {
	node := reloadWindowWarnNode(t, windowWarnDocument+`channels: b: {
	window: "60s"
	inputs: hi: {
		address: {transport: "udp", host: "239.0.0.2", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
	}
}
`)
	assertOneQuotaWarning(t, node.log.String(), "2")
}

func TestAReloadThatChangesNothingDoesNotWarn(t *testing.T) {
	node := reloadWindowWarnNode(t, windowWarnDocument)
	if warnings := quotaWarnings(node.log.String()); len(warnings) != 0 {
		t.Errorf("a reload of a document that fits warned:\n%s", strings.Join(warnings, ""))
	}
}

func TestATransactionThatGrowsAWindowPastTheQuotaWarns(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: windowWarnDocument})

	written := httptest.NewRecorder()
	node.control.ServeHTTP(written, node.request(t, http.MethodPut, "/api/config/channels/a", windowWarnChannel("600s")))
	if written.Code != http.StatusOK {
		t.Fatalf("the transaction = %d, want %d: %s", written.Code, http.StatusOK, written.Body)
	}
	assertOneQuotaWarning(t, node.log.String(), "2")
}
