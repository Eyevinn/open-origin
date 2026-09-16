package api

import "testing"

// The kinds are wire values: they reach logs, a metric label and /api/streams,
// so a duplicate or a re-spelt one is a consumer silently reading the wrong
// event. Pinning the whole set here is also what makes "a later transport adds
// a kind rather than a field" checkable — the rule stated at the const block is
// only a rule if adding one is a visible change.
func TestEveryIngestEventKindHasItsOwnStableWireValue(t *testing.T) {
	want := map[SourceEventKind]string{
		SourceHeartbeat:   "heartbeat",
		SourceConnected:   "connected",
		SourceLost:        "lost",
		SourceReconnected: "reconnected",
		SourceRepublished: "republished",
		SourceSwitched:    "switched",
	}
	if len(want) != 6 {
		t.Fatalf("the set has %d kinds, and this test enumerates them: add the new one here", len(want))
	}
	seen := map[string]SourceEventKind{}
	for kind, value := range want {
		if string(kind) != value {
			t.Errorf("kind %q renders as %q, want %q", kind, string(kind), value)
		}
		if other, taken := seen[value]; taken {
			t.Errorf("%q is the wire value of both %v and %v", value, other, kind)
		}
		seen[value] = kind
	}
}

// TimelineInherited is a fact about the source and defaults to false, which is
// what every transport before CMAF-Ingest is: a grid this node estimates from
// arrival. The zero value being the estimating one is the property worth
// pinning — a source that forgot to set the field must not claim a
// reproducible grid.
func TestASourceInfoInheritsNoTimelineUnlessItSaysSo(t *testing.T) {
	if (SourceInfo{Transport: "udp"}).TimelineInherited {
		t.Fatal("the zero SourceInfo claims an inherited timeline")
	}
	if !(SourceInfo{Transport: "cmaf-ingest", TimelineInherited: true}).TimelineInherited {
		t.Fatal("a source that says it inherits a timeline does not read as one")
	}
}
