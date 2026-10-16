package output

import (
	"bytes"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// cellStart is a grid boundary on the fixture's two-second grid, and openedAt is
// where inside that cell #222's channel opened: 112 ms in. The first anchor is
// the cell before, which is where a looping feed's timeline was when the
// channel came up; the re-anchor snaps to cellStart, 112 ms before the
// Configuration was stamped.
var (
	cellStart = originEpoch
	openedAt  = originEpoch.Add(112 * time.Millisecond)
)

// openInsideACell is the fixture's writer opened at openedAt rather than on the
// grid, which is the one thing #222 needs and the shared fixture cannot give:
// a Configuration stamped off the grid, so that a boundary snapped to the grid
// can land before it.
func openInsideACell(t *testing.T) (*Writer, *timeline.InProcess, *store.Memory) {
	t.Helper()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       segments,
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(openedAt),
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"a-main", "v720"},
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("video-init-bytes")},
			{Ref: api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets}, Data: []byte("audio-init-bytes")},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: cellStart.Add(-2 * time.Second)},
		Window:         60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return writer, events, segments
}

// TestAReanchorInsideTheFirstCellIsStampedNoEarlierThanItsConfiguration is
// #222 at the writer: a boundary whose snapped instant precedes the
// Configuration's own is stamped at the Configuration's instant, the Anchor is
// carried through untouched, and the log — read the way every projection reads
// it, by instant — names Interval 2 as the one in force.
func TestAReanchorInsideTheFirstCellIsStampedNoEarlierThanItsConfiguration(t *testing.T) {
	writer, events, _ := openInsideACell(t)

	boundary := api.IntervalBoundary{
		IntervalID: 2,
		Anchor:     api.TimingAnchor{PTS: 90 * 90000, At: cellStart},
		Reason:     api.IntervalAnchorBroken,
		At:         cellStart,
	}
	if err := writer.StartInterval(boundary); err != nil {
		t.Fatalf("StartInterval: %v", err)
	}

	log, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	var configuration api.ConfigurationOpened
	var reopened api.IntervalOpened
	var closed api.IntervalClosed
	for _, event := range log {
		switch typed := event.(type) {
		case api.ConfigurationOpened:
			configuration = typed
		case api.IntervalOpened:
			if typed.IntervalID == 2 {
				reopened = typed
			}
		case api.IntervalClosed:
			closed = typed
		}
	}
	if reopened.IntervalID != 2 || closed.IntervalID != 1 {
		t.Fatalf("the re-anchor left no interval.closed(1)/interval.opened(2) pair on the log:\n%v", log)
	}
	if reopened.Opened.Before(configuration.Opened) || closed.Closed.Before(configuration.Opened) {
		t.Fatalf("the boundary is stamped closed=%s opened=%s, before the configuration that owns it (%s): "+
			"sorted by instant it leads its own Configuration and the projection refuses the log (#222)",
			closed.Closed.UTC().Format(time.RFC3339Nano), reopened.Opened.UTC().Format(time.RFC3339Nano),
			configuration.Opened.UTC().Format(time.RFC3339Nano))
	}
	if !reopened.Anchor.At.Equal(cellStart) || reopened.Anchor.PTS != boundary.Anchor.PTS {
		t.Fatalf("the floor moved the anchor: %+v, want %+v — the stamp orders the log and the anchor says "+
			"where the content changed, and only the first may be floored", reopened.Anchor, boundary.Anchor)
	}

	lock, err := api.TimingLockAt(log, cellStart.Add(10*time.Second))
	if err != nil {
		t.Fatalf("the log this writer wrote cannot be projected ten seconds on: %v", err)
	}
	if lock.IntervalID != 2 || !lock.Anchor.At.Equal(cellStart) {
		t.Fatalf("interval %d anchored at %s is in force, want interval 2 anchored at %s",
			lock.IntervalID, lock.Anchor.At.UTC().Format(time.RFC3339Nano), cellStart.Format(time.RFC3339Nano))
	}
}

