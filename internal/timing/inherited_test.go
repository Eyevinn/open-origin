package timing

import (
	"bufio"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The second anchor (ING-14, m3-contribution AD-6): an encoder that owns its own
// timeline states where its fragments sit, so the anchor is arithmetic on the
// fragment's tfdt and nothing else. These tests hold it to the three properties
// the epic's byte-identity claim rests on — it reads no arrival stamp, it refuses
// rather than rounds, and the map it establishes does not depend on which
// fragment happened to anchor it.

// inheritedGrid is the 2 s grid at 25 fps every test here runs, counted from the
// epoch. d is 480000 ticks of 240000 and 180000 ticks of the 90 kHz the
// CMAF-Ingest receiver delivers in.
func inheritedGrid(t *testing.T) Grid {
	t.Helper()
	return mustGrid(t, 25, 1)
}

// TestTheInheritedAnchorReadsNoArrivalStamp is the whole distinction between the
// two constructors. A unit with no arrival time anchors here, and the same unit
// is refused by SnapToGrid with the error it has always refused it with: an
// inherited timeline is not a better arrival stamp, it is a different fact.
func TestTheInheritedAnchorReadsNoArrivalStamp(t *testing.T) {
	t.Parallel()
	grid := inheritedGrid(t)
	// A fragment boundary at position 4: 4 × 180000 ticks of 90 kHz.
	unit := api.MediaUnit{TrackID: "v720", DTS: 4 * 180000, PTS: 4 * 180000, RandomAccess: true}

	anchor, err := InheritTimeline(grid, unit, MPEG2TSTimescale)
	if err != nil {
		t.Fatalf("InheritTimeline on a unit with no arrival stamp: %v", err)
	}
	if want := Epoch().Add(8 * time.Second); !anchor.At.Equal(want) {
		t.Errorf("the inherited anchor landed at %s, want %s — position 4 of a 2 s grid",
			anchor.At, want)
	}
	if anchor.PTS != unit.DTS {
		t.Errorf("the inherited anchor pins %d, want the fragment's own tfdt %d", anchor.PTS, unit.DTS)
	}
	if anchor.Timescale != MPEG2TSTimescale {
		t.Errorf("the inherited anchor counts in %d, want the source's %d",
			anchor.Timescale, MPEG2TSTimescale)
	}

	if _, err := SnapToGrid(grid, unit, MPEG2TSTimescale); err == nil ||
		!strings.Contains(err.Error(), "carries no arrival time") {
		t.Errorf("SnapToGrid on the same unit gave %v, want its unchanged "+
			"\"carries no arrival time\" refusal", err)
	}
}

// TestOnlyARandomAccessUnitCanInheritATimeline: a segment can only start on a
// random-access point whichever anchor establishes it, so the rule ADR-0002
// states for the arrival snap is the same rule here.
func TestOnlyARandomAccessUnitCanInheritATimeline(t *testing.T) {
	t.Parallel()
	_, err := InheritTimeline(inheritedGrid(t), api.MediaUnit{
		TrackID: "v720", DTS: 180000, RandomAccess: false,
	}, MPEG2TSTimescale)
	if !errors.Is(err, ErrNotGOPStart) {
		t.Errorf("inheriting on a non-IDR gave %v, want ErrNotGOPStart", err)
	}
}

// TestASegmentDurationThatLeavesARemainderInTheSourceTimescaleIsRefused: d has
// to be exact in the timescale the fragments are counted in, or tfdt / d is a
// rounded position and two nodes rounding the same way is no argument at all.
// TrackSegmentDuration is the one place that division lives (it is what
// SegmentInstantsAgree already reads for PKG-6), so the refusal is its refusal
// and carries both numbers.
func TestASegmentDurationThatLeavesARemainderInTheSourceTimescaleIsRefused(t *testing.T) {
	t.Parallel()
	// 2.002 s — the ×1001 grid, 480480 ticks of 240000 — because it is the d
	// that separates the timescales that divide it from the one that does not.
	grid := mustGridWith(t, 480480, api.Rational{Num: 30000, Den: 1001})
	unit := api.MediaUnit{TrackID: "v720", RandomAccess: true}

	for _, row := range []struct {
		timescale int64
		exact     bool
		d         int64
	}{
		{timescale: 90000, exact: true, d: 180180},  // the CMAF-Ingest door's delivered timescale
		{timescale: 48000, exact: true, d: 96096},   // TIME-2's audio timescale
		{timescale: 240000, exact: true, d: 480480}, // the Configuration's own
		{timescale: 44100, exact: false, d: 0},      // 88288.2 ticks: not a whole number
	} {
		unit.DTS = row.d * 3
		anchor, err := InheritTimeline(grid, unit, row.timescale)
		switch {
		case row.exact && err != nil:
			t.Errorf("a %d Hz source: %v, want d = %d", row.timescale, err, row.d)
		case row.exact && anchor.PTS != row.d*3:
			t.Errorf("a %d Hz source pinned %d, want %d", row.timescale, anchor.PTS, row.d*3)
		case !row.exact && err == nil:
			t.Errorf("a %d Hz source was accepted; 2.002 s is not a whole number of its ticks",
				row.timescale)
		case !row.exact:
			for _, number := range []string{"480480", "240000", "44100"} {
				if !strings.Contains(err.Error(), number) {
					t.Errorf("the refusal %q does not name %s; an operator needs both numbers",
						err, number)
				}
			}
		}
	}
}

// TestAFragmentBoundaryOffTheGridIsRefusedByName: the encoder owns the timeline
// and must honour the grid. A boundary between two positions is a fragment this
// packager cannot place without re-fragmenting it, which it does not do — so the
// sentinel is named and the door drops the fragment (see internal/ingest).
func TestAFragmentBoundaryOffTheGridIsRefusedByName(t *testing.T) {
	t.Parallel()
	grid := inheritedGrid(t)
	// One frame past position 3's boundary, which is the shape an encoder that
	// fragments on its GOP rather than on the channel's d produces.
	_, err := InheritTimeline(grid, api.MediaUnit{
		TrackID: "v720", DTS: 3*180000 + 3600, RandomAccess: true,
	}, MPEG2TSTimescale)
	if !errors.Is(err, ErrOffGrid) {
		t.Fatalf("an off-grid boundary gave %v, want ErrOffGrid", err)
	}
	for _, number := range []string{"543600", "180000"} {
		if !strings.Contains(err.Error(), number) {
			t.Errorf("the refusal %q does not name %s", err, number)
		}
	}
}

// TestTheInheritedSegmentIsADivisionOfTwoIntegersTheEncoderChose is HA-4's
// argument as a property, and it is why two nodes agree: the position is
// tfdt / d, so it depends on the encoder's own tfdt and the operator's own d and
// on nothing either node measured — not an arrival, not a rate, not which
// fragment each node happened to anchor on.
func TestTheInheritedSegmentIsADivisionOfTwoIntegersTheEncoderChose(t *testing.T) {
	t.Parallel()
	grid := inheritedGrid(t)
	const d = 180000

	first, err := InheritTimeline(grid, api.MediaUnit{
		TrackID: "v720", DTS: 2 * d, RandomAccess: true,
	}, MPEG2TSTimescale)
	if err != nil {
		t.Fatalf("anchoring on position 2: %v", err)
	}
	later, err := InheritTimeline(grid, api.MediaUnit{
		TrackID: "v720", DTS: 900 * d, RandomAccess: true,
	}, MPEG2TSTimescale)
	if err != nil {
		t.Fatalf("anchoring on position 900: %v", err)
	}

	// Half an hour apart, and the same map: a node that joined at position 900
	// places the unit at position 1000 where a node anchored at position 2 does.
	for _, pts := range []int64{2 * d, 37*d + 91, 1000 * d, 1000*d + d - 1} {
		if a, b := first.GridTime(grid, pts, VideoTimescale),
			later.GridTime(grid, pts, VideoTimescale); a != b {
			t.Fatalf("pts %d maps to grid time %d under the anchor at position 2 and %d under "+
				"the one at position 900; the inherited map must not depend on which fragment "+
				"anchored it", pts, a, b)
		}
	}
}

// TestTheInheritedAnchorPlacesEveryUnitAtItsOwnTimestampOverD is the criterion
// that no new grid arithmetic is added: with the anchor pinned this way,
// Anchor.GridTime and TrackGrid.Segment — both untouched — already put every
// unit at floor(pts / d) in the source's own timescale.
//
// The property runs over the committed golden unit stream
// (internal/channel/testdata/units.golden, 433 units of both tracks off the
// baseline capture) rather than over timestamps written here, so what it pins is
// a real encoder's numbers: two tracks, 90 kHz, and an audio clock whose
// positions are not multiples of the video frame duration.
func TestTheInheritedAnchorPlacesEveryUnitAtItsOwnTimestampOverD(t *testing.T) {
	t.Parallel()
	grid := inheritedGrid(t)
	const d = 180000 // 2 s at 90 kHz

	units := readGoldenTimestamps(t, "../channel/testdata/units.golden")
	if len(units) < 400 {
		t.Fatalf("the golden yielded %d units; it carries 433", len(units))
	}

	// The anchor is taken from the video track at a boundary, the way the stage
	// takes it: the golden's first video unit is at 0, which is position 0.
	anchor, err := InheritTimeline(grid, api.MediaUnit{
		TrackID: "v720", DTS: 0, RandomAccess: true,
	}, MPEG2TSTimescale)
	if err != nil {
		t.Fatalf("InheritTimeline: %v", err)
	}

	for _, unit := range units {
		timescale := AudioTimescale
		if unit.track == "v720" {
			timescale = VideoTimescale
		}
		trackGrid, err := grid.Track(timescale)
		if err != nil {
			t.Fatalf("the track grid at %d: %v", timescale, err)
		}
		got := trackGrid.Segment(anchor.GridTime(grid, unit.pts, timescale))
		if want := unit.pts / d; got != want {
			t.Fatalf("unit %d of track %s at pts %d landed at position %d, want floor(pts/d) = %d",
				unit.n, unit.track, unit.pts, got, want)
		}
	}
}

// goldenUnit is the three columns this property reads out of the golden.
type goldenUnit struct {
	n     int
	track string
	pts   int64
}

// readGoldenTimestamps parses internal/channel's committed unit stream.
//
// It reads the text golden rather than the gob fixture beside it because the
// property is about the timestamps a reader of that file can see: the golden's
// own header states the clock ("timestamps in 90000 Hz"), and a test that read
// the binary would be asserting over numbers nobody can check by eye.
func readGoldenTimestamps(t *testing.T, path string) []goldenUnit {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("reading %s: %v (run `make fixtures`)", path, err)
	}
	defer func() { _ = file.Close() }()

	var (
		units   []goldenUnit
		clock   = false
		scanner = bufio.NewScanner(file)
	)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "#") {
			clock = clock || strings.Contains(line, "90000 Hz")
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 {
			continue
		}
		n, errN := strconv.Atoi(fields[0])
		pts, errPTS := strconv.ParseInt(fields[2], 10, 64)
		if errN != nil || errPTS != nil {
			t.Fatalf("the golden's line %q is not n/track/pts", line)
		}
		units = append(units, goldenUnit{n: n, track: fields[1], pts: pts})
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if !clock {
		t.Fatalf("%s does not state that its timestamps are counted in 90000 Hz; the property "+
			"below divides them by d expressed in that clock", path)
	}
	return units
}

