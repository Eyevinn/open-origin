package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestLostAfterIsTheStagesOwn holds the exported LostAfter to the value a paced
// stage actually waits, on the shapes TestALostSessionIsNotReadBeforeTwoFrameIntervals
// pins, so a lane that bounds its wait by LostAfter (#1081) moves when the stage
// does. The inherited row is a stage whose grid is built before any unit, so
// lostAfter reads the built grid's rate rather than the declared one (review
// N5 on #1083).
func TestLostAfterIsTheStagesOwn(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		d         time.Duration
		rate      api.Rational
		inherited bool
	}{
		{time.Second, api.Rational{Num: 15, Den: 1}, false},
		{2 * time.Second, api.Rational{Num: 25, Den: 1}, false},
		{2 * time.Second, api.Rational{Num: 30000, Den: 1001}, false},
		{time.Second, api.Rational{}, false},
		{time.Second, api.Rational{Num: 15, Den: 1}, true},
	} {
		options := videoOnly()
		options.SegmentDuration = int64(row.d/time.Millisecond) * VideoTimescale / 1000
		options.FrameRate = row.rate
		options.InheritedTimeline = row.inherited
		s, err := newStage(options)
		if err != nil {
			t.Fatalf("newStage: %v", err)
		}
		if s.built != row.inherited {
			t.Fatalf("the stage's grid is built %t before any unit, want %t", s.built, row.inherited)
		}
		if got, want := LostAfter(row.d, row.rate), s.lostAfter(); got != want {
			t.Errorf("LostAfter(%s, %d/%d) is %s, and the stage waits %s", row.d, row.rate.Num, row.rate.Den, got, want)
		}
	}
}
