package output

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The programmes below are scripted around fixture's three segments, which
// cover [originEpoch, originEpoch+6s) on a 60 s window. At viewAt, the
// window's floor is originEpoch−54s, and the store's first position is
// originEpoch: the two floors disagree between them (HA-4).
var (
	viewAt = originEpoch.Add(6 * time.Second)

	// gone ended before the floor and is not listed.
	gone = programmeAt(-2*time.Hour, -time.Hour, "Gone")
	// early started before the floor: listed, recorded, not playable.
	early = programmeAt(-time.Hour, 2*time.Second, "Early")
	// endsAtFloor ends on the floor, which is not after it: not listed.
	endsAtFloor = programmeAt(-2*time.Minute, -54*time.Second, "Ends at the floor")
	// beforeFloor starts a second before the floor and ends after it: listed, not playable.
	beforeFloor = programmeAt(-55*time.Second, -30*time.Second, "Before the floor")
	// onFloor starts on the floor: playable, with no media to list yet.
	onFloor = programmeAt(-54*time.Second, -30*time.Second, "On the floor")
	// beforeStore starts inside the window and before the store's first
	// position, the only place the window's floor and the store's differ.
	beforeStore = programmeAt(-10*time.Second, 2*time.Second, "Before the store")
	// recorded is wholly inside the window.
	recorded = programmeAt(2*time.Second, 4*time.Second, "Recorded")
	// airing started inside the window and ends after the view instant.
	airing = programmeAt(4*time.Second, time.Hour, "Airing")
	// next is the schedule's, never on the timeline.
	next = programmeAt(time.Hour, 2*time.Hour, "Next")
)

func programmeAt(from, to time.Duration, title string) api.ProgrammeEntry {
	start := originEpoch.Add(from)
	return api.ProgrammeEntry{
		ProgrammeID: api.ProgrammeID("ch-a/" + start.Format(time.RFC3339)),
		From:        start, To: originEpoch.Add(to), Title: title,
	}
}

