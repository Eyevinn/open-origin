package dash

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The two DASH documents spend api.ManifestInput.RetainedFrom in two different
// places, and the split is the point. A SegmentTimeline enumerates per
// Representation, so it takes each track's own floor. A $Number$ template
// enumerates nothing at all — a client derives every URL from
// availabilityStartTime and d — so the only thing that bounds how far back it
// seeks is @timeShiftBufferDepth, which is an MPD-level attribute and therefore
// has one number to spend across every Representation in the document.
//
// internal/store's retention_test.go (same basename) proves the floor itself —
// that RetainedFrom agrees with which bytes the store actually evicted;
// internal/output's proves the origin wires that floor through against a real
// disk tier rather than falling back to the configured window; internal/hls's
// proves the same field's four cases in the media-playlist renderer. This file
// is the MPD's two renderers' share of it.

// dashViewInstant20s is ten segments past the anchor, so a floor has somewhere
// to move to.
var dashViewInstant20s = renderEpoch.Add(20 * time.Second)

// TestASegmentTimelineStartsAtTheRetentionFloor: an S run is an assertion, so
// the bottom of it has to be a position the node can still serve. This is where
// naming a position nothing holds costs the most — a $Number$ client finds a 404
// at the end of arithmetic it did itself, and a timeline client was told the
// segment was there.
func TestASegmentTimelineStartsAtTheRetentionFloor(t *testing.T) {
	in := input(dashViewInstant20s)
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstDashSegment + 6}

	block := representationBlock(t, mustRenderTimeline(t, in), "v720")
	if want := `t="` + decimalDash(dashSegmentTime(firstDashSegment+6)) + `"`; !strings.Contains(block, want) {
		t.Errorf("the S run does not start at the floor (%s):\n%s", want, block)
	}
	if unwanted := `t="` + decimalDash(dashSegmentTime(firstDashSegment)) + `"`; strings.Contains(block, unwanted) {
		t.Errorf("the S run still starts below the floor (%s):\n%s", unwanted, block)
	}
	if want := `r="3"`; !strings.Contains(block, want) {
		t.Errorf("the S run does not cover the four segments above the floor (%s):\n%s", want, block)
	}
}

// TestOneTracksFloorDoesNotTrimAnothersRun is the per-Representation half. A
// quota refuses whichever pack was open, which is one track's partition, so the
// audio Representation keeps its own run when the video one loses a partition —
// the same blast-radius rule ADR-0012 draws for production.
func TestOneTracksFloorDoesNotTrimAnothersRun(t *testing.T) {
	in := input(dashViewInstant20s)
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstDashSegment + 6}

	block := representationBlock(t, mustRenderTimeline(t, in), "a-main")
	if want := `t="` + decimalDash(dashSegmentTime(firstDashSegment)) + `"`; !strings.Contains(block, want) {
		t.Errorf("a-main's run does not start where its own window does (%s) — v720's floor is "+
			"not its floor:\n%s", want, block)
	}
}

// TestATrackWithNoFloorKeepsTheConfiguredWindowInTheTimeline: absence means
// nobody is claiming, and a golden, an adapter compiled before the field existed
// and a view service with no local tier all render as they did before it.
func TestATrackWithNoFloorKeepsTheConfiguredWindowInTheTimeline(t *testing.T) {
	in := input(dashViewInstant20s)
	// A claim about a rendition this document does not carry, so the map is
	// non-nil and the lookup still misses.
	in.RetainedFrom = map[api.TrackID]int64{"v1080": firstDashSegment + 6}

	block := representationBlock(t, mustRenderTimeline(t, in), "v720")
	if want := `t="` + decimalDash(dashSegmentTime(firstDashSegment)) + `"`; !strings.Contains(block, want) {
		t.Errorf("an unclaimed track's run does not start at %s:\n%s", want, block)
	}
}

// TestTheAdvertisedDepthIsClampedByTheWorstFloor is the MPD-level half.
// @timeShiftBufferDepth is a promise about every Representation at once — a
// client that seeks to the back of the buffer expects whichever rendition it
// switches to to have bytes there — so the depth is sized by the track that
// holds the least, not by the one that holds the most.
//
// The two floors here are twelve seconds apart, so a depth taken from the wrong
// one is a different literal rather than a rounding.
func TestTheAdvertisedDepthIsClampedByTheWorstFloor(t *testing.T) {
	at := renderEpoch.Add(time.Minute)
	in := input(at)
	in.Window = api.Window{From: at.Add(-40 * time.Second)}
	in.RetainedFrom = map[api.TrackID]int64{
		"v720":   firstDashSegment + 25, // 10s of depth left at the view instant
		"a-main": firstDashSegment + 19, // 22s
	}

	body := mustRender(t, in)
	if want := `timeShiftBufferDepth="PT10S"`; !strings.Contains(body, want) {
		t.Errorf("the MPD does not carry %s — the depth follows the luckiest track rather than "+
			"the worst:\n%s", want, body)
	}
}

