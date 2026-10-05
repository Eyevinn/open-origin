package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestATrackJoiningAFillerSpanReadsAsAJoin: a FillerOpened written while its
// Configuration's span is open is a track joining it (#566), and the history
// says so rather than showing the generator taking over a second time. A row
// after the span closed opens a span again.
func TestATrackJoiningAFillerSpanReadsAsAJoin(t *testing.T) {
	at := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	events := []api.TimelineEvent{
		api.FillerOpened{ConfigID: 1, From: at, Tracks: []api.TrackID{"a-en"}},
		api.FillerOpened{ConfigID: 1, From: at.Add(2 * time.Second), Tracks: []api.TrackID{"v1080", "v360"}},
		api.FillerClosed{ConfigID: 1, To: at.Add(10 * time.Second)},
		api.FillerOpened{ConfigID: 1, From: at.Add(20 * time.Second), Tracks: []api.TrackID{"a-en"}},
	}
	joins := fillerJoins(events)

	for i, want := range []string{
		"filler opened on configuration 1: the generator took over from the ingest",
		"v1080, v360 joined the filler span on configuration 1",
		"filler closed on configuration 1",
		"filler opened on configuration 1: the generator took over from the ingest",
	} {
		if got := describe(events[i], joins[i]).Detail; !strings.HasPrefix(got, want) {
			t.Errorf("row %d reads %q, want it to begin %q", i, got, want)
		}
	}
}

// TestATrackLeavingAnOpenFillerSpanReadsAsLeaving: a FillerClosed naming tracks
// is them coming back while the span stays open for the others (#664). The
// history says so rather than showing the span closing, and the same track lost
// again inside that span reads as a join.
func TestATrackLeavingAnOpenFillerSpanReadsAsLeaving(t *testing.T) {
	at := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	events := []api.TimelineEvent{
		api.FillerOpened{ConfigID: 1, From: at, Tracks: []api.TrackID{"a-en", "v1080"}},
		api.FillerClosed{ConfigID: 1, To: at.Add(4 * time.Second), Tracks: []api.TrackID{"v1080"}},
		api.FillerOpened{ConfigID: 1, From: at.Add(8 * time.Second), Tracks: []api.TrackID{"v1080"}},
		api.FillerClosed{ConfigID: 1, To: at.Add(10 * time.Second)},
	}
	joins := fillerJoins(events)

	for i, want := range []string{
		"filler opened on configuration 1: the generator took over from the ingest",
		"v1080 left the filler span on configuration 1",
		"v1080 joined the filler span on configuration 1",
		"filler closed on configuration 1",
	} {
		if got := describe(events[i], joins[i]).Detail; !strings.HasPrefix(got, want) {
			t.Errorf("row %d reads %q, want it to begin %q", i, got, want)
		}
	}
}
