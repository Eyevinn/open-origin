package timing

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The anchoring stage's whole output is a table of numbers, so its test is a
// table of numbers. There is no fMP4 in the loop, which is the point of splitting
// the trunk here: ADR-0002's arithmetic can be wrong in a way a box diff would
// only show three phases later, and a text golden shows it now.

// stageEpoch is the wall clock the units in these tests arrive on. It is chosen to
// be a grid boundary plus a bit, so a test can see the snap happen: 11:00:00.6 is
// inside segment (11:00:00)/2 and snapping down is what puts the anchor at
// 11:00:00 rather than at 11:00:00.6.
var stageEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 600_000_000, time.UTC)

func TestTheAnchorSnapsAGOPStartIDRsArrivalDownToTheGridBoundary(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t, 25, 1)

	anchor, err := SnapToGrid(grid, api.MediaUnit{
		TrackID:      "v720",
		PTS:          126000,
		ArrivalTS:    stageEpoch,
		RandomAccess: true,
	}, MPEG2TSTimescale)
	if err != nil {
		t.Fatalf("SnapToGrid: %v", err)
	}

	want := time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)
	if !anchor.At.Equal(want) {
		t.Errorf("the anchor landed at %s, want the grid boundary %s", anchor.At, want)
	}
	if anchor.PTS != 126000 {
		t.Errorf("the anchor's PTS is %d, want the unit's own 126000 — PTS is never rewritten (the build's choice, epic #1254 decision 10)",
			anchor.PTS)
	}

	// The published form restates the PTS in the Configuration's timescale, which
	// is what api.TimingAnchor documents: 126000 at 90 kHz is 336000 at 240000.
	if got := anchor.Published(grid); got.PTS != 336000 || !got.At.Equal(want) {
		t.Errorf("Published() = {%d, %s}, want {336000, %s}", got.PTS, got.At, want)
	}
}

// TestOnlyAGOPStartIDRCanAnchorAnInterval: ADR-0002 anchors on a random-access
// point, because a segment can only start on one. Anchoring on anything else would
// put the grid's origin where no segment can begin.
func TestOnlyAGOPStartIDRCanAnchorAnInterval(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t, 25, 1)

	_, err := SnapToGrid(grid, api.MediaUnit{
		TrackID:      "v720",
		PTS:          126000,
		ArrivalTS:    stageEpoch,
		RandomAccess: false,
	}, MPEG2TSTimescale)
	if !errors.Is(err, ErrNotGOPStart) {
		t.Errorf("anchoring on a non-IDR gave %v, want ErrNotGOPStart", err)
	}
}

// TestAStrayMidSegmentIDRNeverMovesTheAnchor is the ADR's explicit warning: the
// anchor is not derived by counting IDRs, because counting is fragile to stray and
// extra ones. Once an Interval is anchored, a later IDR is an ordinary unit.
func TestAStrayMidSegmentIDRNeverMovesTheAnchor(t *testing.T) {
	t.Parallel()
	units := []api.MediaUnit{
		videoUnit(0, true),
		videoUnit(1, false),
		videoUnit(2, false),
		// A stray IDR two frames in, where no grid boundary is.
		videoUnit(3, true),
		videoUnit(4, false),
	}

	placed := runStage(t, units, videoOnly())
	first := placed[0].Anchor
	for i, unit := range placed {
		if unit.Anchor != first {
			t.Fatalf("unit %d moved the anchor from %+v to %+v", i, first, unit.Anchor)
		}
	}
}

// TestTheStageDropsUnitsBeforeTheAnchoringIDR: before the anchor there is no grid,
// so there is nothing a unit could be placed on. A leading partial GOP has no
// segment it could start, which is the same rule as "a segment can only start on an
// IDR".
func TestTheStageDropsUnitsBeforeTheAnchoringIDR(t *testing.T) {
	t.Parallel()
	units := []api.MediaUnit{
		videoUnit(0, false),
		videoUnit(1, false),
		videoUnit(2, true),
		videoUnit(3, false),
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) != 2 {
		t.Fatalf("the stage emitted %d units, want the 2 at and after the IDR", len(placed))
	}
	if !placed[0].Unit.RandomAccess {
		t.Error("the first emitted unit is not the anchoring IDR")
	}
}

// TestTheFrameRateIsLockedOnlyWhenTwoStepsAgree: the first step off a mid-GOP join
// or a container boundary is routinely not a frame duration, and a rate read off
// that one step yields a frame duration the grid cannot express.
func TestTheFrameRateIsLockedOnlyWhenTwoStepsAgree(t *testing.T) {
	t.Parallel()
	// One anomalous step, then a steady 25 fps.
	units := []api.MediaUnit{
		{TrackID: "v720", PTS: 0, DTS: 0, ArrivalTS: stageEpoch, RandomAccess: true},
		{TrackID: "v720", PTS: 5520, DTS: 5520, ArrivalTS: stageEpoch.Add(61 * time.Millisecond)},
		{TrackID: "v720", PTS: 9120, DTS: 9120, ArrivalTS: stageEpoch.Add(101 * time.Millisecond)},
		{TrackID: "v720", PTS: 12720, DTS: 12720, ArrivalTS: stageEpoch.Add(141 * time.Millisecond)},
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no rate was ever locked")
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the locked rate is %d/%d, want %d/%d — the anomalous first step was taken",
			got.Num, got.Den, want.Num, want.Den)
	}
	if len(placed) != len(units) {
		t.Errorf("the stage emitted %d of %d units; the held ones must be replayed, not dropped",
			len(placed), len(units))
	}
}

