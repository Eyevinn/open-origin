package timing

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TIME-2 chose 240000 for one reason: every broadcast frame rate has an exact
// integer frame duration in it. That claim is either true for the whole rate table
// or the grid drifts, so the table is the test — and it is a golden rather than a
// list of assertions because the interesting output is a page of numbers a reader
// can check against the spec by eye.

// rateTable is the rates TIME-2 names: 24, 25, 30, 50 and 60, and each of them
// over 1001.
//
// It is the package's own broadcastRates and no longer a second copy of it: the
// rate fit names members of that set (grid.go's fitBroadcastRate), so the claim
// this golden checks — that every one of them has an exact frame duration in
// 240000 — has to be checked over the same list the fit reads, or a rate added
// to one and not the other is a rate the grid cannot express.
var rateTable = broadcastRates

func TestEveryBroadcastRateHasAnIntegerFrameDurationInTheGridTimescale(t *testing.T) {
	t.Parallel()
	var out strings.Builder
	out.WriteString("# TIME-2's claim, checked: every broadcast rate has an exact integer frame\n")
	out.WriteString("# duration in 240000. The remainder column is a different question — whether\n")
	out.WriteString("# the segment is a whole number of frames — and it is what PKG-6's alignment\n")
	out.WriteString("# check reads: non-zero means no IDR cadence can land on every boundary —\n")
	out.WriteString("# and, since dev-189, a grid NewGrid refuses to build at all. Every row with a\n")
	out.WriteString("# remainder below is a (rate, d) pair no channel can be configured on.\n")
	out.WriteString("#\n")
	out.WriteString("#      rate  segmentTicks  frameDuration  framesPerSegment  remainder  framesPerChunk\n")

	for _, segment := range []int64{2 * VideoTimescale, 2002 * VideoTimescale / 1000} {
		fmt.Fprintf(&out, "\n# d = %d ticks (%s)\n", segment,
			time.Duration(segment)*time.Second/time.Duration(VideoTimescale))

		for _, rate := range rateTable {
			// Assembled rather than constructed, because half these pairs are
			// ones NewGrid now refuses and the arithmetic they are refused for
			// is what this table prints. The constructor's verdict is asserted
			// against the remainder below, so the table cannot drift away from
			// the rule it illustrates.
			cfg := api.GridConfig{
				SegmentDuration:   segment,
				Timescale:         VideoTimescale,
				FrameRate:         rate,
				AvailabilityStart: Epoch(),
			}
			grid := Grid{cfg: cfg, chunk: 500 * time.Millisecond}

			frame, err := grid.frameDuration()
			if err != nil {
				t.Fatalf("%d/%d fps has no integer frame duration: %v", rate.Num, rate.Den, err)
			}
			frames, remainder, err := grid.framesPerSegment()
			if err != nil {
				t.Fatalf("%d/%d fps: %v", rate.Num, rate.Den, err)
			}

			fmt.Fprintf(&out, "%11s %13d %14d %17d %10d %15d\n",
				fmt.Sprintf("%d/%d", rate.Num, rate.Den),
				segment, frame, frames, remainder, grid.framesPerChunk())

			// The golden would still pass if every number were wrong together, so
			// the one relation that must hold is asserted directly.
			if frame*frames+remainder != segment {
				t.Errorf("%d/%d fps: %d frames of %d ticks plus %d is %d, not the segment's %d",
					rate.Num, rate.Den, frames, frame, remainder, frame*frames+remainder, segment)
			}

			// And the constructor's verdict is the remainder's, in both
			// directions (dev-189): every whole pair builds, no other pair does.
			_, buildErr := NewGrid(cfg, 500*time.Millisecond)
			switch {
			case remainder == 0 && buildErr != nil:
				t.Errorf("%d/%d fps holds %d whole frames in %d ticks and NewGrid refused it: %v",
					rate.Num, rate.Den, frames, segment, buildErr)
			case remainder != 0 && buildErr == nil:
				t.Errorf("%d/%d fps leaves %d ticks over in %d and NewGrid built a grid on it",
					rate.Num, rate.Den, remainder, segment)
			}
		}
	}

	testgolden.Assert(t, "rate-table", []byte(out.String()))
}

