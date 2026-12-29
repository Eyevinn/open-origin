package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestReorderedFeedOnACutClockOpensNoIntervalAtEachIDR is dev-2027: video sent in
// decode order on a clock cut to 1 ms, with no step, its audio about one
// segment behind. Each IDR's offset from its baseline moves by the cut alone
// (under one quantum), and the frame after it in decode order, three frames
// on, always read nearer the IDR, so every IDR was judged a jump and opened an
// Interval; the late audio then landed on each replaced anchor, carried with
// no Boundary, which law 2 reads as a move without one. A feed that never
// steps opens no Interval, and law 2 holds on it with or without its audio.
func TestReorderedFeedOnACutClockOpensNoIntervalAtEachIDR(t *testing.T) {
	feed := timingshapes.Feed{Family: "lead", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 30000, Den: 1001},
		Declared: true, GOP: 15, Segment: 500500 * time.Microsecond, Frames: 150,
		Legs: []timingshapes.Leg{{ID: timingshapes.V720}}, StepAt: -1, Phase: 339 * time.Millisecond,
		Clock: 90, Audio: true, AudioLead: -489 * time.Millisecond, Reorder: 2}
	for _, audio := range []bool{true, false} {
		feed.Audio = audio
		r := runOracle(t, feed)
		if r.fault != nil {
			t.Fatalf("audio %v: %s", audio, r.fault)
		}
		if moved := boundaryUnits(r.placed); len(moved) != 0 {
			t.Errorf("audio %v: a feed that never steps opened %d Intervals, the first at %s pts %d",
				audio, len(moved), moved[0].Unit.TrackID, moved[0].Unit.PTS)
		}
		if why := boundaryOnEveryMove(r); why != "" {
			t.Errorf("audio %v: law 2: %s", audio, why)
		}
	}
}
