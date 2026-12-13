package output

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/Eyevinn/open-origin/internal/dash" // registers both DASH renderers
	"github.com/Eyevinn/open-origin/internal/hls"  // registers both HLS renderers
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testroutes"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

// TestAnInitSegmentIsServedWithItsLength: an init is complete, so it goes out with a
// Content-Length — and with the manifests' own no-cache, because the configID in the
// path is unique within one process lifetime and not across a restart (#114).
func TestAnInitSegmentIsServedWithItsLength(t *testing.T) {
	origin, written := fixture(t)

	body, response := get(t, origin, "/channels/ch-a/1/v720/init-1.mp4")
	if response.Code != http.StatusOK {
		t.Fatalf("GET init-1.mp4 = %d: %s", response.Code, body)
	}
	if got := response.Header().Get("Content-Length"); got == "" {
		t.Error("an init segment was served without a Content-Length")
	}
	if got, want := response.Header().Get("Cache-Control"), "no-cache"; got != want {
		t.Errorf("Cache-Control = %q, want %q", got, want)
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
	case <-time.After(testsupport.WaitCap(t)):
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

// TestEveryDocumentIs404UntilItHasASegmentToList: for up to one segment after a
// channel's first Configuration opens, no document has anything a client can
// play (#322, #338): an empty <SegmentTimeline> is what dash.js loads and never
// recovers from, a $Number$ document then names a segment that 404s, and a live
// HLS playlist with no segment is one Safari fails with MEDIA_ERR_DECODE. A
// request that pins its view instant there is answered the nothing-listed 404
// at once, since waiting cannot change its answer; one that reads the clock is
// held instead (hold_test.go). From the first segment every document answers
// 200 and lists it.
func TestEveryDocumentIs404UntilItHasASegmentToList(t *testing.T) {
	origin, _ := fixture(t)
	before := millis(originEpoch.Add(time.Second))
	after := millis(originEpoch.Add(2 * time.Second))

	for path, lists := range map[string]string{
		"/dash/timeline.mpd": "<S ", "/dash/manifest.mpd": "<SegmentTemplate",
		"/hls/index.m3u8": "#EXT-X-STREAM-INF", "/hls/v720.m3u8": "#EXTINF", "/hls/a-main.m3u8": "#EXTINF",
	} {
		body, response := get(t, origin, "/channels/ch-a"+path+"?nowMS="+before)
		if response.Code != http.StatusNotFound || !strings.Contains(string(body), "nothing is complete yet") {
			t.Errorf("GET %s before the first segment completes = %d, want the nothing-listed 404:\n%s",
				path, response.Code, body)
		}
		body, response = get(t, origin, "/channels/ch-a"+path+"?nowMS="+after)
		if response.Code != http.StatusOK || !strings.Contains(string(body), lists) {
			t.Errorf("GET %s once the first segment is complete = %d, want 200 carrying %q:\n%s",
				path, response.Code, lists, body)
		}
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

// TestTheOriginIsTheSoleRenderPath: there is exactly one implementation of a
// channel's bytes — the origin's projection over the log (ARC-3, ARC-4). The
// writer's frozen Manifest verb declines rather than keeping a second assembly
// of the same document alive, so the two cannot disagree because only one
// exists.
func TestTheOriginIsTheSoleRenderPath(t *testing.T) {
	_, written := fixture(t)

	nowMS := originEpoch.Add(6 * time.Second).UnixMilli()
	if _, _, err := written.writer.Manifest(api.ProtocolDASH, nowMS); !errors.Is(err, api.ErrNoRenderer) {
		t.Fatalf("the writer's Manifest = %v, want %v", err, api.ErrNoRenderer)
	}

	origin, _ := fixture(t)
	fromOrigin, _ := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+millis(originEpoch.Add(6*time.Second)))

	for _, fragment := range []string{
		`availabilityStartTime="1970-01-01T00:00:00Z"`,
		`timescale="240000"`,
		`duration="480000"`,
		`media="../1/v720/$Number$.m4s"`,
		`initialization="../1/a-main/init-1.mp4"`,
	} {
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

// TestRecordMissingAppendsToTheTimelineAndStopsAfterClose: the deadline
// backstop's one write path onto the log, and the same close discipline every
// other append on this writer already has — a closed writer must not put a
// new row behind a Configuration the log already says ended.
func TestRecordMissingAppendsToTheTimelineAndStopsAfterClose(t *testing.T) {
	_, written := fixture(t)

	detected := originEpoch.Add(6 * time.Second)
	if err := written.writer.RecordMissing(api.SegmentsMissing{
		ConfigID: 1,
		Track:    "v720",
		From:     firstSegment + 3,
		To:       firstSegment + 4,
		Detected: detected,
	}); err != nil {
		t.Fatalf("RecordMissing: %v", err)
	}

	all, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	found := false
	for _, event := range all {
		missing, ok := event.(api.SegmentsMissing)
		if !ok {
			continue
		}
		found = true
		if missing.Track != "v720" || missing.From != firstSegment+3 || missing.To != firstSegment+4 {
			t.Errorf("the recorded span is %+v, want {Track: v720, From: %d, To: %d}",
				missing, firstSegment+3, firstSegment+4)
		}
		if !missing.Detected.Equal(detected) {
			t.Errorf("Detected = %s, want %s", missing.Detected, detected)
		}
	}
	if !found {
		t.Fatal("no SegmentsMissing event reached the timeline")
	}

	if err := written.writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := written.writer.RecordMissing(api.SegmentsMissing{
		ConfigID: 1, Track: "v720", From: firstSegment + 4, To: firstSegment + 5, Detected: detected,
	}); err != nil {
		t.Errorf("RecordMissing after Close: %v", err)
	}

	after, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel after Close: %v", err)
	}
	for _, event := range after {
		if missing, ok := event.(api.SegmentsMissing); ok && missing.From == firstSegment+4 {
			t.Error("a closed writer recorded a span behind a Configuration the log already says ended")
		}
	}
}

// TestRecordConcealedAppendsToTheTimelineAndStopsAfterClose: GEN-8's one write
// path onto the log, under the close discipline every other append here has.
//
// The row it puts there is the one thing this writer appends that no renderer
// ever reads back — a short position is legal in both manifest views — so it is
// asserted through the log itself rather than through a document, which is the
// only place it can be seen.
func TestRecordConcealedAppendsToTheTimelineAndStopsAfterClose(t *testing.T) {
	_, written := fixture(t)

	at := originEpoch.Add(6 * time.Second)
	if err := written.writer.RecordConcealed(api.SegmentConcealed{
		ConfigID:  1,
		Track:     "v720",
		Position:  firstSegment + 3,
		Policy:    api.ConcealSplice,
		Shortfall: 800 * time.Millisecond,
		Concealed: at,
	}); err != nil {
		t.Fatalf("RecordConcealed: %v", err)
	}

	all, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	found := false
	for _, event := range all {
		concealed, ok := event.(api.SegmentConcealed)
		if !ok {
			continue
		}
		found = true
		if concealed.Track != "v720" || concealed.Position != firstSegment+3 {
			t.Errorf("the recorded position is %+v, want {Track: v720, Position: %d}",
				concealed, firstSegment+3)
		}
		if concealed.Policy != api.ConcealSplice || concealed.Shortfall != 800*time.Millisecond {
			t.Errorf("the recorded answer is %q over %v, want %q over 800ms",
				concealed.Policy, concealed.Shortfall, api.ConcealSplice)
		}
		if !concealed.Concealed.Equal(at) {
			t.Errorf("Concealed = %s, want %s", concealed.Concealed, at)
		}
	}
	if !found {
		t.Fatal("no SegmentConcealed event reached the timeline")
	}

	if err := written.writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := written.writer.RecordConcealed(api.SegmentConcealed{
		ConfigID: 1, Track: "v720", Position: firstSegment + 4, Policy: api.ConcealShort, Concealed: at,
	}); err != nil {
		t.Errorf("RecordConcealed after Close: %v", err)
	}

	after, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel after Close: %v", err)
	}
	for _, event := range after {
		if concealed, ok := event.(api.SegmentConcealed); ok && concealed.Position == firstSegment+4 {
			t.Error("a closed writer recorded a position behind a Configuration the log already says ended")
		}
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

// The packaged-through watermark, end to end. internal/hls and internal/dash pin
// the rule against a hand-built api.ManifestInput; these two pin the wiring, which
// is the half that can be complete and still deliver nothing — the fixture wrote
// its three segments right up to the predictive edge, so every golden above is
// blind to whether the watermark reaches the renderer at all.

// TestAStalledTrackIsNotAdvertisedPastWhatItProduced is the head-of-outage defect
// on the path that serves clients. The fixture stops producing at
// firstSegment+2 and the view instant is four seconds past it, so the predictive
// window would list two positions no writer ever opened — the bare 404 hls.js
// escalates to fatal on a rendition with no alternate.
func TestAStalledTrackIsNotAdvertisedPastWhatItProduced(t *testing.T) {
	origin, _ := fixture(t)

	// Ten seconds in: positions firstSegment..firstSegment+4 have all had their
	// nominal ends pass, and only the first three were written.
	body, response := get(t, origin,
		"/channels/ch-a/hls/v720.m3u8?nowMS="+millis(originEpoch.Add(10*time.Second)))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}

	playlist := string(body)
	if got, want := strings.Count(playlist, "#EXTINF:"), 3; got != want {
		t.Fatalf("the playlist lists %d segments, want the %d that were written:\n%s",
			got, want, playlist)
	}
	for _, unwritten := range []int64{firstSegment + 3, firstSegment + 4} {
		uri := fmt.Sprintf("/1/v720/%d.m4s", unwritten)
		if strings.Contains(playlist, uri) {
			t.Errorf("%s is advertised and was never written:\n%s", uri, playlist)
		}
		// The other half of the claim: it really would 404, so listing it is
		// not merely untidy.
		_, segment := get(t, origin, "/channels/ch-a"+uri)
		if segment.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 — the fixture does not reproduce a stall", uri, segment.Code)
		}
	}
}

// TestAConfigurationThatHasProducedNothingAdvertisesNoneOfItsOwnPositions is
// the case that actually froze hls.js in Phase 4's item 2, and it is now two
// claims rather than one.
//
// A reconfiguration mints a ConfigID whose positions run from its anchor, and
// the predictive window starts listing them as their nominal ends pass — so an
// encoder that dies across the boundary would leave a whole window advertised
// before anything had written a byte into the new namespace, and long before any
// deadline could fire. The watermark is what covers it: a writer states the
// position before its first from the moment it opens, so absence of a watermark
// never has to stand in for "nothing yet". That half is unchanged.
//
// What changed is the other half. This used to assert that the whole document
// was empty, because the playlist was clipped to the Configuration in force — and
// an empty level is what hls.js escalates to networkError/levelEmptyError with
// fatal=true on a rendition with no alternate, measured at 1 of 3 reconfiguration
// boundaries (24-manual-verification-dash-periods.md). Empty was honest about the
// new Configuration and wrong about the channel: the previous Configuration's
// tail is still inside the window and the origin still serves it. So the new
// Configuration advertises none of its own positions, and the document is not
// empty.
func TestAConfigurationThatHasProducedNothingAdvertisesNoneOfItsOwnPositions(t *testing.T) {
	origin, written := fixture(t)

	// A second Configuration on the same channel, opened and then silent.
	reconfigured, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    2,
		Store:       written.segments,
		Timeline:    written.events,
		Checkpoints: written.events,
		Clock:       timing.NewScriptedClock(originEpoch.Add(6 * time.Second)),
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"v720"},
		Inits: []Init{
			{
				Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets},
				Data: []byte("video-init-bytes"),
			},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch.Add(6 * time.Second)},
	})
	if err != nil {
		t.Fatalf("NewWriter for the second Configuration: %v", err)
	}
	t.Cleanup(func() { _ = reconfigured.Close() })

	body, response := get(t, origin,
		"/channels/ch-a/hls/v720.m3u8?nowMS="+millis(originEpoch.Add(14*time.Second)))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}
	playlist := string(body)

	// Not one position of the silent Configuration, which is the watermark
	// doing its job — eight seconds past the boundary the predictive edge is
	// four positions above the handover and every one of them would 404.
	if strings.Contains(playlist, "../2/v720/") {
		t.Errorf("a Configuration that has produced nothing advertised its own positions:\n%s", playlist)
	}

	// And the document is not empty: the previous Configuration's tail is still
	// inside the window, addressed under its own configID and its own init.
	listed := listedSegments(playlist)
	if len(listed) == 0 {
		t.Fatalf("the window straddling a reconfiguration is empty, which is the level hls.js "+
			"escalates to a fatal error on a rendition with no alternate:\n%s", playlist)
	}
	for _, seg := range listed {
		uri := fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", seg)
		if _, segment := get(t, origin, uri); segment.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200 — the tail is listed and does not serve", uri, segment.Code)
		}
	}
	if !strings.Contains(playlist, `#EXT-X-MAP:URI="../1/v720/init-1.mp4"`) {
		t.Errorf("the tail is listed under an init that is not its own:\n%s", playlist)
	}
	// Still a live playlist rather than an error: a client reloads it.
	if strings.Contains(playlist, "#EXT-X-ENDLIST") {
		t.Errorf("a live playlist was closed:\n%s", playlist)
	}
}

