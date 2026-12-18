package output

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// An hls-program-date-time channel's positions are ruled on the origin's live
// edge, which runs behind the wall clock by a lag that varies (ADR-0015, the
// #1342 amendment). Its documents are rendered from what is closed: the
// watermark and the resolved-through checkpoint its writer publishes, never a
// frontier on the view instant (#1343). These tests drive the origin over such
// a channel at lags that are not whole positions.
//
// internal/channel, internal/packager and internal/timeline have a
// resolved_test.go too (same basename): which channel publishes the
// checkpoint, the backstop that publishes it, and the checkpoint's own rules.

// pdtChannel is one Configuration of an hls-program-date-time channel at d = 2 s
// and timing.MinimumWindow, whose writer publishes what its backstop ruled.
type pdtChannel struct {
	origin   *Origin
	writer   *Writer
	segments *store.Memory
	events   *timeline.InProcess
	grid     api.GridConfig
	base     int64
}

// pdtDelay is the delay pdtFixture's origin is told to add to 2·d.
const pdtDelay = 6 * time.Second

func pdtFixture(t *testing.T) pdtChannel { return pdtFixtureOf(t, false) }

// pdtFixtureOf is pdtFixture, with v720's thumbnail track beside it when thumbs
// is set (the image playlist's).
func pdtFixtureOf(t *testing.T, thumbs bool) pdtChannel {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	tracks := []api.TrackID{"a-main", "v720"}
	inits := []Init{
		{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("video-init-bytes")},
		{Ref: api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets}, Data: []byte("audio-init-bytes")},
	}
	if thumbs {
		tracks = append(tracks, thumbsTrack)
		inits = append(inits, Init{Ref: api.InitRef{Track: thumbsTrack, Version: 1, ParamSets: videoParamSets}})
	}
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:        "ch-a",
		ConfigID:       1,
		Store:          segments,
		Timeline:       events,
		Checkpoints:    events,
		Clock:          timing.NewScriptedClock(originEpoch),
		Grid:           grid,
		Tracks:         tracks,
		Inits:          inits,
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
		Resolved:       true,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	origin, err := NewOrigin(OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return timing.MinimumWindow(2 * time.Second) },
		// A delay the origin adds to 2·d, as it does T on a PDT channel; 6 s is
		// arbitrary, distinct from 2·d so the sum shows.
		PresentationDelay: func(api.ChannelID) time.Duration { return pdtDelay },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return pdtChannel{origin: origin, writer: writer, segments: segments, events: events, grid: grid, base: timing.SegmentAt(grid, originEpoch)}
}

// produce completes positions [from, to) of track.
func (c pdtChannel) produce(t *testing.T, track api.TrackID, from, to int64) {
	t.Helper()
	for seg := from; seg < to; seg++ {
		segment, err := c.writer.BeginSegment(track, seg)
		if err != nil {
			t.Fatalf("BeginSegment(%s, %d): %v", track, seg, err)
		}
		if err := segment.Append([]byte("segment-bytes")); err != nil {
			t.Fatalf("Append: %v", err)
		}
		if err := segment.Complete(); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
}

// at is the view instant lag after the end of position seg.
func (c pdtChannel) at(seg int64, lag time.Duration) string {
	return millis(timing.InstantOfSegment(c.grid, seg+1).Add(lag))
}

// TestALaggedPDTChannelsPlaylistKeepsThreeTargetDurations: the window is counted
// back from what is closed, so at any lag a channel at MinimumWindow lists RFC
// 8216 §6.2.2's three target durations. Counted back from the view instant, as
// every other anchor's is, a lag of 6.6 s at d = 2 s left two segments listed.
func TestALaggedPDTChannelsPlaylistKeepsThreeTargetDurations(t *testing.T) {
	c := pdtFixture(t)
	top := c.base + 9
	c.produce(t, "a-main", c.base, top+1)
	c.produce(t, "v720", c.base, top+1)

	three := 3 * timing.TargetDuration(2*time.Second)
	for _, lag := range []time.Duration{300 * time.Millisecond, 2600 * time.Millisecond,
		4600 * time.Millisecond, 6600 * time.Millisecond, 9100 * time.Millisecond} {
		body, response := get(t, c.origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+c.at(top, lag))
		if response.Code != http.StatusOK {
			t.Fatalf("lag %s: GET v720.m3u8 = %d (%s)", lag, response.Code, body)
		}
		entries := listedEntries(string(body))
		if listed := time.Duration(len(entries)) * 2 * time.Second; listed < three {
			t.Errorf("lag %s: the playlist lists %d segments, %s, under 3·T = %s:\n%s",
				lag, len(entries), listed, three, body)
		}
		if last := entries[len(entries)-1].position(t); last != top {
			t.Errorf("lag %s: the playlist's last position is %d, want the watermark %d", lag, last, top)
		}
	}
}

// TestALaggedPDTChannelMarksNoGapItHasNotRuled is #21 on the lagged clock. The
// backstop has ruled one position of an open span, and the view instant is 3.3 s
// past the next one's deadline on the wall clock. A frontier on the view instant
// marked that next position EXT-X-GAP, and took the mark back when the lagged
// origin's media for it arrived. The checkpoint marks only what was ruled, and
// the media closing the span keeps every mark.
func TestALaggedPDTChannelMarksNoGapItHasNotRuled(t *testing.T) {
	c := pdtFixture(t)
	dead := c.base + 10
	c.produce(t, "v720", c.base, dead)
	c.produce(t, "a-main", c.base, dead+3)
	if err := c.writer.RecordMissing(api.SegmentsMissing{
		ConfigID: 1, Track: "v720", From: dead, To: dead + 1, Detected: originEpoch,
	}); err != nil {
		t.Fatalf("RecordMissing(open): %v", err)
	}
	c.writer.RecordResolved("v720", dead)

	path := "/channels/ch-a/hls/v720.m3u8?nowMS=" + c.at(dead+2, 3300*time.Millisecond)
	before := gapMarks(t, c.origin, path)
	for seg := range before {
		if seg > dead {
			t.Errorf("position %d is marked EXT-X-GAP, above %d, the newest the backstop ruled", seg, dead)
		}
	}

	// The lagged origin's media for dead+1 arrives: the span closes there.
	c.produce(t, "v720", dead+1, dead+2)
	if err := c.writer.RecordMissing(api.SegmentsMissing{
		ConfigID: 1, Track: "v720", From: dead, To: dead + 1, Detected: originEpoch,
	}); err != nil {
		t.Fatalf("RecordMissing(close): %v", err)
	}
	after := gapMarks(t, c.origin, path)
	for seg := range before {
		if !after[seg] {
			t.Errorf("position %d was marked EXT-X-GAP and the next playlist took the mark back", seg)
		}
	}
	if !after[dead] {
		t.Errorf("the ruled position %d is not marked EXT-X-GAP", dead)
	}
}

// gapMarks is every position the playlist at path marks EXT-X-GAP.
func gapMarks(t *testing.T, origin *Origin, path string) map[int64]bool {
	t.Helper()
	body, response := get(t, origin, path)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d (%s)", path, response.Code, body)
	}
	marks := map[int64]bool{}
	for _, entry := range listedEntries(string(body)) {
		if entry.gap {
			marks[entry.position(t)] = true
		}
	}
	return marks
}

