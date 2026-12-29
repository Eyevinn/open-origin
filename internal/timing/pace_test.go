package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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
//
// The one exception is a session whose arrivals have stopped, which leaves no
// newest arrival to read: there the stage reads the clock the channel injects
// (StageOptions.Clock), and pacelost_test.go is that half (dev-889).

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
	t.Parallel()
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
	t.Parallel()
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

// TestAFeedFurtherAheadThanTheBoundIsRefusedRatherThanPublishedEarly is the
// lead bound, and it replaces an assertion of the opposite behaviour.
//
// Until dev-196 the bound's answer was to hand the oldest unit downstream early, on
// the reasoning that this is what an unpaced stage does with every unit and the
// degradation is therefore backwards rather than new. That reasoning was wrong
// about which of the two costs is the larger. Publishing a position the wall
// clock has not reached is the mechanism behind dev-173's live edge in 1970 and the
// restart loop it caused, and it is the very state PaceToArrival exists to
// prevent — a restart's anchor is snapped from an arrival (ADR-0002), so it
// lands behind anything published ahead of the clock and the two Intervals
// collide. So past the bound the unit is refused and counted instead. That is
// loss, and it is deliberate: the feed asking for it is one whose media is dated
// more than MaxLead away from when it arrived.
//
// Both halves are asserted here, because the refusal is only worth having if it
// buys the property it was traded for.
func TestAFeedFurtherAheadThanTheBoundIsRefusedRatherThanPublishedEarly(t *testing.T) {
	t.Parallel()
	const frames = 400

	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true
	options.Report = report
	// One second of media: forty times smaller than the lead this fixture gains.
	options.MaxLead = time.Second

	units := burstFeed(frames, 4)
	placed := runStage(t, units, options)
	clock := units[len(units)-1].ArrivalTS

	// What the refusal buys. Under the early release this was the fixture's whole
	// gained lead, eleven seconds of media published into the future.
	if lead := leadOver(t, placed, clock); lead != 0 {
		t.Errorf("a bounded queue published media %s past the wall clock; the bound's answer "+
			"is to refuse the unit, not to hand it out early", lead)
	}

	// What it costs, counted. A refusal nothing records is what made this cost
	// two investigations to find (dev-184, dev-196).
	if len(report.implausible) == 0 {
		t.Error("the stage refused nothing past a one-second bound on a feed four times real time")
	}
	if got := len(placed) + len(report.implausible); got > frames {
		t.Errorf("the stage accounted for %d of %d units; nothing is placed and refused both",
			got, frames)
	}

	// And the prefix the clock did reach is still published: refusing everything
	// would satisfy the lead assertion by producing nothing.
	if len(placed) == 0 {
		t.Error("the stage placed no unit at all; a bound is not a mute button")
	}
}

// pacedFixture is one unit on a track, stamped so the pacer will look at it.
// Only the track, the stamp and the identifying PTS matter to the queue.
func pacedFixture(track api.TrackID, pts int64) GridUnit {
	return GridUnit{Unit: api.MediaUnit{
		TrackID:   track,
		PTS:       pts,
		DTS:       pts,
		ArrivalTS: stageEpoch,
	}}
}

// drained is the PTS of every unit a queue handed to out, in the order it did.
func drained(out <-chan GridUnit) []int64 {
	var pts []int64
	for {
		select {
		case unit := <-out:
			pts = append(pts, unit.Unit.PTS)
		default:
			return pts
		}
	}
}

// pacer is a stage with nothing but its delay line — no grid, no anchor, no
// estimators. The four tests below drive emit and drainPaced directly because
// what they are about is the queue's own contract: what it holds, what it
// releases, what it refuses and in which order. Reaching those states through a
// fixture would mean constructing a feed that produces them incidentally, and
// the drain-time backstop cannot be reached that way at all — emit's own check
// is what stops it happening, which is the point of it.
func pacer(options StageOptions) *stage {
	options.PaceToArrival = true
	built := &stage{options: options, anchorIndex: -1}
	built.arrived = stageEpoch
	return built
}

