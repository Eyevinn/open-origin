package channel

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The retired Configuration's tail (dev-721): the positions between a
// predecessor's close and its successor's handover belonged to nobody and were
// listed bare, answering 404. The matrix restarts under a same-d control, a
// coarser and a finer d, one old d later and twenty seconds later, and every
// listed position must answer 200. The tail leaves what an open fill covers to
// the fill, so those cells stay slate the origin regenerates rather than turning
// into EXT-X-GAP.

// TestARetiredConfigurationListsNoPositionThatAnswers404 is dev-721: when a
// Configuration's successor takes over after the cell the predecessor closed
// in, the positions between the close and the handover belonged to nobody. The
// predecessor's close records missing only up to that cell, on ADR-0002's
// premise that a successor opens in it; the renderers bound the retired span by
// the successor's handover and list everything below it; so every position in
// between was listed bare and answered 404 for as long as the Period stayed in
// the window.
//
// The premise fails on a coarser grid, where dev-611 pushes the successor past the
// predecessor's last complete position, and after any gap before the successor
// anchors, whatever the grids — so the matrix carries a same-d control that
// mints a new Configuration (a track-set change), an increase and a decrease,
// each restarted under one old d later and twenty seconds later. At every view
// instant for a window, every position of the retired Configuration that the
// HLS media playlist or timeline.mpd lists without a gap must answer 200.
func TestARetiredConfigurationListsNoPositionThatAnswers404(t *testing.T) {
	t.Parallel()
	both := []api.TrackID{"v720", "a-main"}
	for _, change := range []struct {
		name          string
		d1, d2        time.Duration
		restart       time.Duration
		second        []api.TrackID
		wantHLSRetire bool
		wantTail      bool // false where the successor opens in the closing cell
	}{
		{"same_d_new_track_set_quick", 2 * time.Second, 2 * time.Second, 7 * time.Second, []api.TrackID{"v720"}, true, false},
		{"same_d_new_track_set_slow", 2 * time.Second, 2 * time.Second, 20 * time.Second, []api.TrackID{"v720"}, true, true},
		{"2s_to_4s_quick", 2 * time.Second, 4 * time.Second, 7 * time.Second, both, false, true},
		{"2s_to_4s_slow", 2 * time.Second, 4 * time.Second, 20 * time.Second, both, false, true},
		{"4s_to_2s_quick", 4 * time.Second, 2 * time.Second, 7 * time.Second, both, false, false},
		{"4s_to_2s_slow", 4 * time.Second, 2 * time.Second, 20 * time.Second, both, false, true},
	} {
		t.Run(change.name, func(t *testing.T) {
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			first, _ := runOnTracks(t, segments, events, sinkEpoch, change.d1, both)
			second, ended := runOnTracks(t, segments, events, sinkEpoch.Add(change.restart), change.d2, change.second)
			if first.ConfigID() == second.ConfigID() {
				t.Fatalf("both runs are Configuration %d; the change must mint one", first.ConfigID())
			}

			listed := map[string]int{}
			for at := ended; at.Before(ended.Add(60 * time.Second)); at = at.Add(time.Second) {
				origin := originAt(t, segments, events, at)
				for _, ad := range retiredAdvertised(t, origin, at, first.ConfigID()) {
					listed[ad.document]++
					if code := status(origin, ad.path); code != http.StatusOK {
						t.Errorf("at %s, %s lists %s of retired Configuration %d, which answers %d",
							at.UTC().Format(time.RFC3339), ad.document, ad.path, first.ConfigID(), code)
					}
				}
			}
			// Not vacuous: the retired Configuration is in the documents at all.
			if listed["timeline.mpd"] == 0 || change.wantHLSRetire && listed["v720.m3u8"] == 0 {
				t.Fatalf("the documents listed no position of retired Configuration %d: %v", first.ConfigID(), listed)
			}

			// And the other direction: a span recorded missing never covers a
			// position the store serves, which a From set too low would — an
			// EXT-X-GAP over a 200 (dev-21). Derived tracks record no rows of
			// their own; their playlists read the parent's (dev-663).
			origin := originAt(t, segments, events, ended)
			marked := 0
			for _, event := range publishedBy(t, events, "ch-a") {
				missing, ok := event.(api.SegmentsMissing)
				if !ok || missing.ConfigID != first.ConfigID() {
					continue
				}
				if _, kind := iframe.ParentOf(missing.Track); kind != iframe.KindNone {
					t.Errorf("a missing span was recorded on derived track %s: %+v", missing.Track, missing)
				}
				for position := missing.From; position < missing.To; position++ {
					marked++
					path := "/channels/ch-a/" + strconv.FormatUint(uint64(missing.ConfigID), 10) + "/" +
						string(missing.Track) + "/" + strconv.FormatInt(position, 10) + ".m4s"
					if code := status(origin, path); code == http.StatusOK {
						t.Errorf("%s is recorded missing and answers 200", path)
					}
				}
			}
			if change.wantTail && marked == 0 {
				t.Fatalf("retired Configuration %d has no position recorded missing", first.ConfigID())
			}
		})
	}
}

