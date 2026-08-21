package output

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	_ "github.com/Eyevinn/fluxpackr/internal/dash" // registers the DASH renderer

	"github.com/Eyevinn/fluxpackr/internal/hls" // registers both HLS renderers
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The origin's whole claim is that it is a projection: given a store, a timeline
// and a view instant, it produces a channel's bytes with no channel running. So
// these tests never start one. They write into the store and the timeline the way a
// writer would, and then fetch — which is also how a view-role node serves
// (ADR-0013), and why the MPD below can be a golden with a frozen ?nowMS.

// originEpoch is the instant the fixture's Configuration opened, and a grid
// boundary.
var originEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// firstSegment is the grid position originEpoch names: floor(unix / d). It is
// spelled as arithmetic so moving the epoch cannot silently move the expectation.
var firstSegment = originEpoch.Unix() / 2

func TestTheManifestIsAGoldenAtAFrozenViewInstant(t *testing.T) {
	origin, _ := fixture(t)

	body, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+
		millis(originEpoch.Add(6*time.Second)))
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d: %s", response.Code, body)
	}
	if got, want := response.Header().Get("Content-Type"), "application/dash+xml"; got != want {
		t.Errorf("Content-Type = %q, want %q (OUT-1)", got, want)
	}

	testgolden.Assert(t, "manifest", body)
}

// TestTheSameInputRendersTheSameBytesEveryTime: api.ManifestInput.Inits is a map,
// so a renderer that emitted tracks in range order would produce different bytes on
// different runs of one input — the exact failure HA-4 forbids, and the one Go's
// randomized map order will find for you.
func TestTheSameInputRendersTheSameBytesEveryTime(t *testing.T) {
	origin, _ := fixture(t)
	path := "/channels/ch-a/dash/manifest.mpd?nowMS=" + millis(originEpoch.Add(6*time.Second))

	first, _ := get(t, origin, path)
	for range 32 {
		again, _ := get(t, origin, path)
		if string(again) != string(first) {
			t.Fatalf("two renders of one input differ:\n%s\n---\n%s", first, again)
		}
	}
}

// TestAnInitSegmentIsServedWithItsLength: an init is complete and immutable within a
// Configuration, which is what the configID in the path guarantees — so it goes out
// with a Content-Length and a cache lifetime that says so.
func TestAnInitSegmentIsServedWithItsLength(t *testing.T) {
	origin, written := fixture(t)

	body, response := get(t, origin, "/channels/ch-a/1/v720/init-1.mp4")
	if response.Code != http.StatusOK {
		t.Fatalf("GET init-1.mp4 = %d: %s", response.Code, body)
	}
	if got := response.Header().Get("Content-Length"); got == "" {
		t.Error("an init segment was served without a Content-Length")
	}
	if got := response.Header().Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("Cache-Control = %q, want it to say immutable", got)
	}

	stored, err := written.segments.ReadInit(
		api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}, 1)
	if err != nil {
		t.Fatalf("the fixture's init is not in the store: %v", err)
	}
	if string(body) != string(stored) {
		t.Error("the served init is not the stored one")
	}
}

// TestAMediaSegmentIsServedFromTheStore: the URL is the storage key, so serving one
// is a parse and a copy rather than a lookup.
func TestAMediaSegmentIsServedFromTheStore(t *testing.T) {
	origin, _ := fixture(t)

	body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(firstSegment)+".m4s")
	if response.Code != http.StatusOK {
		t.Fatalf("GET a media segment = %d: %s", response.Code, body)
	}
	if got, want := response.Header().Get("Content-Type"), "video/mp4"; got != want {
		t.Errorf("Content-Type = %q, want %q", got, want)
	}
	if string(body) != "first-segment-bytes" {
		t.Errorf("the served segment is %q", body)
	}
}