// TestADepthClampAppliesToBothDocuments: the two MPDs describe one packaging and
// must never disagree about how far back a client may seek, however differently
// they address the segments in between.
func TestADepthClampAppliesToBothDocuments(t *testing.T) {
	at := renderEpoch.Add(time.Minute)
	in := input(at)
	in.Window = api.Window{From: at.Add(-40 * time.Second)}
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstDashSegment + 25, "a-main": firstDashSegment + 25}

	for name, body := range map[string]string{
		"manifest.mpd": mustRender(t, in),
		"timeline.mpd": mustRenderTimeline(t, in),
	} {
		if want := `timeShiftBufferDepth="PT10S"`; !strings.Contains(body, want) {
			t.Errorf("%s does not carry %s:\n%s", name, want, body)
		}
	}
}

// TestADepthClampIgnoresFloorsForTracksThisDocumentDoesNotCarry: a per-track
// media document narrows Inits to one rendition, so a floor for a track that is
// not in this document is a claim about somebody else's manifest.
func TestADepthClampIgnoresFloorsForTracksThisDocumentDoesNotCarry(t *testing.T) {
	at := renderEpoch.Add(time.Minute)
	in := input(at)
	in.Window = api.Window{From: at.Add(-40 * time.Second)}
	in.Inits = map[api.TrackID]api.InitRef{"a-main": in.Inits["a-main"]}
	in.RetainedFrom = map[api.TrackID]int64{
		"v720":   firstDashSegment + 25,
		"a-main": firstDashSegment + 19,
	}

	body := mustRender(t, in)
	if want := `timeShiftBufferDepth="PT22S"`; !strings.Contains(body, want) {
		t.Errorf("the MPD does not carry %s — it spent a floor for a track it does not describe:\n%s",
			want, body)
	}
}

// TestADepthIsNeverWidenedByAFloorBelowTheWindow: the floor narrows what an
// operator configured and never widens it. A node holding an hour when the
// operator asked for forty seconds advertises forty seconds.
func TestADepthIsNeverWidenedByAFloorBelowTheWindow(t *testing.T) {
	at := renderEpoch.Add(time.Minute)
	in := input(at)
	in.Window = api.Window{From: at.Add(-40 * time.Second)}
	unclamped := mustRender(t, in)

	in.RetainedFrom = map[api.TrackID]int64{"v720": firstDashSegment, "a-main": firstDashSegment}
	if clamped := mustRender(t, in); clamped != unclamped {
		t.Errorf("a floor below the window changed the MPD:\n%s\n---\n%s", unclamped, clamped)
	}
}

// TestADepthClampedToNothingIsStillOneSegment: a node that holds only its
// newest segment states the floor the depth has always had rather than PT0S,
// which is a buffer a client cannot seek within at all. A node that has lost
// everything lists nothing, and is no document (dev-338).
func TestADepthClampedToNothingIsStillOneSegment(t *testing.T) {
	at := renderEpoch.Add(time.Minute)
	in := input(at)
	in.Window = api.Window{From: at.Add(-40 * time.Second)}
	newest := timing.SegmentAt(in.Grid, at) - 1
	in.RetainedFrom = map[api.TrackID]int64{"v720": newest, "a-main": newest}

	body := mustRender(t, in)
	if want := `timeShiftBufferDepth="PT2S"`; !strings.Contains(body, want) {
		t.Errorf("the MPD does not carry %s:\n%s", want, body)
	}

	in.RetainedFrom = map[api.TrackID]int64{"v720": firstDashSegment + 500, "a-main": firstDashSegment + 500}
	if body, _, err := renderNumber(in); !errors.Is(err, api.ErrNothingListed) {
		t.Errorf("a node that has lost everything: err = %v, want api.ErrNothingListed; body:\n%s", err, body)
	}
}

// TestTheDepthClampRendersTheSameBytesEveryTime: worstRetainedFrom walks a map,
// and a max over a map is order-independent — but so is every other bug that
// only shows up one run in thirty. HA-4 requires the bytes to be stable, and 32
// renders is what this package's other order tests use.
func TestTheDepthClampRendersTheSameBytesEveryTime(t *testing.T) {
	at := renderEpoch.Add(time.Minute)
	in := input(at)
	in.Window = api.Window{From: at.Add(-40 * time.Second)}
	in.RetainedFrom = map[api.TrackID]int64{
		"v720":   firstDashSegment + 25,
		"a-main": firstDashSegment + 19,
	}

	first := mustRender(t, in)
	firstTimeline := mustRenderTimeline(t, in)
	for range 32 {
		if again := mustRender(t, in); again != first {
			t.Fatalf("two renders of one input differ:\n%s\n---\n%s", first, again)
		}
		if again := mustRenderTimeline(t, in); again != firstTimeline {
			t.Fatalf("two timeline renders of one input differ:\n%s\n---\n%s", firstTimeline, again)
		}
	}
}