// inheritedOptions is a channel on the inherited timeline: the same two tracks
// twoTracks declares, the 25 fps the operator wrote down, and the 90 kHz the
// CMAF-Ingest door delivers in.
func inheritedOptions() StageOptions {
	options := twoTracks()
	options.InheritedTimeline = true
	options.FrameRate = api.Rational{Num: 25, Den: 1}
	options.SourceTimescale = MPEG2TSTimescale
	return options
}

// inheritedFeed is one fragment's worth of both tracks per position, with every
// fragment opening exactly on a grid boundary — the stream this door accepts.
func inheritedFeed(positions int) []api.MediaUnit {
	const (
		d          = 2 * MPEG2TSTimescale // 180000
		videoFrame = 3600                 // 25 fps at 90 kHz
		audioFrame = 1920                 // 1024 samples of 48 kHz at 90 kHz
	)
	var units []api.MediaUnit
	for position := range positions {
		base := int64(position) * d
		for frame := range int64(50) {
			at := base + frame*videoFrame
			units = append(units, api.MediaUnit{
				TrackID: "v720", PTS: at, DTS: at,
				ArrivalTS:    stageEpoch.Add(time.Duration(at) * time.Second / time.Duration(MPEG2TSTimescale)),
				RandomAccess: frame == 0,
			})
		}
		for frame := range int64(d / audioFrame) {
			at := base + frame*audioFrame
			units = append(units, api.MediaUnit{
				TrackID: "a-main", PTS: at, DTS: at,
				ArrivalTS:    stageEpoch.Add(time.Duration(at) * time.Second / time.Duration(MPEG2TSTimescale)),
				RandomAccess: true,
			})
		}
	}
	return units
}

