package monitor

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// How the event history reads SegmentsMissing rows (#721): a closed span written
// twice reads once and names the Configuration whose positions they are, so a
// retired Configuration's tail does not read as its successor's outage. Read
// through the events route the console's recent-events list asks (#1509),
// since the classic page that first printed them is gone (#1512).

// missingRows appends events to the fixture channel and answers the sentences
// the events route gives them, oldest first.
func missingRows(t *testing.T, written ...api.TimelineEvent) []string {
	t.Helper()
	handler, _, events := eventsFixture(t, "")
	appendEvents(t, events, "ch-a", written...)
	var texts []string
	for _, record := range getEvents(t, handler, "").Events {
		texts = append(texts, record.Text)
	}
	return texts
}

// TestAClosedMissingSpanReadsOnceAndNamesItsConfiguration: a closed missing span
// is two identical rows on the log, written with a successor's opening rows when
// it is a retired Configuration's tail (#721). The history shows it once, and
// names the Configuration whose positions they are, so it does not read as the
// new Configuration's outage. A span recorded open and then amended is two
// facts and reads as two rows.
func TestAClosedMissingSpanReadsOnceAndNamesItsConfiguration(t *testing.T) {
	at := nodeNow.Add(-10 * time.Second)
	tail := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 603, To: 610, Detected: at}
	details := missingRows(t,
		api.ConfigurationOpened{ConfigID: 2, Opened: at},
		tail, tail,
		api.SegmentsMissing{ConfigID: 2, Track: "a-main", From: 700, To: 701, Detected: at.Add(time.Second)},
		api.SegmentsMissing{ConfigID: 2, Track: "a-main", From: 700, To: 703, Detected: at.Add(3 * time.Second)},
	)
	want := []string{
		"track v720 of configuration 1 produced nothing for positions [603, 610)",
		"track a-main of configuration 2 produced nothing for positions [700, 701)",
		"track a-main of configuration 2 produced nothing for positions [700, 703)",
	}
	if len(details) != 4 {
		t.Fatalf("the history reads %d rows, want 4 (the closed span once):\n%q", len(details), details)
	}
	for i, w := range want {
		if details[i+1] != w {
			t.Errorf("row %d reads %q, want %q", i+1, details[i+1], w)
		}
	}
}

// TestAnImageTracksResumeFloorReadsAsOne: the one span an image track records is
// a resume's floor (#481, review-995 r3 and r4), so the history
// says which sheets are not listed rather than that the track produced nothing.
func TestAnImageTracksResumeFloorReadsAsOne(t *testing.T) {
	floor := api.SegmentsMissing{ConfigID: 1, Track: "v720-thumbs", From: 60, To: 71,
		Detected: nodeNow.Add(-10 * time.Second)}
	entries := missingRows(t, floor, floor)
	want := "image track v720-thumbs of configuration 1 lists no sheet below position 71: " +
		"when this run resumed, a sheet in [60, 71) was neither on the volume nor one it would write"
	if len(entries) != 1 || entries[0] != want {
		t.Errorf("the image track's floor reads %q, want one row %q", entries, want)
	}
}
