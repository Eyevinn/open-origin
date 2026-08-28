package hls

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// api.ManifestInput.RetainedFrom is the floor of the advertised window, and
// these are its four cases in this renderer: it raises the bottom, it never
// lowers it, one track's floor is not another's, and an unclaimed track renders
// exactly as it did before the field existed.
//
// internal/store's retention_test.go (same basename) proves the floor itself —
// that RetainedFrom agrees with which bytes the store actually evicted;
// internal/output's proves the origin wires that floor through against a real
// disk tier rather than falling back to the configured window; internal/dash's
// proves the same field in the MPD's two renderers. This file is the media
// playlist's share of it.

// viewInstant20s is ten segments past the anchor, which is long enough for a
// floor to have somewhere to move to.
var viewInstant20s = renderEpoch.Add(20 * time.Second)

// TestAPositionBelowTheRetentionFloorIsNotListed is the defect this field
// closes, at the renderer. The window asks for ten segments and the node can
// serve the last four; a playlist that listed the other six would be listing
// bare 404s inside its own window.
func TestAPositionBelowTheRetentionFloorIsNotListed(t *testing.T) {
	in := oneTrack(viewInstant20s, "v720")
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstSegment + 6}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXTINF:"), 4; got != want {
		t.Errorf("a floor at +6 lists %d segments, want %d:\n%s", got, want, body)
	}
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)+6); !strings.Contains(body, want) {
		t.Errorf("the playlist does not start at the floor (%s):\n%s", want, body)
	}
	for seg := firstSegment; seg < firstSegment+6; seg++ {
		if uri := "/v720/" + decimal(int(seg)) + ".m4s"; strings.Contains(body, uri) {
			t.Errorf("the playlist still lists %s, which is below the floor:\n%s", uri, body)
		}
	}
}

// TestARetentionFloorBelowTheWindowChangesNothing: the floor narrows the window
// an operator configured and never widens it. A node holding an hour when the
// operator asked for twenty seconds advertises twenty seconds, because the
// window is the answer to a question that was actually asked.
func TestARetentionFloorBelowTheWindowChangesNothing(t *testing.T) {
	at := renderEpoch.Add(20 * time.Second)
	in := oneTrack(at, "v720")
	in.Window = api.Window{From: at.Add(-8 * time.Second)}
	unclamped := mustRender(t, in)

	in.RetainedFrom = map[api.TrackID]int64{"v720": firstSegment}
	if clamped := mustRender(t, in); clamped != unclamped {
		t.Errorf("a floor below the window changed the playlist:\n%s\n---\n%s", unclamped, clamped)
	}
}

// TestOneTracksFloorDoesNotTrimAnothers: a quota refuses whichever pack happened
// to be open, which is one track's partition and not the channel's — so a video
// rendition that lost a partition must not shorten the audio playlist beside it.
// The failure this guards is the same blast-radius mistake ADR-0012 draws for
// production, at the other end of the window.
func TestOneTracksFloorDoesNotTrimAnothers(t *testing.T) {
	in := oneTrack(viewInstant20s, "a-main")
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstSegment + 6}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXTINF:"), 10; got != want {
		t.Errorf("a-main lists %d segments, want the %d its own window holds — v720's floor "+
			"is not its floor:\n%s", got, want, body)
	}
}

// TestATrackWithNoFloorKeepsTheConfiguredWindow: absence means nobody is
// claiming, never that the node holds nothing. A golden test, an adapter
// compiled before the field existed and a view service with no local tier all
// render as they did before it.
func TestATrackWithNoFloorKeepsTheConfiguredWindow(t *testing.T) {
	in := oneTrack(viewInstant20s, "v720")
	// A claim about a different rendition entirely, so the map is non-nil and
	// the lookup still misses — the case a nil map cannot tell apart.
	in.RetainedFrom = map[api.TrackID]int64{"v1080": firstSegment + 6}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXTINF:"), 10; got != want {
		t.Errorf("an unclaimed track lists %d segments, want the configured %d:\n%s", got, want, body)
	}
}

// TestAFloorPastTheLiveEdgeIsAnEmptyLivePlaylist: a node that has just lost
// everything it held still answers with a playlist a client reloads, not with an
// error and not with an EXT-X-ENDLIST. The target duration has to survive,
// because a client derives its reload interval from it and a document with none
// is one it polls without pause.
func TestAFloorPastTheLiveEdgeIsAnEmptyLivePlaylist(t *testing.T) {
	in := oneTrack(viewInstant20s, "v720")
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstSegment + 500}

	body := mustRender(t, in)
	if strings.Contains(body, "#EXTINF:") {
		t.Errorf("a floor past the live edge still listed a segment:\n%s", body)
	}
	if !strings.Contains(body, "#EXT-X-TARGETDURATION:2") {
		t.Errorf("the empty playlist dropped its target duration:\n%s", body)
	}
	if strings.Contains(body, "#EXT-X-ENDLIST") {
		t.Errorf("a live playlist with nothing to list ended itself:\n%s", body)
	}
}
