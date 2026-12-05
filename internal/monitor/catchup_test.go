package monitor

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The catch-up route (#1551 criterion 2): over windowEvents, each programme
// the programmes route lists gets the timeline's counts inside its own span,
// over the whole window, and nothing outside it.

func getCatchUp(t *testing.T, handler http.Handler, target string) catchUpResponse {
	t.Helper()
	response := do(t, handler, http.MethodGet, target, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200: %s", target, response.Code, response.Body)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store: a picture of now", got)
	}
	var body catchUpResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the catch-up body: %v\n%s", err, response.Body)
	}
	return body
}

// TestTheCatchUpRouteCountsEachProgrammesSpan: Rapport [-90 s, -40 s) began
// before the 60 s window's floor and ends inside it, so the programmes route
// lists it (unplayable) and so does this route; Sportnytt [-40 s, +1200 s)
// airs, so its counts run to now. The filler span opened at -120 s stays open
// through a join and a track leaving it and closes at -8 s: all 50 s of Rapport
// and Sportnytt's 32 s. Sportnytt holds the re-anchor at -30 s and a concealed
// position at -25 s.
//
// Missing counts the positions inside each programme (decision, lead,
// 2026-11-03, #1596 review), on configuration 1's grid of 1 s positions from
// -200 s: Rapport holds [110, 160) and Sportnytt [160, 200), position 200
// being now. a-en's seeded hole [100, 106), two identical rows at -8 s, lies
// before both and counts in neither. v1080's stall [155, 165), an opening row
// at -45 s and a closing row at -35 s, straddles them: 5 and 5. v720's stall
// [170, 174), written as the packager writes one, is Sportnytt's 4. v540's
// stall from 190 is still open, one row at -8 s, so it runs to the backstop's
// frontier, 198: Sportnytt's 8, for 17. Asked 10 s later it has reached 208.
func TestTheCatchUpRouteCountsEachProgrammesSpan(t *testing.T) {
	handler, deps, events := eventsFixture(t, "")
	now := deps.Clock.Now()
	// One Configuration: the window's format change (#1643) would end
	// Configuration 1 at its handover and bound the stalls this test counts.
	written := slices.DeleteFunc(windowEvents(now), func(e api.TimelineEvent) bool {
		opened, ok := e.(api.ConfigurationOpened)
		return ok && opened.ConfigID != 1
	})
	missing := func(track api.TrackID, from, to int64, seconds int) api.TimelineEvent {
		return api.SegmentsMissing{ConfigID: 1, Track: track, From: from, To: to, Detected: at(now, seconds)}
	}
	grid := api.GridConfig{SegmentDuration: 1000, Timescale: 1000, AvailabilityStart: at(now, -200)}
	for _, row := range []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"v1080", "v720", "v540", "a-en"}, Opened: at(now, -150)},
		api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 7, Policy: api.ConcealShort,
			Shortfall: 400 * time.Millisecond, Concealed: at(now, -25)},
		missing("v1080", 155, 156, -45), missing("v1080", 155, 165, -35),
		missing("v720", 170, 171, -27), missing("v720", 170, 174, -24),
		missing("v540", 190, 191, -8),
	} {
		written = slices.Insert(written, slices.IndexFunc(written, func(e api.TimelineEvent) bool { return e.At().After(row.At()) }), row)
	}
	appendEvents(t, events, "ch-a", written...)

	// The golden is the body channel.test.mjs draws the health column from.
	testgolden.Assert(t, "window", do(t, handler, http.MethodGet, "/api/channels/ch-a/catchup", nil).Body.Bytes())
	body := getCatchUp(t, handler, "/api/channels/ch-a/catchup")
	want := []catchUpProgramme{
		{Title: "Rapport", From: at(now, -90).Format(time.RFC3339), To: at(now, -40).Format(time.RFC3339),
			FillerSeconds: 50, SegmentsMissing: 5},
		{Title: "Sportnytt", From: at(now, -40).Format(time.RFC3339), To: at(now, 1200).Format(time.RFC3339),
			FillerSeconds: 32, SegmentsMissing: 17, SegmentsConcealed: 1, Reanchors: 1},
	}
	if !slices.Equal(body.Programmes, want) {
		t.Fatalf("catch-up =\n%+v\nwant\n%+v", body.Programmes, want)
	}
	// The open stall grows with the outage: 10 s on, v540's [190, 208).
	later := getCatchUp(t, handler, "/api/channels/ch-a/catchup?nowMS="+strconv.FormatInt(at(now, 10).UnixMilli(), 10))
	if got := later.Programmes[1].SegmentsMissing; got != 5+4+18 {
		t.Errorf("Sportnytt's missing 10 s on = %d, want %d: the open stall to its frontier", got, 5+4+18)
	}
	if body.Channel != "ch-a" || body.At != now.UTC().Format(time.RFC3339Nano) {
		t.Errorf("channel, at = %q, %q; want ch-a at now", body.Channel, body.At)
	}

	// A view instant pinned before Sportnytt began lists Rapport alone, still
	// airing then, and counts it to that instant: 20 s of filler, and no
	// missing row written yet.
	pinned := getCatchUp(t, handler, "/api/channels/ch-a/catchup?nowMS="+strconv.FormatInt(at(now, -70).UnixMilli(), 10))
	if len(pinned.Programmes) != 1 || pinned.Programmes[0].Title != "Rapport" || pinned.Programmes[0].FillerSeconds != 20 || pinned.Programmes[0].SegmentsMissing != 0 {
		t.Errorf("catch-up at -70 s = %+v, want Rapport alone with 20 s of filler and nothing missing", pinned.Programmes)
	}
}

