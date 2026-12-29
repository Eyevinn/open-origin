package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// AnchoredAt and FillBounds are the shared reading of "where a Configuration's
// numbering takes over" — the walk internal/channel, internal/dash and
// internal/hls each restated before this file made it structural. These tests
// hold the two claims a caller has to be able to trust without re-deriving
// them: the earliest Interval wins over a later re-anchor, and the drop rule
// ADR-0002 requires (a truncated span is dropped rather than rendered empty)
// applies identically whichever field a caller takes over on.

func TestAnchoredAtReturnsTheEarliestMatchingIntervalsPosition(t *testing.T) {
	t.Parallel()
	// A later Interval under the same ConfigID is a re-anchor, not a second
	// handover, so the first row on the log — not the one with the largest
	// position — is the answer.
	first := api.TimingAnchor{PTS: 0, At: Epoch().Add(10 * time.Second)}
	reanchor := api.TimingAnchor{PTS: 0, At: Epoch().Add(40 * time.Second)}
	events := []api.TimelineEvent{
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: first, Opened: first.At},
		api.IntervalOpened{ConfigID: 1, IntervalID: 2, Anchor: reanchor, Opened: reanchor.At},
	}

	position, found := AnchoredAt(events, 1, pushGrid)

	if !found {
		t.Fatalf("AnchoredAt on a ConfigID with an Interval on the log reported not found")
	}
	if want := SegmentAt(pushGrid, first.At); position != want {
		t.Errorf("AnchoredAt returned %d, want %d — the first Interval's position, not the "+
			"re-anchor's %d", position, want, SegmentAt(pushGrid, reanchor.At))
	}
}

func TestAnchoredAtIgnoresAnotherConfigurationsIntervals(t *testing.T) {
	t.Parallel()
	at := Epoch().Add(10 * time.Second)
	events := []api.TimelineEvent{
		api.IntervalOpened{ConfigID: 2, IntervalID: 1, Anchor: api.TimingAnchor{At: at}, Opened: at},
	}

	if position, found := AnchoredAt(events, 1, pushGrid); found {
		t.Errorf("AnchoredAt(events, 1, ...) reported found at %d off a log holding only "+
			"ConfigID 2's Interval", position)
	}
}

func TestAnchoredAtReportsNotFoundWithNoIntervalOnTheLog(t *testing.T) {
	t.Parallel()
	position, found := AnchoredAt(nil, 1, pushGrid)

	if found {
		t.Errorf("AnchoredAt reported found (position %d) off an empty log", position)
	}
	if position != 0 {
		t.Errorf("AnchoredAt returned position %d on a not-found answer, want 0", position)
	}
}

// span is a minimal takeover-and-bound pair, standing in for both
// timing.ConfigSpan's Handover/Bound and internal/dash's start/Bound so
// FillBounds' single test proves the rule for both fields it is asked to fill.
type span struct {
	takeover int64
	bound    int64
}

func fillSpans(spans []span) []span {
	return FillBounds(spans,
		func(s span) int64 { return s.takeover },
		func(span) api.GridConfig { return pushGrid },
		func(s span, bound int64) span { s.bound = bound; return s })
}

func TestFillBoundsBoundsEachSpanAtTheNextKeptSpansTakeover(t *testing.T) {
	t.Parallel()
	kept := fillSpans([]span{{takeover: 0}, {takeover: 10}, {takeover: 20}})

	want := []int64{10, 20, OpenBound}
	for i, s := range kept {
		if s.bound != want[i] {
			t.Errorf("span %d bound = %d, want %d", i, s.bound, want[i])
		}
	}
}

func TestFillBoundsDropsASpanTruncatedToNothingByItsSuccessor(t *testing.T) {
	t.Parallel()
	// ADR-0002 snaps an anchor down to a grid boundary, so two Configurations
	// can overlap; the later one wins and the earlier one, truncated to zero
	// positions, is dropped rather than kept empty. Position 10 owns nothing
	// once position 10 also opens the next span.
	kept := fillSpans([]span{{takeover: 0}, {takeover: 10}, {takeover: 10}})

	if len(kept) != 2 {
		t.Fatalf("FillBounds kept %d spans, want 2 — the span truncated to nothing must be dropped", len(kept))
	}
	for i := 1; i < len(kept); i++ {
		if kept[i-1].takeover >= kept[i].takeover {
			t.Errorf("kept spans %d and %d have takeovers %d and %d, want strictly increasing",
				i-1, i, kept[i-1].takeover, kept[i].takeover)
		}
	}
}

func TestFillBoundsLeavesTheLastKeptSpanOpen(t *testing.T) {
	t.Parallel()
	kept := fillSpans([]span{{takeover: 0}, {takeover: 5}})

	if got := kept[len(kept)-1].bound; got != OpenBound {
		t.Errorf("the last kept span's bound is %d, want OpenBound — the live Configuration has "+
			"no successor to hand over to", got)
	}
}

// Shortfalls is what lets a document state a short position's real duration
// from the log alone (dev-70, ARC-3). The two claims a renderer trusts it for: only
// a row answered with the short policy contributes — a padded or spliced
// position is full length — and where two rows name one position the later one
// by At is the answer, whichever order the slice happens to hold them in.
func TestShortfallsReadOnlyThisTracksShortRowsAndTheLatestRowWins(t *testing.T) {
	t.Parallel()
	at := Epoch().Add(10 * time.Second)
	events := []api.TimelineEvent{
		// The later row first, so the answer is by At and not by position in
		// the slice.
		api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 10, Policy: api.ConcealShort,
			Shortfall: 500 * time.Millisecond, Concealed: at.Add(time.Second)},
		api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 10, Policy: api.ConcealShort,
			Shortfall: 1600 * time.Millisecond, Concealed: at},
		// Padded: full length by construction.
		api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 11, Policy: api.ConcealPad,
			Shortfall: time.Second, Concealed: at},
		// Short, then superseded by a splice.
		api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 12, Policy: api.ConcealShort,
			Shortfall: time.Second, Concealed: at},
		api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 12, Policy: api.ConcealSplice,
			Shortfall: time.Second, Concealed: at.Add(time.Second)},
		// Another Configuration, another track.
		api.SegmentConcealed{ConfigID: 2, Track: "v720", Position: 13, Policy: api.ConcealShort,
			Shortfall: time.Second, Concealed: at},
		api.SegmentConcealed{ConfigID: 1, Track: "a-main", Position: 14, Policy: api.ConcealShort,
			Shortfall: time.Second, Concealed: at},
	}

	got := Shortfalls(api.ManifestInput{Events: events}, 1, "v720")

	if len(got) != 1 || got[10] != 500*time.Millisecond {
		t.Errorf("Shortfalls = %v, want position 10 alone at 500ms — the later of its two rows, "+
			"and nothing for a padded, spliced, other-Configuration or other-track position", got)
	}
}
