package monitor

import (
	"sort"
	"testing"
)

// allowedLabelNames is every label name this node's /metrics may carry. It was
// taken from what the registry exported on the day it was written (#425), so it
// changes no metric: it closes the vocabulary where it already stood.
//
// Two PRD NFRs are why it is a list and not a review habit. NS NFR-6: a TLS
// family is never labelled per certificate SAN — a certificate covers an
// unbounded set of names, and renewal_failures_total is fed by certmagic events
// that carry the domain, so the value is one argument away. CX NFR-6: no family
// gains a per-codec label. Both are MON-12's cardinality rule, and neither was
// asserted by any test: the TLS helpers key on "listener" and would not notice a
// second label beside it.
//
// A new name belongs here only after asking whether its value set is closed and
// small. "san", "domain", "codec", a session, a client address or a request ID
// is not.
var allowedLabelNames = []string{
	"channel",   // bounded and validated channel IDs (MON-12)
	"cause",     // why a re-anchor opened its Interval, timing.ReanchorCauses (#759)
	"code",      // HTTP status code
	"edge",      // a pipeline edge: ingest-demux or demux-trunk (NFR-3)
	"identity",  // an output identity: tfdt-chain or extinf-sum (#1259)
	"input",     // one of a channel's configured inputs
	"invariant", // a timing stage's state invariant, A1 to E2 (#1678)
	"kind",      // manifest, init or media (MON-2)
	"lifecycle", // a channel's lifecycle state
	"listener",  // a TLS listener by its configured name (MON-8, NS NFR-6)
	"object",    // what an hls-pull request fetched: playlist or segment (ADR-0015)
	"outcome",   // how a manifest hold, a format adoption or an hls-pull hedge ended
	"protocol",  // DASH or HLS
	"reason",    // a closed vocabulary of refusal and failure reasons
	"side",      // a residual's side of its lattice slot: early or late (#1259)
	"source",    // the anchor source pinning a channel's grid (ADR-0002)
	"state",     // a channel's ChannelState
	"track",     // one of a channel's configured tracks
	"transport", // an ingest transport
	"version",   // go_info's Go version
}

// TestEveryLabelNameIsOnTheAllowList gathers every family a running node
// registers — the Go and process collectors, the request middleware, and every
// Register* collector, driven by exportedFamilies until each has a child — and
// fails on a label name outside the allow-list. It also fails on an allow-list
// entry nothing carries any more, so the list cannot drift wider than the node.
func TestEveryLabelNameIsOnTheAllowList(t *testing.T) {
	allowed := map[string]bool{}
	for _, name := range allowedLabelNames {
		allowed[name] = true
	}

	seen := map[string]bool{}
	for _, family := range exportedFamilies(t) {
		reported := map[string]bool{}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				name := label.GetName()
				seen[name] = true
				if allowed[name] || reported[name] {
					continue
				}
				reported[name] = true
				t.Errorf("%s carries the label %q, which is not on allowedLabelNames (labelnames_test.go).\n"+
					"  A label is a cardinality commitment (MON-12): no per-certificate SAN label (NS NFR-6) and\n"+
					"  no per-codec label (CX NFR-6). Drop it, or add it to the list only if its value set is\n"+
					"  closed and small.", family.GetName(), name)
			}
		}
	}

	var stale []string
	for name := range allowed {
		if !seen[name] {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		t.Errorf("allowedLabelNames names %q and no gathered family carries it; remove it, so the list "+
			"stays what the node exports rather than what it once did", name)
	}
}
