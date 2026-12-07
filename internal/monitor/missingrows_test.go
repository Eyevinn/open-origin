package monitor

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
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
	return missingRowsAsked(t, "", written...)
}

// missingRowsAsked is missingRows, with the query the route is asked.
func missingRowsAsked(t *testing.T, query string, written ...api.TimelineEvent) []string {
	t.Helper()
	handler, _, events := eventsFixture(t, "")
	appendEvents(t, events, "ch-a", written...)
	var texts []string
	for _, record := range getEvents(t, handler, query).Events {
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

// TestSpansTheVolumeDidNotKeepReadAsOneEventPerRollNamingTheVolume is #2523
// (D-2523-3, D-2523-4): the tracks produced these positions and the volume did
// not keep them, so the event names the volume and not the track, and one
// roll's spans, written per track, read as one event naming every track. The
// next roll, where a track comes round again, is the next event.
func TestSpansTheVolumeDidNotKeepReadAsOneEventPerRollNamingTheVolume(t *testing.T) {
	at := nodeNow.Add(-20 * time.Second)
	video := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 600, To: 605, Detected: at, Unkept: true}
	audio := api.SegmentsMissing{ConfigID: 1, Track: "a-main", From: 600, To: 605, Detected: at.Add(time.Millisecond),
		Unkept: true}
	next := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 605, To: 610, Detected: at.Add(10 * time.Second),
		Unkept: true}
	details := missingRows(t, video, video, audio, audio, next, next)
	want := []string{
		"the volume did not keep positions [600, 605) of track v720, [600, 605) of track a-main of configuration 1 " +
			"(refused by the disk tier); they are a gap",
		"the volume did not keep positions [605, 610) of track v720 of configuration 1 (refused by the disk tier); " +
			"they are a gap",
	}
	if len(details) != len(want) {
		t.Fatalf("the history reads %d events, want %d (one per roll):\n%q", len(details), len(want), details)
	}
	for i, w := range want {
		if details[i] != w {
			t.Errorf("event %d reads %q, want %q", i, details[i], w)
		}
	}
}

// TestARollThatRefusedOneTrackIsNotJoinedByTheNext: under a quota below the
// window the tracks refuse in different partitions, so roll p refuses video
// alone and roll p+1 both. A span joins a roll's event only over that roll's
// positions, so the two rolls read as two events (#2577 r3 B3).
func TestARollThatRefusedOneTrackIsNotJoinedByTheNext(t *testing.T) {
	at := nodeNow.Add(-30 * time.Second)
	details := missingRows(t,
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 600, To: 605, Detected: at, Unkept: true},
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 600, To: 605, Detected: at, Unkept: true},
		api.SegmentsMissing{ConfigID: 1, Track: "a-main", From: 605, To: 610, Detected: at.Add(10 * time.Second),
			Unkept: true},
		api.SegmentsMissing{ConfigID: 1, Track: "a-main", From: 605, To: 610, Detected: at.Add(10 * time.Second),
			Unkept: true},
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 605, To: 610,
			Detected: at.Add(10*time.Second + time.Millisecond), Unkept: true},
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 605, To: 610,
			Detected: at.Add(10*time.Second + time.Millisecond), Unkept: true},
	)
	want := []string{
		"the volume did not keep positions [600, 605) of track v720 of configuration 1 (refused by the disk tier); " +
			"they are a gap",
		"the volume did not keep positions [605, 610) of track a-main, [605, 610) of track v720 of configuration 1 " +
			"(refused by the disk tier); they are a gap",
	}
	if len(details) != len(want) {
		t.Fatalf("the history reads %d events, want %d (one per roll):\n%q", len(details), len(want), details)
	}
	for i, w := range want {
		if details[i] != w {
			t.Errorf("event %d reads %q, want %q", i, details[i], w)
		}
	}
}

