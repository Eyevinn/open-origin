package monitor

import (
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheInvariantCounterExistsOnlyOnceAStageReportsIt is the monitor's half of
// dev-1678: a channel whose stage never reports an invariant (node.timingInvariants
// off) exports no open_origin_timing_invariant_violations_total, and one whose
// stage reports each at 0 as it starts exports them from zero and counts what
// follows.
func TestTheInvariantCounterExistsOnlyOnceAStageReportsIt(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Open("ch-a", []api.TrackID{"v720"}, nil, false)
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_timing_invariant_violations_total") {
		t.Errorf("the counter is exported with no invariant reported:\n%s", exported)
	}

	reporter.TimingInvariantViolated("A1", 0)
	reporter.TimingInvariantViolated("B1", 0)
	want := `open_origin_timing_invariant_violations_total{channel="ch-a",invariant="B1"} 0`
	if exported := scrape(t, health); !strings.Contains(exported, want) {
		t.Errorf("missing %q:\n%s", want, exported)
	}

	reporter.TimingInvariantViolated("B1", 1)
	reporter.TimingInvariantViolated("B1", 1)
	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_timing_invariant_violations_total{channel="ch-a",invariant="A1"} 0`,
		`open_origin_timing_invariant_violations_total{channel="ch-a",invariant="B1"} 2`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %q:\n%s", want, exported)
		}
	}
}
