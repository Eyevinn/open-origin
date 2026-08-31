package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// AnchoredAt and FillBounds are the shared reading of "where a Configuration's
// numbering takes over" — the walk internal/channel, internal/dash and
// internal/hls each restated before this file made it structural. These tests
// hold the two claims a caller has to be able to trust without re-deriving
// them: the earliest Interval wins over a later re-anchor, and the drop rule
// ADR-0002 requires (a truncated span is dropped rather than rendered empty)
// applies identically whichever field a caller takes over on.

func TestAnchoredAtReturnsTheEarliestMatchingIntervalsPosition(t *testing.T) {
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
		func(s span, bound int64) span { s.bound = bound; return s })
}

func TestFillBoundsBoundsEachSpanAtTheNextKeptSpansTakeover(t *testing.T) {
	kept := fillSpans([]span{{takeover: 0}, {takeover: 10}, {takeover: 20}})

	want := []int64{10, 20, OpenBound}
	for i, s := range kept {
		if s.bound != want[i] {
			t.Errorf("span %d bound = %d, want %d", i, s.bound, want[i])
		}
	}
}

func TestFillBoundsDropsASpanTruncatedToNothingByItsSuccessor(t *testing.T) {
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
	kept := fillSpans([]span{{takeover: 0}, {takeover: 5}})

	if got := kept[len(kept)-1].bound; got != OpenBound {
		t.Errorf("the last kept span's bound is %d, want OpenBound — the live Configuration has "+
			"no successor to hand over to", got)
	}
}