// TestARefusalDoesNotCarryTheWatermarkPastItself bounds the isolated-refusal gap
// the watermark deliberately does not close.
//
// A segment that begins and is then refused by the archive is inside the watermark
// — BeginSegment advanced it, and nothing retracts it — so that one position is
// still listed bare until the deadline backstop marks it. That is the known gap
// recorded in 17-manual-verification-players-phase-4.md, one segment wide, and
// closing it means `abandon` recording a span, which is its own commit.
//
// What must hold is that the refusal does not carry the watermark any *further*.
// Everything after a refused position is still clamped, so the failure shape is one
// bare segment rather than every position until real recovery — which is exactly
// the difference 7101994 drew at the other end of an outage.
func TestARefusalDoesNotCarryTheWatermarkPastItself(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	refused := firstSegment + 1
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       refusingStore{SegmentStore: segments, refuse: refused},
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(originEpoch),
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"v720"},
		Inits: []Init{{
			Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets},
			Data: []byte("video-init-bytes"),
		}},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for _, seg := range []int64{firstSegment, refused} {
		segment, beginErr := writer.BeginSegment("v720", seg)
		if beginErr != nil {
			t.Fatalf("BeginSegment(%d): %v", seg, beginErr)
		}
		if err := segment.Append([]byte("bytes")); err != nil {
			t.Fatalf("Append(%d): %v", seg, err)
		}
		completeErr := segment.Complete()
		if seg == refused && !errors.Is(completeErr, api.ErrUnwritable) {
			t.Fatalf("the double did not refuse segment %d: %v", seg, completeErr)
		}
		if seg != refused && completeErr != nil {
			t.Fatalf("Complete(%d): %v", seg, completeErr)
		}
	}

	// The refused position is the watermark: the known one-segment gap.
	if got, want := events.PackagedThrough("ch-a", 1)["v720"], refused; got != want {
		t.Fatalf("the watermark is %d, want %d", got, want)
	}

	// And the bound that matters — a later view lists through the refused
	// position and no further, so the outage is one bare segment and not an
	// open-ended run of them.
	origin, err := NewOrigin(OriginOptions{
		Store: segments, Timeline: events,
		Clock:  timing.NewScriptedClock(originEpoch),
		Window: func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	body, response := get(t, origin,
		"/channels/ch-a/hls/v720.m3u8?nowMS="+millis(originEpoch.Add(12*time.Second)))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}
	playlist := string(body)
	if got, want := strings.Count(playlist, "#EXTINF:"), 2; got != want {
		t.Errorf("the playlist lists %d segments, want %d — the refusal carried the watermark past itself:\n%s",
			got, want, playlist)
	}
	for _, beyond := range []int64{refused + 1, refused + 2, refused + 3} {
		uri := fmt.Sprintf("../1/v720/%d.m4s", beyond)
		if strings.Contains(playlist, uri) {
			t.Errorf("%s is advertised past the refusal:\n%s", uri, playlist)
		}
	}
}