// TestAPDTChannelsDASHManifestIsASegmentTimeline: $Number$ addresses positions
// off the client's wall clock, which nothing closed can bound, so on this anchor
// the canonical MPD is the SegmentTimeline document, which lists only what is
// closed (the user, 2026-10-25). Every other anchor keeps $Number$ (fixture's).
func TestAPDTChannelsDASHManifestIsASegmentTimeline(t *testing.T) {
	c := pdtFixture(t)
	c.produce(t, "a-main", c.base, c.base+6)
	c.produce(t, "v720", c.base, c.base+6)
	at := c.at(c.base+5, 3700*time.Millisecond)

	manifest, response := get(t, c.origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+at)
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d (%s)", response.Code, manifest)
	}
	timelineDoc, _ := get(t, c.origin, "/channels/ch-a/dash/timeline.mpd?nowMS="+at)
	if string(manifest) != string(timelineDoc) {
		t.Errorf("a PDT channel's manifest.mpd is not its timeline.mpd:\n%s", manifest)
	}
	if !strings.Contains(string(manifest), "<SegmentTimeline") || strings.Contains(string(manifest), "$Number$") {
		t.Errorf("a PDT channel's manifest.mpd is not a SegmentTimeline document:\n%s", manifest)
	}

	// SPD = 2·d plus the delay the origin is handed.
	if want := `suggestedPresentationDelay="PT10S"`; !strings.Contains(string(manifest), want) {
		t.Errorf("a PDT channel's manifest.mpd does not carry %s, 2·d plus the delay:\n%s", want, manifest)
	}

	// A channel on another anchor keeps $Number$, and 2·d while it is handed no
	// delay: serve hands it one only when its presentationDelay is written
	// (channelPresentationDelay), and then both documents carry it
	// (TestAWrittenPresentationDelayReachesBothDASHDocumentsOnAPushChannel).
	other, _ := fixture(t)
	otherAt := millis(originEpoch.Add(6 * time.Second))
	number, _ := get(t, other, "/channels/ch-a/dash/manifest.mpd?nowMS="+otherAt)
	if !strings.Contains(string(number), "$Number$") {
		t.Errorf("a channel on another anchor no longer serves $Number$:\n%s", number)
	}
	for _, doc := range []string{"manifest.mpd", "timeline.mpd"} {
		body, _ := get(t, other, "/channels/ch-a/dash/"+doc+"?nowMS="+otherAt)
		if !strings.Contains(string(body), `suggestedPresentationDelay="PT4S"`) {
			t.Errorf("a channel on another anchor moved its %s delay off 2·d:\n%s", doc, body)
		}
	}
}

// TestAPDTPositionAboveWhatIsClosedIsNotRegenerated: inside an open filler span,
// a position below the view instant but above what the lagged channel has closed
// can still receive the media it waits for, so it is not slate (#1343).
func TestAPDTPositionAboveWhatIsClosedIsNotRegenerated(t *testing.T) {
	live := fillLive(t)
	reopened := spanTo + 10
	if err := live.writer.PublishFiller(true, timing.InstantOfSegment(live.grid, reopened), "v720"); err != nil {
		t.Fatalf("PublishFiller(open): %v", err)
	}
	events, err := live.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	now := timing.InstantOfSegment(live.grid, reopened+5)
	closed := map[api.TrackID]int64{"v720": reopened + 1}
	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}

	if _, _, filled := filledPosition(events, ref, reopened+1, now, closed, closed); !filled {
		t.Errorf("position %d, closed and inside the open span, is not filled", reopened+1)
	}
	if _, _, filled := filledPosition(events, ref, reopened+3, now, closed, closed); filled {
		t.Errorf("position %d, below the view instant but above what is closed (%d), is filled",
			reopened+3, reopened+1)
	}
	if _, _, filled := filledPosition(events, ref, reopened+3, now, nil, nil); !filled {
		t.Errorf("on a channel that publishes no ruling, position %d below the view instant is not filled",
			reopened+3)
	}
}
