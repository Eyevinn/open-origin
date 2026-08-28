package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// internal/channel's pace_test.go (same basename) proves the other half: that a
// node which reads live sockets turns this on and a harness replaying a fixture
// does not, and that the two differ in nothing else.
//
// Pacing is the answer to one measured defect: a live feed delivered faster than
// real time places media at grid positions the wall clock has not reached yet,
// and a restart's anchor — snapped from arrival (ADR-0002) — then lands *behind*
// what the channel already published. internal/channel's
// TestARestartBehindWhatWasPublishedRefusesNoSegment is that collision end to
// end; these are the stage's own half of it.
//
// The rule is one sentence: a paced stage does not hand a unit downstream until
// the wall clock has passed the grid instant it landed on. It is not a clamp and
// it is not a drop — the unit keeps its position, it waits for it.
//
// Nothing here reads a Clock, and that is deliberate rather than incidental. A
// live ingest stamps ArrivalTS from the node's one clock as it reads the socket
// (internal/ingest's branch.read), so the newest arrival this stage has seen *is*
// the wall clock, measured at the only place in the pipeline that has it. Asking
// for a second reading would put a clock in a package whose charter says nothing
// below cmd/ constructs one, and would make the stage's output depend on how
// promptly a goroutine woke up rather than on the stream.

// burstEpoch is stageEpoch: 11:00:00.6, six tenths past a two-second boundary, so
// the anchor snaps down to 11:00:00 and a healthy feed's grid instants run six
// tenths of a second *behind* their own arrivals. That residual is why pacing is
// a no-op on the feed TestPacingHoldsNothingBackOnAFeedArrivingAtItsOwnRate
// describes, and it is ADR-0002's, not this fixture's.

// burstFeed is one video track delivered factor times faster than it plays.
// factor 1 is a feed arriving at its own rate.
func burstFeed(frames int, factor int64) []api.MediaUnit {
	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		pts := int64(frame) * videoStep
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     pts,
			DTS:     pts,
			ArrivalTS: stageEpoch.Add(time.Duration(pts) * time.Second /
				time.Duration(MPEG2TSTimescale*factor)),
			RandomAccess: frame%ladderGOP == 0,
		})
	}
	return units
}

// gridInstant is the wall-clock instant a placed unit's grid position names: the
// instant a player asking for the live edge would have to have reached to want
// it.
func gridInstant(t *testing.T, unit GridUnit) time.Time {
	t.Helper()

	trackGrid, err := unit.Grid.Track(unit.Grid.Config().Timescale)
	if err != nil {
		t.Fatalf("the grid in its own timescale: %v", err)
	}
	return unit.Grid.InstantOf(
		unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, trackGrid.Timescale), trackGrid.Timescale)
}

// leadOver is how far past an instant the placed units reach — the number the
// live defect is measured in.
func leadOver(t *testing.T, placed []GridUnit, clock time.Time) time.Duration {
	t.Helper()

	var lead time.Duration
	for _, unit := range placed {
		if ahead := gridInstant(t, unit).Sub(clock); ahead > lead {
			lead = ahead
		}
	}
	return lead
}