// TestAReadAtTheLiveEdgeBlocksAndThenReturnsGrowingBytes is OUT-7 through the HTTP
// surface: a segment that is still being appended to is not a 404 and not a short
// read, it is a response that keeps arriving. That is what makes chunked transfer of
// an in-progress segment possible without a poll loop (OUT-3).
func TestAReadAtTheLiveEdgeBlocksAndThenReturnsGrowingBytes(t *testing.T) {
	origin, written := fixture(t)

	// A segment that exists, has one chunk, and is not complete.
	live := firstSegment + 3
	session := written.session(t)
	if err := session.AppendChunk("v720", live, []byte("chunk-one")); err != nil {
		t.Fatalf("appending the first chunk: %v", err)
	}

	done := make(chan string, 1)
	go func() {
		body, _ := get(t, origin, "/channels/ch-a/1/v720/"+decimal(live)+".m4s")
		done <- string(body)
	}()

	// The reader is now blocked past the first chunk. Appending releases it; only
	// completing ends the response.
	if err := session.AppendChunk("v720", live, []byte("chunk-two")); err != nil {
		t.Fatalf("appending the second chunk: %v", err)
	}
	if err := session.CompleteSegment("v720", live); err != nil {
		t.Fatalf("completing the segment: %v", err)
	}

	select {
	case body := <-done:
		if body != "chunk-onechunk-two" {
			t.Errorf("the live-edge read returned %q, want both chunks", body)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a read at the live edge never returned after the segment completed")
	}
}

// TestAnAbsentSegmentIs404: a segment that was never written and one evicted past the
// window are the same answer to a client — 404, fall back (ADR-0012).
func TestAnAbsentSegmentIs404(t *testing.T) {
	origin, _ := fixture(t)

	for _, path := range []string{
		"/channels/ch-a/1/v720/1.m4s",
		"/channels/ch-a/1/nosuchtrack/" + decimal(firstSegment) + ".m4s",
		"/channels/ch-a/9/v720/" + decimal(firstSegment) + ".m4s",
		"/channels/ch-a/1/v720/init-7.mp4",
	} {
		if _, response := get(t, origin, path); response.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, response.Code)
		}
	}
}

// TestAChannelWithNoConfigurationHasNoManifest: from the read side, a channel that
// never opened a Configuration and a channel that does not exist are the same fact.
func TestAChannelWithNoConfigurationHasNoManifest(t *testing.T) {
	origin, _ := fixture(t)

	body, response := get(t, origin, "/channels/ch-nothing/dash/manifest.mpd?nowMS="+millis(originEpoch))
	if response.Code != http.StatusNotFound {
		t.Errorf("GET an unknown channel's manifest = %d, want 404: %s", response.Code, body)
	}
}

// TestAMalformedViewInstantIsRejected: ?nowMS exists so a manifest can be reproduced
// exactly, and a typo that quietly rendered live time instead would make precisely
// the tests it exists for flaky.
func TestAMalformedViewInstantIsRejected(t *testing.T) {
	origin, _ := fixture(t)

	body, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS=soon")
	if response.Code != http.StatusBadRequest {
		t.Errorf("GET with a malformed view instant = %d, want 400: %s", response.Code, body)
	}
	if !strings.Contains(string(body), "nowMS") {
		t.Errorf("the error does not name the parameter it rejected: %s", body)
	}
}

