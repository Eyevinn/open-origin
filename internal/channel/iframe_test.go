package channel

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// PKG-12's second mechanism is assembled from four packages that each hold their
// own half of it — internal/packager writes the samples, internal/hls writes the
// documents, internal/output serves them and internal/config refuses a name that
// would collide. This is the one place a real capture goes through all four, and
// the assertion is the one a player makes: every position the I-frame playlist
// advertises answers with bytes, and those bytes are a single picture.

// TestTheLaddersIFramePlaylistsAreServedOverARealCapture.
func TestTheLaddersIFramePlaylistsAreServedOverARealCapture(t *testing.T) {
	t.Parallel()
	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    run.segments,
		Timeline: run.events,
		Clock:    timing.NewScriptedClock(sinkEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	nowMS := decimal(sinkEpoch.Add(26 * time.Second).UnixMilli())

	ladder := string(fetch(t, origin, "/channels/ch-a/hls/index.m3u8?nowMS="+nowMS))

	served := 0
	for _, track := range ladderTracks() {
		if track.kind != paramsets.KindVideo {
			continue
		}
		derived := iframe.TrackFor(track.id)
		if !strings.Contains(ladder, `URI="`+string(derived)+`.m3u8"`) {
			t.Errorf("the ladder does not name %s's I-frame playlist:\n%s", track.id, ladder)
			continue
		}

		playlist := string(fetch(t, origin,
			"/channels/ch-a/hls/"+string(derived)+".m3u8?nowMS="+nowMS))
		if !strings.Contains(playlist, "#EXT-X-I-FRAMES-ONLY") {
			t.Errorf("%s's playlist does not say it is I-frames-only:\n%s", derived, playlist)
		}
		listed := advertisedPositions(playlist)
		if len(listed) == 0 {
			t.Errorf("%s advertises no position at all:\n%s", derived, playlist)
			continue
		}

		for _, uri := range listed {
			request := httptest.NewRequest(http.MethodGet, uri+"?nowMS="+nowMS, nil)
			response := httptest.NewRecorder()
			origin.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Errorf("%s advertises %s, which the origin answers %d:\n%s",
					derived, uri, response.Code, playlist)
				continue
			}
			if count := samplesIn(t, response.Body.Bytes()); count != 1 {
				t.Errorf("%s holds %d samples, and an I-frames-only playlist promises one",
					uri, count)
			}
			served++
		}
	}
	if served == 0 {
		t.Fatalf("no I-frame segment was served at all, so this proved nothing")
	}
}

// TestTheIFrameTracksWatermarkNeverExceedsItsParents over the same capture, read
// off the published checkpoints rather than off the writer.
//
// internal/packager holds the ordering as a property of one Push; this holds the
// consequence at the end of a run, which is what a renderer actually reads. A
// derived track ahead of its parent lists a keyframe whose parent segment nothing
// has begun writing (AD-3).
func TestTheIFrameTracksWatermarkNeverExceedsItsParents(t *testing.T) {
	t.Parallel()
	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	lock, err := api.TimingLockAt(channelEvents(t, run.events), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel: %v", err)
	}
	watermarks := run.events.PackagedThrough("ch-a", lock.ConfigID)

	checked := 0
	for track, through := range watermarks {
		parent, kind := iframe.ParentOf(track)
		if kind != iframe.KindIFrame {
			continue
		}
		ahead, known := watermarks[parent]
		if !known {
			t.Errorf("%s has a watermark and its parent %s has none", track, parent)
			continue
		}
		if through > ahead {
			t.Errorf("%s reached position %d and %s only %d", track, through, parent, ahead)
		}
		checked++
	}
	if checked == 0 {
		t.Fatalf("no derived track published a watermark, so this proved nothing")
	}
}