// TestABegunSegmentWithNoBytesIsNotInTheWatermark is the mistake a live run found
// after the unit tests were green, and it is worth a test because it turned the
// watermark into the very thing it exists to prevent.
//
// BeginSegment creates nothing. The store's segment comes into existence on the
// first AppendChunk, so a watermark advanced at BeginSegment advertised a position
// that 404s for as long as the packager took to fill a chunk — half a second at
// the default chunkDuration, in *healthy* operation, on every segment.
func TestABegunSegmentWithNoBytesIsNotInTheWatermark(t *testing.T) {
	_, written := fixture(t)

	begun := firstSegment + 3
	if _, err := written.writer.BeginSegment("v720", begun); err != nil {
		t.Fatalf("BeginSegment: %v", err)
	}

	if got := written.events.PackagedThrough("ch-a", 1)["v720"]; got >= begun {
		t.Errorf("the watermark is %d, which covers segment %d — begun, but holding no bytes yet",
			got, begun)
	}
}

// refusingStore is store.Memory with one segment the archive will not take. It
// embeds the real seam and delegates everything else, so the refusal is the only
// difference between this and the real write path.
type refusingStore struct {
	api.SegmentStore
	refuse int64
}

func (s refusingStore) OpenWrite(
	ctx context.Context, scope api.WriteScope,
) (api.SegmentWriteSession, error) {
	session, err := s.SegmentStore.OpenWrite(ctx, scope)
	if err != nil {
		return nil, err
	}
	return refusingSession{SegmentWriteSession: session, refuse: s.refuse}, nil
}

type refusingSession struct {
	api.SegmentWriteSession
	refuse int64
}