// TestTheWriterAndTheOriginRenderThroughOneFunction: there is exactly one
// implementation of a channel's bytes. The two differ only in where the events came
// from — the writer's own record, or the log — which is what makes byte equality
// between a live tail and a projection true by construction rather than checked
// (ARC-3, ARC-4).
func TestTheWriterAndTheOriginRenderThroughOneFunction(t *testing.T) {
	_, written := fixture(t)

	nowMS := originEpoch.Add(6 * time.Second).UnixMilli()
	fromWriter, contentType, err := written.writer.Manifest(api.ProtocolDASH, nowMS)
	if err != nil {
		t.Fatalf("the writer's Manifest: %v", err)
	}
	if got, want := contentType, "application/dash+xml"; got != want {
		t.Errorf("the writer's content type is %q, want %q", got, want)
	}

	// The window differs — the writer floors it at its own opening instant while
	// the origin reads the configured depth — so what is compared is the part that
	// must not differ: the grid, the tracks and the segment template.
	origin, _ := fixture(t)
	fromOrigin, _ := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+millis(originEpoch.Add(6*time.Second)))

	for _, fragment := range []string{
		`availabilityStartTime="1970-01-01T00:00:00Z"`,
		`timescale="240000"`,
		`duration="480000"`,
		`media="../1/v720/$Number$.m4s"`,
		`initialization="../1/a-main/init-1.mp4"`,
	} {
		if !strings.Contains(string(fromWriter), fragment) {
			t.Errorf("the writer's manifest does not carry %s", fragment)
		}
		if !strings.Contains(string(fromOrigin), fragment) {
			t.Errorf("the origin's manifest does not carry %s", fragment)
		}
	}
}

// TestAConfigurationOpensInTheStateItWasGivenAndRecordsEveryChangeAfter: the
// opening StateChange is part of the Configuration's first three rows, so a
// Configuration that opened thinner than it was declared has to say so there rather
// than by immediately contradicting itself. Everything after it is a transition, and
// a closed writer records none — a state change appended after the closing row would
// put a channel back in service in the log after it had stopped.
func TestAConfigurationOpensInTheStateItWasGivenAndRecordsEveryChangeAfter(t *testing.T) {
	_, written := fixture(t)

	// The fixture states no opening condition, so it opened LIVE.
	if got := states(t, written); len(got) != 1 || got[0] != monitor.ChannelLive {
		t.Fatalf("the log opens with states %v, want just %s", got, monitor.ChannelLive)
	}

	if err := written.writer.PublishState(monitor.ChannelDegraded); err != nil {
		t.Fatalf("PublishState: %v", err)
	}
	if got := states(t, written); len(got) != 2 || got[1] != monitor.ChannelDegraded {
		t.Errorf("the log holds states %v, want the degraded transition appended", got)
	}

	if err := written.writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := written.writer.PublishState(monitor.ChannelLive); err != nil {
		t.Errorf("PublishState after Close: %v", err)
	}

	got := states(t, written)
	if got[len(got)-1] != monitor.ChannelStopped {
		t.Errorf("the log ends in %s, want %s — a closed writer must not put a channel back in service",
			got[len(got)-1], monitor.ChannelStopped)
	}
}

// states lists the content conditions the log recorded, in order.
func states(t *testing.T, written writtenChannel) []api.ChannelState {
	t.Helper()

	all, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}

	var out []api.ChannelState
	for _, event := range all {
		if change, ok := event.(api.StateChange); ok {
			out = append(out, change.State)
		}
	}
	return out
}

// TestTheHLSDocumentsAreGoldensAtAFrozenViewInstant. Both documents go over the
// route rather than through the renderer directly, because what is being pinned
// here is the bridge: the same fixture is rendered inside internal/hls, so a diff
// in one file and not the other says which side moved.
func TestTheHLSDocumentsAreGoldensAtAFrozenViewInstant(t *testing.T) {
	origin, _ := fixture(t)
	nowMS := millis(originEpoch.Add(6 * time.Second))

	for name, path := range map[string]string{
		"index.m3u8": "/channels/ch-a/hls/index.m3u8?nowMS=" + nowMS,
		"v720.m3u8":  "/channels/ch-a/hls/v720.m3u8?nowMS=" + nowMS,
	} {
		body, response := get(t, origin, path)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, response.Code, body)
		}
		if got, want := response.Header().Get("Content-Type"), "application/vnd.apple.mpegurl"; got != want {
			t.Errorf("%s Content-Type = %q, want %q (OUT-1)", name, got, want)
		}
		testgolden.Assert(t, name, body)
	}
}