// TestAUnitWaitingOnOneTrackDoesNotHoldAnother is dev-199 and dev-184's cross-track
// half, stated as the one property per-track queues exist for.
//
// Before it, s.paced was one FIFO for the whole stage and drainPaced tested only
// its head, so a unit on a position the clock had not reached held *every other
// track's* output behind it — measured at 3.4 s and 8.4 s, permanently, because
// each new unit of the poisoned track pushed the head out again.
//
// Nothing is wrong with the waiting unit here. It is five seconds ahead of the
// clock and the bound is thirty, so it is exactly what pacing is for: media
// whose position is correct and early. The defect was never that such a unit
// exists, it was what one of them cost every other track.
func TestAUnitWaitingOnOneTrackDoesNotHoldAnother(t *testing.T) {
	t.Parallel()
	s := pacer(StageOptions{})
	out := make(chan GridUnit, 4)

	// Video first, so that under one queue it is the head.
	if _, alive := s.emit(t.Context(), pacedFixture("v720", 1), stageEpoch.Add(5*time.Second), out); !alive {
		t.Fatal("emit gave up mid-send")
	}
	if _, alive := s.emit(t.Context(), pacedFixture("a-main", 2), stageEpoch.Add(-time.Second), out); !alive {
		t.Fatal("emit gave up mid-send")
	}

	if got, want := drained(out), []int64{2}; !slices.Equal(got, want) {
		t.Errorf("the queue released %v, want %v — a unit waiting on one track must hold "+
			"no other track's output", got, want)
	}
	if got := len(s.paced["v720"]); got != 1 {
		t.Errorf("v720's queue holds %d units, want 1 — the early unit waits, it is not dropped", got)
	}
}

// TestTheBoundFiresOnAUnitPastItAtTheHeadOfTheQueue is dev-196 itself.
//
// The bound used to be paced[last].at − paced[0].at, a span between two queued
// positions. When the head is the unit in the future that span is *negative*, so
// the single state the bound was written for was the one state it could never
// fire on — and the queue behind it stalled for as long as the clock took to
// reach a position it might never reach.
//
// The queue is built by hand, which is what this test is for. emit refuses such
// a unit on the way in, so the only way to be in this state is to have got here
// some other way — and dev-184 and dev-186 each closed one upstream route only for the
// defect to return through another, so the queue's own guard has to work on a
// queue it did not vet.
func TestTheBoundFiresOnAUnitPastItAtTheHeadOfTheQueue(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	s := pacer(StageOptions{MaxLead: time.Second, Report: report})
	out := make(chan GridUnit, 4)

	s.paced = map[api.TrackID][]pacedUnit{"v720": {
		{unit: pacedFixture("v720", 1), at: stageEpoch.Add(time.Hour)},
		{unit: pacedFixture("v720", 2), at: stageEpoch.Add(-time.Second)},
	}}
	s.pacedOrder = []api.TrackID{"v720"}

	if !s.drainPaced(t.Context(), out) {
		t.Fatal("drainPaced gave up mid-send")
	}

	if got, want := drained(out), []int64{2}; !slices.Equal(got, want) {
		t.Errorf("the queue released %v, want %v — an hour-ahead head is refused and what "+
			"waits behind it goes out", got, want)
	}
	if got := len(report.implausible); got != 1 {
		t.Errorf("the stage counted %d refusals, want 1 — a bound that fires silently is "+
			"what cost two investigations", got)
	}
	if got := len(s.paced["v720"]); got != 0 {
		t.Errorf("the queue still holds %d units; nothing in it was due to stay", got)
	}
}

// TestAUnitPastTheBoundIsRefusedWhereverItWouldLandInTheQueue is why the bound
// is tested on the way in and not only at the head.
//
// With one queue per track, a wrongly dated unit behind a hundred healthy ones is
// invisible until they have all drained — so a head-only bound finds it at the
// moment it starts blocking, which is exactly the moment there is no longer a
// useful choice about what to do with it. The unit's place in the queue is never
// the thing that is wrong; its `at` is, and `at` is decided on the way in.
func TestAUnitPastTheBoundIsRefusedWhereverItWouldLandInTheQueue(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	s := pacer(StageOptions{MaxLead: time.Second, Report: report})
	out := make(chan GridUnit, 4)

	// A healthy unit, still waiting: the one the bad unit would hide behind.
	if _, alive := s.emit(t.Context(), pacedFixture("v720", 1), stageEpoch.Add(500*time.Millisecond), out); !alive {
		t.Fatal("emit gave up mid-send")
	}
	carried, alive := s.emit(t.Context(), pacedFixture("v720", 2), stageEpoch.Add(time.Hour), out)
	if !alive {
		t.Fatal("emit gave up mid-send")
	}

	if carried {
		t.Error("the pacer took an hour-ahead unit onto a queue whose head is not due yet")
	}
	if got := len(report.implausible); got != 1 {
		t.Errorf("the stage counted %d refusals, want 1 at the moment the unit arrived", got)
	}
	if got, want := len(s.paced["v720"]), 1; got != want {
		t.Errorf("v720's queue holds %d units, want %d — only the healthy one", got, want)
	}
}