// TestPictureReorderingDoesNotChangeTheLockedFrameRate is the frame rate's half of
// the defect 45a6efd and 84c04b0 each closed one field over, and it is the one that
// reached a conformance gate.
//
// observeRate read the step off presentation timestamps while units arrive in
// decode order, so an encoder that reorders pictures made consecutive steps
// multiples and negatives of the frame duration. At libx264's defaults the positive
// steps run 4Δ, 2Δ, 5Δ, 2Δ, 5Δ… — no two consecutive ones agree, maxRateSteps
// expires, and whatever step frame eight happened to show is locked as the rate.
//
// Against this fixture the PTS reading locks 25/2: 12.5 fps for a 25 fps feed,
// which is exactly what Apple's mediastreamvalidator reported as a MUST-fix against
// examples/abr-ladder.cue — FRAME-RATE=12.5 declared against 21.552 measured. The
// live Phase 5 logs recorded the other arm of the same defect, 25/3, where two 3Δ
// steps happened to agree. Decode timestamps advance by one frame duration per
// frame whatever the reordering does, so the second step agrees with the first.
func TestPictureReorderingDoesNotChangeTheLockedFrameRate(t *testing.T) {
	t.Parallel()
	units := reorderedVideoUnits(200, 50)

	// The fixture's own two claims, checked here rather than trusted, because a
	// fixture that quietly stopped reordering would make this test pass by being
	// the thing it exists not to be.
	reordered := 0
	for i, unit := range units {
		if unit.PTS < unit.DTS {
			t.Fatalf("unit %d is presented at %d before it is decoded at %d", i, unit.PTS, unit.DTS)
		}
		if want := int64(i) * videoStep; unit.DTS != want {
			t.Fatalf("unit %d decodes at %d, want one frame duration per unit at %d", i, unit.DTS, want)
		}
		if i > 0 && unit.PTS-units[i-1].PTS != videoStep {
			reordered++
		}
	}
	if reordered == 0 {
		t.Fatal("no presentation step in the fixture differs from a frame duration, so nothing is reordered")
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no rate was ever locked")
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the locked rate is %d/%d, want %d/%d — a reordered PTS step was read as a frame duration",
			got.Num, got.Den, want.Num, want.Den)
	}
	if got, want := len(placed), len(units); got != want {
		t.Errorf("the stage emitted %d of %d units; reordering is not a discontinuity", got, want)
	}
}

// TestTheFrameRateIsOneLegsOwnAndNotTheLaddersInterleave is the fourth time this
// tree has learned that a ladder is N encodes interleaved onto one edge, and the
// first time the frame rate has been asked.
//
// observeRate kept one lastVideoDTS, one candidate step and one budget for the
// whole stage, and a stage is one channel while a frame rate is one encoder's. With
// three renditions the step it measured was routinely the difference between
// *different legs'* decode timestamps, which is not a frame duration at all — and
// on a ladder whose legs were numbered by three separate muxers it is not even a
// multiple of one.
//
// Against this fixture the per-stage reading locks **375/7, 53.571 fps for a 25 fps
// ladder**, by running its eight-step budget out on steps that alternate 1920 and
// 1680 ticks and taking whichever one frame eight showed. Live, against
// examples/abr-ladder.cue on the ffmpeg command that file documents, twelve origin
// restarts over one running feed locked 46.875 nine times (375/8, a 1920-tick
// cross-leg step), 16.304 once (375/23, a 5520-tick one) and the correct 25.000
// twice. Which one a run got depended on nothing but how the merge happened to
// interleave, which is why a ladder verification could pass over it.
//
// The 25/3 the Phase 5 logs recorded and ae361c9 attributed to picture reordering
// was the same defect's other arm: 10800 ticks is three frame durations, which is
// what a cross-leg step is on a ladder whose muxes *did* agree on a phase.
//
// Nothing about a wrong lock is cosmetic. The rate is the grid's, so it sets
// FramesPerChunk, DASH's @frameRate and HLS's FRAME-RATE — a declared rate against
// a measured one is the MUST-fix Apple's mediastreamvalidator raised over this
// file's neighbour.
func TestTheFrameRateIsOneLegsOwnAndNotTheLaddersInterleave(t *testing.T) {
	t.Parallel()
	// The measured shape: the leg carrying the audio numbered its video one AAC
	// frame off its siblings'. See skewedLadder.
	units := skewedLadder(200, map[api.TrackID]int64{legHi: audioStep})

	// The fixture's own claim, checked rather than trusted, because a fixture whose
	// legs agreed would make this test pass by being the thing it exists not to be:
	// every leg advances by exactly one frame duration on its own timeline, and the
	// interleaved sequence does not.
	lastOf := map[api.TrackID]int64{}
	crossLeg := 0
	var previous api.MediaUnit
	for i, unit := range units {
		if !ladderTracks().Tracks[unit.TrackID].Video {
			continue
		}
		if last, seen := lastOf[unit.TrackID]; seen && unit.DTS-last != videoStep {
			t.Fatalf("unit %d of leg %s steps %d on its own timeline, want one frame duration %d",
				i, unit.TrackID, unit.DTS-last, videoStep)
		}
		lastOf[unit.TrackID] = unit.DTS
		if step := unit.DTS - previous.DTS; previous.TrackID != "" && step > 0 && step != videoStep {
			crossLeg++
		}
		previous = unit
	}
	if crossLeg == 0 {
		t.Fatal("every step in the interleaved order is a frame duration, so reading the ladder " +
			"and reading one leg cannot give different answers and this fixture proves nothing")
	}

	placed := runStage(t, units, ladderTracks())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no rate was ever locked")
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the locked rate is %d/%d, want %d/%d — a step between two renditions was read "+
			"as one rendition's frame duration", got.Num, got.Den, want.Num, want.Den)
	}
}