// TestAThousandAndOneRateNeedsATwoPointZeroZeroTwoSecondSegment is the practical
// consequence of the remainder column, stated once so a reader does not have to
// derive it: 29.97 fps against a 2 s grid can never put an IDR on every boundary,
// so since dev-189 there is no such grid to be had, and 2.002 s is the d there is.
func TestAThousandAndOneRateNeedsATwoPointZeroZeroTwoSecondSegment(t *testing.T) {
	t.Parallel()
	rate := api.Rational{Num: 30000, Den: 1001}

	_, err := NewGrid(api.GridConfig{
		SegmentDuration:   2 * VideoTimescale,
		Timescale:         VideoTimescale,
		FrameRate:         rate,
		AvailabilityStart: Epoch(),
	}, 500*time.Millisecond)
	if err == nil {
		t.Fatal("a 2 s grid at 29.97 fps was built; 59.94 frames is not a number of frames, and no " +
			"encoder cadence divides it, so there is no Configuration this grid could carry (dev-189)")
	}
	// A refusal that does not say what to type instead leaves the operator to
	// derive 2.002 s from 8008 and 480000, which is the derivation dev-189 exists to
	// spare them.
	for _, wanted := range []string{"2.002s", "60 whole frames"} {
		if !strings.Contains(err.Error(), wanted) {
			t.Errorf("the refusal does not name %q, so it states a fault without its remedy: %v",
				wanted, err)
		}
	}

	twoPointZeroZeroTwo := mustGridWith(t, 2002*VideoTimescale/1000, rate)
	frames, remainder, err := twoPointZeroZeroTwo.framesPerSegment()
	if err != nil {
		t.Fatalf("a 2.002 s grid at 29.97 fps: %v", err)
	}
	if remainder != 0 || frames != 60 {
		t.Errorf("29.97 fps against 2.002 s is %d frames with %d ticks over, want 60 and 0",
			frames, remainder)
	}
}

// TestNewGridRefusesEveryPairThatHoldsNoWholeFrame is dev-189 over the family dev-179
// measured rather than over the case that found it.
//
// The reversal it pins: NewGrid used to build any of these and leave the fault to
// be discovered later, on the argument that an IDR cadence is a fact about the
// stream. It is not a fact any stream can supply here — an IDR is a frame, so
// every cadence is a whole number of frame durations and a d that is not one
// admits none (TestAGridThatHoldsNoWholeFrameCanHoldNoGOPCadenceEither walks
// 1800 of them). So the constructor's verdict must be exactly the arithmetic's,
// over every pair and not just the 1001-rates that made the case.
//
// Three shapes are in the table below and all three are refused: every 1001-rate
// against every whole-second d, every whole rate against a 1.001-family d — 25 fps
// on "2.002s" is as impossible as 29.97 on "2s" — and the ordinary misfits, 25 fps
// against "1.5s" and "2.5s".
//
// And each refusal has to be actionable, which is the second half: the duration it
// offers is parsed back out of the sentence and has to build a grid at that rate.
// Advice that fails the check it is advice about is worse than no advice.
func TestNewGridRefusesEveryPairThatHoldsNoWholeFrame(t *testing.T) {
	t.Parallel()
	// The golden's durations plus 1.5 s, which is the misfit that is neither a
	// 1001-rate nor a 1.001-family d and so is the third shape's only witness,
	// and 2.1 s, whose next whole-frame d at 30000/1001 is 63 frames and no
	// whole number of audio ticks (dev-971).
	durations := append(append([]time.Duration{}, segmentDurationTable...),
		1500*time.Millisecond, 2100*time.Millisecond)

	refused := 0
	for _, rate := range broadcastRates {
		for _, d := range durations {
			cfg := api.GridConfig{
				SegmentDuration:   TicksIn(d, VideoTimescale),
				Timescale:         VideoTimescale,
				FrameRate:         rate,
				AvailabilityStart: Epoch(),
			}
			whole := SegmentHoldsWholeFrames(cfg) == nil

			_, err := NewGrid(cfg, 500*time.Millisecond)
			if whole {
				if err != nil {
					t.Errorf("%s fps on %s holds whole frames and NewGrid refused it: %v",
						renderRate(rate), d, err)
				}
				continue
			}
			if err == nil {
				t.Errorf("%s fps on %s is not a whole number of frames and NewGrid built it",
					renderRate(rate), d)
				continue
			}
			refused++

			// The duration the refusal offers, read out of the sentence the
			// operator reads and not recomputed — a recomputed one would agree
			// with the code by construction.
			_, advice, cut := strings.Cut(err.Error(), "use ")
			if !cut {
				t.Errorf("%s fps on %s: the refusal offers no segmentDuration: %v",
					renderRate(rate), d, err)
				continue
			}
			offered, parseErr := time.ParseDuration(strings.Split(advice, ",")[0])
			if parseErr != nil {
				t.Errorf("%s fps on %s: the refusal offers %q, which is not a duration an operator "+
					"could type", renderRate(rate), d, advice)
				continue
			}
			cfg.SegmentDuration = TicksIn(offered, VideoTimescale)
			grid, offerErr := NewGrid(cfg, 500*time.Millisecond)
			if offerErr != nil {
				t.Errorf("%s fps on %s: the refusal offers %s, which NewGrid refuses too: %v",
					renderRate(rate), d, offered, offerErr)
				continue
			}
			// NewGrid does not know whether the channel carries audio, and an
			// audio track restates the grid at AudioTimescale (dev-971): an offer
			// the audio restatement refuses is advice that fails at the next step.
			if _, audioErr := grid.Track(AudioTimescale); audioErr != nil {
				t.Errorf("%s fps on %s: the refusal offers %s, which an audio track refuses: %v",
					renderRate(rate), d, offered, audioErr)
			}
		}
	}

	// The family is most of the table, and a rule that had quietly stopped
	// refusing would otherwise pass every assertion above by refusing nothing.
	// 43 is the golden's durations and 1.5 s; 2.1 s adds the five rates it misfits.
	if want := 48; refused != want {
		t.Errorf("NewGrid refused %d of the %d pairs, want %d; the family dev-179 measured has not "+
			"changed, so a different count is this rule firing differently",
			refused, len(broadcastRates)*len(durations), want)
	}
}