// TestAnInheritedTimelineReachesNoEstimationAndTheArrivalPathStillDoes is the
// criterion that the three bypasses are one branch. The grid is built in
// newStage from the declared rate, so `built` is true before the first unit and
// the rate lock, the IDR cadence and — through observeRate — the arrival snap
// are never called. The same feed on the arrival-time path enters all three,
// which is what makes this a bypass rather than a removal.
func TestAnInheritedTimelineReachesNoEstimationAndTheArrivalPathStillDoes(t *testing.T) {
	t.Parallel()
	feed := inheritedFeed(3)

	inherited := feedStage(t, inheritedOptions(), feed)
	if !inherited.built {
		t.Fatal("an inherited timeline did not build its grid before the first unit")
	}
	if inherited.rates != nil {
		t.Errorf("observeRate ran on an inherited timeline: %d tracks measured", len(inherited.rates))
	}
	if inherited.cadences != nil {
		t.Errorf("observeGOP ran on an inherited timeline: %d tracks measured", len(inherited.cadences))
	}
	if got := inherited.grid.Config().FrameRate; got != (api.Rational{Num: 25, Den: 1}) {
		t.Errorf("the grid's rate is %d/%d, want the declared 25/1", got.Num, got.Den)
	}
	// The cost, asserted rather than assumed: with no cadence, PKG-6's two
	// checks see a zero and return early. The door refuses instead.
	if gop := inherited.gopOf("v720"); gop != 0 {
		t.Errorf("a cadence of %d was locked on an inherited timeline", gop)
	}

	arrival := feedStage(t, twoTracks(), feed)
	if arrival.rates == nil || arrival.cadences == nil {
		t.Fatalf("the arrival-time path measured rates=%v cadences=%v; both must still run",
			arrival.rates != nil, arrival.cadences != nil)
	}
	if !arrival.built {
		t.Fatal("the arrival-time path built no grid, so SnapToGrid was never reached")
	}
	// SnapToGrid is reached only through observeRate, and it is what put the
	// anchor on an arrival boundary: 11:00:00.6 snapped down to 11:00:00.
	if want := stageEpoch.Truncate(2 * time.Second); !arrival.anchor.At.Equal(want) {
		t.Errorf("the arrival-time anchor is at %s, want the snapped %s", arrival.anchor.At, want)
	}
}

