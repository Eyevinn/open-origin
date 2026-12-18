package hls

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// How long a retired Configuration goes on being listed, asserted rather than
// assumed — the media playlist's half of internal/dash's retirement_test.go.
//
// The PRD's survey said HLS has no equivalent rule. It has one, and it is
// stated in configuration.go:88-95 rather than implemented as a step: a
// Configuration whose handover has left the window lists nothing, and
// `mediaRuns` drops a Configuration that lists nothing. So the claim here is the
// same claim internal/dash makes and it has to come out the same number — the
// retired Configuration is served for **exactly one time-shift window** after
// its handover — but it is reached by a different mechanism, which is exactly
// why it is asserted separately rather than argued from the MPD.
//
// The three frozen instants are internal/dash's, one window apart, and in this
// document each of them is a different set of tags:
//
//   - **inside the window** — two EXT-X-MAP tags, the retired Configuration's
//     first, and the boundary's EXT-X-DISCONTINUITY listed on the segment that
//     begins the new Configuration.
//   - **at the boundary** — one window past the handover. The retired
//     Configuration lists nothing, so its EXT-X-MAP is gone; the boundary
//     segment is now the first segment listed, so it still carries the
//     discontinuity tag and EXT-X-DISCONTINUITY-SEQUENCE is still what it was.
//   - **one segment past** — the tag-carrying segment has left the window, and
//     the header takes its count over. This is the transition
//     discontinuitySeq's "strictly before" exists for, and the only instant at
//     which it is visible.
//
// Read together, the three say the thing neither the header nor the tag can say
// alone: the discontinuity sequence number a client computes for the boundary
// segment is one number for that segment's whole life in the window, and the
// count survives the segment that carried it.

// retirementWindow is the window `ladder` configures, restated so the arithmetic
// reads against one name.
const retirementWindow = time.Minute

// The three view instants, as offsets from the handover.
const (
	retirementInside   = 30 * time.Second
	retirementBoundary = retirementWindow
	retirementPast     = retirementWindow + 2*time.Second
)

// TestARetiredConfigurationIsListedForExactlyOneWindow is the claim, at the
// three instants and as bytes.
func TestARetiredConfigurationIsListedForExactlyOneWindow(t *testing.T) {
	retiredMap := `#EXT-X-MAP:URI="../1/v720/init-1.mp4"`

	for _, instant := range []struct {
		name    string
		offset  time.Duration
		maps    int
		retired bool
		// tagged reports whether the boundary segment is still listed, and so
		// still carries its own EXT-X-DISCONTINUITY; header is the count the
		// document's own EXT-X-DISCONTINUITY-SEQUENCE states.
		tagged bool
		header int
	}{
		{"inside", retirementInside, 2, true, true, 0},
		{"boundary", retirementBoundary, 1, false, true, 0},
		{"one-segment-past", retirementPast, 1, false, false, 1},
	} {
		t.Run(instant.name, func(t *testing.T) {
			body := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(instant.offset)))
			testgolden.Assert(t, "v720.m3u8", []byte(body))

			// Each tag asserted beside the golden, because a golden rewritten
			// with -update accepts every change at once and names none of them.
			if got := strings.Count(body, "#EXT-X-MAP:"); got != instant.maps {
				t.Errorf("the playlist carries %d EXT-X-MAP tags, want %d:\n%s",
					got, instant.maps, body)
			}
			if got := strings.Contains(body, retiredMap); got != instant.retired {
				t.Errorf("the retired Configuration's init named = %v, want %v:\n%s",
					got, instant.retired, body)
			}
			if got := strings.Contains(body, "../1/v720/"); got != instant.retired {
				t.Errorf("the retired Configuration's segments listed = %v, want %v:\n%s",
					got, instant.retired, body)
			}

			// The discontinuity tag and the header are two halves of one
			// number, so they are read as a pair: the tag leaves with the
			// segment that carries it and the header takes its count over in
			// the same document.
			if got := strings.Count(body, "#EXT-X-DISCONTINUITY\n"); got != boolToInt(instant.tagged) {
				t.Errorf("the playlist carries %d EXT-X-DISCONTINUITY tags, want %d:\n%s",
					got, boolToInt(instant.tagged), body)
			}
			if got := discontinuitySequenceOf(body); got != instant.header {
				t.Errorf("EXT-X-DISCONTINUITY-SEQUENCE = %d, want %d:\n%s",
					got, instant.header, body)
			}

			// And what a client actually computes for the boundary segment is
			// the same number at all three instants, which is the claim the
			// two tags exist to make jointly. Where the segment has left the
			// window the header alone is that number.
			boundary := "../2/v720/" + decimal(int(hlsHandover)) + ".m4s"
			number, listed := discontinuityNumberOf(body, boundary, instant.header)
			if !listed {
				number = instant.header
			}
			if number != 1 {
				t.Errorf("the boundary segment's discontinuity sequence number is %d, want 1:\n%s",
					number, body)
			}
		})
	}
}