// TestARateThatDoesNotDivideTheTimescaleIsRefused: the grid does not round. A rate
// whose frame duration is fractional in 240000 is one the grid cannot express, and
// approximating it is what accumulates into a frame of drift every half hour.
func TestARateThatDoesNotDivideTheTimescaleIsRefused(t *testing.T) {
	t.Parallel()
	_, err := NewGrid(api.GridConfig{
		SegmentDuration:   2 * VideoTimescale,
		Timescale:         VideoTimescale,
		FrameRate:         api.Rational{Num: 7, Den: 3},
		AvailabilityStart: Epoch(),
	}, 500*time.Millisecond)
	if err == nil {
		t.Fatal("7/3 fps was accepted, so some frame duration was rounded")
	}
	if !strings.Contains(err.Error(), "240000") {
		t.Errorf("the error does not name the timescale that cannot express the rate: %v", err)
	}
}

// TestASegmentShorterThanAFrameIsRefused: a grid whose segment cannot hold one
// frame is not a grid, and it is the one segment-versus-frame relation this package
// does refuse — the rest is the alignment check's business.
func TestASegmentShorterThanAFrameIsRefused(t *testing.T) {
	t.Parallel()
	// 25 fps is 9600 ticks a frame.
	_, err := NewGrid(api.GridConfig{
		SegmentDuration:   9599,
		Timescale:         VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: Epoch(),
	}, 500*time.Millisecond)
	if err == nil {
		t.Fatal("a segment shorter than one frame was accepted")
	}
}