// TestAnInheritedTimelinePlacesEveryUnitAtItsOwnTimestampOverD: the stage's
// output, not the constructor's — the anchor the latch established maps every
// later unit of both tracks onto the position its own timestamp names.
func TestAnInheritedTimelinePlacesEveryUnitAtItsOwnTimestampOverD(t *testing.T) {
	t.Parallel()
	const d = 2 * MPEG2TSTimescale

	placed := runStage(t, inheritedFeed(3), inheritedOptions())
	if len(placed) == 0 {
		t.Fatal("the stage placed nothing")
	}
	for i, unit := range placed {
		if want := unit.Unit.PTS / d; unit.Segment != want {
			t.Fatalf("unit %d of track %s at pts %d landed at position %d, want %d",
				i, unit.Unit.TrackID, unit.Unit.PTS, unit.Segment, want)
		}
	}
	// And the Interval opens where the encoder's first fragment did, which is
	// position 0 of the epoch grid rather than anything about when this process
	// started.
	if !placed[0].Anchor.At.Equal(Epoch()) {
		t.Errorf("the Interval opened at %s, want the epoch — the first fragment's own position",
			placed[0].Anchor.At)
	}
	if placed[0].Anchor.PTS != 0 {
		t.Errorf("the anchor pins %d, want the first fragment's tfdt 0", placed[0].Anchor.PTS)
	}
}

