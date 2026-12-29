package monitor

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestEveryEdgeIsReadInTheRunbookAndInTheHelp holds AllEdges, the runbook and
// the series help to one vocabulary (dev-658). TestEveryExportedFamilyIsNamedByARule
// OrByTheRunbook asks it of a family, and open_origin_dropped_units_total is one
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
		if series := `open_origin_dropped_units_total{edge="` + edge + `"}`; !strings.Contains(string(runbook), series) {
			t.Errorf("%s names no %s; every edge needs a rule or a row saying how to read it", runbookPath, series)
		}
		if !strings.Contains(help, " "+edge+" ") {
			t.Errorf("open_origin_dropped_units_total's help never names the %s edge", edge)
		}
	}
}

// TestTheReanchorEdgeNamesTheLateReturn holds the help and the runbook's
// timing-reanchor row to the third thing that moves the edge: a late return whose
// IDR stays on the map in force (dev-1421) drops the video ahead of its first IDR
// with no Interval and no re-anchor counter beside it (dev-2100), so a reader who
// knows only the re-anchor and the audio re-map takes it for a climb with no
// event. The stage reads no fill state there, so the text names the late return,
// not a filler.
func TestTheReanchorEdgeNamesTheLateReturn(t *testing.T) {
	runbook, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("reading %s: %v", runbookPath, err)
	}
	var row string
	for _, line := range strings.Split(string(runbook), "\n") {
		if strings.HasPrefix(line, "| `open_origin_dropped_units_total{edge=\"timing-reanchor\"}`") {
			row = line
		}
	}
	if row == "" {
		t.Fatalf("%s has no row for the timing-reanchor edge", runbookPath)
	}
	for name, text := range map[string]string{
		"help":          newHealthCollector(NewHealth(nil)).dropped.String(),
		"runbook's row": row,
	} {
		if !strings.Contains(text, "late return") || !strings.Contains(text, "stays on the map in force") {
			t.Errorf("the %s never says a late return whose IDR stays on the map in force (dev-1421) moves timing-reanchor", name)
		}
	}
}

// TestAStageDropLandsOnItsTrack holds open_origin_dropped_units_total's label set
// (dev-768). A stage edge's count is in units of one track — a 40 ms frame, a
// 16.7 ms one, a 21.3 ms AAC frame — so it is only convertible to seconds per
// track: each stage edge has a series per declared track, at zero until
// something is dropped, and none under track="". A transport edge's units belong
// to no track and keep their one series, under track="". A reopen onto fewer
// tracks cuts the one it dropped, as every per-track series is cut (dev-572).
func TestAStageDropLandsOnItsTrack(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	report := health.Open("ch", []api.TrackID{"v", "a"}, []string{"in"}, false)
	report.DroppedOn(EdgeSink, "a", 3)
	report.Dropped(EdgeIngestDemux, 2)

	exported := scrape(t, health)
	has := func(edge, track string, want int) {
		t.Helper()
		series := fmt.Sprintf(`open_origin_dropped_units_total{channel="ch",edge="%s",track="%s"} %d`, edge, track, want)
		if !strings.Contains(exported, series+"\n") {
			t.Errorf("no %s in the scrape", series)
		}
	}
	for _, edge := range StageEdges() {
		for _, track := range []string{"v", "a"} {
			want := 0
			if edge == EdgeSink && track == "a" {
				want = 3
			}
			has(edge, track, want)
		}
		if blank := `edge="` + edge + `",track=""`; strings.Contains(exported, blank) {
			t.Errorf("the %s edge has a series under track=\"\": a stage drop is always a track's", edge)
		}
	}
	has(EdgeIngestDemux, "", 2)
	has(EdgeDemuxTrunk, "", 0)

	health.Open("ch", []api.TrackID{"v"}, []string{"in"}, false)
	if strings.Contains(scrape(t, health), `track="a"`) {
		t.Error("a track the reopened Configuration no longer declares kept its dropped-units series")
	}
}

// TestAnAllowlistDropIsCountedOnTheDoorEdgeAndSurvivesAReopen is D3 on dev-955: a
// UDP or RTP datagram from an address allowSources does not name is the door's
// refusal, counted on ts-ingest and not on ingest-demux, which is demux faults
// only and pages A10 (dev-827). A datagram is no track's, so it lands under
// track="" beside the edge's per-track tail series, and a reopen keeps it, as a
// supervised rebuild keeps every series it does not cut.
func TestAnAllowlistDropIsCountedOnTheDoorEdgeAndSurvivesAReopen(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	report := health.Open("ch", []api.TrackID{"v", "a"}, []string{"in"}, false)
	report.Dropped(EdgeTSIngest, 2)
	health.Open("ch", []api.TrackID{"v", "a"}, []string{"in"}, false)

	exported := scrape(t, health)
	for _, series := range []string{
		`open_origin_dropped_units_total{channel="ch",edge="ts-ingest",track=""} 2`,
		`open_origin_dropped_units_total{channel="ch",edge="ts-ingest",track="v"} 0`,
		`open_origin_dropped_units_total{channel="ch",edge="ingest-demux",track=""} 0`,
	} {
		if !strings.Contains(exported, series+"\n") {
			t.Errorf("no %s in the scrape after a reopen", series)
		}
	}
}

// TestTheDiscardRuleWatchesEveryStageEdge holds A28's edge set to StageEdges,
// in deploy/alerts.yaml and in the runbook's copy of the rule. A stage edge the
// rule leaves out is a discard nothing tickets on however long it climbs, which
// is what a door edge added to the vocabulary and not to the rule would be
// (dev-827).
func TestTheDiscardRuleWatchesEveryStageEdge(t *testing.T) {
	selector := `open_origin_dropped_units_total{edge=~"` + strings.Join(StageEdges(), "|") + `"}`
	for _, path := range []string{alertsPath, runbookPath} {
		document, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("reading %s: %v", path, err)
		}
		if !strings.Contains(string(document), selector) {
			t.Errorf("%s has no A28 selector over every stage edge, want %s", path, selector)
		}
	}
}
