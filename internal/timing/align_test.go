package timing

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestAStableGOPThatDoesNotDivideDNeverYieldsACleanSegment is the case the check
// exists for, and it is worth stating why it is permanent rather than transient. A
// 1.92 s GOP against a 2 s grid produces an IDR on a grid boundary once every 48
// seconds — the least common multiple — and nowhere in between. Nothing about
// waiting, retrying, or rebuilding the pipeline changes that, because both numbers
// are stable: one is configured and the other is what the encoder is doing.
func TestAStableGOPThatDoesNotDivideDNeverYieldsACleanSegment(t *testing.T) {
	grid := mustGrid(t, 25, 1)

	err := GOPDividesSegment(grid, TicksIn(1920*time.Millisecond, VideoTimescale))
	if err == nil {
		t.Fatal("a 1.92s GOP against a 2s segment was accepted; no segment it produces can start on an IDR")
	}
	// The exact sentence, because it is what reaches an operator as the channel's
	// reason and the two numbers in it are the two they have to reconcile.
	if want := "GOP 1.92s does not divide segmentDuration 2s"; err.Error() != want {
		t.Errorf("the reason is %q, want %q", err.Error(), want)
	}
}

// TestTheGOPsThatDoDivideDAreAccepted: an IDR on every boundary is the contract,
// and an IDR on every second boundary meets it just as well — a segment needs a
// random-access point at its start, not at every point in it.
func TestTheGOPsThatDoDivideDAreAccepted(t *testing.T) {
	grid := mustGrid(t, 25, 1)

	for _, gop := range []time.Duration{
		2 * time.Second,        // the baseline capture's -g 50 at 25 fps
		time.Second,            // every second boundary
		500 * time.Millisecond, // every fourth
	} {
		if err := GOPDividesSegment(grid, TicksIn(gop, VideoTimescale)); err != nil {
			t.Errorf("a %s GOP against a 2s segment was refused: %v", gop, err)
		}
	}

	// A GOP longer than d is refused, and the message reads the same way: at d = 2s
	// a 4s GOP leaves every other segment with no random-access point to open on.
	if err := GOPDividesSegment(grid, TicksIn(4*time.Second, VideoTimescale)); err == nil {
		t.Error("a 4s GOP against a 2s segment was accepted; every second segment would have no IDR")
	}
}

// TestAnUnmeasuredGOPIsNotAVerdict: zero means the cadence was never established,
// and a channel must never be failed on a number nobody measured.
func TestAnUnmeasuredGOPIsNotAVerdict(t *testing.T) {
	grid := mustGrid(t, 25, 1)

	err := GOPDividesSegment(grid, 0)
	if err == nil {
		t.Fatal("GOPDividesSegment accepted a cadence of zero as dividing d")
	}
	if !strings.Contains(err.Error(), "positive") {
		t.Errorf("the error is %q, want it to name the precondition rather than the encoder", err.Error())
	}
}

// TestTheSameSegmentNumberIsTheSameInstantInEveryVariant is PKG-6 stated as the
// invariant rather than as the divisibility that implies it. A player switching
// renditions fetches the same number from the new one and expects the media to
// continue where the old one stopped, so the wall-clock instant that number names
// has to be identical on every track — at the first segment and a decade later.
func TestTheSameSegmentNumberIsTheSameInstantInEveryVariant(t *testing.T) {
	grid := mustGrid(t, 25, 1)

	tracks := map[api.TrackID]int64{
		"v1080":  VideoTimescale,
		"v540":   VideoTimescale,
		"a-main": AudioTimescale,
	}
	if err := SegmentInstantsAgree(grid, tracks); err != nil {
		t.Fatalf("the M1 track set does not agree about segment numbers: %v", err)
	}

	// The check is one exact division per track, so the invariant it stands for is
	// asserted here rather than in the production code: segment 0, segment 1, and a
	// segment number as large as the ones a wall-clock grid actually produces —
	// 2026 is grid position 8.8e8 at d = 2s.
	for _, seg := range []int64{0, 1, 30, 946684800, 1_000_000_000} {
		want := grid.InstantOf(grid.PresentationStart(seg), grid.Config().Timescale)
		for track, timescale := range tracks {
			trackGrid, err := grid.Track(timescale)
			if err != nil {
				t.Fatalf("the grid for %s: %v", track, err)
			}
			got := grid.InstantOf(trackGrid.PresentationStart(seg), timescale)
			if !got.Equal(want) {
				t.Errorf("segment %d starts at %s on %s and at %s on the grid",
					seg, got, track, want)
			}
		}
	}
}