func (s refusingSession) CompleteSegment(track api.TrackID, seg int64) error {
	if seg == s.refuse {
		return fmt.Errorf("store: %s segment %d is not writable here: %w",
			track, seg, api.ErrUnwritable)
	}
	return s.SegmentWriteSession.CompleteSegment(track, seg)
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

// TestTheTimelineKeyIsTheOneInternalDASHRegistered is protocolDASHTimeline's
// version of the check above.
func TestTheTimelineKeyIsTheOneInternalDASHRegistered(t *testing.T) {
	if protocolDASHTimeline != dash.ProtocolTimeline {
		t.Errorf("the origin routes %q to a renderer registered as %q",
			protocolDASHTimeline, dash.ProtocolTimeline)
	}
}

// TestBothDASHModesAreAlwaysServed: $Number$ and SegmentTimeline describe one
// packaging, at distinct URLs, so a conformance tool — or a player that trusts
// arithmetic over one that does not — can fetch either from the one channel
// this fixture writes.
func TestBothDASHModesAreAlwaysServed(t *testing.T) {
	origin, _ := fixture(t)
	nowMS := millis(originEpoch.Add(6 * time.Second))

	number, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS)
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d: %s", response.Code, number)
	}

	timeline, response := get(t, origin, "/channels/ch-a/dash/timeline.mpd?nowMS="+nowMS)
	if response.Code != http.StatusOK {
		t.Fatalf("GET timeline.mpd = %d: %s", response.Code, timeline)
	}
	if got, want := response.Header().Get("Content-Type"), "application/dash+xml"; got != want {
		t.Errorf("Content-Type = %q, want %q (OUT-1)", got, want)
	}
	if !strings.Contains(string(timeline), "<SegmentTimeline>") {
		t.Errorf("timeline.mpd does not carry a SegmentTimeline:\n%s", timeline)
	}
	if strings.Contains(string(number), "<SegmentTimeline>") {
		t.Errorf("manifest.mpd unexpectedly carries a SegmentTimeline:\n%s", number)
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

// TestAnOriginWithNoWindowLookupIsRefused is #2675: the window is the
// configuration's, and an origin that restated the schema's default for every
// channel would list a channel with a shorter window back past what the store
// keeps, which is #665's defect by another road.
func TestAnOriginWithNoWindowLookupIsRefused(t *testing.T) {
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	_, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
	})
	if err == nil || !strings.Contains(err.Error(), "a window lookup") {
		t.Errorf("an origin with no window lookup: got %v, want the refusal naming the window lookup", err)
	}
}

// TestAChannelTheConfigurationNoLongerDeclaresHasNoManifests (#665): after a
// reapply removes a channel its log rows remain and its last Configuration still
// projects, but the store ages its namespaces on the window it ran with. The
// origin once listed it back by a default window, offering segments and inits the
// store had released. A channel the window lookup does not declare now has no
// manifest, the same 404 as a channel with no Configuration in force.
func TestAChannelTheConfigurationNoLongerDeclaresHasNoManifests(t *testing.T) {
	declared, written := fixture(t)
	removed, err := NewOrigin(OriginOptions{
		Store:    written.segments,
		Timeline: written.events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return 0 },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	at := "?nowMS=" + millis(originEpoch.Add(6*time.Second))
	for _, document := range []string{"dash/manifest.mpd", "dash/timeline.mpd", "hls/index.m3u8", "hls/v720.m3u8"} {
		path := "/channels/ch-a/" + document + at
		if body, response := get(t, declared, path); response.Code != http.StatusOK {
			t.Fatalf("declared: GET %s = %d, want 200 — the fixture lists this document:\n%s", path, response.Code, body)
		}
		body, response := get(t, removed, path)
		if response.Code != http.StatusNotFound {
			t.Errorf("undeclared: GET %s = %d, want 404:\n%s", path, response.Code, body)
		}
		if got := response.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("undeclared: GET %s Cache-Control = %q, want no-store", path, got)
		}
	}
}

// fixture writes one Configuration's worth of a channel and returns an origin over
// it. No channel runs: the origin depends on the store and the timeline and never on
// a live writer (ARC-3). Its run states the default chunkDuration, as every
// production run states its own.
func fixture(t *testing.T) (*Origin, writtenChannel) {
	t.Helper()
	return chunkedFixture(t, defaultChunk)
}

// defaultChunk is the schema's default chunkDuration (channel.cue).
const defaultChunk = 500 * time.Millisecond

