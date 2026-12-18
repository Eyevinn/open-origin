package monitor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheMuxDelayIsAHistogramPerInputOnTheDecisionsBuckets is MON-17's export
// (#1662): one histogram per channel and input, on the user's buckets of
// 2026-11-12, 0.05 s steps from 0.1 to 2 s. The samples are the committed
// capture's shape, an IDR at 0.70 s and the frame behind it at 0.62 s, and one
// past the last bound, which only +Inf counts.
func TestTheMuxDelayIsAHistogramPerInputOnTheDecisionsBuckets(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	reporter := health.Channel("ch-a")
	for _, delay := range []time.Duration{700 * time.Millisecond, 620 * time.Millisecond,
		700 * time.Millisecond, 2500 * time.Millisecond} {
		reporter.MuxDelay("hi", delay)
	}

	exported := scrape(t, health)
	const series = `open_origin_ingest_mux_delay_seconds_bucket{channel="ch-a",input="hi",le="%s"} %d`
	cumulative := map[string]int{"0.1": 0, "0.6": 0, "0.65": 1, "0.7": 3, "0.75": 3, "2": 3, "+Inf": 4}
	for le, count := range cumulative {
		if want := fmt.Sprintf(series, le, count); !strings.Contains(exported, want) {
			t.Errorf("missing %s:\n%s", want, exported)
		}
	}
	for twentieths := 2; twentieths <= 40; twentieths++ {
		le := fmt.Sprintf(`le="%v"`, float64(twentieths)/20)
		if !strings.Contains(exported, le) {
			t.Errorf("the bucket %s of the decision's 0.05 s steps from 0.1 to 2 s is not exported", le)
		}
	}
	if got := strings.Count(exported, "open_origin_ingest_mux_delay_seconds_bucket{"); got != 40 {
		t.Errorf("exported %d buckets, want the decision's 39 and +Inf", got)
	}
	if want := `open_origin_ingest_mux_delay_seconds_count{channel="ch-a",input="hi"} 4`; !strings.Contains(exported, want) {
		t.Errorf("missing %s:\n%s", want, exported)
	}
}

// TestAnInputTheConfigurationDropsTakesItsMuxDelayWithIt is MON-12's bound on
// the input label: the series is per declared input, so a reopen without one
// stops exporting it, as every other per-input series does.
func TestAnInputTheConfigurationDropsTakesItsMuxDelayWithIt(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	first := health.Open("ch-a", []api.TrackID{"v720"}, []string{"hi", "mid"}, false)
	first.MuxDelay("hi", 700*time.Millisecond)
	first.MuxDelay("mid", 700*time.Millisecond)

	health.Open("ch-a", []api.TrackID{"v720"}, []string{"mid"}, false)

	exported := scrape(t, health)
	if strings.Contains(exported, `open_origin_ingest_mux_delay_seconds_count{channel="ch-a",input="hi"}`) {
		t.Errorf("the dropped input's mux delay is still exported:\n%s", exported)
	}
	if !strings.Contains(exported, `open_origin_ingest_mux_delay_seconds_count{channel="ch-a",input="mid"} 1`) {
		t.Errorf("the kept input's mux delay was not kept across the reopen:\n%s", exported)
	}
}
