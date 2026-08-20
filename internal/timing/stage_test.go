package timing

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
		t.Errorf("the anchor's PTS is %d, want the unit's own 126000 — PTS is never rewritten (TIME-8)",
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

// TestSegmentNumbersAreTheGridPositionOfEachTrack is the stage's golden: two tracks
// on their own timescales, placed on one grid.
func TestSegmentNumbersAreTheGridPositionOfEachTrack(t *testing.T) {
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

// TestTheStageStopsRatherThanGrowingItsBuffer is ING-12's posture on the one buffer
// this stage has: a stream that never states a rate is not a stream this channel can
// package, and dropping the held units would silently package a hole.
func TestTheStageStopsRatherThanGrowingItsBuffer(t *testing.T) {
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
		SegmentDuration: 2 * VideoTimescale,
		ChunkDuration:   500 * time.Millisecond,
		Tracks:          map[api.TrackID]Track{"v720": {Timescale: VideoTimescale, Video: true}},
	}
}

func twoTracks() StageOptions {
	options := videoOnly()
	options.Tracks["a-main"] = Track{Timescale: AudioTimescale}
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