// TestTheIFrameTrackIsNotInTheDeclaredTrackSet. api.ConfigurationOpened.Tracks is
// the operator's set: the monitor renders its length, and a resume compares it
// against what the declaration still says. A derived track in it would inflate the
// first and mint a namespace on every restart through the second — which strands
// the whole window the previous Configuration spilled. It is announced in Inits,
// which is what the origin narrows by and what both renderers read.
func TestTheIFrameTrackIsNotInTheDeclaredTrackSet(t *testing.T) {
	t.Parallel()
	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	lock, err := api.TimingLockAt(channelEvents(t, run.events), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel: %v", err)
	}

	for _, track := range lock.Tracks {
		if _, kind := iframe.ParentOf(track); kind != iframe.KindNone {
			t.Errorf("the Configuration states %s in its track set", track)
		}
	}
	derived := 0
	for _, ref := range lock.Inits {
		if _, kind := iframe.ParentOf(ref.Track); kind == iframe.KindIFrame {
			derived++
		}
	}
	if want := len(ladderVideoTracks()); derived != want {
		t.Errorf("the Configuration announces %d I-frame tracks, want one per video rendition (%d)",
			derived, want)
	}
}

// TestOnlyATrackThatHasASiblingIsMarkedFilledForOne. A filler mark is pruned when
// the same track opens a later position, so a mark on a name no track ever opens
// a segment under is never pruned at all: spelling iframe.TrackFor(track) at the
// fill's call site would have grown the store's pending set by one entry per
// filled audio position, for the life of the Configuration, on every outage.
//
// So the fill asks the Configuration which of its tracks has a sibling, and the
// answer is built from the specs rather than from the names.
func TestOnlyATrackThatHasASiblingIsMarkedFilledForOne(t *testing.T) {
	t.Parallel()
	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	lock, err := api.TimingLockAt(channelEvents(t, run.events), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel: %v", err)
	}

	// Reconstructed from what the Configuration announced, which is the same
	// list the generation built its map from.
	video := map[api.TrackID]bool{}
	for _, ref := range lock.Inits {
		if parent, kind := iframe.ParentOf(ref.Track); kind == iframe.KindIFrame {
			video[parent] = true
		}
	}
	for _, track := range ladderTracks() {
		if got, want := video[track.id], track.kind == paramsets.KindVideo; got != want {
			t.Errorf("%s has a sibling = %t, want %t — an audio track has none, and a mark on a "+
				"name nothing opens a segment under is a mark nothing prunes", track.id, got, want)
		}
	}
}

// TestDerivedTracksIsKeyedByTheTrackTheUnitsArriveOn is the same rule at the
// function the fill actually reads, where a spec list can be handed in directly.
func TestDerivedTracksIsKeyedByTheTrackTheUnitsArriveOn(t *testing.T) {
	t.Parallel()
	specs := []packager.TrackSpec{
		{ID: "v1080", Kind: paramsets.KindVideo},
		{ID: "v1080-iframe", Kind: paramsets.KindVideo, DerivedFrom: "v1080"},
		{ID: "a-main", Kind: paramsets.KindAudio},
	}

	derived := derivedTracks(specs)
	if got, want := len(derived), 1; got != want {
		t.Fatalf("derivedTracks gave %d entries, want %d: %v", got, want, derived)
	}
	if got := derived["v1080"]; got != "v1080-iframe" {
		t.Errorf(`derivedTracks["v1080"] = %q, want "v1080-iframe"`, got)
	}
	if got, has := derived["a-main"]; has {
		t.Errorf(`derivedTracks["a-main"] = %q, and an audio track has no sibling`, got)
	}
}

// ladderVideoTracks is the fixture's video renditions, which is how many I-frame
// tracks a run of it derives.
func ladderVideoTracks() []trackSpec {
	var out []trackSpec
	for _, track := range ladderTracks() {
		if track.kind == paramsets.KindVideo {
			out = append(out, track)
		}
	}
	return out
}

// samplesIn is how many samples a media segment holds, across its fragments.
func samplesIn(t *testing.T, body []byte) int {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("re-parsing a media segment: %v", err)
	}
	if len(parsed.Segments) != 1 {
		t.Fatalf("a media segment parsed as %d segments", len(parsed.Segments))
	}
	count := 0
	for _, fragment := range parsed.Segments[0].Fragments {
		count += len(fragment.Moof.Traf.Trun.Samples)
	}
	return count
}