// chunkedFixture is fixture with its run stating chunk as its cadence.
func chunkedFixture(t *testing.T, chunk time.Duration) (*Origin, writtenChannel) {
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
		Clock:       timing.NewScriptedClock(originEpoch),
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
		ChunkDuration:  chunk,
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
//
// "Real" is now literally true of the SPS, which it was not before PKG-13's
// colour reader. It carried two hand-patched bytes in its VUI — a
// num_units_in_tick and a time_scale written over the emulation prevention that
// follows the aspect ratio, and the record two bytes shorter for it — and the
// truncation was invisible because mp4ff's AVC parser stops at the aspect ratio
// unless a caller asks for the whole VUI. Reading the colour asks for all of it,
// and every DASH render off this fixture became a 500. The bytes below are
// x264's own, byte-identical through the patch point:
//
//	ffmpeg -f lavfi -i "testsrc2=size=480x270:rate=25" -frames:v 1 \
//	  -c:v libx264 -profile:v high -level 3.1 -f h264 -
//
// internal/dash carried the same patched copy and is corrected the same way.
var (
	videoParamSets = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
				0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
				0x19, 0x60,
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

// TestATimeAddressedSegmentIsTheSameBytesAsTheNumberAddressedOne is the
// invariant the $Time$ alias exists to keep: two addresses, one segment.
//
// dash/timeline.mpd addresses by $Time$ because $Number$ under a SegmentTimeline
// needs a client to read S@n and dash.js does not, so the timeline document was
// unplayable by the reference DASH client. The alias is only sound if it cannot
// disagree with the number route about a segment's bytes — hence a byte
// comparison rather than a status check.
func TestATimeAddressedSegmentIsTheSameBytesAsTheNumberAddressedOne(t *testing.T) {
	origin, _ := fixture(t)

	// The address the timeline's $Time$ template produces: the grid position
	// times d, in the grid's own timescale.
	const d = 2 * timing.VideoTimescale
	at := firstSegment * d

	byTime, timeResponse := get(t, origin, "/channels/ch-a/1/v720/time/"+decimal(at)+".m4s")
	if timeResponse.Code != http.StatusOK {
		t.Fatalf("GET a time-addressed segment = %d: %s", timeResponse.Code, byTime)
	}
	byNumber, numberResponse := get(t, origin, "/channels/ch-a/1/v720/"+decimal(firstSegment)+".m4s")
	if numberResponse.Code != http.StatusOK {
		t.Fatalf("GET the same segment by number = %d: %s", numberResponse.Code, byNumber)
	}

	if string(byTime) != string(byNumber) {
		t.Errorf("the two addresses for segment %d serve different bytes:\nby time:   %q\nby number: %q",
			firstSegment, byTime, byNumber)
	}
	if got, want := timeResponse.Header().Get("Content-Type"), "video/mp4"; got != want {
		t.Errorf("the time-addressed Content-Type is %q, want %q", got, want)
	}
}

// TestATimeThatIsNotASegmentBoundaryIsNotFound: rounding would serve a client
// bytes for an instant it did not ask for, and a client that computed an address
// wrongly is better told so. Every real $Time$ value is a multiple of d, because
// every segment starts at N·d on the grid.
func TestATimeThatIsNotASegmentBoundaryIsNotFound(t *testing.T) {
	origin, _ := fixture(t)

	const d = 2 * timing.VideoTimescale
	for _, tc := range []struct {
		name string
		path string
		want int
	}{
		{"a time inside a segment", "/channels/ch-a/1/v720/time/" + decimal(firstSegment*d+1) + ".m4s",
			http.StatusNotFound},
		{"a negative time", "/channels/ch-a/1/v720/time/-480000.m4s", http.StatusBadRequest},
		{"a time that is not a number", "/channels/ch-a/1/v720/time/soon.m4s", http.StatusBadRequest},
		{"a boundary in a track that does not exist", "/channels/ch-a/1/nope/time/" + decimal(firstSegment*d) + ".m4s",
			http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, response := get(t, origin, tc.path)
			if response.Code != tc.want {
				t.Errorf("GET %s = %d, want %d: %s", tc.path, response.Code, tc.want, body)
			}
		})
	}
}

// thumbsTrack is v720's thumbnail track, named by the rule internal/iframe
// owns.
var thumbsTrack = api.TrackID("v720" + iframe.ThumbnailSuffix)

// sheetChannel is a channel whose v720 track has a thumbnail track beside it,
// written the way #481's stage writes one: an init with no bytes, and each
// sheet s stored once under its last tile's grid position s·3k+2k.
type sheetChannel struct {
	origin   *Origin
	segments *store.Memory
	events   *timeline.InProcess
	metrics  *monitor.Metrics
	// through is one past the last grid position written.
	through int64
	// span is 3k, the positions one sheet covers, and k the tile spacing.
	span, k int64
	// sheets are the sheet numbers written, oldest first.
	sheets []int64
}

// sheetFixture writes sheets·3k grid positions of v720 on a grid of d, with a
// sheet every 3k of them. Its k is timing.ThumbnailCadence's, the one #481's
// stage writes by, so the origin is asserted to read by the same k and not by
// a copy of O2. A non-zero window bounds the store's ring. Each of extra is a
// track beside v720, on v720's init, written at every position as v720 is.
func sheetFixture(t *testing.T, d time.Duration, sheets int64, window time.Duration, extra ...api.TrackID) sheetChannel {
	t.Helper()

	options := store.Options{}
	if window > 0 {
		options.Retention = func(api.ChannelID) store.Retention {
			return store.Retention{Window: window, SegmentDuration: d}
		}
	}
	segments := store.NewMemory(options)
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	grid := api.GridConfig{
		SegmentDuration:   timing.TicksIn(d, timing.VideoTimescale),
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       segments,
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(originEpoch),
		Grid:        grid,
		Tracks:      append([]api.TrackID{"v720", thumbsTrack}, extra...),
		Inits: append([]Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("video-init-bytes")},
			{Ref: api.InitRef{Track: thumbsTrack, Version: 1, ParamSets: videoParamSets}},
		}, extraInits(extra)...),
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	write := func(track api.TrackID, seg int64, body []byte) {
		segment, beginErr := writer.BeginSegment(track, seg)
		if beginErr != nil {
			t.Fatalf("BeginSegment(%s, %d): %v", track, seg, beginErr)
		}
		if err := segment.Append(body); err != nil {
			t.Fatalf("Append(%s, %d): %v", track, seg, err)
		}
		if err := segment.Complete(); err != nil {
			t.Fatalf("Complete(%s, %d): %v", track, seg, err)
		}
	}
	k := timing.ThumbnailCadence(grid)
	channel := sheetChannel{segments: segments, events: events, span: preview.SheetTiles * k, k: k}
	first := timing.SegmentAt(grid, originEpoch)
	for seg := first; seg < first+sheets*channel.span; seg++ {
		for _, track := range append([]api.TrackID{"v720"}, extra...) {
			write(track, seg, []byte(fmt.Sprintf("segment-%d-bytes", seg)))
		}
		if sheet := seg / channel.span; seg == timing.SheetPosition(grid, sheet) {
			write(thumbsTrack, seg, sheetBytes(sheet))
			channel.sheets = append(channel.sheets, sheet)
		}
	}
	channel.through = first + sheets*channel.span
	if len(channel.sheets) < 2 {
		t.Fatalf("the fixture wrote %d sheets; every test here needs two", len(channel.sheets))
	}

	channel.metrics = monitor.NewMetrics()
	channel.origin, err = NewOrigin(OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return max(window, 60*time.Second) },
		Metrics:  channel.metrics,
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return channel
}

// extraInits is an init on v720's parameter sets for each track.
func extraInits(tracks []api.TrackID) []Init {
	inits := make([]Init, 0, len(tracks))
	for _, track := range tracks {
		inits = append(inits, Init{
			Ref:  api.InitRef{Track: track, Version: 1, ParamSets: videoParamSets},
			Data: []byte(string(track) + "-init-bytes"),
		})
	}
	return inits
}

// sheetBytes is what the fixture stores as sheet s: a JPEG's SOI marker and
// bytes no text path would carry unchanged, so a served copy that was
// re-encoded on the way out does not compare equal.
func sheetBytes(sheet int64) []byte {
	return append([]byte{0xff, 0xd8, 0xff, 0x00, 0x80}, decimal(sheet)...)
}