func TestTheCatchUpRouteRefusesWhatItCannotAnswer(t *testing.T) {
	handler, _, _ := eventsFixture(t, "")
	for target, want := range map[string]int{
		"/api/channels/ch-z/catchup":            http.StatusNotFound,
		"/api/channels/ch-a/catchup?nowMS=soon": http.StatusBadRequest,
	} {
		if got := do(t, handler, http.MethodGet, target, nil).Code; got != want {
			t.Errorf("GET %s = %d, want %d", target, got, want)
		}
	}
	if body := getCatchUp(t, handler, "/api/channels/ch-a/catchup"); body.Programmes == nil || len(body.Programmes) != 0 {
		t.Errorf("an empty timeline answers %+v, want an empty list", body.Programmes)
	}
}

// TestTheRoutesLeaveOutARowATakeoverWithdrew is #2491's review F1: a taker's
// held segment.concealed row for a position it serves as the volume holds it
// (timeline.InProcess.Release, #2489) is in neither the events route's
// rows nor Sportnytt's segments_concealed; the row it kept is in both.
func TestTheRoutesLeaveOutARowATakeoverWithdrew(t *testing.T) {
	handler, deps, events := eventsFixture(t, "")
	now := deps.Clock.Now()
	appendEvents(t, events, "ch-a", windowEvents(now)...)
	events.Hold()
	concealed := func(position int64, seconds int) api.TimelineEvent {
		return api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: position, Policy: api.ConcealShort,
			Shortfall: 400 * time.Millisecond, Concealed: at(now, seconds)}
	}
	appendEvents(t, events, "ch-a", concealed(7, -25), concealed(8, -24))
	if err := events.Release(func(ref api.TrackRef, seg int64) bool {
		return ref == api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"} && seg == 7
	}); err != nil {
		t.Fatalf("Release: %v", err)
	}

	programmes := getCatchUp(t, handler, "/api/channels/ch-a/catchup").Programmes
	if len(programmes) != 2 || programmes[1].SegmentsConcealed != 1 {
		t.Errorf("catch-up = %+v, want Sportnytt's segments_concealed 1: position 8's row, not 7's", programmes)
	}
	var positions []int64
	for _, record := range getEvents(t, handler, "").Events {
		if record.Type != api.EventSegmentConcealed {
			continue
		}
		var row api.SegmentConcealed
		if err := json.Unmarshal(record.Event, &row); err != nil {
			t.Fatalf("decoding a segment.concealed row: %v", err)
		}
		positions = append(positions, row.Position)
	}
	if want := []int64{8}; !slices.Equal(positions, want) {
		t.Errorf("the events route's segment.concealed rows are for positions %v, want %v", positions, want)
	}
}