// TestACleanInheritedFeedReportsAResidualOfZero is the user's decision on
// #2242 (2026-11-19): open_origin_ingest_pts_residual_seconds stays on an inherited
// timeline (hls-pull, cmaf-ingest-tfdt), where no cut rule reads it and it says
// only how the encoder's own stamps sit on the declared rate's lattice. Unlike
// A/V drift, which the stage leaves out there (#1672), it is reported for every
// placed video frame, and a feed whose every frame is on its slot reads 0, with
// a noise of 0, and nothing for an audio track.
func TestACleanInheritedFeedReportsAResidualOfZero(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := inheritedOptions()
	options.Report = report
	placed := runStage(t, inheritedFeed(3), options)

	video := 0
	for _, unit := range placed {
		if unit.Unit.TrackID == "v720" {
			video++
		}
	}
	if video == 0 || len(report.residuals["v720"]) != video {
		t.Fatalf("reported %d residuals for %d placed v720 frames on an inherited timeline, want one each",
			len(report.residuals["v720"]), video)
	}
	for i, r := range report.residuals["v720"] {
		if r != 0 {
			t.Fatalf("residual %d is %v on a clean inherited feed, want 0", i, r)
		}
	}
	if sigma, known := report.noise["v720"]; !known || sigma != 0 {
		t.Errorf("the noise gauge reads %v (reported %v), want 0", sigma, known)
	}
	if _, audio := report.noise["a-main"]; audio || len(report.residuals["a-main"]) > 0 {
		t.Error("an audio track was given a residual series; no source defines its lattice")
	}
}

// TestAnInheritedTimelinePlacesAReorderedFragmentByItsDecodeTime is #317 at the
// stage. An encoder whose IDR carries a positive composition offset decodes its
// fragment over [d·N, d·(N+1)) and presents it two frames later, so the last
// pictures of the GOP present past d·(N+1). The fragment is the encoder's
// position N all the same (tfdt / d), and every unit of it is placed there: by
// its decode time, not its presentation time.
func TestAnInheritedTimelinePlacesAReorderedFragmentByItsDecodeTime(t *testing.T) {
	t.Parallel()
	const (
		d     = 2 * MPEG2TSTimescale
		frame = MPEG2TSTimescale / 25
		lead  = 2 * frame
	)
	// The presentation index of each of a 50-frame GOP's frames in decode order:
	// I, then P B B with the P three frames ahead, then one P.
	order := []int64{0}
	for p := int64(3); p < 50; p += 3 {
		order = append(order, p, p-2, p-1)
	}
	for i := int64(len(order)); i < 50; i++ {
		order = append(order, i)
	}

	var units []api.MediaUnit
	for position := range int64(3) {
		for k, shown := range order {
			dts := position*d + int64(k)*frame
			units = append(units, api.MediaUnit{
				TrackID: "v720", DTS: dts, PTS: position*d + shown*frame + lead,
				RandomAccess: k == 0,
			})
		}
	}
	if last := units[49]; last.PTS < d {
		t.Fatalf("the fixture's GOP ends presenting at %d, inside position 0; this test's premise "+
			"is a tail that presents past d·(N+1)", last.PTS)
	}

	placed := runStage(t, units, inheritedOptions())
	if len(placed) != len(units) {
		t.Fatalf("the stage placed %d units of %d", len(placed), len(units))
	}
	for i, unit := range placed {
		if want := unit.Unit.DTS / d; unit.Segment != want {
			t.Errorf("unit %d at dts %d, pts %d landed at position %d, want its fragment's %d = tfdt / d",
				i, unit.Unit.DTS, unit.Unit.PTS, unit.Segment, want)
		}
	}
}

// TestAnInheritedTimelineHoldsUntilAFragmentBoundaryCanAnchorIt: the grid exists
// first and the anchor still waits for a unit it can be derived from, so the
// latch and the replay stay exactly what they are on the arrival-time path. A
// producer that leads with an off-grid IDR — which the door refuses, so this is
// the shape that never went through one — anchors on the next boundary and the
// units ahead of it are dropped, the way a leading partial GOP always is.
func TestAnInheritedTimelineHoldsUntilAFragmentBoundaryCanAnchorIt(t *testing.T) {
	t.Parallel()
	const d = 2 * MPEG2TSTimescale

	units := []api.MediaUnit{
		// An IDR one frame past position 1: no anchor can be derived from it.
		{TrackID: "v720", PTS: d + 3600, DTS: d + 3600, RandomAccess: true},
		{TrackID: "v720", PTS: d + 7200, DTS: d + 7200, RandomAccess: false},
		// The next fragment, on the boundary.
		{TrackID: "v720", PTS: 2 * d, DTS: 2 * d, RandomAccess: true},
		{TrackID: "v720", PTS: 2*d + 3600, DTS: 2*d + 3600, RandomAccess: false},
	}

	placed := runStage(t, units, inheritedOptions())
	if len(placed) != 2 {
		t.Fatalf("the stage emitted %d units, want the 2 at and after the anchoring boundary", len(placed))
	}
	if !placed[0].Unit.RandomAccess || placed[0].Unit.PTS != 2*d {
		t.Errorf("the first emitted unit is at pts %d, want the boundary at %d",
			placed[0].Unit.PTS, 2*d)
	}
	if placed[0].Segment != 2 {
		t.Errorf("the anchoring fragment opened position %d, want 2 = tfdt / d", placed[0].Segment)
	}
}