// programmeOrigin is fixture's channel with the programme rows appended, served
// with the schedule's next and its clock at viewAt, so a document's
// relative URIs, fetched with no ?nowMS, are judged at the same instant.
// appended rows follow the standard ones.
func programmeOrigin(t *testing.T, metrics *monitor.Metrics, appended ...api.ProgrammeEntry) *Origin {
	t.Helper()
	_, written := fixture(t)
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	rows := []api.ProgrammeEntry{gone, early, endsAtFloor, beforeFloor, onFloor, beforeStore, recorded, airing}
	for _, entry := range append(rows, appended...) {
		if err := appender.Append(entry); err != nil {
			t.Fatalf("Append %s: %v", entry.Title, err)
		}
	}
	origin, err := NewOrigin(OriginOptions{
		Store:    written.segments,
		Timeline: written.events,
		Clock:    timing.NewScriptedClock(viewAt),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Next: func(_ api.ChannelID, at time.Time) *api.ProgrammeEntry {
			if at.Before(next.From) {
				return &next
			}
			return nil
		},
		Metrics: metrics,
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

func programmePath(entry api.ProgrammeEntry, document string) string {
	return "/channels/ch-a/programmes/" + entry.From.Format(time.RFC3339) + "/" + document
}

// TestTheProgrammeListNamesRecordedAiringAndNext is criteria 1 and 3's list
// half: rows ending after the floor in From order with their state, playable
// only from the floor on, then the schedule's next, never playable.
func TestTheProgrammeListNamesRecordedAiringAndNext(t *testing.T) {
	origin := programmeOrigin(t, nil)

	body, response := get(t, origin, "/channels/ch-a/programmes?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET programmes = %d: %s", response.Code, body)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want no-cache", got)
	}
	if got := response.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	var list []programmeView
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	row := func(entry api.ProgrammeEntry, state string, playable bool) programmeView {
		return programmeView{
			ID: entry.ProgrammeID, Title: entry.Title, State: state, Playable: playable,
			From: entry.From.Format(time.RFC3339), To: entry.To.Format(time.RFC3339),
		}
	}
	want := []programmeView{
		row(early, "recorded", false),
		row(beforeFloor, "recorded", false),
		row(onFloor, "recorded", true),
		row(beforeStore, "recorded", true),
		row(recorded, "recorded", true),
		row(airing, "airing", true),
		row(next, "next", false),
	}
	if !slices.Equal(list, want) {
		t.Errorf("list =\n%+v\nwant\n%+v", list, want)
	}

	// A pinned instant before airing started is the list at that instant.
	body, _ = get(t, origin, "/channels/ch-a/programmes?nowMS="+millis(originEpoch.Add(3*time.Second)))
	if strings.Contains(string(body), airing.Title) {
		t.Errorf("at +3s the list names %s, which starts at +4s: %s", airing.Title, body)
	}
}

// TestTheProgrammeListKeepsTheLastRowPerProgrammeID: a programme with two rows
// is listed once, from the row appended last, which its documents render over
// too, and a last row the floor excludes drops the programme (decision, user,
// 2026-11-02, #1563).
func TestTheProgrammeListKeepsTheLastRowPerProgrammeID(t *testing.T) {
	revised := recorded
	revised.To, revised.Title = originEpoch.Add(6*time.Second), "Recorded again"
	// cutShort's first row is listed on its own; its last ends on the floor.
	cutShort := programmeAt(-3*time.Minute, time.Second, "Cut short")
	cutShortLast := cutShort
	cutShortLast.To = originEpoch.Add(-54 * time.Second)
	origin := programmeOrigin(t, nil, revised, cutShort, cutShortLast)
	at := "?nowMS=" + millis(viewAt)

	body, _ := get(t, origin, "/channels/ch-a/programmes"+at)
	var list []programmeView
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	var got []string
	for _, view := range list {
		if view.ID == recorded.ProgrammeID {
			got = append(got, view.Title+" "+view.To+" "+view.State)
		}
		if view.ID == cutShort.ProgrammeID {
			t.Errorf("the list names %+v, whose last row ends on the floor", view)
		}
	}
	if want := []string{"Recorded again " + revised.To.Format(time.RFC3339) + " recorded"}; !slices.Equal(got, want) {
		t.Errorf("rows for %s = %q, want %q", recorded.ProgrammeID, got, want)
	}

	listed := listedHLSSegments(t, origin, programmePath(recorded, "hls/v720.m3u8")+at)
	if want := []int64{firstSegment + 1, firstSegment + 2}; !slices.Equal(listed, want) {
		t.Errorf("the programme's playlist lists %v, want %v, the last row's [From, To)", listed, want)
	}
}

// TestTheProgrammeListCarriesWhatTheScheduleSaidOfAProgramme: the sub-title,
// description, category and icon on a programme's row are listed with it under
// those names, and a row with none lists none of the four.
func TestTheProgrammeListCarriesWhatTheScheduleSaidOfAProgramme(t *testing.T) {
	described := recorded
	described.SubTitle, described.Description = "Episode 2", "What happens in it."
	described.Category, described.Icon = "News", "https://example.com/recorded.jpg"
	origin := programmeOrigin(t, nil, described)

	body, _ := get(t, origin, "/channels/ch-a/programmes?nowMS="+millis(viewAt))
	var list []map[string]any
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	want := map[string]any{
		"subTitle": "Episode 2", "description": "What happens in it.",
		"category": "News", "icon": "https://example.com/recorded.jpg",
	}
	seen := 0
	for _, row := range list {
		got := map[string]any{}
		for key := range want {
			if value, ok := row[key]; ok {
				got[key] = value
			}
		}
		switch row["id"] {
		case string(recorded.ProgrammeID):
			seen++
			if !maps.Equal(got, want) {
				t.Errorf("%s lists %v, want %v", recorded.ProgrammeID, got, want)
			}
		case string(airing.ProgrammeID):
			seen++
			if len(got) != 0 {
				t.Errorf("%s lists %v, which its row does not carry", airing.ProgrammeID, got)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("the list names %d of %s and %s: %s", seen, recorded.ProgrammeID, airing.ProgrammeID, body)
	}
}

// TestTheProgrammeListFloorIsTheWindowNotTheStore: a programme starting between
// the window's floor and the store's first position is playable, its documents
// answer 200, and the floor is now − window to the second: a start on it is
// playable, one a second before it is not, and a span ending on it is gone.
func TestTheProgrammeListFloorIsTheWindowNotTheStore(t *testing.T) {
	origin := programmeOrigin(t, nil)
	at := "?nowMS=" + millis(viewAt)

	body, _ := get(t, origin, "/channels/ch-a/programmes"+at)
	var list []programmeView
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decoding %s: %v", body, err)
	}
	playable := map[api.ProgrammeID]bool{}
	for _, view := range list {
		playable[view.ID] = view.Playable
	}
	if _, listed := playable[endsAtFloor.ProgrammeID]; listed {
		t.Errorf("the list names %s, which ends on the floor", endsAtFloor.Title)
	}
	for _, c := range []struct {
		entry api.ProgrammeEntry
		want  bool
	}{{beforeFloor, false}, {onFloor, true}, {beforeStore, true}} {
		if got, listed := playable[c.entry.ProgrammeID]; !listed || got != c.want {
			t.Errorf("%s: listed = %v, playable = %v, want playable %v", c.entry.Title, listed, got, c.want)
		}
	}

	for _, document := range []string{"dash/manifest.mpd", "dash/timeline.mpd", "hls/index.m3u8", "hls/v720.m3u8"} {
		path := programmePath(beforeStore, document) + at
		if body, response := get(t, origin, path); response.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %s", path, response.Code, body)
		}
		path = programmePath(beforeFloor, document) + at
		if body, response := get(t, origin, path); response.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404: %s", path, response.Code, body)
		}
	}
}

// TestAProgrammeDocumentRendersOverTheProgrammesWindow is criterion 2 at the
// input: the window the origin hands the renderer is the programme's
// [From, To), rebased to zero, and the live document's is unchanged.
func TestAProgrammeDocumentRendersOverTheProgrammesWindow(t *testing.T) {
	origin := programmeOrigin(t, nil)
	nowMS := viewAt.UnixMilli()

	for _, entry := range []api.ProgrammeEntry{recorded, airing} {
		window, err := origin.programmeWindow("ch-a", entry.From.Format(time.RFC3339), nowMS)
		if err != nil {
			t.Fatalf("%s: programmeWindow: %v", entry.Title, err)
		}
		in, err := origin.manifestInput("ch-a", api.ProtocolHLS, "", nowMS, window)
		if err != nil {
			t.Fatalf("%s: manifestInput: %v", entry.Title, err)
		}
		if want := (api.Window{From: entry.From, To: entry.To, RebaseToZero: true}); in.Window != want {
			t.Errorf("%s: Window = %+v, want %+v", entry.Title, in.Window, want)
		}
	}
	live, err := origin.manifestInput("ch-a", api.ProtocolHLS, "", nowMS, api.Window{})
	if err != nil {
		t.Fatalf("manifestInput: %v", err)
	}
	if want := (api.Window{From: viewAt.Add(-60 * time.Second)}); live.Window != want {
		t.Errorf("live Window = %+v, want %+v", live.Window, want)
	}
}

// TestEveryProgrammeDocumentIsServedOverItsWindow is criterion 2 through the
// routes: each of the four documents under the programme prefix answers 200,
// and the media playlist lists nothing before the programme's From, which the
// live one does.
func TestEveryProgrammeDocumentIsServedOverItsWindow(t *testing.T) {
	origin := programmeOrigin(t, nil)
	at := "?nowMS=" + millis(viewAt)

	for _, document := range []string{"dash/manifest.mpd", "dash/timeline.mpd", "hls/index.m3u8", "hls/v720.m3u8"} {
		path := programmePath(recorded, document) + at
		if body, response := get(t, origin, path); response.Code != http.StatusOK {
			t.Errorf("GET %s = %d: %s", path, response.Code, body)
		} else if got := response.Header().Get("Cache-Control"); got != "no-cache" {
			t.Errorf("GET %s Cache-Control = %q, want no-cache", path, got)
		}
	}

	if live := listedHLSSegments(t, origin, "/channels/ch-a/hls/v720.m3u8"+at); !slices.Contains(live, firstSegment) {
		t.Fatalf("the live playlist lists %v, without %d: the fixture no longer tells the windows apart", live, firstSegment)
	}
	listed := listedHLSSegments(t, origin, programmePath(recorded, "hls/v720.m3u8")+at)
	if want := []int64{firstSegment + 1}; !slices.Equal(listed, want) {
		t.Errorf("the programme's playlist lists %v, want %v, its [From, To)", listed, want)
	}
}

// TestAHeldProgrammeDocumentKeepsItsWindow: a programme document with nothing
// to list yet is held, and the hold's re-render is over the programme's window
// and not the live one, which lists the position before From at once.
func TestAHeldProgrammeDocumentKeepsItsWindow(t *testing.T) {
	_, written := fixture(t)
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	starting := programmeAt(2*time.Second, time.Hour, "Starting")
	if err := appender.Append(starting); err != nil {
		t.Fatalf("Append: %v", err)
	}

	for _, document := range []string{"hls/v720.m3u8", "hls/index.m3u8", "dash/timeline.mpd"} {
		// At +3s the programme's first position, [+2s, +4s), is still open.
		origin, clock, _ := heldOrigin(t, written, written.segments, originEpoch.Add(3*time.Second))
		path := programmePath(starting, document)
		done := serveInBackground(t.Context(), origin, path)
		awaitHold(t, clock, path)
		response, held := stepUntilAnswered(t, clock, path, done)
		if response.Code != http.StatusOK || held != time.Second {
			t.Errorf("GET %s = %d after %s, want 200 after 1s, when [+2s, +4s) completes:\n%s",
				path, response.Code, held, response.Body)
		}
		if before := "/" + decimal(firstSegment) + ".m4s"; strings.Contains(response.Body.String(), before) {
			t.Errorf("the held %s lists %s, before the programme's From:\n%s", document, before, response.Body)
		}
	}
}

// TestAHeldProgrammeDocumentAnswers404AtItsBound is OUT-12 on the programme
// route: a programme document that never gets anything to list — a retention
// floor past the live edge — is held for holdBound, 3.5 s on this 2 s grid, and
// then answered the nothing-listed 404, with the hold counted as expired.
func TestAHeldProgrammeDocumentAnswers404AtItsBound(t *testing.T) {
	_, written := fixture(t)
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	starting := programmeAt(2*time.Second, time.Hour, "Starting")
	if err := appender.Append(starting); err != nil {
		t.Fatalf("Append: %v", err)
	}

	for _, document := range []string{"hls/v720.m3u8", "hls/index.m3u8", "dash/timeline.mpd"} {
		origin, clock, metrics := heldOrigin(t, written, floorPastTheEdge{written.segments}, originEpoch.Add(10*time.Second))
		path := programmePath(starting, document)
		done := serveInBackground(t.Context(), origin, path)
		awaitHold(t, clock, path)

		response, held := stepUntilAnswered(t, clock, path, done)
		if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "nothing is complete yet") {
			t.Errorf("GET %s at its bound = %d, want the nothing-listed 404:\n%s", path, response.Code, response.Body)
		}
		if want := 3*time.Second + defaultChunk; held != want {
			t.Errorf("GET %s was held %s, want its bound, %s", path, held, want)
		}
		if got := holds(t, metrics, "expired"); got != 1 {
			t.Errorf("GET %s counted %v expired holds, want 1", path, got)
		}
	}
}

