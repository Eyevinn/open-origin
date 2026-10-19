package ingest

import (
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The routing table every path test routes against: two channels whose
// publishing points are disjoint, one of them declaring two tracks, and one
// input on a transport this door does not serve.
func testIngestRoutes() []ingestRoute {
	return []ingestRoute{
		{
			Prefix:    "/live/ch1",
			Transport: TransportCMAFIngest,
			Channel:   "ch1",
			Input:     "encoder-a",
			Tracks:    map[string]api.TrackID{"stream0": "v1080", "stream1": "a-main"},
		},
		{
			Prefix:    "/live/ch2",
			Transport: TransportCMAFIngest,
			Channel:   "ch2",
			Input:     "encoder-b",
			Tracks:    map[string]api.TrackID{"video": "v720"},
		},
		{
			Prefix:    "/legacy",
			Transport: TransportRTP,
			Channel:   "ch3",
			Input:     "multicast",
			Tracks:    map[string]api.TrackID{"video": "v576"},
		},
	}
}

func TestAPostsPathRoutesToADeclaredTrackOrIsRefusedByName(t *testing.T) {
	long := "/live/ch1/stream0/" + strings.Repeat("a", maxIngestPath)

	for _, each := range []struct {
		name   string
		path   string
		input  string
		track  api.TrackID
		object string
		reason string
	}{
		// The two POST shapes of the header's deviation 1, and the probe.
		{
			name:  "a fragment posted to the track's own URL names the track and no object",
			path:  "/live/ch1/stream0",
			input: "encoder-a",
			track: "v1080",
		},
		{
			name:   "a templated object name is carried and is not part of the routing",
			path:   "/live/ch1/stream0/00007.m4s",
			input:  "encoder-a",
			track:  "v1080",
			object: "00007.m4s",
		},
		{
			name:  "a CMAF file extension on the track segment is unwrapped",
			path:  "/live/ch1/stream1.cmfa",
			input: "encoder-a",
			track: "a-main",
		},
		{
			name:  "the deprecated Streams keyword is unwrapped",
			path:  "/live/ch1/Streams(stream1.cmfa)",
			input: "encoder-a",
			track: "a-main",
		},
		{
			name:  "the publishing point itself is the liveness probe and names no track",
			path:  "/live/ch1",
			input: "encoder-a",
		},
		{
			name:  "a trailing slash is the same publishing point",
			path:  "/live/ch1/",
			input: "encoder-a",
		},
		{
			name:   "the second channel's prefix routes to the second channel",
			path:   "/live/ch2/video/1.m4s",
			input:  "encoder-b",
			track:  "v720",
			object: "1.m4s",
		},

		// The six refusals, each by name.
		{
			name:   "an empty path names no publishing point",
			path:   "",
			reason: RefusedPathEmpty,
		},
		{
			name:   "the bare root names no publishing point",
			path:   "/",
			reason: RefusedPathEmpty,
		},
		{
			name:   "a path longer than the bound is refused on its length",
			path:   long,
			reason: RefusedPathTooLong,
		},
		{
			name:   "more segments than Interface 1 can produce is a shape refusal",
			path:   "/live/ch1/stream0/chunks/00007.m4s",
			reason: RefusedPathTooLong,
		},
		{
			name:   "a parent-directory segment is refused rather than normalised",
			path:   "/live/ch1/../ch2/video",
			reason: RefusedPathTraversal,
		},
		{
			name:   "a current-directory segment is refused for the same reason",
			path:   "/live/ch1/./stream0",
			reason: RefusedPathTraversal,
		},
		{
			name:   "an empty segment is refused for the same reason",
			path:   "/live//ch1/stream0",
			reason: RefusedPathTraversal,
		},
		{
			name:   "a path no declared prefix matches is an unknown publishing point",
			path:   "/live/ch9/stream0",
			reason: RefusedPathUnknownChannel,
		},
		{
			name:   "a prefix that matches half a segment is not a match",
			path:   "/live/ch10/stream0",
			reason: RefusedPathUnknownChannel,
		},
		{
			name:   "an HLS playlist is not Interface 1's manifest and is refused",
			path:   "/live/ch1/index.m3u8",
			reason: RefusedPathUnknownTrack,
		},
		{
			name:   "a declared prefix with an undeclared track is an unknown track",
			path:   "/live/ch1/stream9",
			reason: RefusedPathUnknownTrack,
		},
		{
			name:   "another input's track name is not this input's",
			path:   "/live/ch1/video",
			reason: RefusedPathUnknownTrack,
		},
		{
			name:   "a track on an input whose transport is not cmaf-ingest is refused",
			path:   "/legacy/video",
			reason: RefusedPathTransport,
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			route, track, object, reason := routeIngestPath(each.path, testIngestRoutes())
			if reason != each.reason {
				t.Fatalf("reason = %q, want %q", reason, each.reason)
			}
			if each.reason != "" {
				if route != nil {
					t.Fatalf("a refused path routed to input %s", route.Input)
				}
				return
			}
			if route == nil {
				t.Fatal("an accepted path routed nowhere")
			}
			if route.Input != each.input {
				t.Errorf("input = %q, want %q", route.Input, each.input)
			}
			if track != each.track {
				t.Errorf("track = %q, want %q", track, each.track)
			}
			if object != each.object {
				t.Errorf("object = %q, want %q", object, each.object)
			}
		})
	}
}