// TestARetiredTailLeavesWhatAFillCoversToTheFill: a predecessor torn down while
// it was being filled — a reconfiguration inside an outage carries the fill on
// and closes no span — has its cells regenerated as slate by the origin
// (output's filledPosition), so they are the fill's content and the tail
// records no hole over them: a hole there would mark EXT-X-GAP over slate the
// origin serves, and filledPosition would then refuse them too. A fill the
// predecessor closed covers only its own extent, and the tail resumes after it.
// A track with no watermark records nothing, as unsettled does.
func TestARetiredTailLeavesWhatAFillCoversToTheFill(t *testing.T) {
	t.Parallel()
	grid := dchangeGridForTail(2 * time.Second)
	const reached, bound = int64(893352602), int64(893352610)
	at := func(position int64) time.Time { return timing.InstantOfSegment(grid, position) }
	prior := api.TimingLock{ConfigID: 1, Grid: grid, Inits: []api.InitRef{
		{Track: "a-main"}, {Track: "v720"}, {Track: "v720-iframe"}, {Track: "v1080"},
	}}

	for _, c := range []struct {
		name string
		log  []api.TimelineEvent
		want []output.Hole
	}{
		{"no fill", nil, []output.Hole{
			{ConfigID: 1, Track: "a-main", From: reached + 1, To: bound},
			{ConfigID: 1, Track: "v720", From: reached + 1, To: bound},
		}},
		{"a fill still open", []api.TimelineEvent{
			api.FillerOpened{ConfigID: 1, From: at(reached + 1)},
		}, nil},
		{"a fill closed inside the tail", []api.TimelineEvent{
			api.FillerOpened{ConfigID: 1, From: at(reached + 1)},
			api.FillerClosed{ConfigID: 1, To: at(reached + 4)},
		}, []output.Hole{
			{ConfigID: 1, Track: "a-main", From: reached + 4, To: bound},
			{ConfigID: 1, Track: "v720", From: reached + 4, To: bound},
		}},
		{"a fill of one track only", []api.TimelineEvent{
			api.FillerOpened{ConfigID: 1, From: at(reached + 3), Tracks: []api.TrackID{"a-main"}},
		}, []output.Hole{
			{ConfigID: 1, Track: "a-main", From: reached + 1, To: reached + 3},
			{ConfigID: 1, Track: "v720", From: reached + 1, To: bound},
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })
			scope := api.WriteScope{Channel: "ch-a", ConfigID: 1}
			for _, track := range []api.TrackID{"a-main", "v720"} { // v1080 has no watermark
				if err := events.PublishPackaged(scope, track, reached); err != nil {
					t.Fatal(err)
				}
			}
			sink := &Sink{options: SinkOptions{Channel: "ch-a", Timeline: events}}
			holes := sink.retiredTail(opening{retiring: prior, retiringLog: c.log}, grid, bound)
			if !slices.Equal(holes, c.want) {
				t.Fatalf("retiredTail = %+v, want %+v", holes, c.want)
			}
		})
	}
}