// TestAProgrammesLadderIsWhatEveryOverlappingConfigurationCarries is the
// user's 2026-11-02 decision on #1503: cfg-2 adds v1080 at +6s, so a programme
// across the change names a-main and v720 only, and its v1080 playlist is a
// 404, while a programme inside cfg-2 and the live ladder name v1080.
func TestAProgrammesLadderIsWhatEveryOverlappingConfigurationCarries(t *testing.T) {
	_, written := fixture(t)
	addRendition(t, written, originEpoch.Add(6*time.Second), firstSegment+3, 3)
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 2})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	across := programmeAt(2*time.Second, 10*time.Second, "Across")
	inside := programmeAt(8*time.Second, 10*time.Second, "Inside")
	for _, entry := range []api.ProgrammeEntry{across, inside} {
		if err := appender.Append(entry); err != nil {
			t.Fatalf("Append %s: %v", entry.Title, err)
		}
	}
	origin, err := NewOrigin(OriginOptions{
		Store:    written.segments,
		Timeline: written.events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	at := "?nowMS=" + millis(originEpoch.Add(12*time.Second))

	names := func(path string) map[string]bool {
		t.Helper()
		body, response := get(t, origin, path+at)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, response.Code, body)
		}
		named := map[string]bool{}
		for _, rendition := range []string{"a-main", "v720", "v1080"} {
			named[rendition] = strings.Contains(string(body), rendition+".m3u8")
		}
		return named
	}
	for path, want := range map[string]map[string]bool{
		"/channels/ch-a/hls/index.m3u8":         {"a-main": true, "v720": true, "v1080": true},
		programmePath(inside, "hls/index.m3u8"): {"a-main": true, "v720": true, "v1080": true},
		programmePath(across, "hls/index.m3u8"): {"a-main": true, "v720": true, "v1080": false},
	} {
		if got := names(path); !maps.Equal(got, want) {
			t.Errorf("GET %s names %v, want %v", path, got, want)
		}
	}
	path := programmePath(across, "hls/v1080.m3u8") + at
	if body, response := get(t, origin, path); response.Code != http.StatusNotFound {
		t.Errorf("GET %s = %d, want 404, a rendition cfg-1 never carried:\n%s", path, response.Code, body)
	}
}

