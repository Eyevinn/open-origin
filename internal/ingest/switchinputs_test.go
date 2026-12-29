package ingest

import (
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASwitchNamesBothInputsInItsFields is dev-510's switch half: the inputs a
// SourceSwitched moved between are the frozen event's Input and Previous, so a
// consumer reads them without parsing Detail, which is for humans.
func TestASwitchNamesBothInputsInItsFields(t *testing.T) {
	g := newGroup(t, SwitchBackManual)

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})

	switches := g.switches()
	if len(switches) != 1 {
		t.Fatalf("%d switch events, want exactly one: %+v", len(switches), switches)
	}
	if got := switches[0]; got.Input != "backup" || got.Previous != "main" {
		t.Fatalf("the switch says Input=%q Previous=%q, want Input=%q Previous=%q",
			got.Input, got.Previous, "backup", "main")
	}
}
