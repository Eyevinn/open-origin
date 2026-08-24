package output

import (
	"errors"
	"fmt"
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

// This file is the one place window's two halves are asserted against each
// other. The origin advertises a depth and the store's janitor keeps a depth,
// and they are derived by different arithmetic in different packages from the
// same operator number — so "the manifest never lists a position eviction
// removed" is a property neither package can state alone, and it is exactly the
// property a viewer at the back of the window experiences as a 404.

const evictionWindow = 30 * time.Second

// evictingFixture is fixture() with a bounded ring and a long run of segments.
// It writes one track rather than two, because what is under test is the
// relationship between two depths and a second rendition would only double the
// bytes.
func evictingFixture(t *testing.T, segments int64) (*Origin, *store.Memory) {
	t.Helper()

	const d = 2 * time.Second
	memStore := store.NewMemory(store.Options{
		Retention: func(api.ChannelID) store.Retention {
			return store.Retention{Window: evictionWindow, SegmentDuration: d}
		},
	})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       memStore,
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
		Window:         evictionWindow,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for i := range segments {
		segment, beginErr := writer.BeginSegment("v720", firstSegment+i)
		if beginErr != nil {
			t.Fatalf("BeginSegment(%d): %v", firstSegment+i, beginErr)
		}
		if err = segment.Append([]byte(fmt.Sprintf("segment-%d-bytes", firstSegment+i))); err != nil {
			t.Fatalf("Append(%d): %v", firstSegment+i, err)
		}
		if err = segment.Complete(); err != nil {
			t.Fatalf("Complete(%d): %v", firstSegment+i, err)
		}
	}

	origin, err := NewOrigin(OriginOptions{
		Store:    memStore,
		Inits:    memStore,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return evictionWindow },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin, memStore
}

// TestEverySegmentTheWindowListsIsStillThere is the claim, and it is asserted by
// fetching every listed position rather than by comparing two numbers. The two
// depths are computed in different packages by different arithmetic — the
// janitor rounds up to a whole partition and adds a margin, the origin subtracts
// a duration from the view instant — so an off-by-one between them is exactly
// the kind of thing an arithmetic assertion would restate rather than catch.
func TestEverySegmentTheWindowListsIsStillThere(t *testing.T) {
	// 90s of media: three 30s partitions, so the oldest is evicted well before
	// the view instant at the end.
	const written = 45
	origin, _ := evictingFixture(t, written)
	viewAt := originEpoch.Add(written * 2 * time.Second)

	body, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}

	listed := listedSegments(string(body))
	if len(listed) == 0 {
		t.Fatalf("the playlist lists nothing at all:\n%s", body)
	}
	for _, seg := range listed {
		uri := fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", seg)
		if _, segment := get(t, origin, uri); segment.Code != http.StatusOK {
			t.Errorf("GET %s = %d, want 200 — the window advertises a position the janitor evicted",
				uri, segment.Code)
		}
	}

	// The other half: eviction really did happen, or the loop above proves
	// nothing. The oldest position written is behind the window and gone.
	uri := fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", firstSegment)
	if _, segment := get(t, origin, uri); segment.Code != http.StatusNotFound {
		t.Errorf("GET %s = %d, want 404 — nothing was evicted, so this fixture tests nothing",
			uri, segment.Code)
	}
}

// TestTheAdvertisedDepthIsTheConfiguredWindow closes the loop on the other side
// of the knob: DASH states the depth as a number rather than by listing, so a
// window an operator changed has to be visible there too — it is what a client
// reads to decide how far back it may seek.
func TestTheAdvertisedDepthIsTheConfiguredWindow(t *testing.T) {
	const written = 45
	origin, _ := evictingFixture(t, written)
	viewAt := originEpoch.Add(written * 2 * time.Second)

	body, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d: %s", response.Code, body)
	}
	// PT30S is 30s in the one spelling the renderer produces; asserting the
	// literal rather than reformatting the duration keeps this a statement about
	// the document a client parses.
	if want := `timeShiftBufferDepth="PT30S"`; !strings.Contains(string(body), want) {
		t.Errorf("the MPD does not carry %s:\n%s", want, body)
	}
}

// TestAnEvictedSegmentIsAMissAndNotAnError: eviction and never-written are the
// same answer to a client — 404, fall back (ADR-0012) — so the store's own
// ErrNotFound must not reach the origin as a 500 once a janitor is the thing
// producing it. Asserted at the store as well as through HTTP, because a 404 for
// the wrong reason is still a 404.
func TestAnEvictedSegmentIsAMissAndNotAnError(t *testing.T) {
	origin, memStore := evictingFixture(t, 45)

	_, _, err := memStore.Read(api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}, firstSegment)
	if !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the store reports an evicted segment as %v, want ErrNotFound", err)
	}

	uri := fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", firstSegment)
	_, response := get(t, origin, uri)
	if response.Code != http.StatusNotFound {
		t.Errorf("GET %s = %d, want 404", uri, response.Code)
	}
}

// listedSegments pulls the segment numbers out of a media playlist's URIs. It
// parses the URI line rather than counting #EXTINF tags, because what the next
// assertion needs is the positions themselves — and a count would pass over a
// playlist that listed the right number of the wrong segments.
func listedSegments(playlist string) []int64 {
	var out []int64
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, isSegment := strings.CutSuffix(line, ".m4s")
		if !isSegment {
			continue
		}
		// The URI is relative to the playlist ("../1/v720/N.m4s"), so the
		// position is the last path element and not the whole line.
		if slash := strings.LastIndex(name, "/"); slash >= 0 {
			name = name[slash+1:]
		}
		seg, err := strconv.ParseInt(name, 10, 64)
		if err == nil {
			out = append(out, seg)
		}
	}
	return out
}