// TestARetiredConfigurationsOpenFillIsListedAndServedAsSlate is the same case
// end to end, where a player sees it: the predecessor stops with a fill still
// open over the cells after its last completion, and a successor mints over it
// later. Those cells were slate before dev-721 — listed, and regenerated by the
// origin — and they stay slate: the documents list them without a gap and
// every listed position answers 200. A tail recorded over them instead would
// turn the slate into EXT-X-GAP and an omitted S run, with the origin refusing
// them as well, which agrees with itself and is still the viewer losing the
// fill.
func TestARetiredConfigurationsOpenFillIsListedAndServedAsSlate(t *testing.T) {
	t.Parallel()
	both := []api.TrackID{"v720", "a-main"}
	for _, change := range []struct {
		name   string
		d1, d2 time.Duration
		second []api.TrackID
		hls    bool // whether v720's playlist still lists the retired Configuration
	}{
		{"same_d_new_track_set", 2 * time.Second, 2 * time.Second, []api.TrackID{"v720"}, true},
		{"2s_to_4s", 2 * time.Second, 4 * time.Second, both, false},
	} {
		t.Run(change.name, func(t *testing.T) {
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			first, _ := runOnTracks(t, segments, events, sinkEpoch, change.d1, both)
			reached, known := events.PackagedThrough("ch-a", first.ConfigID())["v720"]
			if !known {
				t.Fatalf("Configuration %d has no watermark for v720", first.ConfigID())
			}
			appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: first.ConfigID()})
			if err != nil {
				t.Fatalf("OpenAppend: %v", err)
			}
			grid := dchangeGridForTail(change.d1)
			fill := api.FillerOpened{ConfigID: first.ConfigID(), From: timing.InstantOfSegment(grid, reached+1)}
			if err := appender.Append(fill); err != nil {
				t.Fatalf("Append(FillerOpened): %v", err)
			}
			_ = appender.Close()

			second, ended := runOnTracks(t, segments, events, sinkEpoch.Add(20*time.Second), change.d2, change.second)
			if first.ConfigID() == second.ConfigID() {
				t.Fatalf("both runs are Configuration %d; the change must mint one", first.ConfigID())
			}

			filled := map[string]int{}
			for at := ended; at.Before(ended.Add(60 * time.Second)); at = at.Add(5 * time.Second) { // slate is regenerated per request
				origin := originAt(t, segments, events, at)
				for _, ad := range retiredAdvertised(t, origin, at, first.ConfigID()) {
					if code := status(origin, ad.path); code != http.StatusOK {
						t.Errorf("at %s, %s lists %s of retired Configuration %d, which answers %d",
							at.UTC().Format(time.RFC3339), ad.document, ad.path, first.ConfigID(), code)
					}
					if position, isV720 := v720Position(ad.path, grid); isV720 && position > reached {
						filled[ad.document]++
					}
				}
			}
			if filled["timeline.mpd"] == 0 || change.hls && filled["v720.m3u8"] == 0 {
				t.Fatalf("no document lists a filled v720 position of retired Configuration %d above its "+
					"watermark %d: %v", first.ConfigID(), reached, filled)
			}
		})
	}
}

// v720Position is the grid position a v720 segment path names, by $Number$ or
// by $Time$ on grid.
func v720Position(path string, grid api.GridConfig) (int64, bool) {
	parts := strings.Split(strings.TrimSuffix(path, ".m4s"), "/")
	byTime := len(parts) > 2 && parts[len(parts)-2] == "time"
	if byTime {
		parts = slices.Delete(parts, len(parts)-2, len(parts)-1)
	}
	if len(parts) < 2 || parts[len(parts)-2] != "v720" {
		return 0, false
	}
	value, err := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if byTime {
		value /= grid.SegmentDuration
	}
	return value, err == nil
}

// dchangeGridForTail is the sink's grid on d.
func dchangeGridForTail(d time.Duration) api.GridConfig {
	return api.GridConfig{
		SegmentDuration:   int64(d/time.Second) * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		AvailabilityStart: timing.Epoch(),
	}
}

