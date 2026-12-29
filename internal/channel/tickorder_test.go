package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheFillClosesTheLandedPositionOnTheTickItsDeadlineFalls is what the GEN-4
// ordering in the deadline poll buys (sink.go: fillLost before CheckDeadlines),
// pinned by its outcome rather than its call order (dev-1046).
//
// The position a track's loss landed in holds real media and is the ingest's.
// Its ordinary closure is the next position's first unit, and on a fillable
// outage that unit is the fill's. Its deadline is its end plus
// timing.DeadlineGraceSegments·d, and a silent loss is decided the loss timeout
// after the track's last arrival, which at the schema's default is the same two
// segments. So when a track's last unit lands within one poll of its position's
// end, the verdict and the deadline come due on one tick. The fill running first
// delivers into the next position and closes the landed one the ordinary way.
// The backstop running first gives it up instead, and
// open_origin_segments_missed_deadline_total moves for a position nothing was late
// for.
//
// The reach-back (fillBacklog) does not hold this, which is why
// TestAFillableOutageMissesAtMostOnePositionPerTrack stays green under the swap:
// it bounds where the fill starts, and the landed position is below that start
// in either order. Only the order decides who closes it.
//
// Nothing here computes the deadline. The same feed on a channel with no
// generator leaves each landed position to the backstop, and the tick it gives
// that position up on is its deadline. In this capture the video renditions
// share the tick. a-main's last unit lands just past a boundary, most of a
// segment before its position's end, so its verdict comes a tick before its
// deadline and the order is not what saves it.
func TestTheFillClosesTheLandedPositionOnTheTickItsDeadlineFalls(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))

	unfilled, backstop := startStampedLadder(t, func(*SinkOptions) {})
	unfilled.feed(units)
	unfilled.starve(lastArrival + 3*fillTimeout)
	if err := unfilled.stop(); err != nil {
		t.Fatalf("Drain, unfilled arm: %v", err)
	}

	run, fill := startStampedLadder(t, filled)
	run.feed(units)
	run.starve(lastArrival + 3*fillTimeout)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain, filled arm: %v", err)
	}

	var shared []api.TrackID
	for _, track := range ladderTrackIDs() {
		gaveUp, filledFrom := unfilled.states.missed[track], run.states.filled[track]
		if len(gaveUp) == 0 || len(filledFrom) == 0 || filledFrom[0] != gaveUp[0]+1 {
			t.Fatalf("track %s: the unfilled backstop first gave up %v and the fill starts at %v; the "+
				"case needs the fill's first position to be the one after the landed one",
				track, gaveUp, filledFrom)
		}
		if !fill.first[track].Equal(backstop.first[track]) {
			continue
		}
		shared = append(shared, track)
		if missed := run.states.missed[track]; len(missed) != 0 {
			t.Errorf("track %s: the backstop gave up %v, want none: the loss and landed position %d's "+
				"deadline fell on one tick (%s), and the fill must close it before the backstop rules "+
				"on it (GEN-4)", track, missed, gaveUp[0], fill.first[track].Sub(sinkEpoch))
		}
	}
	if len(shared) == 0 {
		t.Fatalf("no track's loss was decided on its landed position's deadline (fills %v, deadlines %v), "+
			"so the order between them decides nothing here", fill.first, backstop.first)
	}
}

// firstStamp is the scripted instant a track was first filled or first missed,
// which recordingStates keeps as positions only.
type firstStamp struct {
	clock timing.Clock
	first map[api.TrackID]time.Time
}

func (f *firstStamp) stamp(track api.TrackID) {
	if _, seen := f.first[track]; !seen {
		f.first[track] = f.clock.Now()
	}
}

// stampedStates wraps the run's recordingStates: a filled arm stamps fills, an
// unfilled one stamps misses. Both are called on the sink's goroutine and read
// after Drain, as recordingStates' own fields are.
type stampedStates struct {
	*recordingStates
	fills, misses *firstStamp
}

func (s *stampedStates) SegmentFilled(track api.TrackID, seg int64) {
	s.fills.stamp(track)
	s.recordingStates.SegmentFilled(track, seg)
}

func (s *stampedStates) SegmentMissed(track api.TrackID, seg int64) {
	s.misses.stamp(track)
	s.recordingStates.SegmentMissed(track, seg)
}

// startStampedLadder is startLadderWith with the reporter wrapped. It returns
// the misses' stamps on a channel with no generator and the fills' on one with.
func startStampedLadder(t *testing.T, adjust func(*SinkOptions)) (*starvedRun, *firstStamp) {
	t.Helper()
	var stamps *firstStamp
	run := startLadderWith(t, func(o *SinkOptions) {
		adjust(o)
		inner := o.Report.(*recordingStates)
		fills := &firstStamp{clock: inner.clk, first: map[api.TrackID]time.Time{}}
		misses := &firstStamp{clock: inner.clk, first: map[api.TrackID]time.Time{}}
		o.Report = &stampedStates{recordingStates: inner, fills: fills, misses: misses}
		stamps = misses
		if o.Slate != nil {
			stamps = fills
		}
	})
	return run, stamps
}