// TestAMixedRateLadderTakesTheAnchoringLegsRate is the decision the test above
// cannot express, and it is the half of the question that is a design rather than a
// defect: a Grid carries one FrameRate and a ladder has N video tracks, so *which
// leg's* has to be answered out loud.
//
// It is the anchoring track's — the one whose GOP-start IDR ADR-0002 already
// snapped the grid's origin from — so the Configuration's two timing facts are
// facts about one named stream. Per-track state alone would pass the test above and
// fail this one: it would lock whichever leg reached two agreeing steps first, which
// on a mixed-rate ladder is decided by how the merge interleaves, and that is the
// nondeterminism this work exists to remove rather than to move one level up.
//
// A mixed-rate ladder is deliberately *not* refused. Nothing about it is
// unpackageable — every leg's own segments are correct and every cadence still
// divides d — and the only thing wrong is the rate declared on the legs that are not
// the anchoring one, which is wrong today and worse. So this asserts that both legs
// still place every unit, and observeRate records what is owed: HLS states
// FRAME-RATE per variant and DASH @frameRate per Representation, so the manifests
// can express this exactly and the frozen api.GridConfig is the only thing in the
// way.
//
// Fixture claim: independent-mux-offsets.
func TestAMixedRateLadderTakesTheAnchoringLegsRate(t *testing.T) {
	t.Parallel()
	const frames = 200

	options := StageOptions{
		SegmentDuration: 2 * VideoTimescale,
		ChunkDuration:   500 * time.Millisecond,
		Classification:  ladderPolicy(),
		Tracks: map[api.TrackID]Track{
			legMid: {Timescale: VideoTimescale, Video: true},
			legHi:  {Timescale: VideoTimescale, Video: true},
		},
	}

	var units []api.MediaUnit
	for frame := range frames {
		at := int64(frame) * videoStep
		arrival := stageEpoch.Add(time.Duration(at) * time.Second / time.Duration(MPEG2TSTimescale))

		// The 25 fps leg goes first, so it is the one whose IDR anchors.
		units = append(units, api.MediaUnit{
			TrackID: legMid, PTS: at, DTS: at, ArrivalTS: arrival,
			RandomAccess: frame%ladderGOP == 0,
		})
		// And the 50 fps leg puts two frames in the same span, on the same 2 s
		// cadence, which is what makes it a legitimate rendition of one channel
		// rather than a broken one.
		for half := range int64(2) {
			pts := at + half*videoStep/2
			units = append(units, api.MediaUnit{
				TrackID: legHi, PTS: pts, DTS: pts, ArrivalTS: arrival,
				RandomAccess: frame%ladderGOP == 0 && half == 0,
			})
		}
	}

	placed := runStage(t, units, options)
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no rate was ever locked")
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the locked rate is %d/%d, want the anchoring leg's %d/%d", got.Num, got.Den, want.Num, want.Den)
	}

	// Neither leg is refused over the disagreement, and the 50 fps one is not
	// thinned to fit the grid: the grid numbers segments, it does not resample.
	for _, leg := range []struct {
		track api.TrackID
		want  int
	}{{legMid, frames}, {legHi, 2 * frames}} {
		if got := placedOn(placed, leg.track); got != leg.want {
			t.Errorf("leg %s placed %d of %d units; a rate disagreement is not a reason to drop media",
				leg.track, got, leg.want)
		}
	}
}

// TestAudioNeverFeedsTheVideoFrameRate is a pin rather than a fix: it holds before
// this file's ladder change and after it, and it is here because the number the
// live defect locked made it worth measuring rather than reading off the call site.
//
// FRAME-RATE=46.875 is 90000/1920, and 1920 ticks is exactly one 1024-sample AAC
// frame at 48 kHz — so "the rate detector is reading the audio track" was as good
// an explanation of the live measurement as the ladder was, and the two are fixed
// differently. It is not what happened: forward calls observeRate only under
// Track.Video, and observeRate now looks at one *video* track's units by name.
//
// The reason to hold it is that Track.Video is not read off the bitstream. It comes
// from the operator's declared kind through internal/channel's kindOf, which
// answers video for every kind that is not exactly "audio" — safe only because the
// CUE schema constrains the field to two values. This fails if that ever stops
// being true.
func TestAudioNeverFeedsTheVideoFrameRate(t *testing.T) {
	t.Parallel()
	options := StageOptions{
		Classification:  api.ClassificationPolicy{JudgeFrames: 1},
		SegmentDuration: 2 * VideoTimescale,
		ChunkDuration:   500 * time.Millisecond,
		Tracks: map[api.TrackID]Track{
			"v720":   {Timescale: VideoTimescale, Video: true},
			"a-main": {Timescale: AudioTimescale},
		},
	}

	// Audio leads, so its own steps are the first this stage ever sees, and two of
	// them agree long before the video's do: read as video, 1920 ticks locks 375/8
	// — the 46.875 the live ladder declared.
	var units []api.MediaUnit
	for frame := range 40 {
		for _, pts := range audioBetween(frame) {
			units = append(units, api.MediaUnit{
				TrackID: "a-main", PTS: pts, DTS: pts, RandomAccess: true,
				ArrivalTS: stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)),
			})
		}
		units = append(units, videoUnit(frame, frame%ladderGOP == 0))
	}

	placed := runStage(t, units, options)
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no rate was ever locked")
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the locked rate is %d/%d, want the video track's %d/%d", got.Num, got.Den, want.Num, want.Den)
	}
}