// TestASpanBelowTheRollsFirstStartsItsOwnEvent: a track's span wholly below the
// positions of the roll's first span is an earlier roll's, so it is an event of
// its own (#2577 r4 N6).
func TestASpanBelowTheRollsFirstStartsItsOwnEvent(t *testing.T) {
	at := nodeNow.Add(-30 * time.Second)
	video := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 605, To: 610, Detected: at, Unkept: true}
	audio := api.SegmentsMissing{ConfigID: 1, Track: "a-main", From: 600, To: 605, Detected: at.Add(time.Millisecond),
		Unkept: true}
	details := missingRows(t, video, video, audio, audio)
	want := []string{
		"the volume did not keep positions [605, 610) of track v720 of configuration 1 (refused by the disk tier); " +
			"they are a gap",
		"the volume did not keep positions [600, 605) of track a-main of configuration 1 (refused by the disk tier); " +
			"they are a gap",
	}
	if !slices.Equal(details, want) {
		t.Errorf("the history reads\n%q\nwant\n%q", details, want)
	}
}

// TestAThumbnailChannelsRollIsOneEventWhateverOrderItsRowsLand: a thumbnail
// track rolls once a sheet, and the sheet it hands over lies a partition below
// the spans the media tracks hand over at the same roll (#2577 r4 B4: v720 and
// a-main hand over [15, 20) as v720-thumbs hands over [10, 11)). Whichever order
// the roll's rows land in, each roll reads as one event naming its three tracks.
func TestAThumbnailChannelsRollIsOneEventWhateverOrderItsRowsLand(t *testing.T) {
	type roll struct{ video, audio, sheet api.SegmentsMissing }
	at := nodeNow.Add(-40 * time.Second)
	span := func(track api.TrackID, from, to int64) api.SegmentsMissing {
		return api.SegmentsMissing{ConfigID: 1, Track: track, From: from, To: to, Unkept: true}
	}
	rolls := []roll{
		{span("v720", 15, 20), span("a-main", 15, 20), span("v720-thumbs", 10, 11)},
		{span("v720", 30, 35), span("a-main", 30, 35), span("v720-thumbs", 25, 26)},
	}
	sentence := func(spans ...api.SegmentsMissing) string {
		runs := make([]string, len(spans))
		for i, s := range spans {
			runs[i] = fmt.Sprintf("[%d, %d) of track %s", s.From, s.To, s.Track)
		}
		return "the volume did not keep positions " + strings.Join(runs, ", ") +
			" of configuration 1 (refused by the disk tier); they are a gap"
	}
	for _, order := range []struct {
		name  string
		lands func(r roll) []api.SegmentsMissing
	}{
		{"the sheet first", func(r roll) []api.SegmentsMissing { return []api.SegmentsMissing{r.sheet, r.video, r.audio} }},
		{"the sheet after the audio", func(r roll) []api.SegmentsMissing {
			return []api.SegmentsMissing{r.video, r.audio, r.sheet}
		}},
		{"the sheet between video and audio", func(r roll) []api.SegmentsMissing {
			return []api.SegmentsMissing{r.video, r.sheet, r.audio}
		}},
	} {
		t.Run(order.name, func(t *testing.T) {
			var written []api.TimelineEvent
			var want []string
			for i, r := range rolls {
				spans := order.lands(r)
				for j := range spans {
					spans[j].Detected = at.Add(time.Duration(i)*10*time.Second + time.Duration(j)*time.Millisecond)
					written = append(written, spans[j], spans[j])
				}
				want = append(want, sentence(spans...))
			}
			if details := missingRows(t, written...); !slices.Equal(details, want) {
				t.Errorf("the history reads\n%q\nwant one event per roll\n%q", details, want)
			}
		})
	}
}