// runOnTracks runs the fixture once on a declared segmentDuration of d and a
// declared subset of its tracks, nil for all of them: the units of the others
// are dropped before the sink sees them, so a run on fewer tracks is a
// track-set change and mints a Configuration on the same grid. The run stops a
// moment after its last unit, which is the instant it reports: the clock is
// moved there before the source ends, so the Interval closes when a stop at
// that moment would close it.
func runOnTracks(
	t *testing.T, segments *store.Memory, events *timeline.InProcess, base time.Time, d time.Duration,
	tracks []api.TrackID,
) (*Sink, time.Time) {
	t.Helper()

	var units []fixtureUnit
	for _, unit := range readFixture(t) {
		if tracks == nil || slices.Contains(tracks, unit.track) {
			units = append(units, unit)
		}
	}
	options := sinkOptions(segments, events, base)
	options.SegmentDuration = d
	options.Tracks = slices.DeleteFunc(options.Tracks, func(spec trackSpec) bool {
		return tracks != nil && !slices.Contains(tracks, spec.id)
	})
	clock := timing.NewScriptedClock(base)
	options.Clock = clock
	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(units, base)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	var last time.Duration
	for _, unit := range units {
		last = max(last, unit.arrivalOffset)
	}
	stop := base.Add(last + 10*time.Millisecond)
	stopped := make(chan api.MediaUnit)
	go func() {
		defer close(stopped)
		for unit := range media {
			stopped <- unit
		}
		clock.Advance(stop.Sub(clock.Now()))
	}()
	if err := sink.Drain(t.Context(), stopped, nil); err != nil {
		t.Fatalf("Drain on d=%s: %v", d, err)
	}
	return sink, stop
}

// originAt is an origin over the run's store and log whose clock stands at one
// view instant, on a 60 s window, regenerating slate for what a fill covers.
func originAt(t *testing.T, segments *store.Memory, events *timeline.InProcess, at time.Time) *output.Origin {
	t.Helper()

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(at),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) output.SlateSource {
			return output.SlateSource{Generator: slate.New(slate.Options{}), Chunk: 500 * time.Millisecond}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// status is the code one request to the origin answers.
func status(origin *output.Origin, path string) int {
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	return response.Code
}

// served is a document's body, or nil where the origin does not answer 200: a
// document with nothing to list answers 404 once the window has slid past the
// frozen successor's last position, and it then advertises nothing.
func served(origin *output.Origin, path string) []byte {
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	if response.Code != http.StatusOK {
		return nil
	}
	return response.Body.Bytes()
}

// advertised is one segment URL a document lists without a gap.
type advertised struct {
	document string
	path     string
}

// retiredAdvertised is every segment URL of one Configuration that v720's HLS
// media playlist and timeline.mpd list without a gap at one view instant,
// resolved against the origin's paths.
func retiredAdvertised(t *testing.T, origin *output.Origin, at time.Time, id api.ConfigID) []advertised {
	t.Helper()

	query := "?nowMS=" + decimal(at.UnixMilli())
	prefix := "/channels/ch-a/" + strconv.FormatUint(uint64(id), 10) + "/"
	var out []advertised

	gap := false
	for _, line := range strings.Split(string(served(origin, "/channels/ch-a/hls/v720.m3u8"+query)), "\n") {
		switch {
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasSuffix(line, ".m4s"):
			path := "/channels/ch-a/" + strings.TrimPrefix(line, "../")
			if !gap && strings.HasPrefix(path, prefix) {
				out = append(out, advertised{document: "v720.m3u8", path: path})
			}
			gap = false
		}
	}

	var document struct {
		Periods []struct {
			Sets []struct {
				Representations []struct {
					Template struct {
						Media string `xml:"media,attr"`
						S     []struct {
							T int64 `xml:"t,attr"`
							D int64 `xml:"d,attr"`
							R int64 `xml:"r,attr"`
						} `xml:"SegmentTimeline>S"`
					} `xml:"SegmentTemplate"`
				} `xml:"Representation"`
			} `xml:"AdaptationSet"`
		} `xml:"Period"`
	}
	if body := served(origin, "/channels/ch-a/dash/timeline.mpd"+query); body == nil {
		return out
	} else if err := xml.Unmarshal(body, &document); err != nil {
		t.Fatalf("parsing timeline.mpd: %v", err)
	}
	for _, period := range document.Periods {
		for _, set := range period.Sets {
			for _, representation := range set.Representations {
				template := representation.Template
				next := int64(0)
				for _, s := range template.S {
					if s.T == 0 {
						// An S without @t continues the one before it.
						s.T = next
					}
					next = s.T + (s.R+1)*s.D
					for i := int64(0); i <= s.R; i++ {
						path := "/channels/ch-a/" + strings.TrimPrefix(strings.Replace(template.Media,
							"$Time$", strconv.FormatInt(s.T+i*s.D, 10), 1), "../")
						if strings.HasPrefix(path, prefix) {
							out = append(out, advertised{document: "timeline.mpd", path: path})
						}
					}
				}
			}
		}
	}
	return out
}