// TestTrackSegmentDurationIsExactOrItIsAnError is the function both the packager and
// the manifest go through, so its exactness is the thing that keeps a segment's tfdt
// and its declared @duration from disagreeing.
//
// The rejection case is the one that matters and it is not contrived: a 29.97 fps
// grid has d = 480480 ticks, and 44.1 kHz audio under it is 88288.2 ticks a segment.
// Rounding that would give a manifest a segment duration the media does not have, and
// the drift would only surface in a conformance run.
func TestTrackSegmentDurationIsExactOrItIsAnError(t *testing.T) {
	t.Parallel()
	twoSeconds := api.GridConfig{
		SegmentDuration:   2 * VideoTimescale,
		Timescale:         VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: Epoch(),
	}
	// The 29.97 fps grid: 2.002 s, which is 60 frames at 30000/1001.
	twoPointZeroZeroTwo := twoSeconds
	twoPointZeroZeroTwo.SegmentDuration = 2002 * VideoTimescale / 1000
	twoPointZeroZeroTwo.FrameRate = api.Rational{Num: 30000, Den: 1001}

	exact := []struct {
		grid      api.GridConfig
		timescale int64
		want      int64
	}{
		// The grid's own timescale is the identity case, and it is the video track's.
		{grid: twoSeconds, timescale: VideoTimescale, want: 2 * VideoTimescale},
		{grid: twoSeconds, timescale: AudioTimescale, want: 96000},
		// 44.1 kHz is exact at a two-second segment: 88200 ticks.
		{grid: twoSeconds, timescale: 44100, want: 88200},
		{grid: twoSeconds, timescale: 90000, want: 180000},
		{grid: twoPointZeroZeroTwo, timescale: VideoTimescale, want: 480480},
		{grid: twoPointZeroZeroTwo, timescale: AudioTimescale, want: 96096},
	}
	for _, c := range exact {
		got, err := TrackSegmentDuration(c.grid, c.timescale)
		if err != nil {
			t.Errorf("a segment of %d ticks at %d, restated at %d: %v",
				c.grid.SegmentDuration, c.grid.Timescale, c.timescale, err)
			continue
		}
		if got != c.want {
			t.Errorf("a segment of %d ticks at %d is %d ticks at %d, want %d",
				c.grid.SegmentDuration, c.grid.Timescale, got, c.timescale, c.want)
		}
	}

	// 480480 * 44100 / 240000 is 88288.2, so there is no whole number of 44.1 kHz
	// ticks in a 2.002 s segment.
	if _, err := TrackSegmentDuration(twoPointZeroZeroTwo, 44100); err == nil {
		t.Error("a 44.1 kHz track under a 2.002 s grid was accepted; 88288.2 ticks is not a segment")
	}

	for _, timescale := range []int64{0, -48000} {
		if _, err := TrackSegmentDuration(twoSeconds, timescale); err == nil {
			t.Errorf("a timescale of %d was accepted", timescale)
		}
	}
}

// TestSegmentNumbersAreFloorDivisionEvenBeforeTheGridOrigin: Go's / truncates
// towards zero, which would put the tick before the origin into segment 0 beside
// the tick after it. Two segments sharing a number is two sets of bytes sharing a
// storage key.
func TestSegmentNumbersAreFloorDivisionEvenBeforeTheGridOrigin(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t, 25, 1)

	cases := map[int64]int64{
		0:       0,
		1:       0,
		479999:  0,
		480000:  1,
		959999:  1,
		-1:      -1,
		-480000: -1,
		-480001: -2,
	}
	for tick, want := range cases {
		if got := grid.Segment(tick); got != want {
			t.Errorf("Segment(%d) = %d, want %d", tick, got, want)
		}
	}
}

// TestPresentationStartIsTheSegmentsGridStart is TIME-3's tfdt value: d·N, not a
// running decode-time sum.
func TestPresentationStartIsTheSegmentsGridStart(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t, 25, 1)

	for _, seg := range []int64{0, 1, 42, 883_612_800} {
		if got, want := grid.PresentationStart(seg), 480000*seg; got != want {
			t.Errorf("PresentationStart(%d) = %d, want %d", seg, got, want)
		}
	}
}

// TestAudioKeepsItsOwnTimescale is TIME-2's other half: the same wall-clock
// boundaries, counted in the units the track's samples are measured in.
func TestAudioKeepsItsOwnTimescale(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t, 25, 1)

	audio, err := grid.Track(AudioTimescale)
	if err != nil {
		t.Fatalf("the audio track's grid: %v", err)
	}
	if got, want := audio.SegmentDuration, int64(96000); got != want {
		t.Errorf("a 2 s segment at 48000 is %d ticks, want %d", got, want)
	}

	// TIME-4: audio segment N starts at the first audio frame at or after the video
	// segment start. Assigning by floor is what implements that, and the
	// consequence is the documented per-segment duration variance — 96000/1024 is
	// 93.75 AAC frames, so segments hold 93 or 94.
	const aacFrame = 1024
	counts := map[int64]int{}
	for frame := int64(0); frame < 400; frame++ {
		counts[audio.Segment(frame*aacFrame)]++
	}
	for seg, count := range counts {
		if seg == audio.Segment(399*aacFrame) {
			// The last segment is only partly covered by the loop.
			continue
		}
		if count != 93 && count != 94 {
			t.Errorf("audio segment %d holds %d frames, want 93 or 94", seg, count)
		}
	}
}