// TestAProgrammeDescribedByARetiredConfigurationStatesNoMeasurement is the
// lead's 2026-11-02 decision on #1503 (review-1520-r3 N5): the node keeps no
// measurement of a retired Configuration, so a programme that ended before
// cfg-2 took over, described by cfg-1, is handed no measured bitrate, while a
// programme cfg-2 describes is handed the live one.
func TestAProgrammeDescribedByARetiredConfigurationStatesNoMeasurement(t *testing.T) {
	origin, written := fixture(t)
	addRendition(t, written, originEpoch.Add(6*time.Second), firstSegment+3, 3)
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 2})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	before := programmeAt(2*time.Second, 6*time.Second, "Before")
	across := programmeAt(4*time.Second, 10*time.Second, "Across")
	for _, entry := range []api.ProgrammeEntry{before, across} {
		if err := appender.Append(entry); err != nil {
			t.Fatalf("Append %s: %v", entry.Title, err)
		}
	}
	nowMS := originEpoch.Add(12 * time.Second).UnixMilli()

	live, err := origin.manifestInput("ch-a", api.ProtocolHLS, "", nowMS, api.Window{})
	if err != nil {
		t.Fatalf("manifestInput: %v", err)
	}
	if len(live.MeasuredPeak) == 0 || len(live.MeasuredAverage) == 0 {
		t.Fatalf("the live input carries no measurement (peak %v, average %v): the fixture tells nothing apart",
			live.MeasuredPeak, live.MeasuredAverage)
	}
	for _, c := range []struct {
		entry    api.ProgrammeEntry
		measured bool
	}{{before, false}, {across, true}} {
		window, err := origin.programmeWindow("ch-a", c.entry.From.Format(time.RFC3339), nowMS)
		if err != nil {
			t.Fatalf("%s: programmeWindow: %v", c.entry.Title, err)
		}
		in, err := origin.manifestInput("ch-a", api.ProtocolHLS, "", nowMS, window)
		if err != nil {
			t.Fatalf("%s: manifestInput: %v", c.entry.Title, err)
		}
		if got := len(in.MeasuredPeak) > 0 && len(in.MeasuredAverage) > 0; got != c.measured {
			t.Errorf("%s: measured = %v (peak %v, average %v), want %v",
				c.entry.Title, got, in.MeasuredPeak, in.MeasuredAverage, c.measured)
		}
		if !c.measured && (len(in.MeasuredPeak) > 0 || len(in.MeasuredAverage) > 0) {
			t.Errorf("%s: a retired Configuration's programme carries peak %v, average %v",
				c.entry.Title, in.MeasuredPeak, in.MeasuredAverage)
		}
	}
}