// TestARetiredConfigurationLeavesExactlyOneWindowAfterItsHandover is the half a
// frozen instant cannot see, and it is the number internal/dash's own sweep has
// to agree with: a playlist and an MPD that retired a Configuration at different
// instants would be two documents describing two windows of one channel.
//
// A Configuration that stopped being listed and came back is the failure this
// sweep catches and a single instant cannot: a media sequence number is the
// previous plus one, so a Configuration reappearing below the live one is a
// document whose numbering stops naming grid positions.
func TestARetiredConfigurationLeavesExactlyOneWindowAfterItsHandover(t *testing.T) {
	listed, gone := 0, time.Time{}
	for step := range 45 {
		at := hlsHandoverAt.Add(time.Duration(step) * 2 * time.Second)
		body := mustRender(t, reconfiguredTrack(at))

		if !strings.Contains(body, "../1/v720/") {
			if gone.IsZero() {
				gone = at
			}
			continue
		}
		if !gone.IsZero() {
			t.Fatalf("the retired Configuration stopped being listed at %s and came back at %s:\n%s",
				gone, at, body)
		}
		listed++
	}

	if gone.IsZero() {
		t.Fatal("the retired Configuration was listed at every sampled instant, so this measured nothing")
	}
	if want := hlsHandoverAt.Add(retirementWindow); !gone.Equal(want) {
		t.Errorf("the retired Configuration stopped being listed at %s, want %s — exactly one %s"+
			" window after its handover", gone, want, retirementWindow)
	}
	if want := int(retirementWindow / (2 * time.Second)); listed != want {
		t.Errorf("the retired Configuration was listed at %d refreshes, want %d — one window at d = 2s",
			listed, want)
	}
}

// TestTheDiscontinuityCountSurvivesTheSegmentThatCarriedIt is the assertion the
// three goldens make as bytes, stated as the relation a reader can check.
//
// EXT-X-DISCONTINUITY-SEQUENCE counts the boundaries *strictly before* the first
// segment listed, and that is what keeps it consistent as the window slides onto
// a boundary and then past it. While the boundary segment is listed it carries
// its own tag and the header stays where it was; the instant that segment leaves
// the window the tag goes with it and the header takes it over. Neither half is
// enough: a header that counted the boundary while its tag was still listed
// would double-count it, and one that never took it over would lose it.
func TestTheDiscontinuityCountSurvivesTheSegmentThatCarriedIt(t *testing.T) {
	boundary := "../2/v720/" + decimal(int(hlsHandover)) + ".m4s"

	// The two consecutive refreshes the transition happens between. At the
	// first the boundary segment is the oldest listed; at the second it has
	// gone.
	before := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(retirementBoundary)))
	after := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(retirementPast)))

	if !strings.Contains(before, boundary) {
		t.Fatalf("the boundary segment is not listed at the window's own edge:\n%s", before)
	}
	if strings.Contains(after, boundary) {
		t.Fatalf("the boundary segment is still listed one segment past the edge:\n%s", after)
	}
	if got, want := discontinuitySequenceOf(before), 0; got != want {
		t.Errorf("the header counts %d boundaries while the boundary segment carries its own tag,"+
			" want %d:\n%s", got, want, before)
	}
	if got, want := discontinuitySequenceOf(after), 1; got != want {
		t.Errorf("the header counts %d boundaries after the tag-carrying segment left, want %d:\n%s",
			got, want, after)
	}
	if got, want := strings.Count(after, "#EXT-X-DISCONTINUITY\n"), 0; got != want {
		t.Errorf("the playlist states %d discontinuity tags once the boundary left, want %d:\n%s",
			got, want, after)
	}
}

// TestRenderMediaTakesNoArgumentBeyondItsInput is the negative the adoption work
// owes this package, stated as a compile-time fact rather than as a comment.
//
// A carriage policy is a channel's declaration, and the temptation is to hand it
// to the renderer so a playlist can say which sample entries its segments use. A
// playlist cannot need to: the carriage is in the init the EXT-X-MAP names, and
// an init is immutable within a Configuration (ADR-0004) — so the document
// already points at the answer. Taking the policy as an argument would make
// renderMedia a function of something api.ManifestInput does not carry, which is
// a store read at render time on a view-role node with no channels running
// (ARC-3), and two nodes rendering one instant differently (HA-4).
func TestRenderMediaTakesNoArgumentBeyondItsInput(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(retirementInside))

	// Handing renderMedia to something typed api.RendererFunc is the assertion,
	// and it is made at compile time: a renderer that grew an argument, or that
	// took a store or a carriage lookup, would not be one of these.
	assertRendersFromItsInputAlone(t, renderMedia, in)
}

// assertRendersFromItsInputAlone is where the shape is pinned: the parameter is
// api.RendererFunc, so the call site is a compile-time statement about the
// renderer's signature, and the body is the runtime half — one input is one
// answer, however many times it is asked (HA-4).
func assertRendersFromItsInputAlone(t *testing.T, render api.RendererFunc, in api.ManifestInput) {
	t.Helper()

	first, _, err := render(in)
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	for range 32 {
		again, _, err := render(in)
		if err != nil {
			t.Fatalf("rendering: %v", err)
		}
		if string(again) != string(first) {
			t.Fatalf("two renders of one input differ:\n%s\n---\n%s", first, again)
		}
	}
}

// --- helpers --------------------------------------------------------------

// discontinuitySequenceOf is the count the document's own header states, and
// zero when there is no header at all — which is the same statement, written the
// way the library writes it when the count is zero.
func discontinuitySequenceOf(playlist string) int {
	rest, found := cutPrefix(playlist, "#EXT-X-DISCONTINUITY-SEQUENCE:")
	if !found {
		return 0
	}
	value := 0
	for _, c := range rest {
		if c < '0' || c > '9' {
			break
		}
		value = value*10 + int(c-'0')
	}
	return value
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
