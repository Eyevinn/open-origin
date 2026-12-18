package output

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// #566: a filler span is open-ended on the log and is a fact about the channel,
// so a regeneration bounded by nothing else answered every unwritten position of
// the Configuration with slate — positions days ahead of the view instant, and
// positions of a track whose input stayed live. These are the two bounds.

// countingSlate is the real generator, counting what it is asked for, so a
// refusal can be held to costing no slate encode.
type countingSlate struct {
	api.SlateGenerator
	asked atomic.Int64
}

func (c *countingSlate) Generate(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	c.asked.Add(1)
	return c.SlateGenerator.Generate(target, span)
}

// boundView is an origin over an empty store at the view instant now, reading
// events and regenerating with generator.
func boundView(t *testing.T, events ChannelTimeline, generator api.SlateGenerator, now time.Time) *Origin {
	t.Helper()

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(now),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) SlateSource {
			return SlateSource{Generator: generator, Chunk: fillerChunk}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// TestAPositionAboveTheViewInstantIsNotRegenerated is the self-review's
// measurement kept as a test: a span opened and left open, the view two
// positions into it. The last complete position is slate; every position above
// it, two days ahead included, is a 404 that asked the generator for nothing —
// not slate a CDN caches for an hour over the media that arrives for it later.
func TestAPositionAboveTheViewInstantIsNotRegenerated(t *testing.T) {
	live := fillLive(t)
	reopened := spanTo + 10
	if err := live.writer.PublishFiller(true, timing.InstantOfSegment(live.grid, reopened), "v720"); err != nil {
		t.Fatalf("PublishFiller(open): %v", err)
	}
	view := reopened + 2
	generator := &countingSlate{SlateGenerator: live.generator}
	origin := boundView(t, live.events, generator, timing.InstantOfSegment(live.grid, view))

	if body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(view-1)+".m4s"); response.Code != http.StatusOK {
		t.Fatalf("GET position %d, the view's last complete one inside the open span = %d (%s), want 200",
			view-1, response.Code, body)
	}
	before := generator.asked.Load()
	for _, ahead := range []int64{1, 98, 99_998} {
		seg := view + ahead
		body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s")
		if response.Code != http.StatusNotFound {
			t.Errorf("GET position %d, %d ahead of the view = %d (%d bytes, Cache-Control %q), want 404",
				seg, ahead, response.Code, len(body), response.Header().Get("Cache-Control"))
		}
	}
	if asked := generator.asked.Load() - before; asked != 0 {
		t.Errorf("refusing three positions ahead of the view asked the generator for %d positions, want none", asked)
	}
}

// TestUnderPartialLossOnlyTheFilledTrackIsRegenerated: audio filled, video
// live. An unwritten video position inside the span is a 404 (ADR-0012) and not
// a slate frame in the middle of live picture; the audio one is slate. And a
// track that joins the open span later is regenerated from where it joined.
func TestUnderPartialLossOnlyTheFilledTrackIsRegenerated(t *testing.T) {
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	t.Cleanup(func() { _ = appender.Close() })

	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	joined := spanFrom + 3
	for _, event := range []api.TimelineEvent{
		api.ConfigurationOpened{
			ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"a-main", "v720"},
			Inits: []api.InitRef{
				{Track: "v720", Version: 1, ParamSets: slateParamSets},
				{Track: "a-main", Version: 1, ParamSets: audioParamSets},
			},
			Opened: originEpoch,
		},
		api.FillerOpened{ConfigID: 1, From: timing.InstantOfSegment(grid, spanFrom), Tracks: []api.TrackID{"a-main"}},
		api.FillerOpened{ConfigID: 1, From: timing.InstantOfSegment(grid, joined), Tracks: []api.TrackID{"v720"}},
	} {
		if err := appender.Append(event); err != nil {
			t.Fatalf("Append(%T): %v", event, err)
		}
	}

	generator := &countingSlate{SlateGenerator: slate.New(slate.Options{})}
	origin := boundView(t, events, generator, timing.InstantOfSegment(grid, joined+3))

	for _, check := range []struct {
		track string
		seg   int64
		want  int
	}{
		{"a-main", spanFrom, http.StatusOK},
		{"a-main", joined, http.StatusOK},
		{"v720", spanFrom, http.StatusNotFound},
		{"v720", joined - 1, http.StatusNotFound},
		{"v720-iframe", joined - 1, http.StatusNotFound},
		{"v720", joined, http.StatusOK},
	} {
		body, response := get(t, origin, "/channels/ch-a/1/"+check.track+"/"+decimal(check.seg)+".m4s")
		if response.Code != check.want {
			t.Errorf("GET %s position %d (audio filled from %d, video joining at %d) = %d (%d bytes), want %d",
				check.track, check.seg, spanFrom, joined, response.Code, len(body), check.want)
		}
	}
}

// TestATrackThatLeavesAnOpenSpanIsNotRegeneratedFromThere is #664: a span open
// on two tracks, and video's ingest returns while audio's is still lost, so the
// span stays open. Video's positions from its return are real media; a read of
// one that misses the store (a refused or corrupt pack, a RAM-only node past
// its ring) is a 404, not slate cached for an hour over live picture. Its
// filled positions before the return still regenerate, and a second loss
// rejoins the span from where it rejoined.
func TestATrackThatLeavesAnOpenSpanIsNotRegeneratedFromThere(t *testing.T) {
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	t.Cleanup(func() { _ = appender.Close() })

	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	left, rejoined := spanFrom+3, spanFrom+8
	for _, event := range []api.TimelineEvent{
		api.ConfigurationOpened{
			ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"a-main", "v720"},
			Inits: []api.InitRef{
				{Track: "v720", Version: 1, ParamSets: slateParamSets},
				{Track: "a-main", Version: 1, ParamSets: audioParamSets},
			},
			Opened: originEpoch,
		},
		api.FillerOpened{ConfigID: 1, From: timing.InstantOfSegment(grid, spanFrom),
			Tracks: []api.TrackID{"a-main", "v720"}},
		api.FillerClosed{ConfigID: 1, To: timing.InstantOfSegment(grid, left), Tracks: []api.TrackID{"v720"}},
		api.FillerOpened{ConfigID: 1, From: timing.InstantOfSegment(grid, rejoined), Tracks: []api.TrackID{"v720"}},
	} {
		if err := appender.Append(event); err != nil {
			t.Fatalf("Append(%T): %v", event, err)
		}
	}

	origin := boundView(t, events, slate.New(slate.Options{}), timing.InstantOfSegment(grid, rejoined+3))
	for _, check := range []struct {
		track string
		seg   int64
		want  int
	}{
		{"v720", left - 1, http.StatusOK},
		{"v720", left, http.StatusNotFound},
		{"v720-iframe", left, http.StatusNotFound},
		{"v720", rejoined - 1, http.StatusNotFound},
		{"v720", rejoined, http.StatusOK},
		{"a-main", left, http.StatusOK},
		{"a-main", rejoined - 1, http.StatusOK},
	} {
		body, response := get(t, origin, "/channels/ch-a/1/"+check.track+"/"+decimal(check.seg)+".m4s")
		if response.Code != check.want {
			t.Errorf("GET %s position %d (video left the span at %d and rejoined at %d) = %d (%d bytes, %q), want %d",
				check.track, check.seg, left, rejoined, response.Code, len(body),
				response.Header().Get("Cache-Control"), check.want)
		}
	}
}