// TestAStreamWithoutPictureReorderingLocksItsFrameRate pins the ordinary case the
// whole rest of this suite is made of, as one named assertion.
//
// Every other fixture in this tree carries PTS == DTS, so "the ordinary case still
// works" is asserted everywhere and findable nowhere. Moving the rate onto decode
// timestamps cannot regress it — the two clocks are the same number here — and this
// is where a reader looking for that property finds it stated.
func TestAStreamWithoutPictureReorderingLocksItsFrameRate(t *testing.T) {
	t.Parallel()
	var units []api.MediaUnit
	for frame := range 200 {
		units = append(units, videoUnit(frame, frame%50 == 0))
	}

	placed := runStage(t, units, videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no rate was ever locked")
	}
	for i, unit := range units {
		if unit.PTS != unit.DTS {
			t.Fatalf("unit %d carries PTS %d and DTS %d; this fixture is the un-reordered one",
				i, unit.PTS, unit.DTS)
		}
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the locked rate is %d/%d, want %d/%d", got.Num, got.Den, want.Num, want.Den)
	}
}

// TestPictureReorderingDoesNotChangeTheMeasuredIDRCadence is the neighbour to the
// rate, and it is a pin rather than a fix: observeGOP reads presentation timestamps
// and is right to.
//
// The reorder delay is constant, and an IDR-to-IDR step is a difference between two
// frames of the same kind, so the delay cancels and the PTS step is the GOP
// duration exactly. That was worked out rather than measured when the rate moved to
// decode timestamps, so here it is measured: the same reordered fixture that locked
// 12.5 fps for a 25 fps feed locks its 2 s cadence correctly, before and after.
func TestPictureReorderingDoesNotChangeTheMeasuredIDRCadence(t *testing.T) {
	t.Parallel()
	placed := runStage(t, reorderedVideoUnits(200, 50), videoOnly())
	if len(placed) == 0 {
		t.Fatal("the stage emitted nothing, so no cadence was ever measured")
	}

	last := placed[len(placed)-1]
	if got, want := last.GOP, 2*VideoTimescale; got != want {
		t.Fatalf("the locked cadence is %d ticks, want the fixture's own %d — 2 s at %d",
			got, want, VideoTimescale)
	}
	if err := GOPDividesSegment(last.Grid, last.GOP); err != nil {
		t.Errorf("the cadence measured off a reordered stream does not divide d: %v", err)
	}
}

// TestSegmentNumbersAreTheGridPositionOfEachTrack is the stage's golden: two tracks
// on their own timescales, placed on one grid.
func TestSegmentNumbersAreTheGridPositionOfEachTrack(t *testing.T) {
	t.Parallel()
	var units []api.MediaUnit
	// Six seconds of 25 fps video and 48 kHz AAC, interleaved by decode time the way
	// a transport delivers them.
	for frame := 0; frame < 150; frame++ {
		units = append(units, videoUnit(frame, frame%50 == 0))
	}
	for frame := 0; frame < 282; frame++ {
		units = append(units, audioUnit(frame))
	}

	placed := runStage(t, units, twoTracks())

	var out strings.Builder
	out.WriteString("# every segment the stage placed, by the unit that opened it\n")
	out.WriteString("# track    segment    pts  randomAccess  units\n")

	edges := map[string]map[int64][]GridUnit{}
	for _, unit := range placed {
		track := string(unit.Unit.TrackID)
		if edges[track] == nil {
			edges[track] = map[int64][]GridUnit{}
		}
		edges[track][unit.Segment] = append(edges[track][unit.Segment], unit)
	}

	for _, track := range []string{"a-main", "v720"} {
		segments := edges[track]
		numbers := make([]int64, 0, len(segments))
		for seg := range segments {
			numbers = append(numbers, seg)
		}
		sortInt64s(numbers)

		for _, seg := range numbers {
			held := segments[seg]
			fmt.Fprintf(&out, "%-8s %8d %6d %5t  (%d units)\n",
				track, seg, held[0].Unit.PTS, held[0].Unit.RandomAccess, len(held))
		}
	}
	testgolden.Assert(t, "two-tracks", []byte(out.String()))

	// Every video segment must open on a random-access unit: the encoder's 2 s GOP
	// against a 2 s grid is what PKG-6 requires of it, and a segment that opened on
	// a non-IDR would be one no decoder can start at.
	for seg, held := range edges["v720"] {
		if !held[0].Unit.RandomAccess {
			t.Errorf("video segment %d opens on a non-IDR at pts %d", seg, held[0].Unit.PTS)
		}
	}
}