// addRendition opens cfg-2 at at, carrying the fixture's two tracks and a
// third, v1080, and completes segments positions from from on all three.
func addRendition(t *testing.T, written writtenChannel, at time.Time, from, segments int64) {
	t.Helper()
	tracks := []api.TrackID{"a-main", "v720", "v1080"}
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    2,
		Store:       written.segments,
		Timeline:    written.events,
		Checkpoints: written.events,
		Clock:       timing.NewScriptedClock(at),
		Grid:        secondGrid(2 * timing.VideoTimescale),
		Tracks:      tracks,
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("v720-init")},
			{Ref: api.InitRef{Track: "v1080", Version: 1, ParamSets: videoParamSets}, Data: []byte("v1080-init")},
			{Ref: api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets}, Data: []byte("audio-init")},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: at},
	})
	if err != nil {
		t.Fatalf("NewWriter for cfg-2: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	for i := range segments {
		for _, track := range tracks {
			segment, err := writer.BeginSegment(track, from+i)
			if err != nil {
				t.Fatalf("BeginSegment: %v", err)
			}
			if err := segment.Append([]byte("cfg-2-bytes")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := segment.Complete(); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		}
	}
}

// TestAProgrammeWithNoDocumentIs404 is criterion 3's route half: unknown,
// misspelt, not yet started and started-before-the-floor programmes answer
// 404 on every document, and so does an undeclared channel.
func TestAProgrammeWithNoDocumentIs404(t *testing.T) {
	origin := programmeOrigin(t, nil)
	at := "?nowMS=" + millis(viewAt)
	cases := map[string]string{
		"unknown":       "/channels/ch-a/programmes/" + originEpoch.Add(3*time.Second).Format(time.RFC3339) + "/",
		"misspelt":      "/channels/ch-a/programmes/" + recorded.From.Format("2006-01-02T15:04:05+00:00") + "/",
		"before floor":  programmePath(early, ""),
		"ended":         programmePath(gone, ""),
		"next":          programmePath(next, ""),
		"other channel": "/channels/ch-b/programmes/" + recorded.From.Format(time.RFC3339) + "/",
	}
	for name, prefix := range cases {
		for _, document := range []string{"dash/manifest.mpd", "dash/timeline.mpd", "hls/index.m3u8", "hls/v720.m3u8"} {
			body, response := get(t, origin, prefix+document+at)
			if response.Code != http.StatusNotFound {
				t.Errorf("%s: GET %s = %d, want 404: %s", name, prefix+document, response.Code, body)
			}
			if got := response.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s: GET %s Cache-Control = %q, want no-store", name, prefix+document, got)
			}
		}
	}

	// Not yet started: airing, viewed a second before its From.
	path := programmePath(airing, "hls/index.m3u8") + "?nowMS=" + millis(airing.From.Add(-time.Second))
	if body, response := get(t, origin, path); response.Code != http.StatusNotFound {
		t.Errorf("not yet started: GET %s = %d, want 404: %s", path, response.Code, body)
	}
}