// TestATrackWhoseTimescaleCannotCarryTheGridIsNamedWithBothNumbers is the failure
// this check exists to catch, and it takes a real channel to produce: 29.97 fps
// needs d = 2.002 s for the grid to hold a whole number of frames, and a 44.1 kHz
// audio track under that d has a segment 1 that starts 200 ms of a tick away from
// the grid's. At a whole-second d no integer timescale can fail, which is why the
// check is worth having rather than obviously satisfied — it is the 1001-rate
// channels that break it, and they are the ones nobody tests by hand.
//
// The message has to carry the track as well as the arithmetic, because the track
// is what the operator can change.
func TestATrackWhoseTimescaleCannotCarryTheGridIsNamedWithBothNumbers(t *testing.T) {
	grid, err := NewGrid(api.GridConfig{
		// 2.002 s: the segment duration that makes 30000/1001 fps a whole number
		// of frames per segment.
		SegmentDuration:   480480,
		Timescale:         VideoTimescale,
		FrameRate:         api.Rational{Num: 30000, Den: 1001},
		AvailabilityStart: Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("NewGrid: %v", err)
	}

	// 48 kHz carries 2.002 s exactly, at 96096 ticks. 44.1 kHz does not.
	if err := SegmentInstantsAgree(grid, map[api.TrackID]int64{
		"v1080":  VideoTimescale,
		"a-main": AudioTimescale,
	}); err != nil {
		t.Fatalf("a 29.97 fps channel with AAC at 48 kHz was refused: %v", err)
	}

	defect := SegmentInstantsAgree(grid, map[api.TrackID]int64{
		"v1080":  VideoTimescale,
		"a-cd":   44100,
		"a-main": AudioTimescale,
	})
	if defect == nil {
		t.Fatal("a 44.1 kHz track under a 2.002s segment was accepted; its segment numbers drift from the grid's")
	}
	for _, want := range []string{"a-cd", "44100", "480480"} {
		if !strings.Contains(defect.Error(), want) {
			t.Errorf("the reason %q does not name %q", defect.Error(), want)
		}
	}
	// Sorted, not map order: this string is a channel's stated reason, and one that
	// named a different track on each restart would read as two different faults.
	if strings.Index(defect.Error(), "a-cd") != strings.LastIndex(defect.Error(), "a-cd") {
		t.Errorf("the reason names one track twice: %q", defect.Error())
	}
}

// TestTheStageMeasuresTheEncodersIDRCadence: the cadence is measured rather than
// configured, because the operator declares no GOP anywhere — and because what a
// segment boundary can actually land on is a real random-access point, not a
// configured intention.
func TestTheStageMeasuresTheEncodersIDRCadence(t *testing.T) {
	// Four seconds of 25 fps with an IDR every 50 frames, which is the baseline
	// capture's -g 50 and the cadence examples/single-track.cue is written for.
	var units []api.MediaUnit
	for frame := range 101 {
		units = append(units, videoUnit(frame, frame%50 == 0))
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing")
	}

	last := placed[len(placed)-1]
	if got, want := last.GOP, 2*VideoTimescale; got != want {
		t.Errorf("the measured cadence is %d ticks, want %d — two seconds at timescale %d",
			got, want, VideoTimescale)
	}
	if err := GOPDividesSegment(last.Grid, last.GOP); err != nil {
		t.Errorf("the capture's own cadence was judged misaligned: %v", err)
	}

	// Nothing is claimed before two cadences have agreed, which takes three IDRs.
	// The first units carry a zero rather than a guess.
	if placed[0].GOP != 0 {
		t.Errorf("the first placed unit already claims a cadence of %d ticks", placed[0].GOP)
	}
}

// TestAnIrregularIDRIsNotACadence: a stray random-access point produces a short
// step and then the remainder, and the two disagree. Nothing is locked, so the
// alignment check stays quiet — which is the safe direction, because failing a
// channel on a cadence that was never established is worse than not checking.
func TestAnIrregularIDRIsNotACadence(t *testing.T) {
	// IDRs at frames 0, 50, 63, 100: a steady 2 s cadence with one stray in it.
	stray := map[int]bool{0: true, 50: true, 63: true, 100: true}

	var units []api.MediaUnit
	for frame := range 101 {
		units = append(units, videoUnit(frame, stray[frame]))
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing")
	}
	if got := placed[len(placed)-1].GOP; got != 0 {
		t.Errorf("the stage locked a cadence of %d ticks from steps that never repeated", got)
	}
}

// TestARegularMidGOPIDRIsTheRealCadence: this is the case that separates
// "measured" from "approximating what the encoder was configured with". An IDR
// every 25 frames on a 50-frame GOP means there genuinely is a random-access point
// every second, and a segment boundary may land on any of them — so one second is
// the correct answer and two would be the wrong one.
func TestARegularMidGOPIDRIsTheRealCadence(t *testing.T) {
	var units []api.MediaUnit
	for frame := range 101 {
		units = append(units, videoUnit(frame, frame%25 == 0))
	}

	placed := runStage(t, units, videoOnly())
	if got, want := placed[len(placed)-1].GOP, VideoTimescale; got != want {
		t.Errorf("the measured cadence is %d ticks, want %d — one second, which is what arrived",
			got, want)
	}
}

// TestAnIDRIntervalTornByALossIsNotACadence is #73: a periodic outage leaves the
// random-access points that survive it the outage's period apart, twice in a
// row, and the sink failed a channel for an 8 s GOP its encoder never had. An
// interval with a transport break inside it says nothing about the encoder, so
// the measurement restarts at the IDR that follows the break.
func TestAnIDRIntervalTornByALossIsNotACadence(t *testing.T) {
	// A 2 s cadence with two outages of 100 frames each, each swallowing one
	// IDR: frames 0 and 50 arrive, 51–149 do not, 150 arrives flagged by the
	// demux, 151–249 do not, 250 arrives flagged, then 251–400 cleanly. The
	// surviving IDRs at 50, 150 and 250 sit 4 s apart twice — the shape that
	// locked 4 s and failed the channel.
	lost := func(frame int) bool {
		return (frame > 50 && frame < 150) || (frame > 150 && frame < 250)
	}
	var units []api.MediaUnit
	for frame := range 401 {
		if lost(frame) {
			continue
		}
		unit := videoUnit(frame, frame%50 == 0)
		unit.Discontinuity = frame == 150 || frame == 250
		units = append(units, unit)
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing")
	}
	if got, want := placed[len(placed)-1].GOP, 2*VideoTimescale; got != want {
		t.Errorf("the measured cadence is %d ticks, want %d — the encoder's 2 s, not the outage's 4 s",
			got, want)
	}
}

// segmentDurationTable is the set of segment durations the whole-frames golden
// below judges every broadcast rate against: the whole seconds an operator
// actually types, their 1.001 counterparts, and the two half-second values that
// show the fault is not only a 1001 one.
var segmentDurationTable = []time.Duration{
	time.Second, 1001 * time.Millisecond,
	2 * time.Second, 2002 * time.Millisecond,
	2500 * time.Millisecond,
	4 * time.Second, 4004 * time.Millisecond,
	6 * time.Second, 6006 * time.Millisecond,
	10 * time.Second,
}

// TestWhichRateAndSegmentDurationPairsHoldWholeFrames is #179's family, as a
// table rather than as the one case that found it.
//
// The one case was 29.97 fps against 2 s, which is the default combination of the
// rate most of North American broadcast runs at and the segmentDuration every
// example in this repository uses. The table says what that case is an instance
// of, and the shape it draws is the reason the diagnostic names numbers rather
// than rates: every 1001-rate fails against every whole-second d, every whole
// rate fails against every 1.001-second d, and 25 fps fails against 2.5 s while
// every other rate there passes.
//
// Golden, because the claim is the whole shape and not any one row — a rule that
// stopped firing for one rate would still pass an assertion written about the
// rate that found it.
func TestWhichRateAndSegmentDurationPairsHoldWholeFrames(t *testing.T) {
	var out strings.Builder
	out.WriteString("# Which (frameRate, segmentDuration) pairs hold a whole number of frames, and\n")
	out.WriteString("# therefore which channels can be filled at all (GEN-7) and can have an IDR\n")
	out.WriteString("# cadence that divides d (PKG-6). \"ok\" is whole; a number is the ticks left\n")
	out.WriteString("# over, followed by the segmentDuration the reason offers instead.\n")

	for _, rate := range broadcastRates {
		fmt.Fprintf(&out, "\n# %s fps\n", renderRate(rate))
		for _, d := range segmentDurationTable {
			grid := api.GridConfig{
				SegmentDuration:   TicksIn(d, VideoTimescale),
				Timescale:         VideoTimescale,
				FrameRate:         rate,
				AvailabilityStart: Epoch(),
			}
			err := SegmentHoldsWholeFrames(grid)
			if err == nil {
				fmt.Fprintf(&out, "%10s  ok\n", d)
				continue
			}

			// The advice is read back out of the sentence rather than recomputed,
			// because a golden that recomputed it would agree with the code by
			// construction and prove nothing about what the operator is told.
			_, advice, cut := strings.Cut(err.Error(), "use ")
			if !cut {
				t.Fatalf("%s fps at %s: the reason offers no segmentDuration: %v", renderRate(rate), d, err)
			}
			frame, frameErr := (Grid{cfg: grid}).frameDuration()
			if frameErr != nil {
				t.Fatalf("%s fps: %v", renderRate(rate), frameErr)
			}
			fmt.Fprintf(&out, "%10s  %6d ticks over, use %s\n", d, grid.SegmentDuration%frame, advice)

			// And the advice has to be true, which the table alone cannot say.
			offered, parseErr := time.ParseDuration(strings.Split(advice, ",")[0])
			if parseErr != nil {
				t.Fatalf("%s fps at %s: the reason offers %q, which is not a duration", renderRate(rate), d, advice)
			}
			grid.SegmentDuration = TicksIn(offered, VideoTimescale)
			if again := SegmentHoldsWholeFrames(grid); again != nil {
				t.Errorf("%s fps: the reason offers %s, which is not whole either: %v",
					renderRate(rate), offered, again)
			}
		}
	}

	testgolden.Assert(t, "whole-frame-grids", []byte(out.String()))
}

// TestAGridThatHoldsNoWholeFrameCanHoldNoGOPCadenceEither is the implication that
// puts this check in this file rather than inside the slate generator that first
// refused such a grid.
//
// An IDR is a frame, so an encoder's cadence is a whole number of frame durations;
// GOPDividesSegment accepts a cadence only when d is a whole number of *it*. So a
// d that is not a whole number of frames is one no cadence can divide, for any
// encoder, at any GOP length — which is why #179's symptom was a missing filler
// and its cause is a grid the live media could not have been packaged on either.
//
// It is also the argument #189 acted on: a check that can only ever refuse is not
// a check the grid should be built to wait for. The grid below is therefore one
// NewGrid no longer returns, assembled by unbuildableGridWith — which asserts the
// refusal — so this stays the reason the refusal exists rather than becoming a
// second opinion about it.
func TestAGridThatHoldsNoWholeFrameCanHoldNoGOPCadenceEither(t *testing.T) {
	rate := api.Rational{Num: 30000, Den: 1001}
	grid := unbuildableGridWith(t, 2*VideoTimescale, rate)
	if err := SegmentHoldsWholeFrames(grid.Config()); err == nil {
		t.Fatal("29.97 fps against a 2 s segment reports whole frames; 59.94 is not 60")
	}

	frame, err := grid.frameDuration()
	if err != nil {
		t.Fatalf("29.97 fps has no integer frame duration: %v", err)
	}
	// Every cadence an encoder could hold, up to a GOP a minute long. None of
	// them divides d, and that is not a property of the range: 8008 does not
	// divide 480000, so no multiple of 8008 can.
	for frames := int64(1); frames <= 1800; frames++ {
		if err := GOPDividesSegment(grid, frames*frame); err == nil {
			t.Fatalf("a %d-frame GOP was accepted against a grid that holds no whole frame", frames)
		}
	}
}