// TestOneTracksQueueIsBoundedInUnitsAndNotOnlyInTime is ING-12 on this buffer,
// and it is a different obligation from the lead bound rather than a second
// spelling of it.
//
// MaxLead is a duration, so what it bounds is how stale the queue's contents may
// be — not how many of them there are. Every unit here is one second ahead of
// the clock against a thirty-second bound, so the lead bound admits all of them
// and would go on admitting them for as long as a sender cared to send: that is
// ING-12's amplification shape, and a time span does not see it.
func TestOneTracksQueueIsBoundedInUnitsAndNotOnlyInTime(t *testing.T) {
	t.Parallel()
	const (
		bound = 8
		sent  = 4 * bound
	)

	report := &recordingReporter{}
	s := pacer(StageOptions{MaxPaced: bound, Report: report})
	out := make(chan GridUnit, sent)

	for pts := range sent {
		if _, alive := s.emit(t.Context(), pacedFixture("v720", int64(pts)), stageEpoch.Add(time.Second), out); !alive {
			t.Fatal("emit gave up mid-send")
		}
	}

	if got := len(s.paced["v720"]); got != bound {
		t.Errorf("one track's queue holds %d units against a bound of %d; the lead bound "+
			"admits every one of them, so it is not what bounds this", got, bound)
	}
	if got, want := len(report.implausible), sent-bound; got != want {
		t.Errorf("the stage counted %d refusals, want %d", got, want)
	}
	if got := len(drained(out)); got != 0 {
		t.Errorf("the queue released %d units; none of them is due", got)
	}
}

// TestTheUnitBoundIsDerivedFromTheLeadAtTheFastestLegalRate pins
// defaultMaxPaced at two settings of its source (dev-2677): ceil(maxLead ×
// 187.5) + 1, E-AC-3's one-block units at 48 kHz being the most a second any paced
// track carries. At the default 30 s lead that is 5626, past the 5625 units a
// legal E-AC-3 track holds 30 s ahead; at a 10 s lead it is 1876. Both are
// written out rather than read from defaultMaxPaced, which a moved derivation
// would agree with. Every unit sent lies inside the lead, so the one refusal is
// the count's.
func TestTheUnitBoundIsDerivedFromTheLeadAtTheFastestLegalRate(t *testing.T) {
	t.Parallel()
	for _, step := range []struct {
		lead, configured time.Duration
		bound            int
	}{
		{30 * time.Second, 0, 5626},
		{10 * time.Second, 10 * time.Second, 1876},
	} {
		report := &recordingReporter{}
		s := pacer(StageOptions{MaxLead: step.configured, Report: report})
		out := make(chan GridUnit, 1)

		for i := range step.bound + 1 {
			at := stageEpoch.Add(step.lead * time.Duration(i+1) / time.Duration(step.bound+1))
			if _, alive := s.emit(t.Context(), pacedFixture("a-ec3", int64(i)), at, out); !alive {
				t.Fatal("emit gave up mid-send")
			}
		}

		if got := len(s.paced["a-ec3"]); got != step.bound {
			t.Errorf("at a %s lead one track's queue holds %d units, want the derived bound %d",
				step.lead, got, step.bound)
		}
		if got := len(report.implausible); got != 1 {
			t.Errorf("at a %s lead the stage refused %d of %d units inside the lead, want only the one past %d",
				step.lead, got, step.bound+1, step.bound)
		}
	}
}

// TestTheQueuesDrainInAStableOrderAcrossTracks is a correctness requirement and
// not a tidiness one. The queues live in a map, Go randomises map iteration, and
// the order tracks drain in is the order the packager sees units in — so
// iterating the map directly would make one run's output differ from the next's,
// which the goldens and the byte-identity lanes read as a diff.
func TestTheQueuesDrainInAStableOrderAcrossTracks(t *testing.T) {
	t.Parallel()
	tracks := []api.TrackID{"v1080", "v720", "v480", "a-main"}

	var first []int64
	for run := range 20 {
		s := pacer(StageOptions{})
		out := make(chan GridUnit, len(tracks))
		for i, track := range tracks {
			// Not due yet, so the order is decided by the drain and not by the sends.
			if _, alive := s.emit(t.Context(), pacedFixture(track, int64(i)), stageEpoch.Add(10*time.Second), out); !alive {
				t.Fatal("emit gave up mid-send")
			}
		}
		s.arrived = stageEpoch.Add(20 * time.Second)
		if !s.drainPaced(t.Context(), out) {
			t.Fatal("drainPaced gave up mid-send")
		}

		order := drained(out)
		if run == 0 {
			first = order
			continue
		}
		if !slices.Equal(order, first) {
			t.Fatalf("run %d drained %v, run 0 drained %v — cross-track delivery order may not "+
				"depend on Go's map iteration", run, order, first)
		}
	}
	if len(first) != len(tracks) {
		t.Errorf("the drain released %d units, want %d", len(first), len(tracks))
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
	t.Parallel()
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