// TestEveryListedSheetIsTheOneStoredUnderItsKey is the sheet key stated once
// and read three ways (#481): the fixture writes each sheet under
// timing.SheetPosition, as the stage does, and on every grid of the probe both
// DASH documents and the HLS image playlist list exactly the sheets written,
// each of which the origin serves as the bytes stored for that number. A
// renderer or the origin with its own copy of s·3k+2k that drifted from the
// writer's lists a sheet the origin 404s, or serves another sheet's bytes.
func TestEveryListedSheetIsTheOneStoredUnderItsKey(t *testing.T) {
	const sheets = 5
	for _, ms := range []int64{960, 1000, 1600, 1920, 2000, 2500, 3000, 3200, 3840, 4000, 5000, 6000,
		7000, 10000, 15000, 20000, 30000} {
		d := time.Duration(ms) * time.Millisecond
		t.Run(d.String(), func(t *testing.T) {
			grid := api.GridConfig{SegmentDuration: timing.TicksIn(d, timing.VideoTimescale), Timescale: timing.VideoTimescale}
			positions := sheets*preview.SheetTiles*timing.ThumbnailCadence(grid) + 2
			channel := sheetFixture(t, d, sheets, time.Duration(positions)*d)
			origin, err := NewOrigin(OriginOptions{
				Store:    channel.segments,
				Timeline: channel.events,
				Clock:    timing.NewScriptedClock(originEpoch.Add(time.Duration(positions) * d)),
				Window:   func(api.ChannelID) time.Duration { return time.Duration(positions) * d },
				Metrics:  monitor.NewMetrics(),
			})
			if err != nil {
				t.Fatalf("NewOrigin: %v", err)
			}

			listed := map[string][]int64{
				"dash/timeline.mpd": listedDASHSheets(t, origin, "/channels/ch-a/dash/timeline.mpd", channel.sheets),
				"dash/manifest.mpd": listedDASHSheets(t, origin, "/channels/ch-a/dash/manifest.mpd", channel.sheets),
				"hls image playlist": listedHLSSheets(t, origin,
					"/channels/ch-a/hls/"+string(thumbsTrack)+".m3u8"),
			}
			for document, numbers := range listed {
				if !slices.Equal(numbers, channel.sheets) {
					t.Errorf("%s lists sheets %v, want the %v written (k=%d)", document, numbers, channel.sheets, channel.k)
				}
				for _, sheet := range numbers {
					path := "/channels/ch-a/1/" + string(thumbsTrack) + "/" + decimal(sheet) + ".jpg"
					if body, response := get(t, origin, path); response.Code != http.StatusOK || !bytes.Equal(body, sheetBytes(sheet)) {
						t.Errorf("%s lists sheet %d: GET %s = %d %q, want 200 %q", document, sheet, path,
							response.Code, body, sheetBytes(sheet))
					}
				}
			}
		})
	}
}

// TestAViewNodeRendersTheSameThumbnailDocuments is HA-4 for the image track
// (#1006): a leader's origin — the channel's window looked up, its slate
// source, its metrics — and a channel-less one given only the store, the log
// and the same view instant answer every document that lists the thumbnail
// track with the same bytes. ARC-3 makes a document a function of
// ManifestInput, so nothing a node holds about the channel may reach the image
// AdaptationSet or the image playlist. The sheets themselves are not compared:
// they are leader-generated and may differ between nodes (ADR-0010), which is
// why both origins here read one store.
func TestAViewNodeRendersTheSameThumbnailDocuments(t *testing.T) {
	const d = 2 * time.Second
	const sheets = 3
	channel := sheetFixture(t, d, sheets, 0)
	at := originEpoch.Add(time.Duration(sheets*channel.span) * d)

	// The leader's slate source is a real generator, as channelSlate hands a
	// production leader: a nil one is what a node that regenerates nothing has,
	// which is the view's side of the comparison, not the leader's.
	generator := slate.New(slate.Options{})
	leader, err := NewOrigin(OriginOptions{
		Store:    channel.segments,
		Timeline: channel.events,
		Clock:    timing.NewScriptedClock(at),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) SlateSource {
			return SlateSource{Generator: generator, Chunk: time.Second}
		},
		Metrics: monitor.NewMetrics(),
	})
	if err != nil {
		t.Fatalf("NewOrigin(leader): %v", err)
	}
	view, err := NewOrigin(OriginOptions{
		Store:    channel.segments,
		Timeline: channel.events,
		Clock:    timing.NewScriptedClock(at),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin(view): %v", err)
	}

	for _, path := range []string{
		"/channels/ch-a/dash/manifest.mpd",
		"/channels/ch-a/dash/timeline.mpd",
		"/channels/ch-a/hls/index.m3u8",
		"/channels/ch-a/hls/" + string(thumbsTrack) + ".m3u8",
	} {
		want, response := get(t, leader, path)
		if response.Code != http.StatusOK {
			t.Fatalf("leader GET %s = %d: %s", path, response.Code, want)
		}
		if !bytes.Contains(want, []byte(thumbsTrack)) {
			t.Fatalf("the leader's %s does not name %s, so this test asserts nothing about it:\n%s",
				path, thumbsTrack, want)
		}
		got, response := get(t, view, path)
		if response.Code != http.StatusOK || !bytes.Equal(got, want) {
			t.Errorf("view GET %s = %d, not the leader's bytes\nleader:\n%s\nview:\n%s",
				path, response.Code, want, got)
		}
	}
	if listed := listedHLSSheets(t, view, "/channels/ch-a/hls/"+string(thumbsTrack)+".m3u8"); len(listed) == 0 {
		t.Errorf("the view's image playlist lists no sheet of the %v written", channel.sheets)
	}
}

// listedDASHSheets is the sheet numbers a DASH document's image Representation
// addresses. A flat @duration template addresses every number from its
// @startNumber on, so of those it is the ones written.
func listedDASHSheets(t *testing.T, origin *Origin, path string, written []int64) []int64 {
	t.Helper()
	body, response := get(t, origin, path)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, response.Code, body)
	}
	document, err := mpd.ReadFromString(string(body))
	if err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	var numbers []int64
	for _, period := range document.Periods {
		for _, set := range period.AdaptationSets {
			if set.ContentType != "image" {
				continue
			}
			template := set.Representations[0].SegmentTemplate
			start := int64(*template.StartNumber)
			if template.SegmentTimeline == nil {
				for _, sheet := range written {
					if sheet >= start {
						numbers = append(numbers, sheet)
					}
				}
				continue
			}
			for _, s := range template.SegmentTimeline.S {
				for range s.R + 1 {
					numbers = append(numbers, start)
					start++
				}
			}
		}
	}
	return numbers
}

// listedHLSSheets is the sheet numbers an HLS image playlist lists.
func listedHLSSheets(t *testing.T, origin *Origin, path string) []int64 {
	t.Helper()
	body, response := get(t, origin, path)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, response.Code, body)
	}
	var numbers []int64
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		if !strings.HasSuffix(line, ".jpg") {
			continue
		}
		name := line[strings.LastIndex(line, "/")+1 : len(line)-len(".jpg")]
		var sheet int64
		if _, err := fmt.Sscan(name, &sheet); err != nil {
			t.Fatalf("%s lists %q, which names no sheet number", path, line)
		}
		numbers = append(numbers, sheet)
	}
	return numbers
}

