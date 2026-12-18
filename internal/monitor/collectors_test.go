package monitor

import (
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestTheRefusalHelpTextNamesHLSPull is #1336's gap 13 for the series: an
// hls-pull input's refusals are counted on open_origin_ingest_refusals_total with
// no door behind them, so its HELP says that series is where they are.
func TestTheRefusalHelpTextNamesHLSPull(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.DoorRefused("hls-pull", "pdt-missing")
	for line := range strings.Lines(scrape(t, health)) {
		if strings.HasPrefix(line, "# HELP open_origin_ingest_refusals_total ") {
			if !strings.Contains(line, "what an hls-pull input refused of what it fetched") {
				t.Errorf("the refusal series' HELP does not name hls-pull:\n%s", line)
			}
			return
		}
	}
	t.Fatal("no HELP line for the refusal series")
}