// uriAttribute matches the URIs a document names: an HLS EXT-X-MAP's URI and a
// DASH SegmentTemplate's initialization and media.
var uriAttribute = regexp.MustCompile(`(?:URI|initialization|media)="([^"]+)"`)

// TestAProgrammeDocumentsSegmentsResolveUnderItsPrefix is criterion 4: every
// init and segment URI the programme's HLS media playlist and DASH manifest
// name, resolved against the document's own URL, is a 200, with no ?nowMS, as
// a player fetches it.
func TestAProgrammeDocumentsSegmentsResolveUnderItsPrefix(t *testing.T) {
	origin := programmeOrigin(t, nil)

	resolve := func(document, reference string) string {
		base, err := url.Parse("http://origin" + document)
		if err != nil {
			t.Fatalf("parsing %s: %v", document, err)
		}
		target, err := base.Parse(reference)
		if err != nil {
			t.Fatalf("resolving %q against %s: %v", reference, document, err)
		}
		if !strings.HasPrefix(target.Path, "/channels/ch-a/programmes/") {
			t.Errorf("%s names %q, which resolves outside the programme prefix: %s", document, reference, target.Path)
		}
		return target.Path
	}
	fetch := func(path string) {
		if body, response := get(t, origin, path); response.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %s", path, response.Code, body)
		}
	}

	playlist := programmePath(recorded, "hls/v720.m3u8")
	body, response := get(t, origin, playlist)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", playlist, response.Code, body)
	}
	named := 0
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		for _, match := range uriAttribute.FindAllStringSubmatch(line, -1) {
			fetch(resolve(playlist, match[1]))
			named++
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			fetch(resolve(playlist, line))
			named++
		}
	}
	if named < 2 {
		t.Errorf("%s names %d URIs, want an init and a segment:\n%s", playlist, named, body)
	}

	manifest := programmePath(recorded, "dash/manifest.mpd")
	body, response = get(t, origin, manifest)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", manifest, response.Code, body)
	}
	templates := uriAttribute.FindAllStringSubmatch(string(body), -1)
	if len(templates) == 0 {
		t.Fatalf("%s names no SegmentTemplate:\n%s", manifest, body)
	}
	for _, match := range templates {
		reference := strings.NewReplacer("$RepresentationID$", "v720", "$Number$", decimal(firstSegment+1)).
			Replace(match[1])
		if strings.Contains(reference, "$") || !strings.Contains(reference, "v720") {
			continue // another representation's, or an addressing this test does not fill
		}
		fetch(resolve(manifest, reference))
	}
}