// TestALiveFeedIsNotPlacedAheadOfTheWallClock is the fix, stated as the property
// it establishes.
//
// Sixteen seconds of media delivered in four is what `ffmpeg` does on the first
// second of a feed — `speed=2.37x` in retired-00-ffmpeg.log, before -re pacing
// settles — exaggerated until the gap is unmissable. Unpaced, every one of those
// four hundred frames is placed at once and the newest sits eleven seconds in the
// future; that is what TestABurstDeliveredFeedIsNotADiscontinuity asserts, and it
// stays true, because a replayed capture is not a live ingest and must not be
// held.
//
// Paced, the same four hundred frames are placed only as the clock reaches them.
// Nothing is dropped for being early and nothing is judged implausible: the units
// waiting are content, and the run ends before the clock reaches the last of them
// only because the fixture stops feeding.
func TestALiveFeedIsNotPlacedAheadOfTheWallClock(t *testing.T) {
	const frames = 400 // sixteen seconds of media at 25 fps

	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true
	options.Report = report

	units := burstFeed(frames, 4)
	placed := runStage(t, units, options)

	// The clock, as the stream itself reported it: the newest arrival the stage
	// ever saw.
	clock := units[len(units)-1].ArrivalTS

	if lead := leadOver(t, placed, clock); lead != 0 {
		t.Errorf("a paced feed placed media %s past the wall clock; the grid may not run ahead of it", lead)
	}
	if len(placed) == 0 || len(placed) >= frames {
		t.Errorf("the stage placed %d of %d units; a burst four times real time must be held back, not dropped and not passed through",
			len(placed), frames)
	}

	// Pacing is not classification. A burst is still not a discontinuity, and a
	// unit waiting for its position is still content.
	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Errorf("a paced burst opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if len(report.implausible) != 0 {
		t.Errorf("the stage refused %d units of an intact timeline, want 0", len(report.implausible))
	}

	// And what it did place, it placed in order and lost nothing in the middle:
	// the released units are the front of the feed, not a sample of it.
	for i, unit := range placed {
		if want := units[i].PTS; unit.Unit.PTS != want {
			t.Fatalf("placed unit %d carries pts %d, want %d — pacing reordered or skipped the feed",
				i, unit.Unit.PTS, want)
		}
	}
}

// TestPacingHoldsNothingBackOnAFeedArrivingAtItsOwnRate is the cost side of the
// same rule, and the reason it can be on for every live channel rather than for
// a channel an operator marked.
//
// ADR-0002 snaps the anchor *down* to the grid boundary containing the anchoring
// IDR's arrival, so every unit of a healthy Interval inherits that residual and
// sits that far *behind* its own arrival — six tenths of a second here. A feed
// arriving at its own rate is therefore never ahead of the clock, the queue is
// never occupied, and pacing adds no latency and holds nothing.
func TestPacingHoldsNothingBackOnAFeedArrivingAtItsOwnRate(t *testing.T) {
	const frames = 200

	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true
	options.Report = report

	placed := runStage(t, burstFeed(frames, 1), options)

	if got, want := placedOn(placed, "v720"), frames; got != want {
		t.Errorf("a paced feed arriving at its own rate placed %d of %d units", got, want)
	}
	if len(report.implausible) != 0 {
		t.Errorf("the stage refused %d units of an intact timeline, want 0", len(report.implausible))
	}
}

// TestAFeedFurtherAheadThanTheBoundIsPlacedRatherThanHeld is ING-12 on the one
// buffer this rule adds.
//
// The queue is media the clock has not reached, so its size is a duration and a
// hostile sender can name it: a feed blasted at a hundred times real time asks
// this stage to hold minutes of frames. It does not. Past MaxLead of media the
// oldest unit is handed downstream early — which is exactly what an unpaced stage
// does with every unit, so the degradation is back to today's behaviour rather
// than into a new one, and the buffer stays bounded by a duration times a
// bitrate.
func TestAFeedFurtherAheadThanTheBoundIsPlacedRatherThanHeld(t *testing.T) {
	const frames = 400

	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true
	// One second of media: forty times smaller than the lead this fixture gains.
	options.MaxLead = time.Second

	placed := runStage(t, burstFeed(frames, 4), options)

	// Everything but the bound's own worth, which is still waiting when the feed
	// stops. Twenty-five frames is one second at 25 fps.
	if got, want := len(placed), frames-30; got < want {
		t.Errorf("the stage placed %d of %d units against a one-second bound, want at least %d — "+
			"a bounded queue degrades by publishing early, not by dropping",
			got, frames, want)
	}
}

// burstRestartFeed is burstFeed with an encoder restart in it: media below
// restartAt is delivered factor times faster than it plays, media above it
// arrives at its own rate from wherever the burst had got to, and its timestamps
// start again from zero.
//
// That is the live shape rather than an invented one. `ffmpeg` opens a feed
// faster than real time and then paces at 1x, so a restart lands while the grid
// is still ahead of the clock — and ADR-0002 snaps the resumed Interval's anchor
// from the resumed IDR's *arrival*, which is behind the positions the burst
// already reached.
func burstRestartFeed(frames, restartAt int, factor int64) []api.MediaUnit {
	restartPTS := int64(restartAt) * videoStep
	burstEnd := time.Duration(restartPTS) * time.Second / time.Duration(MPEG2TSTimescale*factor)

	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		elapsed := int64(frame) * videoStep
		pts, randomAccess := elapsed, frame%ladderGOP == 0

		arrival := stageEpoch.Add(time.Duration(elapsed) * time.Second /
			time.Duration(MPEG2TSTimescale*factor))
		if frame >= restartAt {
			pts = elapsed - restartPTS
			randomAccess = frame == restartAt || (frame-restartAt)%ladderGOP == 0
			arrival = stageEpoch.Add(burstEnd +
				time.Duration(elapsed-restartPTS)*time.Second/time.Duration(MPEG2TSTimescale))
		}

		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrival,
			RandomAccess: randomAccess,
		})
	}
	return units
}