// TestAnInheritedTimelineNeedsADeclaredFrameRate: the grid is built before the
// first unit, NewGrid refuses a zero rate, and nothing on this path estimates
// one — so the stage refuses to start rather than falling back to an estimate it
// does not make. The loader refuses such a channel by name a layer earlier.
func TestAnInheritedTimelineNeedsADeclaredFrameRate(t *testing.T) {
	t.Parallel()
	options := inheritedOptions()
	options.FrameRate = api.Rational{}

	_, err := newStage(options)
	if err == nil {
		t.Fatal("an inherited timeline with no declared frame rate was accepted")
	}
	if !strings.Contains(err.Error(), "frame rate") {
		t.Errorf("the refusal %q does not name the frame rate", err)
	}
}

// feedStage runs a feed through one stage and hands the stage itself back, so a
// test can assert what the estimators did rather than only what came out. It is
// the one test in this package that reaches inside the stage, and it does so
// because "observeRate was never called" is not observable from the output: a
// declared rate produces the same grid either way.
func feedStage(t *testing.T, options StageOptions, units []api.MediaUnit) *stage {
	t.Helper()

	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit, 4*len(units)+16)
	for _, unit := range units {
		if !s.forward(t.Context(), unit, out) {
			t.Fatalf("the stage stopped early")
		}
	}
	return s
}

// TestAnAbsoluteEpochScaleTimestampRescalesWithoutOverflowing is ING-14's own
// trap, and it is the third instance of the one nanosToTicks and ticksToNanos
// already carry: the one-line ticks·to/from form overflows an int64 on an
// absolute timestamp, and until an inherited timeline landed every value that
// reached Rescale was a 33-bit transport-stream timestamp or a difference
// between two of them.
//
// A wall-clock-derived tfdt is what a conforming contribution encoder produces —
// the position on this anchor is tfdt / d, so the only tfdt that puts a channel
// at the live edge is one counted from the grid's own origin — and at 90 kHz
// that is ~1.6e14 ticks today. Anchor.Published rescales exactly that absolute
// value into the Configuration's timescale for the timeline to carry (HA-4), so
// a wrapped product here would put a negative anchor in the log rather than
// failing anywhere a test would see.
func TestAnAbsoluteEpochScaleTimestampRescalesWithoutOverflowing(t *testing.T) {
	t.Parallel()
	// 2026-09-16T12:00:00Z in 90 kHz ticks, which is what an encoder counting
	// from the epoch emits.
	const ticks = 1789646400 * 90000

	got := Rescale(ticks, MPEG2TSTimescale, VideoTimescale)
	if want := int64(1789646400) * VideoTimescale; got != want {
		t.Errorf("Rescale(%d, 90000, 240000) = %d, want %d", int64(ticks), got, want)
	}
	if got <= 0 {
		t.Errorf("the rescaled value is %d: the product wrapped", got)
	}

	// And the anchor's published form, which is the value the timeline carries.
	grid := inheritedGrid(t)
	anchor, err := InheritTimeline(grid, api.MediaUnit{
		TrackID: "v720", DTS: (ticks / 180000) * 180000, RandomAccess: true,
	}, MPEG2TSTimescale)
	if err != nil {
		t.Fatalf("InheritTimeline at epoch scale: %v", err)
	}
	published := anchor.Published(grid)
	if published.PTS <= 0 {
		t.Errorf("the published anchor pins %d ticks, which is not a time", published.PTS)
	}
	if want := Rescale(anchor.PTS, MPEG2TSTimescale, VideoTimescale); published.PTS != want {
		t.Errorf("the published anchor pins %d, want %d", published.PTS, want)
	}
}