// TestTheProgrammeListIsCountedUnderItsOwnKind: the list is kind="programmes"
// with no protocol, and a programme's documents keep their manifest kind and
// protocol label, with no programme label (MON-12).
func TestTheProgrammeListIsCountedUnderItsOwnKind(t *testing.T) {
	metrics := monitor.NewMetrics()
	origin := programmeOrigin(t, metrics)
	at := "?nowMS=" + millis(viewAt)

	get(t, origin, "/channels/ch-a/programmes"+at)
	get(t, origin, programmePath(recorded, "hls/index.m3u8")+at)

	families, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	counted := map[string]float64{}
	for _, family := range families {
		if family.GetName() != "open_origin_delivery_requests_total" {
			continue
		}
		for _, series := range family.GetMetric() {
			labels := map[string]string{}
			for _, label := range series.GetLabel() {
				labels[label.GetName()] = label.GetValue()
			}
			counted[labels["kind"]+" "+labels["protocol"]+" "+labels["code"]] += series.GetCounter().GetValue()
		}
	}
	if want := map[string]float64{"programmes  200": 1, "manifest hls 200": 1}; !maps.Equal(counted, want) {
		t.Errorf("open_origin_delivery_requests_total by kind, protocol and code = %v, want %v", counted, want)
	}
}