// TestASheetJoinsOnlyTheRollWhosePartitionItTrails: a roll hands over a sheet
// in the partition its media tracks let go or the one below it, so a sheet the
// volume refused alone, under a quota below the window, is not joined to an
// earlier or later roll's media spans, however near in the list (#2577 r5 B5,
// the reviewer's probe 8 cases B, C and D).
func TestASheetJoinsOnlyTheRollWhosePartitionItTrails(t *testing.T) {
	at := nodeNow.Add(-4 * time.Hour)
	span := func(track api.TrackID, from, to int64, after time.Duration) api.SegmentsMissing {
		return api.SegmentsMissing{ConfigID: 1, Track: track, From: from, To: to, Detected: at.Add(after), Unkept: true}
	}
	sentence := func(runs ...string) string {
		return "the volume did not keep positions " + strings.Join(runs, ", ") +
			" of configuration 1 (refused by the disk tier); they are a gap"
	}
	for _, c := range []struct {
		name  string
		spans []api.SegmentsMissing
		want  []string
	}{
		{"video refused, then a later roll's sheet alone", []api.SegmentsMissing{
			span("v720", 15, 20, 0), span("v720-thumbs", 25, 26, 30*time.Second),
		}, []string{sentence("[15, 20) of track v720"), sentence("[25, 26) of track v720-thumbs")}},
		{"a sheet refused alone, then a later roll's media", []api.SegmentsMissing{
			span("v720-thumbs", 25, 26, 0), span("v720", 35, 40, 10*time.Second),
			span("a-main", 35, 40, 10*time.Second+time.Millisecond),
		}, []string{sentence("[25, 26) of track v720-thumbs"),
			sentence("[35, 40) of track v720", "[35, 40) of track a-main")}},
		{"an incident, and three hours on one whose first roll lands its sheet first", []api.SegmentsMissing{
			span("v720", 15, 20, 0), span("a-main", 15, 20, time.Millisecond),
			span("v720-thumbs", 5410, 5411, 3*time.Hour), span("v720", 5415, 5420, 3*time.Hour+time.Millisecond),
			span("a-main", 5415, 5420, 3*time.Hour+2*time.Millisecond),
		}, []string{sentence("[15, 20) of track v720", "[15, 20) of track a-main"),
			sentence("[5410, 5411) of track v720-thumbs", "[5415, 5420) of track v720", "[5415, 5420) of track a-main")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var written []api.TimelineEvent
			for _, s := range c.spans {
				written = append(written, s, s)
			}
			query := "?from=" + url.QueryEscape(nodeNow.Add(-5*time.Hour).Format(time.RFC3339))
			if details := missingRowsAsked(t, query, written...); !slices.Equal(details, c.want) {
				t.Errorf("the history reads\n%q\nwant\n%q", details, c.want)
			}
		})
	}
}

// TestAnImageTracksSheetsTheVolumeDidNotKeepNameTheVolume: a sheet the volume
// refused reads as the volume's, not as a resume's floor, when its span stands
// alone in its roll (#2577 r2 N5).
func TestAnImageTracksSheetsTheVolumeDidNotKeepNameTheVolume(t *testing.T) {
	sheets := api.SegmentsMissing{ConfigID: 1, Track: "v720-thumbs", From: 600, To: 605,
		Detected: nodeNow.Add(-10 * time.Second), Unkept: true}
	details := missingRows(t, sheets, sheets)
	want := "the volume did not keep positions [600, 605) of track v720-thumbs of configuration 1 " +
		"(refused by the disk tier); they are a gap"
	if len(details) != 1 || details[0] != want {
		t.Errorf("the image track's unkept span reads %q, want one event %q", details, want)
	}
}

// TestARowTheConsoleLeavesOutDoesNotSplitARoll: the console excludes concealed
// rows, so one between a roll's tracks leaves the roll one event in its list.
func TestARowTheConsoleLeavesOutDoesNotSplitARoll(t *testing.T) {
	at := nodeNow.Add(-20 * time.Second)
	video := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 600, To: 605, Detected: at, Unkept: true}
	audio := api.SegmentsMissing{ConfigID: 1, Track: "a-main", From: 600, To: 605, Detected: at.Add(time.Millisecond),
		Unkept: true}
	concealed := api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 640, Shortfall: time.Millisecond,
		Concealed: at.Add(time.Microsecond)}
	handler, _, events := eventsFixture(t, "")
	appendEvents(t, events, "ch-a", video, video, concealed, audio, audio)
	var texts []string
	for _, record := range getEvents(t, handler, "?exclude=concealed").Events {
		texts = append(texts, record.Text)
	}
	want := "the volume did not keep positions [600, 605) of track v720, [600, 605) of track a-main of " +
		"configuration 1 (refused by the disk tier); they are a gap"
	if len(texts) != 1 || texts[0] != want {
		t.Errorf("the roll reads %q with concealed rows left out, want one event %q", texts, want)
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