// TestAClosedIntervalPublishesNothingAboveWhereTheResumingOneAnchored is the
// collision itself, one layer below internal/channel's reproduction of it.
//
// A restart re-anchors from the resumed IDR's arrival, so the positions from that
// boundary upwards belong to the new Interval. Whatever the pacer is still
// holding when that happens is media of the *closed* Interval mapped at or above
// that boundary — the clock never reached it, so it was never published, and
// there is no Interval left that could place it. It is dropped, for the same
// reason place drops a unit below the Interval that opened it: an Interval that
// has closed produces nothing on either side of its own bounds.
//
// Emitting it instead is the whole defect: two Intervals writing the same
// positions, and the store — segment numbers are strictly monotonic per
// configuration and track — as the last place that disagreement is discovered.
//
// # The one position the two Intervals do share
//
// The assertion is *above* the position the resumed Interval anchored at, not at
// it, and that is the difference between what the store refuses and what it
// tolerates. ADR-0002 snaps the new anchor *down* to the grid boundary containing
// the resumed IDR's arrival, so the closing Interval was legitimately writing
// into that same cell right up to the moment its encoder died — a paced feed
// publishes to the clock, and the clock is inside that cell by definition of
// having snapped down into it.
//
// That cell is still *open* when the new Interval reaches it, and the arithmetic
// says it must be. A position is completed either by a unit of the next one — for
// a paced feed, only once the clock has passed the next position's start, which
// is after the cell the anchor snapped into — or by the packager's deadline
// backstop, which waits a segment plus a segment of grace past the position's
// end, three d after the cell began. Both are strictly later than any arrival
// that could still snap an anchor into this cell, so a re-anchor cannot land on a
// position this Configuration has already completed. That is the whole reason
// pacing is sufficient on its own and no push at the re-anchor is needed: it is
// not that the two Intervals never touch, it is that they can only ever touch a
// segment nobody has closed.
func TestAClosedIntervalPublishesNothingAboveWhereTheResumingOneAnchored(t *testing.T) {
	const (
		frames    = 550
		restartAt = 400 // sixteen seconds of media, delivered in four
	)

	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true

	placed := runStage(t, burstRestartFeed(frames, restartAt, 4), options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v", len(boundaries), describe(boundaries))
	}
	resumed := boundaries[0].Anchor

	// The position the resuming Interval anchored at, and the first one it owns.
	trackGrid, err := boundaries[0].Grid.Track(VideoTimescale)
	if err != nil {
		t.Fatalf("the grid in the video timescale: %v", err)
	}
	opened := trackGrid.Segment(boundaries[0].Grid.TicksSince(resumed.At, VideoTimescale))

	for _, unit := range placed {
		if unit.Anchor.At.Equal(resumed.At) && unit.Anchor.PTS == resumed.PTS {
			continue
		}
		if unit.Segment > opened {
			t.Errorf("the closed Interval published segment %d at pts %d, above position %d "+
				"where the resumed Interval anchored — that position is completed before the "+
				"resumed feed reaches it, and the store refuses the second writer",
				unit.Segment, unit.Unit.PTS, opened)
		}
	}

	// And the resumed feed is still placed: dropping the overlap instead of
	// holding it would satisfy the check above by producing nothing.
	after := 0
	for _, unit := range placed {
		if unit.Segment > opened {
			after++
		}
	}
	if want := frames - restartAt - ladderGOP; after < want {
		t.Errorf("the resumed feed placed %d units above position %d, want at least %d",
			after, opened, want)
	}
}