// TestAChannelThatReanchoredInsideItsFirstCellStillServesManifests is the same
// log read through the origin: the request the walkthrough saw answer 500 for
// four and a half minutes answers 200 — on both protocols, at an instant well
// after the boundary and at one inside the cell. This fixture writes no segment,
// so each document answers the nothing-listed 404 (#338), and that is the
// projection succeeding: the 500 was the projection refusing the log.
func TestAChannelThatReanchoredInsideItsFirstCellStillServesManifests(t *testing.T) {
	writer, events, segments := openInsideACell(t)
	if err := writer.StartInterval(api.IntervalBoundary{
		IntervalID: 2,
		Anchor:     api.TimingAnchor{PTS: 90 * 90000, At: cellStart},
		Reason:     api.IntervalAnchorBroken,
		At:         cellStart,
	}); err != nil {
		t.Fatalf("StartInterval: %v", err)
	}
	origin, err := NewOrigin(OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(openedAt),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	for _, at := range []time.Time{openedAt.Add(time.Second), cellStart.Add(10 * time.Second), cellStart.Add(5 * time.Minute)} {
		nowMS := "?nowMS=" + strconv.FormatInt(at.UnixMilli(), 10)
		for _, path := range []string{"/channels/ch-a/hls/index.m3u8", "/channels/ch-a/dash/manifest.mpd"} {
			body, response := get(t, origin, path+nowMS)
			if response.Code != http.StatusNotFound || !strings.Contains(string(body), "nothing is complete yet") {
				t.Errorf("GET %s at %s = %d, want the nothing-listed 404:\n%s",
					path, at.UTC().Format(time.RFC3339), response.Code, body)
			}
		}
	}
}

// TestAManifestThatCannotBeProjectedIsNamedOnceAMinutePerChannel is the other
// half of #222: the 500 that used to be written with its reason appearing
// nowhere. The log here is one the origin cannot project and no writer
// produces: an IntervalOpened naming a configuration that never opens, which
// the timeline sink passes through unchanged (it floors only rows whose
// Configuration it has seen, #1093). The test is about the origin's 500 and its
// once-a-minute line, not about how such a log comes to be.
func TestAManifestThatCannotBeProjectedIsNamedOnceAMinutePerChannel(t *testing.T) {
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1, Term: 0})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	grid := api.GridConfig{
		SegmentDuration: 2 * timing.VideoTimescale, Timescale: timing.VideoTimescale,
		FrameRate: api.Rational{Num: 25, Den: 1}, AvailabilityStart: timing.Epoch(),
	}
	for _, event := range []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"v720"},
			Inits: []api.InitRef{{Track: "v720", Version: 1, ParamSets: videoParamSets}}, Opened: openedAt},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{At: cellStart.Add(-2 * time.Second)}, Opened: openedAt},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalAnchorBroken, Closed: cellStart},
		api.IntervalOpened{ConfigID: 2, IntervalID: 2, Anchor: api.TimingAnchor{At: cellStart}, Opened: cellStart},
	} {
		if err := appender.Append(event); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	var logged bytes.Buffer
	clock := timing.NewScriptedClock(cellStart.Add(10 * time.Second))
	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    clock,
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Logger:   slog.New(slog.NewTextHandler(&logged, nil)),
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	path := "/channels/ch-a/hls/index.m3u8?nowMS=" + strconv.FormatInt(cellStart.Add(10*time.Second).UnixMilli(), 10)
	for i := range 3 {
		body, response := get(t, origin, path)
		if response.Code != http.StatusInternalServerError {
			t.Fatalf("request %d: GET %s = %d, want 500 — this log is the unreadable one and the origin must say so:\n%s",
				i, path, response.Code, body)
		}
	}
	lines := strings.Count(logged.String(), "a manifest could not be projected")
	if lines != 1 {
		t.Fatalf("three requests for an unprojectable manifest inside one minute produced %d log lines, want 1:\n%s",
			lines, logged.String())
	}
	for _, want := range []string{`channel=ch-a`, `protocol=hls`, `interval 2 opens under configuration 2`} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the line names no %s:\n%s", want, logged.String())
		}
	}

	clock.Advance(time.Minute)
	get(t, origin, path)
	if lines := strings.Count(logged.String(), "a manifest could not be projected"); lines != 2 {
		t.Fatalf("a minute later the failure was named %d times in all, want 2: a channel that stays dead has to be "+
			"in every shift's log\n%s", lines, logged.String())
	}
}

// TestAManifestThatCannotBeRenderedIsNamedOnceAMinutePerChannel is #660's
// second half: a document the renderer refuses answers 500, and that 500 was
// once written with no line naming the channel or the cause. An AAC track with
// no AudioSpecificConfig is a refusal the DASH renderer still has.
func TestAManifestThatCannotBeRenderedIsNamedOnceAMinutePerChannel(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel: "ch-a", ConfigID: 1, Store: segments, Timeline: events, Checkpoints: events,
		Clock: timing.NewScriptedClock(originEpoch),
		Grid: api.GridConfig{
			SegmentDuration: 2 * timing.VideoTimescale, Timescale: timing.VideoTimescale,
			FrameRate: api.Rational{Num: 25, Den: 1}, AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"a-main"},
		Inits: []Init{{
			Ref:  api.InitRef{Track: "a-main", Version: 1, ParamSets: api.ParamSets{Codec: api.CodecAAC}},
			Data: []byte("audio-init-bytes"),
		}},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
		Window:         60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	segment, err := writer.BeginSegment("a-main", firstSegment)
	if err != nil {
		t.Fatalf("BeginSegment: %v", err)
	}
	if err := segment.Append([]byte("bytes")); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := segment.Complete(); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	var logged bytes.Buffer
	clock := timing.NewScriptedClock(originEpoch.Add(6 * time.Second))
	origin, err := NewOrigin(OriginOptions{
		Store: segments, Timeline: events, Clock: clock,
		Window: func(api.ChannelID) time.Duration { return 60 * time.Second },
		Logger: slog.New(slog.NewTextHandler(&logged, nil)),
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	const said = "a manifest could not be rendered"
	path := "/channels/ch-a/dash/manifest.mpd?nowMS=" + millis(originEpoch.Add(6*time.Second))
	for i := range 3 {
		if body, response := get(t, origin, path); response.Code != http.StatusInternalServerError {
			t.Fatalf("request %d: GET %s = %d, want 500:\n%s", i, path, response.Code, body)
		}
	}
	if lines := strings.Count(logged.String(), said); lines != 1 {
		t.Fatalf("three requests for an unrenderable manifest inside one minute produced %d log lines, want 1:\n%s",
			lines, logged.String())
	}
	for _, want := range []string{`channel=ch-a`, `protocol=dash`, `AudioSpecificConfig`} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the line names no %s:\n%s", want, logged.String())
		}
	}

	clock.Advance(time.Minute)
	get(t, origin, path)
	if lines := strings.Count(logged.String(), said); lines != 2 {
		t.Fatalf("a minute later the failure was named %d times in all, want 2\n%s", lines, logged.String())
	}
}