// TestASheetIsServedAsTheJPEGThatWasStored is #482's criterion 1, on both of
// #481's grids: the URL's number is the sheet, and the sheet is stored under
// its last tile's position, so a sheet the store holds is served whole, as
// image/jpeg, with a media segment's caching.
func TestASheetIsServedAsTheJPEGThatWasStored(t *testing.T) {
	for _, grid := range []struct {
		name string
		d    time.Duration
	}{
		{"a 2 s grid tiles every fifth position", 2 * time.Second},
		{"a 3.2 s grid tiles every third position", 3200 * time.Millisecond},
		// O2 rounds 10 s / d, and 1.67 rounds where truncating would not.
		{"a 6 s grid tiles every second position", 6 * time.Second},
	} {
		t.Run(grid.name, func(t *testing.T) {
			channel := sheetFixture(t, grid.d, 3, 0)
			for _, sheet := range channel.sheets {
				path := "/channels/ch-a/1/" + string(thumbsTrack) + "/" + decimal(sheet) + ".jpg"
				body, response := get(t, channel.origin, path)
				if response.Code != http.StatusOK {
					t.Fatalf("GET %s = %d: %s", path, response.Code, body)
				}
				if got, want := response.Header().Get("Content-Type"), "image/jpeg"; got != want {
					t.Errorf("GET %s Content-Type = %q, want %q", path, got, want)
				}
				if got, want := response.Header().Get("Cache-Control"), "public, max-age=3600"; got != want {
					t.Errorf("GET %s Cache-Control = %q, want a media segment's %q", path, got, want)
				}
				if want := sheetBytes(sheet); !bytes.Equal(body, want) {
					t.Errorf("GET %s served %q, want the stored %q", path, body, want)
				}

				// The position the sheet is stored under is not its address:
				// read as a sheet number it names a sheet far ahead.
				position := sheet*channel.span + channel.span - channel.k
				path = "/channels/ch-a/1/" + string(thumbsTrack) + "/" + decimal(position) + ".jpg"
				if _, response := get(t, channel.origin, path); response.Code != http.StatusNotFound {
					t.Errorf("GET %s = %d, want 404: a grid position is not a sheet number", path, response.Code)
				}
			}
		})
	}
}

// TestEachTrackKindAnswersOnlyItsOwnRoutes is #482's criterion 2, and the init
// beside it. Every path below names bytes the store holds, so each 404 is the
// route refusing the track's kind and not a miss: a thumbnail track's sheet as
// .m4s would go out as video/mp4, its empty init would be a 200 with no body,
// and a media segment would go out as image/jpeg.
func TestEachTrackKindAnswersOnlyItsOwnRoutes(t *testing.T) {
	channel := sheetFixture(t, 2*time.Second, 3, 0)
	sheet := channel.sheets[0]
	position := sheet*channel.span + channel.span - channel.k
	thumbs := "/channels/ch-a/1/" + string(thumbsTrack) + "/"

	for _, tc := range []struct{ name, path string }{
		{"a sheet's position as .m4s", thumbs + decimal(position) + ".m4s"},
		{"a sheet's position as a $Time$ .m4s", thumbs + "time/" +
			decimal(position*timing.TicksIn(2*time.Second, timing.VideoTimescale)) + ".m4s"},
		{"a thumbnail track's init", thumbs + "init-1.mp4"},
		{"a media track's segment as a sheet", "/channels/ch-a/1/v720/" + decimal(sheet) + ".jpg"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if body, response := get(t, channel.origin, tc.path); response.Code != http.StatusNotFound {
				t.Errorf("GET %s = %d (%s), want 404:\n%q", tc.path, response.Code,
					response.Header().Get("Content-Type"), body)
			}
		})
	}

	// The media track's own routes are unchanged by the thumbnail track beside it.
	for _, path := range []string{
		"/channels/ch-a/1/v720/" + decimal(position) + ".m4s",
		"/channels/ch-a/1/v720/init-1.mp4",
	} {
		if body, response := get(t, channel.origin, path); response.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200: %s", path, response.Code, body)
		}
	}
}

// TestASheetBehindTheWindowIsAMiss is #482's criterion 3. The origin applies no
// floor of its own: the store's janitor evicts the thumbnail track's
// partitions by grid position like any track's, and a sheet it evicted is the
// same 404 an evicted media segment is (ADR-0012).
func TestASheetBehindTheWindowIsAMiss(t *testing.T) {
	// 90 s of media under a 30 s window, as evictingFixture writes.
	channel := sheetFixture(t, 2*time.Second, 3, evictionWindow)
	oldest, newest := channel.sheets[0], channel.sheets[len(channel.sheets)-1]

	ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: thumbsTrack}
	if _, _, err := channel.segments.Read(ref, oldest*channel.span+channel.span-channel.k); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("the store reads the oldest sheet as %v, want ErrNotFound: nothing was evicted, "+
			"so this fixture tests nothing", err)
	}
	thumbs := "/channels/ch-a/1/" + string(thumbsTrack) + "/"
	if _, response := get(t, channel.origin, thumbs+decimal(oldest)+".jpg"); response.Code != http.StatusNotFound {
		t.Errorf("GET the evicted sheet %d = %d, want 404", oldest, response.Code)
	}
	if body, response := get(t, channel.origin, thumbs+decimal(newest)+".jpg"); response.Code != http.StatusOK {
		t.Errorf("GET the newest sheet %d = %d, want 200: %s", newest, response.Code, body)
	}
}

// TestTheSheetRouteIsRegistered is #482's criterion 4: internal/testroutes
// holds no list of routes, it walks a router, so the walk of the origin's own
// is what lists the .jpg route, for both methods every origin route answers.
func TestTheSheetRouteIsRegistered(t *testing.T) {
	origin, _ := fixture(t)
	routes, err := testroutes.Of(origin.handler)
	if err != nil {
		t.Fatalf("testroutes.Of(origin): %v", err)
	}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		want := testroutes.Route{Method: method, Pattern: "/channels/{channel}/{configID}/{track}/{number}.jpg"}
		if !slices.Contains(routes, want) {
			t.Errorf("the origin's routes do not include %s: %v", want, routes)
		}
	}
}

