package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// These are #576. window is the one sizing field a running channel takes live, so a
// reapply that grows it past what segdirQuota can hold is an update with no
// restart. The quota warning used to run only at startup, so the node that
// needed it most — one an operator had just retuned — never printed it.
//
// The node spills, so the warning in play is the quota one. Its quota is 20 MiB
// and each channel declares 2 Mbit/s: a 60 s window projects to 15 MB, which
// fits, and two of them, or one at 600 s, do not.
const windowWarnDocument = reapplyDocument + `
node: {segdir: "/var/lib/open-origin/segments", segdirQuota: "20MiB"}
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

// reloadWindowWarnNode starts a node on start and applies document to it the way
// arrival says: by SIGHUP over the edited file, or as a whole-document PUT.
func reloadWindowWarnNode(t *testing.T, arrival, start, document string) *reapplyNode {
	t.Helper()
	node := newReapplyNode(t, reapplyRig{document: start})
	if arrival == "SIGHUP" {
		if err := os.WriteFile(node.path, []byte(document), 0o600); err != nil {
			t.Fatalf("editing the document: %v", err)
		}
		node.supervision.reapply()
	} else {
		written := httptest.NewRecorder()
		node.control.ServeHTTP(written, node.request(t, http.MethodPut, "/api/config", document))
		if written.Code != http.StatusOK {
			t.Fatalf("the transaction = %d, want %d: %s", written.Code, http.StatusOK, written.Body)
		}
	}
	if generation := node.configs.Generation(); generation != 2 {
		t.Fatalf("the %s left generation %d, want 2:\n%s", arrival, generation, node.log)
	}
	return node
}

func TestAReloadThatGrowsAWindowPastTheQuotaWarns(t *testing.T) {
	node := reloadWindowWarnNode(t, "SIGHUP", windowWarnDocument, windowWarnDocument+`channels: a: window: "600s"`+"\n")
	assertOneQuotaWarning(t, node.log.String(), "2")
}

// The node-wide half: neither channel is over the quota on its own.
func TestAReloadThatAddsAChannelPastTheNodeWideQuotaWarns(t *testing.T) {
	node := reloadWindowWarnNode(t, "SIGHUP", windowWarnDocument, windowWarnDocument+`channels: b: {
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
	node := reloadWindowWarnNode(t, "SIGHUP", windowWarnDocument, windowWarnDocument)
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

// These are #614. segdir and segdirQuota are read only when the spill tier
// opens, at startup, so a reapply's windows land in the tier the node started
// with. The warning judged them against the next document's tier instead.

// ramWarnings are the node's RAM-only window lines.
func ramWarnings(log string) []string {
	var lines []string
	for line := range strings.Lines(log) {
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "has to fit in RAM") {
			lines = append(lines, line)
		}
	}
	return lines
}

// ramOnlyDocument is a RAM-only node whose channel a projects to 150 MB: 20
// Mbit/s over a 60 s window, far under the 1 GiB this package's nodes see
// (testMemory).
const ramOnlyDocument = reapplyDocument + `
channels: a: {
	window: "60s"
	inputs: hi: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 20_000_000, pid: 256}]
	}
}
`

// A RAM-only node reloads a document that declares a segdir and a 4 GiB quota
// and grows a's window to 600 s, 1.5 GB. The quota would hold it, but the node
// opened no spill tier and a reapply does not open one: the ring holds the whole
// window, which is the OPS-7 warning. By either path a generation arrives, so
// the control plane's Reconcile (controlReconcile) is held to it as well as the
// signal path.
func TestAReloadThatAddsASegdirToARAMOnlyNodeStillWarnsAboutRAM(t *testing.T) {
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			node := reloadWindowWarnNode(t, arrival, ramOnlyDocument, ramOnlyDocument+
				`node: {segdir: "/var/lib/open-origin/segments", segdirQuota: "4GiB"}`+"\n"+`channels: a: window: "600s"`+"\n")
			warnings := ramWarnings(node.log.String())
			if len(warnings) != 1 || !strings.Contains(warnings[0], "generation=2 ") {
				t.Errorf("want one RAM WARN naming generation 2: the node started with no segdir and a "+
					"reapply does not open one (#614); got %d:\n%s", len(warnings), node.log)
			}
			if quota := quotaWarnings(node.log.String()); len(quota) != 0 {
				t.Errorf("the node judged a spill tier it never opened:\n%s", strings.Join(quota, ""))
			}
		})
	}
}