// TestAMediaPlaylistIsNarrowedToItsOwnTrack is the whole of the track selector as a
// property: api.ManifestInput has no track field, so "this document is about v720"
// exists only as a narrowed Inits — and if the narrowing were dropped, the playlist
// would still render, from whichever rendition the map iterated first.
func TestAMediaPlaylistIsNarrowedToItsOwnTrack(t *testing.T) {
	origin, _ := fixture(t)
	nowMS := millis(originEpoch.Add(6 * time.Second))

	video, _ := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+nowMS)
	audio, _ := get(t, origin, "/channels/ch-a/hls/a-main.m3u8?nowMS="+nowMS)

	for _, c := range []struct {
		track     string
		body      []byte
		neighbour string
	}{
		{track: "v720", body: video, neighbour: "a-main"},
		{track: "a-main", body: audio, neighbour: "v720"},
	} {
		if want := `#EXT-X-MAP:URI="../1/` + c.track + `/init-1.mp4"`; !strings.Contains(string(c.body), want) {
			t.Errorf("%s's playlist does not carry %s:\n%s", c.track, want, c.body)
		}
		if strings.Count(string(c.body), "#EXT-X-MAP:") != 1 {
			t.Errorf("%s's playlist carries more than one EXT-X-MAP:\n%s", c.track, c.body)
		}
		if strings.Contains(string(c.body), c.neighbour) {
			t.Errorf("%s's playlist mentions %s:\n%s", c.track, c.neighbour, c.body)
		}
		if got, want := strings.Count(string(c.body), "#EXTINF:"), 3; got != want {
			t.Errorf("%s's playlist lists %d segments, want the %d that were written:\n%s",
				c.track, got, want, c.body)
		}
	}
}

// TestEveryVariantTheLadderNamesIsFetchable: a multivariant playlist is a promise
// about URLs, and a variant nobody can fetch is the one failure a player reports as
// "the stream is broken" with nothing on this node to look at.
func TestEveryVariantTheLadderNamesIsFetchable(t *testing.T) {
	origin, _ := fixture(t)
	nowMS := millis(originEpoch.Add(6 * time.Second))

	ladder, _ := get(t, origin, "/channels/ch-a/hls/index.m3u8?nowMS="+nowMS)

	named := 0
	for _, line := range strings.Split(string(ladder), "\n") {
		uri := line
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			_, quoted, found := strings.Cut(line, `URI="`)
			if !found {
				t.Errorf("an EXT-X-MEDIA tag names no URI: %s", line)
				continue
			}
			uri, _, _ = strings.Cut(quoted, `"`)
		} else if strings.HasPrefix(line, "#") || line == "" {
			continue
		}

		named++
		path := "/channels/ch-a/hls/" + uri + "?nowMS=" + nowMS
		if body, response := get(t, origin, path); response.Code != http.StatusOK {
			t.Errorf("GET %s = %d: %s", path, response.Code, body)
		}
	}
	if named == 0 {
		t.Fatalf("the ladder names no playlists at all:\n%s", ladder)
	}
}

// TestAPlaylistForATrackTheConfigurationNeverCarriedIs404: from the read side, a
// track that was never declared and a channel that does not exist are the same
// fact, so they get the same answer. What must not happen is a 500 — a typo in a
// URL is not this node's fault, and a 500 puts it in the wrong alert.
func TestAPlaylistForATrackTheConfigurationNeverCarriedIs404(t *testing.T) {
	origin, _ := fixture(t)

	body, response := get(t, origin,
		"/channels/ch-a/hls/nosuchtrack.m3u8?nowMS="+millis(originEpoch.Add(6*time.Second)))
	if response.Code != http.StatusNotFound {
		t.Fatalf("GET an unknown track's playlist = %d, want 404: %s", response.Code, body)
	}
	if !strings.Contains(string(body), "track") {
		t.Errorf("the 404 body does not say what was missing: %s", body)
	}
}