// TestACorruptPTSIsDroppedRatherThanPoisoningTheHighWaterMark is Test 4's
// residual, reproduced directly: a single unit whose PTS was bitflipped lands
// hours off the grid, and everything after it in the golden's own log kept
// being refused by the store because the corrupt unit had already become the
// per-track high-water mark. The clamp exists so this unit never reaches that
// far in the first place — it is dropped and counted, and every honest unit
// after it is placed normally.
func TestACorruptPTSIsDroppedRatherThanPoisoningTheHighWaterMark(t *testing.T) {
	t.Parallel()
	// A steady run first, so the rate is locked and the grid built well before
	// the corruption — exactly the shape Test 4 recorded: a channel that had
	// been running cleanly hit one bitflipped PES header.
	var units []api.MediaUnit
	for frame := 0; frame < 10; frame++ {
		units = append(units, videoUnit(frame, frame == 0))
	}

	// A PTS ~6.6h ahead of its own arrival stamp — the shape Test 4 recorded —
	// with an otherwise ordinary arrival time.
	corrupt := videoUnit(10, false)
	corrupt.PTS += 6*3600*MPEG2TSTimescale + 36*60*MPEG2TSTimescale
	units = append(units, corrupt)
	for frame := 11; frame < 14; frame++ {
		units = append(units, videoUnit(frame, false))
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.Report = report

	placed := runStage(t, units, options)

	if len(placed) != len(units)-1 {
		t.Fatalf("the stage emitted %d units, want %d — exactly the corrupt one dropped",
			len(placed), len(units)-1)
	}
	for _, unit := range placed {
		if unit.Unit.PTS == corrupt.PTS {
			t.Fatalf("the corrupt unit at pts %d was emitted; it must be dropped", corrupt.PTS)
		}
	}

	// Nothing about the honest units on either side of the corruption moved: the
	// stream never actually jumped, only one PES header's timestamp did.
	last := placed[len(placed)-1]
	if last.Unit.PTS != int64(13)*videoStep {
		t.Errorf("the last emitted unit carries pts %d, want the honest frame 13's %d",
			last.Unit.PTS, int64(13)*videoStep)
	}

	if len(report.implausible) != 1 {
		t.Fatalf("the reporter saw %d implausible units, want exactly 1", len(report.implausible))
	}
	if track := report.implausible[0].track; track != "v720" {
		t.Errorf("the reporter named track %q, want v720", track)
	}
}

// TestOrdinaryJitterNeverTripsThePlausibilityClamp: the clamp exists for a
// timestamp that is categorically wrong, not for the ordinary handful of
// milliseconds between a frame's encode and its arrival. A unit whose PTS and
// arrival agree exactly — as every fixture in this file already arranges —
// must never be refused.
func TestOrdinaryJitterNeverTripsThePlausibilityClamp(t *testing.T) {
	t.Parallel()
	var units []api.MediaUnit
	for frame := 0; frame < 10; frame++ {
		units = append(units, videoUnit(frame, frame == 0))
	}

	report := &recordingReporter{}
	options := videoOnly()
	options.Report = report

	placed := runStage(t, units, options)
	if len(placed) != len(units) {
		t.Fatalf("the stage emitted %d of %d ordinary units", len(placed), len(units))
	}
	if len(report.implausible) != 0 {
		t.Errorf("the reporter saw %d implausible units on a clean feed, want 0", len(report.implausible))
	}
}

// TestATrackNeverPlacesOneDecodeTimeTwiceInARow is B1's clause "B1 repeat"
// (#1702): a unit on the decode time its track placed last, on the same
// anchor, steps zero from it, which continues no timeline (continues). Placed,
// it handed the packager a sample of no decode duration. It is refused as an
// implausible timestamp, as a held outlier is, and every other unit is placed:
// a frame jittered half a frame late followed by one half a frame early (the
// oracle's jitter family), and a step back of one frame (its step family).
func TestATrackNeverPlacesOneDecodeTimeTwiceInARow(t *testing.T) {
	t.Parallel()
	const at = 100
	for _, c := range []struct {
		name  string
		shift func(units []api.MediaUnit)
	}{
		{"jittered-half-a-frame-each-way", func(units []api.MediaUnit) {
			units[at].PTS, units[at].DTS = units[at].PTS+videoStep/2, units[at].DTS+videoStep/2
			units[at+1].PTS, units[at+1].DTS = units[at+1].PTS-videoStep/2, units[at+1].DTS-videoStep/2
		}},
		{"stepped-back-one-frame", func(units []api.MediaUnit) {
			for i := at + 1; i < len(units); i++ {
				units[i].PTS, units[i].DTS = units[i].PTS-videoStep, units[i].DTS-videoStep
			}
		}},
	} {
		for _, paced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paced=%t", c.name, paced), func(t *testing.T) {
				units := skewedVideoUnits(300, 0)
				c.shift(units)
				if units[at].DTS != units[at+1].DTS {
					t.Fatal("the feed repeats no decode time")
				}
				report := &recordingReporter{}
				options := videoOnly()
				options.PaceToArrival = paced
				options.Report = report
				placed := runStage(t, units, options)

				for i := 1; i < len(placed); i++ {
					if placed[i].Anchor == placed[i-1].Anchor && placed[i].Unit.DTS == placed[i-1].Unit.DTS {
						t.Errorf("decode time %d placed twice in a row on one anchor", placed[i].Unit.DTS)
					}
				}
				if len(placed) != len(units)-1 {
					t.Errorf("%d of the feed's %d units placed, want all but the repeat", len(placed), len(units))
				}
				if len(report.implausible) != 1 {
					t.Errorf("%d units refused as implausible, want the repeat alone", len(report.implausible))
				}
			})
		}
	}
}

// TestAConfigurationOpeningIDROnTheLastDecodeTimeIsPlaced is the one repeated
// decode time that is input, not a defect (review r1 of #1715): a redundancy
// trunk's takeover whose parameter sets differ forwards the returning leg's
// IDR whatever its DTS (#719, #825), so on a switch-back of a pair in step it
// lands on the decode time the other leg's unit of that instant just took.
// The two go out under two Configurations, and the new one has to open on
// that IDR: refused, its sets rode on the next P frame (#719 one layer down)
// and pts_implausible moved on a healthy switch.
func TestAConfigurationOpeningIDROnTheLastDecodeTimeIsPlaced(t *testing.T) {
	t.Parallel()
	const at = 160 // mid-GOP: the leg it took over from sent a P frame of that instant
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xeb}}}
	for _, paced := range []bool{false, true} {
		t.Run(fmt.Sprintf("paced=%t", paced), func(t *testing.T) {
			units := skewedVideoUnits(300, 0)
			idr := units[at]
			idr.RandomAccess, idr.ParamSets = true, sets
			idr.ArrivalTS = idr.ArrivalTS.Add(time.Millisecond)
			feed := append(slices.Clone(units[:at+1]), idr)
			feed = append(feed, units[at+1:]...)
			for i := at + 1; i < len(feed); i++ {
				feed[i].RandomAccess = (i-at-1)%50 == 0 // the returning leg's GOPs
			}

			report := &recordingReporter{}
			options := videoOnly()
			options.PaceToArrival = paced
			options.Report = report
			placed := runStage(t, feed, options)

			opened := false
			for _, p := range placed {
				if p.Unit.ParamSets == sets {
					opened = true
					if !p.Unit.RandomAccess || p.Unit.DTS != idr.DTS {
						t.Errorf("the new sets ride on DTS %d random-access=%t, want the IDR at %d",
							p.Unit.DTS, p.Unit.RandomAccess, idr.DTS)
					}
				}
			}
			if !opened {
				t.Error("no placed unit carries the new sets")
			}
			if len(placed) != len(feed) {
				t.Errorf("%d of the feed's %d units placed, want all", len(placed), len(feed))
			}
			if len(report.implausible) != 0 {
				t.Errorf("%d units refused as implausible on a healthy switch, want 0", len(report.implausible))
			}
			// B1 repeat reads the two as two Configurations, as the stage does.
			if v, red := invariantsOf(options, feed)["B1 repeat"]; red {
				t.Errorf("the invariant runner: %s", v)
			}
		})
	}
}