// unsetWindowDocument is a RAM-only node whose channel a leaves its window unset,
// and addsASegdir is the edit that gives that node a segdir it will not open
// until it restarts.
const unsetWindowDocument = reapplyDocument + `
channels: a: inputs: hi: {
	address: {transport: "udp", host: "239.0.0.1", port: 5000}
	tracks: [{name: "v1", kind: "video", bandwidth: 20_000_000, pid: 256}]
}
`
const addsASegdir = `node: {segdir: "/var/lib/open-origin/segments", segdirQuota: "4GiB"}` + "\n"

// The dry run of that edit reads the chain serve's start load built, and so
// defaults a's window from the tier the node opened: it names no RAM warning
// for a 4h ring the reload would not grow (#1531).
func TestTheDryRunOfAddingASegdirToARAMOnlyNodeKeepsTheDefaultedWindow(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: unsetWindowDocument})
	answered := httptest.NewRecorder()
	node.control.ServeHTTP(answered, node.request(t, http.MethodPost, "/api/config/validate",
		unsetWindowDocument+addsASegdir))
	if answered.Code != http.StatusOK {
		t.Fatalf("the dry run = %d, want %d: %s", answered.Code, http.StatusOK, answered.Body)
	}
	if strings.Contains(answered.Body.String(), "fit in RAM") {
		t.Errorf("the dry run warned about RAM for a 60 s window:\n%s", answered.Body)
	}
}

// The same reload with a's window unset (#1523, the user's 2026-11-02 decision):
// an unset window is 4h on a node running with a disk tier, and the tier that
// decides is the one this node opened, so the generation keeps "60s" and the
// RAM-only ring does not grow to 4h before the restart that opens the segdir.
func TestAReloadThatAddsASegdirToARAMOnlyNodeKeepsItsDefaultedWindow(t *testing.T) {
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			node := reloadWindowWarnNode(t, arrival, unsetWindowDocument, unsetWindowDocument+addsASegdir)
			next, _ := node.configs.Current()
			if got := time.Duration(next.Channels["a"].Window); got != time.Minute {
				t.Errorf("window = %s, want 1m0s: the node opened no disk tier, and a reload does not open one", got)
			}
			if warnings := ramWarnings(node.log.String()); len(warnings) != 0 {
				t.Errorf("a 60 s window warned about RAM:\n%s", strings.Join(warnings, ""))
			}
		})
	}
}

// A spilling node whose window is already past its 20 MiB quota reloads a
// document that raises only the quota. The quota the tier opened with still
// refuses packs, so the warning still names it.
func TestAReloadThatRaisesOnlyTheQuotaStillWarnsThatPacksWillBeRefused(t *testing.T) {
	over := windowWarnDocument + `channels: a: window: "600s"` + "\n"
	for _, arrival := range generationArrivals {
		t.Run(arrival, func(t *testing.T) {
			t.Parallel()
			node := reloadWindowWarnNode(t, arrival, over, over+`node: segdirQuota: "200MiB"`+"\n")
			assertOneQuotaWarning(t, node.log.String(), "2")
			if warnings := quotaWarnings(node.log.String()); !strings.Contains(warnings[0], "quota=20MiB ") {
				t.Errorf("the WARN does not name the 20MiB quota the tier opened with (#614):\n%s", warnings[0])
			}
		})
	}
}
