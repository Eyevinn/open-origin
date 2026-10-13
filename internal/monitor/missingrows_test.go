package monitor

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// How the history page reads SegmentsMissing rows (#721): a closed span written
// twice reads once and names the Configuration whose positions they are, so a
// retired Configuration's tail does not read as its successor's outage.

// TestAClosedMissingSpanReadsOnceAndNamesItsConfiguration: a closed missing span
// is two identical rows on the log, written with a successor's opening rows when
// it is a retired Configuration's tail (#721). The history shows it once, and
// names the Configuration whose positions they are, so it does not read as the
// new Configuration's outage. A span recorded open and then amended is two
// facts and reads as two rows.
func TestAClosedMissingSpanReadsOnceAndNamesItsConfiguration(t *testing.T) {
	at := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	tail := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 603, To: 610, Detected: at}
	events := []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 2, Opened: at},
		tail, tail,
		api.SegmentsMissing{ConfigID: 2, Track: "a-main", From: 700, To: 701, Detected: at.Add(time.Second)},
		api.SegmentsMissing{ConfigID: 2, Track: "a-main", From: 700, To: 703, Detected: at.Add(3 * time.Second)},
	}
	var details []string
	for _, entry := range historyEntries(events) {
		details = append(details, entry.Detail)
	}
	want := []string{
		"track a-main of configuration 2 produced nothing for positions [700, 703)",
		"track a-main of configuration 2 produced nothing for positions [700, 701)",
		"track v720 of configuration 1 produced nothing for positions [603, 610)",
	}
	if len(details) != 4 {
		t.Fatalf("the history reads %d rows, want 4 (the closed span once):\n%q", len(details), details)
	}
	for i, w := range want {
		if details[i] != w {
			t.Errorf("row %d reads %q, want %q", i, details[i], w)
		}
	}
}