// TestARepeatInFlightWritesNoOpeningOnTheNewAnchor is the refused repeat's
// noteOpening kept off for a unit in flight, as on the normal path (review r2
// of #1715): after a judged jump on the reference, a sibling video
// rendition's closed-Interval units are still arriving, placed by the anchor
// the jump replaced. One of them repeated is refused, and writes no opening
// against the new anchor's cell, which the sibling's misplaced would read.
func TestARepeatInFlightWritesNoOpeningOnTheNewAnchor(t *testing.T) {
	t.Parallel()
	const (
		frames = 500
		idr    = 300
		lag    = 12 // frames the sibling is muxed behind the reference
		again  = idr - 4
	)
	at := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(ticks) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.Tracks["v360"] = Track{Timescale: VideoTimescale, Video: true}
	options.Report = report
	s, err := newStage(options)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan GridUnit, 4*frames)
	snapshot := func() (openings, bool) {
		if o, known := s.openings["v360"]; known {
			return *o, true
		}
		return openings{}, false
	}
	repeated := false
	for frame := range frames {
		src := int64(frame) * videoStep
		ts := src
		if frame >= idr {
			ts -= 900 // a judged jump: under half a frame
		}
		s.forward(t.Context(), api.MediaUnit{TrackID: "v720", PTS: ts, DTS: ts,
			ArrivalTS: at(src), RandomAccess: frame%50 == 0}, out)
		if frame < lag {
			continue
		}
		sib := int64(frame-lag) * videoStep
		unit := api.MediaUnit{TrackID: "v360", PTS: sib, DTS: sib, ArrivalTS: at(src), RandomAccess: (frame-lag)%50 == 0}
		s.forward(t.Context(), unit, out)
		if frame-lag != again {
			continue
		}
		if !s.inFlight["v360"] {
			t.Fatalf("v360's frame %d is not in flight: no judged jump left it with the closed Interval", again)
		}
		before, noted := snapshot()
		refused := len(report.implausible)
		s.forward(t.Context(), unit, out)
		if got := len(report.implausible); got != refused+1 {
			t.Fatalf("the repeat at DTS %d was not refused (%d implausible before, %d after)", sib, refused, got)
		}
		after, notedAfter := snapshot()
		if notedAfter != noted || !reflect.DeepEqual(after, before) {
			t.Errorf("the refused repeat in flight wrote v360's openings: %+v (known %t), was %+v (known %t)",
				after, notedAfter, before, noted)
		}
		repeated = true
	}
	if !repeated {
		t.Fatal("the feed sent no repeat")
	}
}

// TestAUnitWithNoArrivalStampIsNotRefused: the clamp judges a unit against its
// own wall-clock arrival, so a unit that carries none has no evidence to judge
// it against — refusing it on a fact this stage does not have would be worse
// than letting it through.
func TestAUnitWithNoArrivalStampIsNotRefused(t *testing.T) {
	t.Parallel()
	var units []api.MediaUnit
	for frame := 0; frame < 5; frame++ {
		units = append(units, videoUnit(frame, frame == 0))
	}
	units = append(units, api.MediaUnit{TrackID: "v720", PTS: 5 * videoStep, DTS: 5 * videoStep})

	placed := runStage(t, units, videoOnly())
	if len(placed) != len(units) {
		t.Fatalf("the stage emitted %d of %d units; a unit with no arrival stamp must not be refused",
			len(placed), len(units))
	}
}

func TestPlacedUnitsReportSignedClockSkewAndAVDrift(t *testing.T) {
	t.Parallel()
	units := []api.MediaUnit{
		videoUnit(0, true),
		videoUnit(1, false),
		videoUnit(2, false),
		videoUnit(3, false),
		audioUnit(3),
	}
	report := &recordingReporter{}
	options := twoTracks()
	options.Report = report

	placed := runStage(t, units, options)
	if len(placed) != len(units) {
		t.Fatalf("the stage placed %d of %d ordinary units", len(placed), len(units))
	}

	// stageEpoch is 600 ms inside its grid cell. The anchor snaps down to that
	// cell's boundary, so otherwise perfectly paced units carry a signed -600 ms
	// PTS-to-arrival skew rather than an absolute-value drift.
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if got, want := report.clockSkew[track], -600*time.Millisecond; got != want {
			t.Errorf("%s clock skew = %s, want %s", track, got, want)
		}
	}

	// Different frame cadences do not create drift: both tracks preserve the same
	// PTS-grid-minus-arrival relationship to the shared anchor.
	if got, want := report.avDrift, time.Duration(0); got != want {
		t.Errorf("A/V drift = %s, want %s", got, want)
	}
}