// TestAGridPositionSurvivesTheRoundTripThroughAnInstant: the arrival snap converts
// a wall-clock instant into grid ticks and back, and the naive one-line form of
// that conversion overflows an int64 for any instant within decades of now.
func TestAGridPositionSurvivesTheRoundTripThroughAnInstant(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t, 25, 1)

	for _, instant := range []time.Time{
		Epoch(),
		time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC),
		time.Date(2099, time.December, 31, 23, 59, 59, 0, time.UTC),
	} {
		ticks := grid.TicksSince(instant, VideoTimescale)
		if got := grid.InstantOf(ticks, VideoTimescale); !got.Equal(instant) {
			t.Errorf("%s converted to %d ticks and back to %s", instant, ticks, got)
		}

		// The identity CONTEXT.md fixes: the wall-clock instant and the segment
		// number are the same number.
		if got, want := grid.Segment(ticks), instant.Unix()/2; got != want {
			t.Errorf("%s is segment %d, want %d (its Unix second over d)", instant, got, want)
		}

		// The package-level pair the manifest renderers share: an instant's
		// segment must cover it, and the segment's own start must map back to
		// the same segment, exactly. A DASH Period@start and an HLS
		// EXT-X-PROGRAM-DATE-TIME are InstantOfSegment's answer, and a client
		// does SegmentAt's arithmetic against it — a residue between the two
		// would put a manifest's stated instant in the neighbouring segment.
		seg := SegmentAt(grid.Config(), instant)
		start := InstantOfSegment(grid.Config(), seg)
		if start.After(instant) || !instant.Before(InstantOfSegment(grid.Config(), seg+1)) {
			t.Errorf("%s landed in segment %d, but that segment covers [%s, %s)",
				instant, seg, start, InstantOfSegment(grid.Config(), seg+1))
		}
		if got := SegmentAt(grid.Config(), start); got != seg {
			t.Errorf("segment %d begins at %s, which maps back to segment %d", seg, start, got)
		}
	}
}

// TestGridConfigConversionsUseFloorDivisionAtEveryBoundary holds the package-level
// conversion seam to the same negative-infinity rule as Grid.Segment. The origin
// is deliberately not the epoch: renderers receive the origin from GridConfig and
// must not accidentally derive a position from Unix time itself.
func TestGridConfigConversionsUseFloorDivisionAtEveryBoundary(t *testing.T) {
	t.Parallel()
	origin := time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)
	grid := api.GridConfig{
		SegmentDuration:   2 * VideoTimescale,
		Timescale:         VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: origin,
	}

	for _, c := range []struct {
		name string
		at   time.Time
		want int64
	}{
		{name: "one nanosecond before the origin", at: origin.Add(-time.Nanosecond), want: -1},
		{name: "at the origin", at: origin, want: 0},
		{name: "one nanosecond before the next segment", at: origin.Add(2*time.Second - time.Nanosecond), want: 0},
		{name: "at the next segment", at: origin.Add(2 * time.Second), want: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := SegmentAt(grid, c.at); got != c.want {
				t.Errorf("SegmentAt(%s) = %d, want %d", c.at, got, c.want)
			}
		})
	}

	for _, seg := range []int64{-2, -1, 0, 1, 2, 883_612_800} {
		want := origin.Add(time.Duration(seg) * 2 * time.Second)
		if got := InstantOfSegment(grid, seg); !got.Equal(want) {
			t.Errorf("InstantOfSegment(%d) = %s, want %s", seg, got, want)
		}
		if got := SegmentAt(grid, InstantOfSegment(grid, seg)); got != seg {
			t.Errorf("segment %d maps back to segment %d", seg, got)
		}
	}
}

// TestTheRateIsReadOffTheBitstreamExactly: 30000/1001 is not representable in
// binary floating point, and it is also not in any table this code carries — it
// falls out of reducing the observed step.
func TestTheRateIsReadOffTheBitstreamExactly(t *testing.T) {
	t.Parallel()
	cases := map[int64]api.Rational{
		3600: {Num: 25, Den: 1},
		3750: {Num: 24, Den: 1},
		3003: {Num: 30000, Den: 1001},
		3754: {Num: 45000, Den: 1877}, // a rate nobody broadcasts, reduced exactly anyway
		1800: {Num: 50, Den: 1},
		1500: {Num: 60, Den: 1},
		1501: {Num: 90000, Den: 1501},
	}
	for step, want := range cases {
		got, err := RateFromStep(MPEG2TSTimescale, step)
		if err != nil {
			t.Fatalf("RateFromStep(90000, %d): %v", step, err)
		}
		if got != want {
			t.Errorf("a step of %d ticks is %d/%d, want %d/%d", step, got.Num, got.Den, want.Num, want.Den)
		}
	}
}

