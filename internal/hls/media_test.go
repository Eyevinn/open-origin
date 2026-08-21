package hls

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The media playlist is where HLS stops being a spelling difference from DASH. An
// MPD hands a client arithmetic and lets it derive every URL; a playlist
// enumerates. So these tests are about the set of numbers, and about the two
// bounds that decide it: the live edge, and the instant the Configuration was
// anchored.

// TestTheMediaPlaylistIsAGolden pins one rendition's whole window.
func TestTheMediaPlaylistIsAGolden(t *testing.T) {
	testgolden.Assert(t, "v720.m3u8", []byte(mustRender(t, oneTrack(viewInstant6s, "v720"))))
}

// TestTheSameWindowRendersTheSameBytesEveryTime. The narrowed map has one entry, so
// map order cannot reorder it — but the events slice and the segment loop can, and
// a document whose bytes moved between two renders of one input is the failure HA-4
// forbids wherever it comes from.
func TestTheSameWindowRendersTheSameBytesEveryTime(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	first := mustRender(t, in)

	for range 32 {
		if again := mustRender(t, in); again != first {
			t.Fatalf("two renders of one window differ:\n%s\n---\n%s", first, again)
		}
	}
}

// TestThePlaylistListsOnlyItsOwnTrack: the track selector is a narrowed Inits and
// nothing else, so the whole of "this document is about v720" has to be visible in
// the paths and in the one EXT-X-MAP.
func TestThePlaylistListsOnlyItsOwnTrack(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if got, want := strings.Count(body, "#EXT-X-MAP:"), 1; got != want {
		t.Errorf("the playlist carries %d EXT-X-MAP tags, want %d:\n%s", got, want, body)
	}
	if want := `#EXT-X-MAP:URI="../7/v720/init-1.mp4"`; !strings.Contains(body, want) {
		t.Errorf("the playlist does not carry %s:\n%s", want, body)
	}
	for _, other := range []string{"v1080", "v540", "a-main"} {
		if strings.Contains(body, other) {
			t.Errorf("v720's playlist mentions %s:\n%s", other, body)
		}
	}
}

// TestTheMediaSequenceIsTheGridPosition. A media sequence number that was an index
// into the window would mean a different instant on every rendition and on every
// reload, and a player switching renditions asks the new one for the number the old
// one stopped at. On a wall-clock grid the only number with that property is the
// grid position itself — the same number DASH's $Number$ carries and the store keys
// by (PKG-6, ARC-1).
func TestTheMediaSequenceIsTheGridPosition(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)); !strings.Contains(body, want) {
		t.Errorf("the playlist does not carry %s:\n%s", want, body)
	}
	for offset := range 3 {
		want := "../7/v720/" + decimal(int(firstSegment)+offset) + ".m4s"
		if !strings.Contains(body, want) {
			t.Errorf("the playlist does not list %s:\n%s", want, body)
		}
	}
}

// TestTheSegmentBeingWrittenIsNotListed. Segment N covers [d·N, d·(N+1)), so at the
// view instant the segment containing it is still being appended to. The origin will
// serve it, growing, to a client that asks for it (OUT-7) — but listing it with a
// full EXTINF states a duration the bytes do not have, which is a stall for every
// player that trusts the number. It is also the instant DASH makes a segment
// available at, so the two protocols advertise one live edge.
func TestTheSegmentBeingWrittenIsNotListed(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	inProgress := "../7/v720/" + decimal(int(firstSegment)+3) + ".m4s"
	if strings.Contains(body, inProgress) {
		t.Errorf("the playlist lists %s, which is still being written:\n%s", inProgress, body)
	}
	if got, want := strings.Count(body, "#EXTINF:"), 3; got != want {
		t.Errorf("the playlist lists %d segments six seconds in, want %d:\n%s", got, want, body)
	}
}

// TestTheWindowNeverPrecedesTheAnchor. The window a caller asks for is a duration
// back from the view instant and knows nothing about when the channel started, so
// without the second bound a channel two segments old would advertise a minute of
// segments that were never written — and every one of them a 404 a player counts
// against the rendition.
func TestTheWindowNeverPrecedesTheAnchor(t *testing.T) {
	in := oneTrack(renderEpoch.Add(4*time.Second), "v720")
	in.Window = api.Window{From: renderEpoch.Add(-time.Hour)}

	body := mustRender(t, in)
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)); !strings.Contains(body, want) {
		t.Errorf("the playlist does not start at the anchored segment (%s):\n%s", want, body)
	}
	if got, want := strings.Count(body, "#EXTINF:"), 2; got != want {
		t.Errorf("the playlist lists %d segments, want the %d the channel has produced:\n%s",
			got, want, body)
	}
}