func TestAVDriftReportsTheReferenceTracksRelativeTimestampOffset(t *testing.T) {
	t.Parallel()
	audio := audioUnit(3)
	audio.PTS += 900 // 10 ms on the 90 kHz source clock; arrival stays aligned.
	audio.DTS += 900
	units := []api.MediaUnit{
		videoUnit(0, true),
		videoUnit(1, false),
		videoUnit(2, false),
		videoUnit(3, false),
		audio,
	}
	report := &recordingReporter{}
	options := twoTracks()
	options.Report = report

	runStage(t, units, options)
	if got, want := report.avDrift, 10*time.Millisecond; got != want {
		t.Errorf("A/V drift = %s, want timestamp offset %s", got, want)
	}
}

// recordingReporter is a hand-written test double for timing.Reporter — no
// mocking framework, per this tree's convention.
type recordingReporter struct {
	implausible []struct {
		track api.TrackID
		seg   int64
	}

	// unanchorable is refuse's own series (#233), kept apart from implausible
	// for the reason the two counters are apart: one is a fact about the feed
	// and the other a fact about this stage.
	unanchorable []struct {
		track api.TrackID
		seg   int64
	}
	clockSkew map[api.TrackID]time.Duration
	avDrift   time.Duration
	// offsets is each track's latest TrackOffset (#2356).
	offsets map[api.TrackID]time.Duration

	// dropped is every count Dropped was handed, per edge (#645), and
	// droppedTracks the same per track (#768).
	dropped       map[string]int
	droppedTracks map[string]map[api.TrackID]int

	// residuals, noise and withinNoise are the input's shape (#1259,
	// residual_test.go).
	residuals   map[api.TrackID][]time.Duration
	noise       map[api.TrackID]time.Duration
	withinNoise map[api.TrackID]int

	// invariants is every count TimingInvariantViolated was handed, per
	// invariant (#1678, invariantcheck_test.go).
	invariants map[string]int

	// repeated is every unit DTSRepeated named, per track (#1786,
	// flvclamp_test.go).
	repeated map[api.TrackID]int
}

var _ Reporter = (*recordingReporter)(nil)

func (r *recordingReporter) DroppedOn(edge string, track api.TrackID, n int) {
	if r.dropped == nil {
		r.dropped = map[string]int{}
		r.droppedTracks = map[string]map[api.TrackID]int{}
	}
	r.dropped[edge] += n
	if r.droppedTracks[edge] == nil {
		r.droppedTracks[edge] = map[api.TrackID]int{}
	}
	r.droppedTracks[edge][track] += n
}

func (r *recordingReporter) PTSImplausible(track api.TrackID, seg int64) {
	r.implausible = append(r.implausible, struct {
		track api.TrackID
		seg   int64
	}{track, seg})
}

func (r *recordingReporter) UnitsUnanchorable(track api.TrackID, seg int64) {
	r.unanchorable = append(r.unanchorable, struct {
		track api.TrackID
		seg   int64
	}{track, seg})
}

func (r *recordingReporter) IngestClockSkew(track api.TrackID, skew time.Duration) {
	if r.clockSkew == nil {
		r.clockSkew = map[api.TrackID]time.Duration{}
	}
	r.clockSkew[track] = skew
}

func (r *recordingReporter) AVDrift(drift time.Duration) { r.avDrift = drift }

func (r *recordingReporter) TrackOffset(track api.TrackID, offset time.Duration) {
	if r.offsets == nil {
		r.offsets = map[api.TrackID]time.Duration{}
	}
	r.offsets[track] = offset
}

func (r *recordingReporter) TimingInvariantViolated(invariant string, n int) {
	if r.invariants == nil {
		r.invariants = map[string]int{}
	}
	r.invariants[invariant] += n
}

// TestTheStageStopsRatherThanGrowingItsBuffer is ING-12's posture on the one buffer
// this stage has: a stream that never states a rate is not a stream this channel can
// package, and dropping the held units would silently package a hole.
func TestTheStageStopsRatherThanGrowingItsBuffer(t *testing.T) {
	t.Parallel()
	// Every unit is an IDR at the same timestamp, so no step is ever positive.
	units := make([]api.MediaUnit, 40)
	for i := range units {
		units[i] = api.MediaUnit{TrackID: "v720", PTS: 0, DTS: 0, ArrivalTS: stageEpoch, RandomAccess: true}
	}

	options := videoOnly()
	options.MaxHeld = 8

	placed := runStage(t, units, options)
	if len(placed) != 0 {
		t.Errorf("the stage emitted %d units without ever locking a rate", len(placed))
	}
}

// --- fixtures -------------------------------------------------------------

const (
	videoStep = 3600 // 25 fps on a 90 kHz clock
	audioStep = 1920 // one 1024-sample AAC frame at 48 kHz, on a 90 kHz clock
)

func videoUnit(frame int, randomAccess bool) api.MediaUnit {
	pts := int64(frame) * videoStep
	return api.MediaUnit{
		TrackID:      "v720",
		PTS:          pts,
		DTS:          pts,
		ArrivalTS:    stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)),
		RandomAccess: randomAccess,
	}
}