// TestFramesPerChunkIsAFrameCountAndNotWallTime: a chunk target that is not a
// whole number of frames floors, so two nodes cut the same chunks (HA-4). 500 ms at
// 25 fps is 12.5 frames, and 12 is the answer on every node.
func TestFramesPerChunkIsAFrameCountAndNotWallTime(t *testing.T) {
	t.Parallel()
	// Each case carries the d its rate holds whole frames of, because since dev-189
	// there is no grid at the other pairing to ask this of — 29.97 fps lives on
	// 2.002 s. The answer does not depend on d either way: a chunk is a frame
	// count, and a frame is the rate's.
	cases := []struct {
		rate    api.Rational
		segment int64
		chunk   time.Duration
		want    int64
	}{
		{rate: api.Rational{Num: 25, Den: 1}, segment: 2 * VideoTimescale,
			chunk: 500 * time.Millisecond, want: 12},
		{rate: api.Rational{Num: 25, Den: 1}, segment: 2 * VideoTimescale,
			chunk: 480 * time.Millisecond, want: 12},
		{rate: api.Rational{Num: 50, Den: 1}, segment: 2 * VideoTimescale,
			chunk: 500 * time.Millisecond, want: 25},
		{rate: api.Rational{Num: 30000, Den: 1001}, segment: 2002 * VideoTimescale / 1000,
			chunk: 500 * time.Millisecond, want: 14},
		// Never zero: a chunk shorter than a frame is one frame, because an empty
		// chunk is not a chunk.
		{rate: api.Rational{Num: 25, Den: 1}, segment: 2 * VideoTimescale,
			chunk: time.Millisecond, want: 1},
	}
	for _, c := range cases {
		grid, err := NewGrid(api.GridConfig{
			SegmentDuration:   c.segment,
			Timescale:         VideoTimescale,
			FrameRate:         c.rate,
			AvailabilityStart: Epoch(),
		}, c.chunk)
		if err != nil {
			t.Fatalf("a grid at %d/%d fps with a %v chunk: %v", c.rate.Num, c.rate.Den, c.chunk, err)
		}
		if got := grid.framesPerChunk(); got != c.want {
			t.Errorf("%v at %d/%d fps is %d frames, want %d", c.chunk, c.rate.Num, c.rate.Den, got, c.want)
		}
	}
}

func mustGrid(t *testing.T, num, den int64) Grid {
	t.Helper()
	return mustGridWith(t, 2*VideoTimescale, api.Rational{Num: num, Den: den})
}

// unbuildableGridWith is the Grid value NewGrid refuses to return (dev-189),
// assembled from its fields for the tests whose subject is *why* it is refused —
// the arithmetic on such a grid still has to be computable to be argued about.
//
// It asserts the refusal itself, so it cannot become a way of quietly keeping a
// grid the constructor has started accepting again.
func unbuildableGridWith(t *testing.T, segment int64, rate api.Rational) Grid {
	t.Helper()
	cfg := api.GridConfig{
		SegmentDuration:   segment,
		Timescale:         VideoTimescale,
		FrameRate:         rate,
		AvailabilityStart: Epoch(),
	}
	if _, err := NewGrid(cfg, 500*time.Millisecond); err == nil {
		t.Fatalf("NewGrid built a grid of %d ticks at %d/%d fps; this helper is for the grids it "+
			"refuses, and a grid it accepts should be built with mustGridWith",
			segment, rate.Num, rate.Den)
	}
	return Grid{cfg: cfg, chunk: 500 * time.Millisecond}
}