// TestAShorterWindowTrimsTheOldSegments is the sliding half of the same rule: the
// advertised depth is the one operator knob DASH states as timeShiftBufferDepth, so
// the two protocols have to trim at the same instant.
func TestAShorterWindowTrimsTheOldSegments(t *testing.T) {
	at := renderEpoch.Add(10 * time.Second)
	in := oneTrack(at, "v720")
	in.Window = api.Window{From: at.Add(-4 * time.Second)}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXTINF:"), 2; got != want {
		t.Errorf("a four-second window lists %d segments, want %d:\n%s", got, want, body)
	}
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)+3); !strings.Contains(body, want) {
		t.Errorf("the playlist does not start at %s:\n%s", want, body)
	}
}

// TestAPlaylistThatHasNothingYetIsStillALivePlaylist: a Configuration that opened
// this second has no complete segment, and that is a playlist a client reloads
// rather than an error or an EXT-X-ENDLIST. The target duration still has to be
// there and still has to be d — a client derives its reload interval from it.
func TestAPlaylistThatHasNothingYetIsStillALivePlaylist(t *testing.T) {
	body := mustRender(t, oneTrack(renderEpoch, "v720"))

	if strings.Contains(body, "#EXTINF:") {
		t.Errorf("a Configuration that just opened listed a segment:\n%s", body)
	}
	if strings.Contains(body, "#EXT-X-ENDLIST") {
		t.Errorf("a live playlist was closed:\n%s", body)
	}
	if !strings.Contains(body, "#EXT-X-TARGETDURATION:2") {
		t.Errorf("the playlist does not state the grid's target duration:\n%s", body)
	}
}

// TestTheTargetDurationComesFromTheGridRatherThanTheWindow. EXT-X-TARGETDURATION
// MUST NOT change over a playlist's lifetime, and a figure computed from whatever
// happens to be in the window would move as the window slid — which would move the
// polling cadence of every player at once. On a wall-clock grid d is the answer and
// it is immutable, so this is one of the few HLS tags that needs no state at all.
func TestTheTargetDurationComesFromTheGridRatherThanTheWindow(t *testing.T) {
	for _, at := range []time.Time{
		renderEpoch, renderEpoch.Add(4 * time.Second), renderEpoch.Add(time.Hour),
	} {
		body := mustRender(t, oneTrack(at, "v720"))
		if !strings.Contains(body, "#EXT-X-TARGETDURATION:2\n") {
			t.Errorf("at %s the playlist states a different target duration:\n%s", at, body)
		}
	}
}

// TestTheVersionCoversTheTagsTheDocumentCarries: EXT-X-MAP in a playlist that is
// not I-frames-only requires version 6, and a playlist that under-declares is one a
// client is entitled to refuse. It is computed from the contents rather than
// asserted so a tag added later cannot leave the claim behind.
func TestTheVersionCoversTheTagsTheDocumentCarries(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if !strings.Contains(body, "#EXT-X-VERSION:6\n") {
		t.Errorf("a playlist carrying EXT-X-MAP declares a version below 6:\n%s", body)
	}
}

// TestTheFirstSegmentIsDatedAndTheRestAreDerived. EXT-X-PROGRAM-DATE-TIME is what
// ties a media sequence number to the wall clock, which is the whole point of a
// wall-clock grid — but every later segment's date is the previous one plus its
// EXTINF, and on this grid that derivation is exact. Repeating the tag would restate
// a fact the client already has.
func TestTheFirstSegmentIsDatedAndTheRestAreDerived(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if got, want := strings.Count(body, "#EXT-X-PROGRAM-DATE-TIME:"), 1; got != want {
		t.Errorf("the playlist carries %d date tags, want %d:\n%s", got, want, body)
	}
	// The date is the grid boundary the first listed segment starts at, which is
	// the instant the Configuration was anchored to.
	if want := "#EXT-X-PROGRAM-DATE-TIME:" + renderEpoch.Format(time.RFC3339); !strings.Contains(body, want) {
		t.Errorf("the playlist does not date its first segment %s:\n%s", want, body)
	}
}

// TestAMediaPlaylistRefusesAWholeLadder. The narrowing is the whole of the track
// selector, so handing this renderer four tracks is a bridge that forgot to narrow —
// and the honest failure is a refusal naming the count, not whichever rendition the
// map iterated first.
func TestAMediaPlaylistRefusesAWholeLadder(t *testing.T) {
	in := ladder(viewInstant6s)
	in.Protocol = ProtocolMedia

	_, _, err := api.RenderManifest(in)
	if err == nil {
		t.Fatal("a four-track input rendered as one rendition's playlist")
	}
	if !strings.Contains(err.Error(), "one track") {
		t.Errorf("the error does not say what it wanted: %v", err)
	}
}

// --- fixtures -------------------------------------------------------------

// oneTrack is the ladder with Inits narrowed to one rendition, which is exactly what
// internal/output's bridge hands this renderer.
func oneTrack(at time.Time, track api.TrackID) api.ManifestInput {
	in := ladder(at)
	in.Protocol = ProtocolMedia
	in.Inits = map[api.TrackID]api.InitRef{track: in.Inits[track]}
	return in
}
