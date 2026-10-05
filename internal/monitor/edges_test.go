package monitor

import (
	"os"
	"strings"
	"testing"
)

// TestEveryEdgeIsReadInTheRunbookAndInTheHelp holds AllEdges, the runbook and
// the series help to one vocabulary (#658). TestEveryExportedFamilyIsNamedByARule
// OrByTheRunbook asks it of a family, and fluxpackr_dropped_units_total is one
// family whose edges mean different things — a bug on demux-trunk, a lossy
// network on ingest-demux, the cost of a stop on sink — so an edge added without
// a row would be a series an operator reads with no way to tell which.
func TestEveryEdgeIsReadInTheRunbookAndInTheHelp(t *testing.T) {
	runbook, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("reading %s: %v", runbookPath, err)
	}
	help := newHealthCollector(NewHealth(nil)).dropped.String()
	for _, edge := range AllEdges() {
		if series := `fluxpackr_dropped_units_total{edge="` + edge + `"}`; !strings.Contains(string(runbook), series) {
			t.Errorf("%s names no %s; every edge needs a rule or a row saying how to read it", runbookPath, series)
		}
		if !strings.Contains(help, " "+edge+" ") {
			t.Errorf("fluxpackr_dropped_units_total's help never names the %s edge", edge)
		}
	}
}