func mustGridWith(t *testing.T, segment int64, rate api.Rational) Grid {
	t.Helper()
	grid, err := NewGrid(api.GridConfig{
		SegmentDuration:   segment,
		Timescale:         VideoTimescale,
		FrameRate:         rate,
		AvailabilityStart: Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("a grid of %d ticks at %d/%d fps: %v", segment, rate.Num, rate.Den, err)
	}
	return grid
}

// TestASegmentDurationThatPutsAPositionOffAWholeNanosecondIsRefused is dev-1239. A
// tick is 12500/3 ns, so a position whose start N·d is no multiple of three ticks
// begins at an instant time.Time cannot hold; InstantOfSegment floors it and
// SegmentAt floors it again, and position 1 of 50 frames at 24 fps (2.083334 s
// typed, 500000 ticks) reads back as position 0. An arrival anchor is such an
// instant, so every IDR lands one tick before its boundary and the channel fails
// with a misalignment its encoder did not cause. NewGrid refuses that d, offering
// the nearest writable one as its whole-frames refusal does, and accepts every d
// an operator types exactly.
func TestASegmentDurationThatPutsAPositionOffAWholeNanosecondIsRefused(t *testing.T) {
	t.Parallel()
	grid := func(num, den, ticks int64) api.GridConfig {
		return api.GridConfig{
			SegmentDuration:   ticks,
			Timescale:         VideoTimescale,
			FrameRate:         api.Rational{Num: num, Den: den},
			AvailabilityStart: Epoch(),
		}
	}
	if got := SegmentAt(grid(24, 1, 500000), InstantOfSegment(grid(24, 1, 500000), 1)); got != 0 {
		t.Fatalf("position 1 of a 500000-tick grid reads back as %d: the case this refusal is for has moved", got)
	}
	for _, each := range []struct {
		name  string
		cfg   api.GridConfig
		offer string // "" when the grid is accepted
	}{
		{"2.083334s at 24 fps", grid(24, 1, 500000), "use 2.125s"},
		{"1.666667s at 30 fps", grid(30, 1, 400000), "use 1.7s"},
		{"3.461792s at 24000/1001", grid(24000, 1001, 830830), "use 3.5035s"},
		{"2s at 25 fps", grid(25, 1, 2*VideoTimescale), ""},
		{"2s at 24 fps", grid(24, 1, 2*VideoTimescale), ""},
		{"2.002s at 30000/1001", grid(30000, 1001, 480480), ""},
		{"1.05s at 60 fps", grid(60, 1, 252000), ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			_, err := NewGrid(each.cfg, time.Second)
			if each.offer == "" {
				if err != nil {
					t.Fatalf("an exactly typed d was refused: %v", err)
				}
				for seg := int64(860398848); seg < 860398851; seg++ {
					if got := SegmentAt(each.cfg, InstantOfSegment(each.cfg, seg)); got != seg {
						t.Errorf("position %d reads back as %d", seg, got)
					}
				}
				return
			}
			if !errors.Is(err, ErrSegmentMisfit) {
				t.Fatalf("NewGrid: %v, want ErrSegmentMisfit", err)
			}
			if !strings.Contains(err.Error(), "nanoseconds") || !strings.HasSuffix(err.Error(), each.offer) {
				t.Errorf("the refusal does not say why or does not end %q: %v", each.offer, err)
			}
		})
	}
}

// TestPositionPastEndsAnOffGridToOnThePositionHoldingIt is ADR-0016's rule on the
// one function the HLS and DASH documents and the served bytes share: an on-grid To
// ends on the position it begins, an off-grid To on the next one, and a To before
// the grid's origin on position 0 or the position it begins.
func TestPositionPastEndsAnOffGridToOnThePositionHoldingIt(t *testing.T) {
	origin := time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)
	grid := api.GridConfig{
		SegmentDuration:   2 * VideoTimescale,
		Timescale:         VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: origin,
	}
	for _, c := range []struct {
		name string
		to   time.Time
		want int64
	}{
		{"on the grid", origin.Add(10 * time.Second), 5},
		{"one nanosecond past a position", origin.Add(10*time.Second + time.Nanosecond), 6},
		{"one nanosecond before a position", origin.Add(10*time.Second - time.Nanosecond), 5},
		{"the origin", origin, 0},
		{"one nanosecond past the origin", origin.Add(time.Nanosecond), 1},
		{"one nanosecond before the origin", origin.Add(-time.Nanosecond), 0},
		{"on the grid before the origin", origin.Add(-4 * time.Second), -2},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := PositionPast(grid, c.to); got != c.want {
				t.Errorf("PositionPast(%s) = %d, want %d", c.to.Sub(origin), got, c.want)
			}
		})
	}
}