// reorderedVideoUnits is one video track in *decode* order, carrying presentation
// timestamps that jump the way an encoder that reorders pictures produces them.
//
// It exists because every other fixture in this tree carries PTS == DTS — the
// committed capture's encoder emits no B-frames — so no test here could tell the
// two clocks apart, which is how one defect reached three fields in a row
// (45a6efd, 84c04b0, observeRate).
//
// The shape is libx264 at its defaults: bframes=3 with b-pyramid=normal, so a
// mini-GOP of four display frames is emitted as the P that closes it, then the
// middle B the other two reference, then those two. A mini-GOP truncated by the
// next IDR is emitted in display order, which is what an encoder does with the
// frames it has left. Decode order is the order the bytes reach a socket, so
// ArrivalTS follows DTS.
//
// The two invariants a reader should hold this fixture to: DTS advances by exactly
// one frame duration per unit, whatever any of the above does to PTS, and no unit
// is presented before it is decoded.
func reorderedVideoUnits(frames, gop int) []api.MediaUnit {
	// reorderDelay is how many frame durations the presentation clock runs ahead of
	// the decode clock. One mini-GOP is what this structure needs and what a real
	// muxer states.
	const reorderDelay = 4

	display := make([]int, 0, frames)
	for base := 0; base < frames; base += gop {
		display = append(display, base) // the IDR opens its own GOP
		for start := base + 1; start < base+gop && start < frames; start += 4 {
			end := min(start+4, base+gop, frames) // exclusive
			block := []int{end - 1}               // the P that closes the mini-GOP
			var bidirectional []int
			for i := start; i < end-1; i++ {
				bidirectional = append(bidirectional, i)
			}
			if len(bidirectional) == 3 {
				// b-pyramid: the middle B is a reference, so it is decoded first.
				bidirectional[0], bidirectional[1] = bidirectional[1], bidirectional[0]
			}
			display = append(display, append(block, bidirectional...)...)
		}
	}

	units := make([]api.MediaUnit, 0, len(display))
	for decode, shown := range display {
		dts := int64(decode) * videoStep
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          int64(shown+reorderDelay) * videoStep,
			DTS:          dts,
			ArrivalTS:    stageEpoch.Add(time.Duration(dts) * time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: shown%gop == 0,
		})
	}
	return units
}

func audioUnit(frame int) api.MediaUnit {
	pts := int64(frame) * audioStep
	return api.MediaUnit{
		TrackID:      "a-main",
		PTS:          pts,
		DTS:          pts,
		ArrivalTS:    stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)),
		RandomAccess: true,
	}
}

func videoOnly() StageOptions {
	return StageOptions{
		Classification:  api.ClassificationPolicy{JudgeFrames: 1},
		SegmentDuration: 2 * VideoTimescale,
		ChunkDuration:   500 * time.Millisecond,
		Tracks:          map[api.TrackID]Track{"v720": {Timescale: VideoTimescale, Video: true}},
		ReferenceVideo:  "v720",
	}
}

func twoTracks() StageOptions {
	options := videoOnly()
	options.Tracks["a-main"] = Track{Timescale: AudioTimescale}
	options.ReferenceAudio = "a-main"
	return options
}

// runStage feeds units through the stage and collects what came out. It closes its
// input, so the stage's own close discipline is what ends the collection — a stage
// that leaked its output goroutine would hang here rather than pass.
func runStage(t *testing.T, units []api.MediaUnit, options StageOptions) []GridUnit {
	t.Helper()

	in := make(chan api.MediaUnit)
	out, err := Stage(t.Context(), in, options)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}

	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()

	var placed []GridUnit
	for unit := range out {
		placed = append(placed, unit)
	}
	return placed
}

func sortInt64s(values []int64) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

// TestTheStageSaysWhyItGaveUpOnItsBuffer is the other half of
// TestTheStageStopsRatherThanGrowingItsBuffer: that one asserts the stage stops,
// this one asserts anybody downstream can tell that it did.
//
// Closing the output is how this stage ends in three unrelated situations — the
// source closed, the context was cancelled, and this one — so a consumer reading
// the close alone cannot distinguish a channel whose feed ended from a channel
// that gave up on a stream it cannot package. That is not hypothetical: it is
// how a cold-started channel receiving audio and no video reached
// hub.LifecycleStopped with an empty reason, no log line and no restart (#75).
func TestTheStageSaysWhyItGaveUpOnItsBuffer(t *testing.T) {
	t.Parallel()
	// Every unit is an IDR at the same timestamp, so no step is ever positive
	// and the grid is never built — the shape a stream with no video has by
	// construction, since nothing in it can ever anchor an interval.
	units := make([]api.MediaUnit, 40)
	for i := range units {
		units[i] = api.MediaUnit{TrackID: "v720", PTS: 0, DTS: 0, ArrivalTS: stageEpoch, RandomAccess: true}
	}

	var faults []error
	options := videoOnly()
	options.MaxHeld = 8
	options.Fault = func(err error) { faults = append(faults, err) }

	runStage(t, units, options)

	if len(faults) != 1 {
		t.Fatalf("the stage reported %d faults giving up on its buffer, want exactly 1: %v", len(faults), faults)
	}
	for _, want := range []string{"8"} {
		if !strings.Contains(faults[0].Error(), want) {
			t.Errorf("the reason %q does not mention %q, so it does not say what bound was reached", faults[0], want)
		}
	}
}

// TestAUnitStatingItsOwnEpochRetiresTheOneCarried is #605's second half. A
// declined unit's epoch waits in carried for the next emitted unit of its
// track; a unit that states its own epoch is the encoder's newer word, so the
// older one must not ride on the bare unit after it. The shape is a refused
// run carrying encoder B's sets, then a failover whose first forwarded unit
// restates A's: the next P-frame would otherwise be described by B's.
func TestAUnitStatingItsOwnEpochRetiresTheOneCarried(t *testing.T) {
	t.Parallel()
	older := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68, 0xee}}}
	newer := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xeb}}}
	s := &stage{}

	s.drop(api.MediaUnit{TrackID: "v720", ParamSets: older})
	if got := s.carry(api.MediaUnit{TrackID: "v720", ParamSets: newer}); got.ParamSets != newer {
		t.Fatal("a unit stating its own epoch was given the carried one")
	}
	if got := s.carry(api.MediaUnit{TrackID: "v720"}); got.ParamSets != nil {
		t.Fatal("the bare unit after one stating its own epoch was given the older carried epoch")
	}
}
