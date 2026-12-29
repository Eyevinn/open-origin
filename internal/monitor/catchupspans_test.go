package monitor

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheCatchUpRouteStopsAnEndedConfigurationsSpanAtItsHandover (dev-1725): a
// Configuration that ends with positions its last completion never reached
// leaves one row for the span, as the packager's closeMissingSpan writes it
// when an encoder is killed and restarted. One row is a span still open, and
// catch-up read it to the backstop's frontier whatever Configuration came
// next, so every later programme counted the successor's own positions as
// missing, more with every second.
//
// Configuration 1 runs a 1 s grid from -200 s. v720's span [140, 142) is its one
// row, written at -58 s as configuration 2 takes over at position 142. Rapport
// [-90 s, -40 s) holds positions [110, 160) and Sportnytt [-40 s, +1200 s)
// [160, 200). Configuration 1's span is Rapport's 2 and nothing of Sportnytt's;
// configuration 2's own v720 stall from 170, one row, is open and runs to the
// frontier, 198, as the first test's v540 does: Sportnytt's 28, and 10 s on, 38.
// Before the fix the first span ran to the frontier too: Rapport's 20 and
// Sportnytt's 38 + 28.
func TestTheCatchUpRouteStopsAnEndedConfigurationsSpanAtItsHandover(t *testing.T) {
	handler, deps, events := eventsFixture(t, "")
	now := deps.Clock.Now()
	grid := api.GridConfig{SegmentDuration: 1000, Timescale: 1000, AvailabilityStart: at(now, -200)}
	tracks := []api.TrackID{"v720"}
	programme := func(title string, from, to int) api.TimelineEvent {
		return api.ProgrammeEntry{ProgrammeID: api.ProgrammeID(title), Title: title, From: at(now, from), To: at(now, to)}
	}
	appendEvents(t, events, "ch-a",
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: tracks, Opened: at(now, -150)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{At: at(now, -150)}, Opened: at(now, -150)},
		programme("Rapport", -90, -40),
		programme("Sportnytt", -40, 1200),
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 140, To: 142, Detected: at(now, -58)},
		api.ConfigurationOpened{ConfigID: 2, Grid: grid, Tracks: tracks, Opened: at(now, -58)},
		api.IntervalOpened{ConfigID: 2, IntervalID: 1, Anchor: api.TimingAnchor{At: at(now, -58)}, Opened: at(now, -58)},
		api.SegmentsMissing{ConfigID: 2, Track: "v720", From: 170, To: 171, Detected: at(now, -28)},
	)

	missing := func(target string) []int {
		var got []int
		for _, p := range getCatchUp(t, handler, target).Programmes {
			got = append(got, p.SegmentsMissing)
		}
		return got
	}
	if got, want := missing("/api/channels/ch-a/catchup"), []int{2, 28}; !slices.Equal(got, want) {
		t.Errorf("segments_missing = %v, want %v: configuration 1's span ends at its handover", got, want)
	}
	later := "/api/channels/ch-a/catchup?nowMS=" + strconv.FormatInt(at(now, 10).UnixMilli(), 10)
	if got, want := missing(later), []int{2, 38}; !slices.Equal(got, want) {
		t.Errorf("segments_missing 10 s on = %v, want %v: the current Configuration's open span grows, the ended one's does not", got, want)
	}
}

// TestTheCatchUpRouteCountsNothingForAConfigurationASuccessorTookOverWholly
// (dev-1725): configuration 2 opens at -58 s, taking over at position 142, and
// writes one row [142, 143); configuration 3 takes over at -57.5 s in the same
// cell, so configuration 2 owns no position and no document lists any of it
// (timing.FillBounds drops it), and configuration 1 is bounded at 142. The rows
// name nothing a programme holds: 0 and 0. Before the fix configuration 2's one
// row ran to the frontier, 198, over the positions configuration 3 produced:
// Rapport's 18 and Sportnytt's 38.
func TestTheCatchUpRouteCountsNothingForAConfigurationASuccessorTookOverWholly(t *testing.T) {
	handler, deps, events := eventsFixture(t, "")
	now := deps.Clock.Now()
	grid := api.GridConfig{SegmentDuration: 1000, Timescale: 1000, AvailabilityStart: at(now, -200)}
	tracks := []api.TrackID{"v720"}
	half := now.Add(-57500 * time.Millisecond)
	programme := func(title string, from, to int) api.TimelineEvent {
		return api.ProgrammeEntry{ProgrammeID: api.ProgrammeID(title), Title: title, From: at(now, from), To: at(now, to)}
	}
	appendEvents(t, events, "ch-a",
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: tracks, Opened: at(now, -150)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{At: at(now, -150)}, Opened: at(now, -150)},
		programme("Rapport", -90, -40),
		programme("Sportnytt", -40, 1200),
		api.ConfigurationOpened{ConfigID: 2, Grid: grid, Tracks: tracks, Opened: at(now, -58)},
		api.IntervalOpened{ConfigID: 2, IntervalID: 1, Anchor: api.TimingAnchor{At: at(now, -58)}, Opened: at(now, -58)},
		api.SegmentsMissing{ConfigID: 2, Track: "v720", From: 142, To: 143, Detected: half},
		api.ConfigurationOpened{ConfigID: 3, Grid: grid, Tracks: tracks, Opened: half},
		api.IntervalOpened{ConfigID: 3, IntervalID: 1, Anchor: api.TimingAnchor{At: half}, Opened: half},
	)
	var got []int
	for _, p := range getCatchUp(t, handler, "/api/channels/ch-a/catchup").Programmes {
		got = append(got, p.SegmentsMissing)
	}
	if want := []int{0, 0}; !slices.Equal(got, want) {
		t.Errorf("segments_missing = %v, want %v: a Configuration that owns no position counts none", got, want)
	}
}