// TestTheMediaPlaylistKeyIsTheOneInternalHLSRegistered. The route table names the
// registry key as a literal because this package must not import a renderer — the
// ErrNoRenderer branch is what lets a build ship without one — so the two spellings
// are held equal here instead, in the one place that can see both.
func TestTheMediaPlaylistKeyIsTheOneInternalHLSRegistered(t *testing.T) {
	if protocolHLSMedia != hls.ProtocolMedia {
		t.Errorf("the origin routes %q to a renderer registered as %q",
			protocolHLSMedia, hls.ProtocolMedia)
	}
}

// --- fixtures -------------------------------------------------------------

// writtenChannel is a channel's worth of state, written the way a real writer writes
// it: through the real writer, into the real store and the real timeline.
type writtenChannel struct {
	segments *store.Memory
	events   *timeline.InProcess
	writer   *Writer
}

// session opens a second write session on the fixture's channel, for the tests that
// need to append to a segment while a reader is blocked on it.
func (w writtenChannel) session(t *testing.T) api.SegmentWriteSession {
	t.Helper()
	session, err := w.segments.OpenWrite(t.Context(),
		api.WriteScope{Channel: "ch-a", ConfigID: 1, Term: 0})
	if err != nil {
		t.Fatalf("opening a second write session: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

// fixture writes one Configuration's worth of a channel and returns an origin over
// it. No channel runs: the origin depends on the store and the timeline and never on
// a live writer (ARC-3).
func fixture(t *testing.T) (*Origin, writtenChannel) {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:  "ch-a",
		ConfigID: 1,
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"a-main", "v720"},
		// These refs declare no bandwidth, which is deliberate: the golden below
		// therefore pins the undeclared path, where the renderer falls back to its
		// nominal figure. The declared path is goldened in internal/channel, where a
		// ChannelConfig is what the tracks come from.
		Inits: []Init{
			{
				Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets},
				Data: []byte("video-init-bytes"),
			},
			{
				Ref:  api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets},
				Data: []byte("audio-init-bytes"),
			},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
		Window:         60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	// Three completed segments, so a manifest has a window with something in it.
	for i := range int64(3) {
		for _, track := range []api.TrackID{"a-main", "v720"} {
			segment, beginErr := writer.BeginSegment(track, firstSegment+i)
			if beginErr != nil {
				t.Fatalf("BeginSegment: %v", beginErr)
			}
			body := "first-segment-bytes"
			if i > 0 {
				body = "later-segment-bytes"
			}
			if err := segment.Append([]byte(body)); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := segment.Complete(); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		}
	}

	origin, err := NewOrigin(OriginOptions{
		Store:    segments,
		Inits:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin, writtenChannel{segments: segments, events: events, writer: writer}
}

// videoParamSets and audioParamSets are a real AVC High profile parameter set pair
// and a real AAC-LC 48 kHz stereo AudioSpecificConfig. They are real bytes because a
// renderer derives a codec string, a resolution and a sampling rate from them, so a
// fake would only ever exercise the error path.
var (
	videoParamSets = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
				0x00, 0x00, 0x03, 0xe9, 0x00, 0x00, 0xbb, 0x80, 0xf1, 0x83, 0x19, 0x60,
			},
			{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
		},
	}
	audioParamSets = api.ParamSets{
		Codec:   api.CodecAAC,
		Records: [][]byte{{0x11, 0x90}},
	}
)

// get performs one request against the origin and returns the body and the
// recorder.
func get(t *testing.T, origin *Origin, path string) ([]byte, *httptest.ResponseRecorder) {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, path, nil)
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, request)

	body, err := io.ReadAll(response.Body)
	if err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading the response to %s: %v", path, err)
	}
	return body, response
}

func millis(at time.Time) string { return decimal(at.UnixMilli()) }

// decimal renders an int64 the one way these tests render one.
func decimal(v int64) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	negative := v < 0
	if negative {
		v = -v
	}
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	if negative {
		return "-" + string(digits)
	}
	return string(digits)
}