// Every refusal this file declares earns a status, and none of them earns the
// zero a map with a missing key would return.
func TestEveryRefusalReasonEarnsAStatusAndNoneIsASuccess(t *testing.T) {
	reasons := []string{
		RefusedPathEmpty, RefusedPathTooLong, RefusedPathTraversal,
		RefusedPathUnknownChannel, RefusedPathUnknownTrack, RefusedPathTransport,
		RefusedUnauthorized, RefusedMethod, RefusedNotBound,
		RefusedFragmentTooLarge, RefusedBoxTooLarge, RefusedFragmentMalformed,
		RefusedNoInit, RefusedUnsupportedCodec, RefusedTimescaleChanged,
		RefusedTimescaleUnusable, RefusedTooManySamples, RefusedBoxNotAllowed,
		RefusedInitUnpackageable, RefusedTfdtNotWallclock,
		RefusedConnections, RefusedAttempts, RefusedBytes,
	}
	seen := map[string]bool{}
	for _, reason := range reasons {
		if seen[reason] {
			t.Errorf("%q is declared twice, so two refusals share one label value", reason)
		}
		seen[reason] = true

		status := ingestRefusalStatus(reason)
		if status < 400 || status > 499 {
			// Every refusal this door makes is the request's fault or the
			// door's policy; a 5xx would tell a conforming source to retry the
			// same thing (§5.3 item 5d is for receiver-side errors, which these
			// are not).
			t.Errorf("%q earns status %d, which is not a client-error status", reason, status)
		}
	}
}

func TestAPathIsComparedInOneSpelling(t *testing.T) {
	for _, each := range []struct{ raw, want string }{
		{"/live/ch1", "/live/ch1"},
		{"live/ch1", "/live/ch1"},
		{"/live/ch1/", "/live/ch1"},
		{"live/ch1///", "/live/ch1"},
		{"/", "/"},
		{"", "/"},
	} {
		if got := normaliseIngestPath(each.raw); got != each.want {
			t.Errorf("normaliseIngestPath(%q) = %q, want %q", each.raw, got, each.want)
		}
	}
}

// A track name may hold a dot (schema/input.cue), so the whole path segment is
// looked up before an extension is stripped (ING-3).
func TestATrackNameWithADotIsLookedUpWholeBeforeAnExtensionIsStripped(t *testing.T) {
	route := func(tracks map[string]api.TrackID) []ingestRoute {
		return []ingestRoute{{Prefix: "/live/ch1", Transport: TransportCMAFIngest, Channel: "ch1", Input: "e", Tracks: tracks}}
	}
	both := route(map[string]api.TrackID{"audio": "a", "audio.en": "a-en"})
	dotted := route(map[string]api.TrackID{"audio.en": "a-en"})
	for _, each := range []struct {
		name   string
		routes []ingestRoute
		path   string
		track  api.TrackID
		reason string
	}{
		{"whole segment beats the stripped one", both, "/live/ch1/audio.en", "a-en", ""},
		{"whole segment with an object", both, "/live/ch1/audio.en/seg-1.m4s", "a-en", ""},
		{"extension still reaches the dotted track", both, "/live/ch1/audio.en.cmfa", "a-en", ""},
		{"extension still reaches the plain track", both, "/live/ch1/audio.cmfa", "a", ""},
		{"dotted track alone, bare", dotted, "/live/ch1/audio.en", "a-en", ""},
		{"dotted track alone, with an object", dotted, "/live/ch1/audio.en/seg-1.m4s", "a-en", ""},
		{"an unknown name is still refused", dotted, "/live/ch1/audio.fr", "", RefusedPathUnknownTrack},
	} {
		t.Run(each.name, func(t *testing.T) {
			_, track, _, reason := routeIngestPath(each.path, each.routes)
			if track != each.track || reason != each.reason {
				t.Fatalf("%s routed to (%q, %q), want (%q, %q)", each.path, track, reason, each.track, each.reason)
			}
		})
	}
}
