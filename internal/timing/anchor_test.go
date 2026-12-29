package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// PushPast is one line of arithmetic and two claims, and the claims are what
// these tests hold it to: the Interval it restates opens strictly after the
// position it was told to clear, and the map it describes does not move. The
// second is the one a reader has to be able to trust without re-deriving it —
// a push that shifted the map would move every unit of the Configuration a
// whole segment away from the wall-clock instant it arrived at, which is a
// latency regression no manifest would show.

// pushGrid is a 2 s grid at 25 fps on TIME-2's timescale, counted from the
// epoch, which is what makes a grid position and a wall-clock instant the same
// number.
var pushGrid = api.GridConfig{
	SegmentDuration:   2 * VideoTimescale,
	Timescale:         VideoTimescale,
	FrameRate:         api.Rational{Num: 25, Den: 1},
	AvailabilityStart: Epoch(),
}

func TestAnAnchorPushedPastACollidingHandoverKeepsItsMap(t *testing.T) {
	t.Parallel()
	// The shape TestAResolutionChangeKeepsBothProtocolsContinuous measured: two
	// Configurations minted inside one cell against one anchor, the second
	// carrying the first's own pinned pair.
	at := Epoch().Add(38 * time.Second)
	anchor := api.TimingAnchor{PTS: 341120, At: at}
	occupied := SegmentAt(pushGrid, at)

	pushed := PushPast(anchor, pushGrid, occupied)

	if got := SegmentAt(pushGrid, pushed.At); got != occupied+1 {
		t.Errorf("the pushed anchor opens at position %d, want %d — the first position "+
			"the Configuration in front of it does not own", got, occupied+1)
	}
	// The map is the difference between the pinned instant and the pinned
	// timestamp. Both moved by one d, so it did not move at all: a unit whose
	// PTS is p lands on the same grid tick under either anchor.
	before := TicksIn(anchor.At.Sub(Epoch()), pushGrid.Timescale) - anchor.PTS
	after := TicksIn(pushed.At.Sub(Epoch()), pushGrid.Timescale) - pushed.PTS
	if before != after {
		t.Errorf("the pushed anchor states a different PTS-to-grid map (%d, was %d): pushing a "+
			"handover forward must move where the numbering starts and nothing else", after, before)
	}
}

func TestAnAnchorClearOfEveryHandoverIsNotPushed(t *testing.T) {
	t.Parallel()
	// The ordinary case, which is every reconfiguration that is more than one
	// segment from the one before it: nothing to clear, so nothing moves. It is
	// asserted because a push nobody needed would cost a whole segment of live
	// latency on every boundary, silently.
	at := Epoch().Add(40 * time.Second)
	anchor := api.TimingAnchor{PTS: 341120, At: at}

	for _, occupied := range []int64{SegmentAt(pushGrid, at) - 1, SegmentAt(pushGrid, at.Add(-10*time.Second))} {
		if pushed := PushPast(anchor, pushGrid, occupied); pushed != anchor {
			t.Errorf("PushPast past position %d moved the anchor to {pts %d, at %s}, want it untouched",
				occupied, pushed.PTS, pushed.At.UTC().Format(time.RFC3339Nano))
		}
	}
}

func TestAnAnchorBehindItsPredecessorIsPushedClearOfEveryPositionItOwns(t *testing.T) {
	t.Parallel()
	// A push of more than one cell is not reachable from an arrival-snapped
	// anchor, because arrivals only move forwards — but the rule is stated over
	// positions rather than over arrivals, and a rule that only holds for the
	// distance it was measured at is a rule with an unstated bound.
	at := Epoch().Add(38 * time.Second)
	anchor := api.TimingAnchor{PTS: 341120, At: at}
	occupied := SegmentAt(pushGrid, at.Add(6*time.Second))

	pushed := PushPast(anchor, pushGrid, occupied)

	if got := SegmentAt(pushGrid, pushed.At); got != occupied+1 {
		t.Errorf("the pushed anchor opens at position %d, want %d", got, occupied+1)
	}
	if want := anchor.PTS + (occupied+1-SegmentAt(pushGrid, at))*pushGrid.SegmentDuration; pushed.PTS != want {
		t.Errorf("the pushed anchor pins pts %d, want %d — the same span the instant moved by",
			pushed.PTS, want)
	}
}

func TestAnAnchorOnAGridWithNoArithmeticIsNotPushed(t *testing.T) {
	t.Parallel()
	// A grid that states no timescale states no positions either, so there is no
	// collision to resolve. It returns the anchor rather than a zero one: the
	// caller is opening a Configuration, and a fabricated anchor is worse than
	// the one the stream supplied.
	anchor := api.TimingAnchor{PTS: 341120, At: Epoch().Add(38 * time.Second)}
	if pushed := PushPast(anchor, api.GridConfig{}, 0); pushed != anchor {
		t.Errorf("PushPast on an empty grid returned {pts %d, at %s}, want the anchor untouched",
			pushed.PTS, pushed.At.UTC().Format(time.RFC3339Nano))
	}
}

// TestAnAnchorPulledBackToAnAdoptedPositionKeepsItsMap is dev-119's half of the
// pair above. A resumed Configuration reaches its numbering back to the oldest
// position the volume holds, and the one thing that must not move is the map:
// a unit's grid position is read through the anchor, so a PTS→grid that shifted
// by a cell would renumber everything this run is about to write.
func TestAnAnchorPulledBackToAnAdoptedPositionKeepsItsMap(t *testing.T) {
	t.Parallel()
	opened := api.TimingAnchor{PTS: 900_000, At: time.Unix(1_000_000, 0).UTC()}
	opens := SegmentAt(pushGrid, opened.At)

	pulled := PullBackTo(opened, pushGrid, opens-4)
	if got := SegmentAt(pushGrid, pulled.At); got != opens-4 {
		t.Errorf("the pulled anchor opens at position %d, want %d", got, opens-4)
	}
	if got, want := pulled.PTS-opened.PTS, -4*pushGrid.SegmentDuration; got != want {
		t.Errorf("the pulled anchor moved its PTS by %d ticks and its instant by four cells; the "+
			"two have to move together by %d or the map is not the same function", got, want)
	}
}

// TestAnAnchorIsNotPulledForwardIsTheMintCase. Nothing is behind a Configuration
// nobody resumed, and a position at or above where the anchor already opens must
// leave it exactly where the stream put it.
func TestAnAnchorIsNotPulledForwardIsTheMintCase(t *testing.T) {
	t.Parallel()
	opened := api.TimingAnchor{PTS: 900_000, At: time.Unix(1_000_000, 0).UTC()}
	opens := SegmentAt(pushGrid, opened.At)

	if got := PullBackTo(opened, pushGrid, opens); got != opened {
		t.Errorf("an anchor pulled back to the position it already opens at became %+v, want %+v",
			got, opened)
	}
	if got := PullBackTo(opened, pushGrid, opens+3); got != opened {
		t.Errorf("an anchor pulled back to a position above its own became %+v, want %+v", got, opened)
	}
}