// TestASheetIsCountedUnderItsOwnKind: a sheet is neither a media segment nor
// an init, so a .jpg delivery is counted as kind="image" and the media
// series stay CMAF only (MON-2).
func TestASheetIsCountedUnderItsOwnKind(t *testing.T) {
	channel := sheetFixture(t, 2*time.Second, 3, 0)
	thumbs := "/channels/ch-a/1/" + string(thumbsTrack) + "/"
	get(t, channel.origin, thumbs+decimal(channel.sheets[0])+".jpg")
	get(t, channel.origin, thumbs+"init-1.mp4")

	families, err := channel.metrics.Registry().Gather()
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
			counted[labels["kind"]+" "+labels["code"]] += series.GetCounter().GetValue()
		}
	}
	if want := map[string]float64{"image 200": 1, "init 404": 1}; !maps.Equal(counted, want) {
		t.Errorf("open_origin_delivery_requests_total by kind and code = %v, want %v", counted, want)
	}
}

// TestTheHLSWindowCapsTheMediaAndIFramePlaylistsOnly is #1018: hlsWindow is how
// much of the window the HLS media and I-frame playlists list, while DASH's
// timeShiftBufferDepth and the image playlist keep the whole window, and a
// segment older than the cap but inside the window is still served by its URL.
// The fixture writes four sheets' worth of positions, all inside the window, so
// an uncapped playlist lists four times what the cap allows.
func TestTheHLSWindowCapsTheMediaAndIFramePlaylistsOnly(t *testing.T) {
	const d = 2 * time.Second
	iframes := api.TrackID("v720" + iframe.Suffix)
	channel := sheetFixture(t, d, 4, 0, iframes)
	first := channel.through - int64(len(channel.sheets))*channel.span
	window := time.Duration(channel.through-first) * d
	capped := window / 4

	origin, err := NewOrigin(OriginOptions{
		Store:     channel.segments,
		Timeline:  channel.events,
		Clock:     timing.NewScriptedClock(originEpoch.Add(window)),
		Window:    func(api.ChannelID) time.Duration { return window },
		HLSWindow: func(api.ChannelID) time.Duration { return capped },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	// The cap is whole segments between the view instant less hlsWindow and
	// the watermark, so it lists at most hlsWindow/d of them, and the oldest
	// position the window holds is not among them.
	most := int(capped / d)
	for _, track := range []api.TrackID{"v720", iframes} {
		listed := listedHLSSegments(t, origin, "/channels/ch-a/hls/"+string(track)+".m3u8")
		if len(listed) == 0 || len(listed) > most {
			t.Errorf("%s.m3u8 lists %d segments, want 1 to %d: hlsWindow %s of %s on a %s grid",
				track, len(listed), most, capped, window, d)
		}
		if slices.Contains(listed, first) {
			t.Errorf("%s.m3u8 lists position %d, %s before the view instant, past hlsWindow %s",
				track, first, window, capped)
		}
	}
	if body, response := get(t, origin, "/channels/ch-a/hls/index.m3u8"); response.Code != http.StatusOK ||
		!strings.Contains(string(body), "v720.m3u8") {
		t.Errorf("GET index.m3u8 = %d, want 200 naming v720.m3u8:\n%s", response.Code, body)
	}

	// The image playlist is not capped: a sheet spans 3k positions, as long as
	// the cap here, so a capped one would hold one sheet or none.
	thumbs := "/channels/ch-a/hls/" + string(thumbsTrack) + ".m3u8"
	if sheets := listedHLSSheets(t, origin, thumbs); !slices.Equal(sheets, channel.sheets) {
		t.Errorf("the image playlist lists sheets %v, want every one the window holds, %v", sheets, channel.sheets)
	}

	mpd, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd")
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d: %s", response.Code, mpd)
	}
	if depth := advertisedDepth(t, string(mpd)); depth != window {
		t.Errorf("timeShiftBufferDepth = %s, want the window %s: hlsWindow is HLS's alone", depth, window)
	}

	// Past the cap but inside the window: the node keeps it, and a segment is
	// served by URL with no window consulted.
	oldest := "/channels/ch-a/1/v720/" + decimal(first) + ".m4s"
	if body, response := get(t, origin, oldest); response.Code != http.StatusOK ||
		string(body) != fmt.Sprintf("segment-%d-bytes", first) {
		t.Errorf("GET %s = %d %q, want 200 with the stored bytes", oldest, response.Code, body)
	}
}

// listedHLSSegments is the positions a media playlist names, oldest first.
func listedHLSSegments(t *testing.T, origin *Origin, path string) []int64 {
	t.Helper()
	body, response := get(t, origin, path)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, response.Code, body)
	}
	var positions []int64
	for line := range strings.Lines(string(body)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") || !strings.HasSuffix(line, ".m4s") {
			continue
		}
		var position int64
		if _, err := fmt.Sscan(line[strings.LastIndex(line, "/")+1:len(line)-len(".m4s")], &position); err != nil {
			t.Fatalf("%s lists %q, which names no position", path, line)
		}
		positions = append(positions, position)
	}
	return positions
}

// TestAWrittenPresentationDelayReachesBothDASHDocumentsOnAPushChannel: the
// delay the origin is handed past 2·d is a channel's written presentationDelay
// less 2·d on every anchor, not only T on the PDT one, so an arrival-time
// channel's $Number$ manifest.mpd and its timeline.mpd both suggest it.
func TestAWrittenPresentationDelayReachesBothDASHDocumentsOnAPushChannel(t *testing.T) {
	_, channel := fixture(t)
	origin, err := NewOrigin(OriginOptions{
		Store:             channel.segments,
		Timeline:          channel.events,
		Clock:             timing.NewScriptedClock(originEpoch),
		Window:            func(api.ChannelID) time.Duration { return 60 * time.Second },
		PresentationDelay: func(api.ChannelID) time.Duration { return 3 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	at := "?nowMS=" + millis(originEpoch.Add(6*time.Second))
	for _, path := range []string{"/channels/ch-a/dash/manifest.mpd", "/channels/ch-a/dash/timeline.mpd"} {
		body, response := get(t, origin, path+at)
		if response.Code != http.StatusOK || !strings.Contains(string(body), `suggestedPresentationDelay="PT7S"`) {
			t.Errorf("GET %s = %d, want 200 suggesting 2·2s + 3s = PT7S:\n%s", path, response.Code, body)
		}
	}
}
