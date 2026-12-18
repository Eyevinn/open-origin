package slate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/sei"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The four grids GEN-6 names, as the numbers TIME-1's timescale turns them into.
//
// Two of them cannot use a two-second segment and that is not an oversight: at
// 30000/1001 a frame is 8008 units of the 240000 grid, 480000 is not a multiple
// of it, and cadence() refuses a Configuration whose segment does not hold a
// whole number of frames. 480480 is 2.002 s, which is the segment duration an
// NTSC channel actually runs, and it holds exactly 60 or 120 frames.
//
// The chosen positions are where each rate says something. 1798 at two seconds
// is 00:59:56 in the grid's epoch, so a 25 or 50 fps segment there crosses two
// whole-second boundaries and lands nowhere near zero — a timecode computed from
// the frame index alone, or from the segment index alone, would be visibly wrong
// rather than accidentally right. 30 at 2.002 s is the top of the first minute,
// which is where drop-frame counting first skips labels.
var timecodeGrids = map[string]struct {
	rate            api.Rational
	segmentDuration int64
	position        int64

	// counting and dropFrame are what the grid is expected to imply, asserted
	// rather than derived so that a change to the rounding rule fails here.
	counting  int
	dropFrame bool
}{
	"25":    {api.Rational{Num: 25, Den: 1}, 480000, 1798, 25, false},
	"50":    {api.Rational{Num: 50, Den: 1}, 480000, 1798, 50, false},
	"29.97": {api.Rational{Num: 30000, Den: 1001}, 480480, 30, 30, true},
	"59.94": {api.Rational{Num: 60000, Den: 1001}, 480480, 30, 60, true},
}

// timecodeTarget is hevcTarget at an arbitrary rate and segment duration, which
// the fixed 25 fps twin above it cannot express.
func timecodeTarget(sets api.ParamSets, rate api.Rational, segmentDuration int64) api.SlateTarget {
	return api.SlateTarget{
		Track:     "video",
		Timescale: 240000,
		Grid: api.GridConfig{
			SegmentDuration: segmentDuration,
			Timescale:       240000,
			FrameRate:       rate,
		},
		ParamSets: sets,
	}
}

// timeCodeOf reads the clock timestamp off a generated sample, and asserts on
// the way through everything about its carriage that GEN-6 promises: that the
// sample opens with the SEI rather than closing with it, that the NAL unit is a
// prefix SEI, and that the message is payload type 136.
//
// It parses with mp4ff rather than with hi265, deliberately. hi265 wrote these
// bytes, so a round trip through its own reader would prove only that it is
// self-consistent; mp4ff's sei package is a second implementation of ISO/IEC
// 23008-2 D.2.27 that has never seen the writer's intent. It is also the reader
// the rest of this repository already depends on.
func timeCodeOf(t *testing.T, sample []byte) sei.ClockTS {
	t.Helper()

	nalus := splitSample(t, sample)
	if len(nalus) < 2 {
		t.Fatalf("a generated sample carries %d NAL units, want the SEI and the slice", len(nalus))
	}
	if got := hevc.GetNaluType(nalus[0][0]); got != hevc.NALU_SEI_PREFIX {
		t.Fatalf("the sample opens with NAL unit type %s, want %s", got, hevc.NALU_SEI_PREFIX)
	}

	// The two-byte HEVC NAL unit header is not part of the SEI RBSP.
	messages, err := sei.ExtractSEIData(bytes.NewReader(nalus[0][2:]))
	if err != nil {
		t.Fatalf("reading the SEI messages: %v", err)
	}
	if len(messages) != 1 {
		t.Fatalf("the prefix SEI carries %d messages, want 1", len(messages))
	}
	if messages[0].Type() != sei.SEITimeCodeType {
		t.Fatalf("the SEI message is payload type %d, want %d (time_code)",
			messages[0].Type(), sei.SEITimeCodeType)
	}

	decoded, err := sei.DecodeTimeCodeSEI(&messages[0])
	if err != nil {
		t.Fatalf("decoding the Time Code SEI: %v", err)
	}
	message, is := decoded.(*sei.TimeCodeSEI)
	if !is {
		t.Fatalf("the decoded message is a %T, want a *sei.TimeCodeSEI", decoded)
	}
	if len(message.Clocks) != 1 {
		t.Fatalf("the Time Code SEI carries %d clock timestamps, want 1", len(message.Clocks))
	}
	return message.Clocks[0]
}

// formatTimeCode renders a clock timestamp the way SMPTE writes one, so that a
// golden line and a failure message read as a timecode rather than as eight
// numbers.
//
// The semicolon is keyed on counting_type, which is the stream-level statement
// that this clock drops labels — so every frame of a 30000/1001 span renders
// with one. That is not what ffmpeg does, and the difference is measured rather
// than assumed: ffmpeg keys the same notation on cnt_dropped_flag, so a probe
// shows the semicolon only on the nine frames in ten minutes where a label was
// actually skipped. timecode_ffmpeg_test.go asserts ffmpeg's rendering; this one
// is the SEI's own fields, which is what a golden should pin.
func formatTimeCode(clock sei.ClockTS) string {
	separator := ":"
	if clock.CountingType == 4 {
		separator = ";"
	}
	return fmt.Sprintf("%02d:%02d:%02d%s%02d",
		clock.Hours, clock.Minutes, clock.Seconds, separator, clock.NFrames)
}

// TestEveryGeneratedHEVCFrameCarriesItsGridPosition is GEN-6's whole claim, at
// the four rates the criterion names: a probe reading a filled span frame by
// frame finds a timecode on every picture, and every one of them says where on
// the grid that picture sits.
//
// Two segments rather than one, because the arithmetic that turns a grid
// position into a frame number is the part most likely to be wrong, and a span
// of one segment cannot tell `position × framesPerSegment` from `frameIndex`
// alone. The expected value is computed here from seconds — the criterion's own
// `FirstSegment × d + frameIndex / rate` — rather than from the frame count the
// implementation uses, so the two derivations have to agree.
func TestEveryGeneratedHEVCFrameCarriesItsGridPosition(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 176)

	for name, grid := range timecodeGrids {
		t.Run(name, func(t *testing.T) {
			target := timecodeTarget(sets, grid.rate, grid.segmentDuration)
			const segments = 2
			units, err := New(Options{}).Generate(target, api.SlateSpan{
				FirstSegment: grid.position, Segments: segments, Elapsed: time.Minute,
			})
			if err != nil {
				t.Fatalf("generating slate: %v", err)
			}

			perSegment := int64(len(units)) / segments
			for i, unit := range units {
				position := grid.position + int64(i)/perSegment
				frame := int64(i) % perSegment

				// The frame's number in the grid's epoch, taken the long way
				// round: the segment's start in frames plus the index within it,
				// where the segment's start comes from the *duration* of a
				// segment and the rate rather than from the frames-per-segment
				// the backend cached.
				perSecond := grid.rate.Num
				start := position * grid.segmentDuration * perSecond /
					(target.Grid.Timescale * grid.rate.Den)
				want := timecodeFor(timecodeClock{
					rate:             grid.counting,
					dropFrame:        grid.dropFrame,
					framesPerSegment: 1,
				}, start+frame, 0)

				got := timeCodeOf(t, unit.Payload)
				if got.Hours != want.Hours || got.Minutes != want.Minutes ||
					got.Seconds != want.Seconds || got.NFrames != want.Frames {
					t.Fatalf("unit %d (grid position %d, frame %d) reads %s, want %02d:%02d:%02d:%02d",
						i, position, frame, formatTimeCode(got),
						want.Hours, want.Minutes, want.Seconds, want.Frames)
				}
				if got.CntDroppedFlag != want.Dropped {
					t.Errorf("unit %d reads cnt_dropped_flag %v, want %v",
						i, got.CntDroppedFlag, want.Dropped)
				}

				// counting_type is a property of the grid and not of the frame,
				// so it is asserted on every one of them: a stream that changed
				// it midway would tell a decoder to display the same clock two
				// different ways.
				wantCounting := byte(1)
				if grid.dropFrame {
					wantCounting = 4
				}
				if got.CountingType != wantCounting {
					t.Errorf("unit %d reads counting_type %d, want %d",
						i, got.CountingType, wantCounting)
				}
				if !got.ClockTimeStampFlag || !got.FullTimeStampFlag {
					t.Errorf("unit %d reads clock_timestamp_flag %v, full_timestamp_flag %v, want both set",
						i, got.ClockTimeStampFlag, got.FullTimeStampFlag)
				}
			}
		})
	}
}

// TestTheTimeCodeSEIDoesNotMoveTheCachedSliceBytes is the criterion the whole
// design rests on, stated as an equality rather than as a benchmark.
//
// A timecode that varied the *coded picture* would be correct and would quietly
// undo the frame cache: an IDR costs hi265 tens of milliseconds, a filler span
// repeats one across every position it covers, and re-encoding per frame would
// make a sixty-second fill sixty seconds of work. So the assertion is byte
// equality between what the encoder produced once and the tail of every sample
// that carries it — at two grid positions whose timecodes are hours apart, which
// is what rules out a slice that happens to be stable only within a segment.
//
// It reaches inside the backend rather than going through Generate twice,
// because the two halves of the claim are "the encoder ran once" and "its bytes
// are in every sample unchanged", and only the cache itself can say the first.
func TestTheTimeCodeSEIDoesNotMoveTheCachedSliceBytes(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 176)
	target := timecodeTarget(sets, api.Rational{Num: 25, Den: 1}, 480000)

	backend, err := prepareHEVC(Options{}, target)
	if err != nil {
		t.Fatalf("preparing the HEVC backend: %v", err)
	}
	const elapsed = 90 * time.Second
	idr, pskip, err := backend.frames(elapsed)
	if err != nil {
		t.Fatalf("encoding the segment's frames: %v", err)
	}

	for _, position := range []int64{7, 1798} {
		units, err := backend.units(target, api.SlateSpan{
			FirstSegment: position, Segments: 1, Elapsed: elapsed,
		})
		if err != nil {
			t.Fatalf("generating grid position %d: %v", position, err)
		}
		for i, unit := range units {
			slice := idr
			if i > 0 {
				slice = pskip[i-1]
			}
			if !bytes.HasSuffix(unit.Payload, slice) {
				t.Fatalf("the sample at grid position %d frame %d does not end in the coded picture the encoder cached",
					position, i)
			}
			if prefix := len(unit.Payload) - len(slice); prefix != lengthPrefix+timeCodeNALUBytes {
				t.Errorf("grid position %d frame %d carries %d bytes in front of the slice, want %d",
					position, i, prefix, lengthPrefix+timeCodeNALUBytes)
			}
		}
	}

	// And the cache really is a cache: nothing above re-encoded, so the bytes
	// the backend still holds are the ones the first call produced.
	again, _, err := backend.frames(elapsed)
	if err != nil {
		t.Fatalf("re-reading the cached frames: %v", err)
	}
	if &again[0] != &idr[0] {
		t.Error("the IDR was re-encoded behind a span that only needed it prepended to")
	}
}

// timeCodeNALUBytes is what one Time Code SEI costs on the wire, without its
// length prefix: two bytes of HEVC NAL unit header, one payloadType, one
// payloadSize, six bytes of time_code payload and one rbsp_trailing_bits byte.
//
// It is a constant in a test and not in the package, because nothing in the
// package may depend on it — an escaped emulation-prevention byte would make a
// real NAL longer, and a writer that started emitting a time offset would too.
// It is here so that the cost GEN-6 states as "~12 bytes per frame" is a
// measurement this suite keeps making rather than an estimate in a task file.
const timeCodeNALUBytes = 11

// TestDropFrameSkipsLabelsAndNotFrames is TIME-3's fractional rates read through
// GEN-6, and it is the assertion most worth writing carefully, because a
// plausible drop-frame implementation and a correct one differ only here.
//
// Drop-frame counting does not drop frames. Every frame is coded, transmitted
// and displayed; what is skipped is two of the *labels* at the top of every
// minute except every tenth, which is what keeps a clock counting 30 labels a
// second honest against a stream running 30000/1001 of them. So the count of
// pictures across ten minutes is unchanged, the last label of the tenth minute
// is the one a wall clock agrees with, and the two frames after each skipped
// minute carry the labels :02 and :03 rather than :00 and :01.
func TestDropFrameSkipsLabelsAndNotFrames(t *testing.T) {
	for name, counting := range map[string]struct {
		rate    int
		dropped int64
	}{
		"29.97": {30, 2},
		"59.94": {60, 4},
	} {
		t.Run(name, func(t *testing.T) {
			clock := timecodeClock{rate: counting.rate, dropFrame: true, framesPerSegment: 1}
			perMinute := int64(counting.rate) * 60

			// Ten minutes of frames, one frame at a time. The whole claim is a
			// property of the walk rather than of any single reading: nine
			// minutes skip labels, the tenth does not, and no frame is ever
			// skipped — so the run covers 10 × perMinute − 9 × dropped *frames*
			// while the labels it carries span a full ten minutes.
			frames := perMinute*10 - 9*counting.dropped
			labelled, skips, drops := int64(-1), int64(0), 0
			for frame := int64(0); frame < frames; frame++ {
				at := timecodeFor(clock, frame, 0)
				label := (int64(at.Hours)*3600+int64(at.Minutes)*60+int64(at.Seconds))*
					int64(counting.rate) + int64(at.Frames)

				if labelled >= 0 && label <= labelled {
					t.Fatalf("frame %d is labelled %02d:%02d:%02d;%02d, which does not follow the frame before it",
						frame, at.Hours, at.Minutes, at.Seconds, at.Frames)
				}
				if labelled >= 0 {
					skips += label - labelled - 1
				}
				if at.Dropped {
					drops++
					if label-labelled-1 != counting.dropped {
						t.Errorf("frame %d says labels were dropped and %d were",
							frame, label-labelled-1)
					}
				}
				labelled = label
			}

			if want := 9 * counting.dropped; skips != want {
				t.Errorf("%d labels were skipped across ten minutes, want %d", skips, want)
			}
			if drops != 9 {
				t.Errorf("%d frames carry cnt_dropped_flag across ten minutes, want 9", drops)
			}

			// The tenth minute keeps its labels, which is the correction the
			// whole scheme exists for: the frame after the run above is exactly
			// 00:10:00:00, so the clock and the wall have not parted.
			tenth := timecodeFor(clock, frames, 0)
			if tenth.Minutes != 10 || tenth.Seconds != 0 || tenth.Frames != 0 || tenth.Dropped {
				t.Errorf("the top of the tenth minute reads %02d:%02d:%02d:%02d dropped=%v, want 00:10:00:00 dropped=false",
					tenth.Hours, tenth.Minutes, tenth.Seconds, tenth.Frames, tenth.Dropped)
			}
		})
	}

	// The rates that look like the NTSC family and are not. Dropping two labels
	// a minute corrects a 30/1.001 clock and corrects nothing else, so 24000/1001
	// counts straight through — a grid that dropped labels there would be a
	// timecode drifting the wrong way at 3.6 seconds a day.
	for _, rate := range []api.Rational{
		{Num: 24000, Den: 1001}, {Num: 48000, Den: 1001},
		{Num: 25, Den: 1}, {Num: 30, Den: 1}, {Num: 60, Den: 1},
	} {
		clock, err := newTimecodeClock(rate, 1)
		if err != nil {
			t.Fatalf("deriving the clock for %d/%d: %v", rate.Num, rate.Den, err)
		}
		if clock.dropFrame {
			t.Errorf("%d/%d counts drop-frame, and drop-frame is 30000/1001 and 60000/1001 only",
				rate.Num, rate.Den)
		}
	}
}

// TestTheCountingRateIsTheRoundedFrameRate pins the one conversion between
// TIME-3's exact rational rate and the integer the SEI counts labels in.
//
// It rounds rather than truncates, and the difference is the whole NTSC family:
// 30000/1001 counts thirty labels a second and drops two of them a minute, while
// a truncated 29 would be a clock that ran fast by a second every half minute
// and no amount of dropping would fix.
func TestTheCountingRateIsTheRoundedFrameRate(t *testing.T) {
	for _, want := range []struct {
		rate  api.Rational
		count int
	}{
		{api.Rational{Num: 24000, Den: 1001}, 24},
		{api.Rational{Num: 25, Den: 1}, 25},
		{api.Rational{Num: 30000, Den: 1001}, 30},
		{api.Rational{Num: 50, Den: 1}, 50},
		{api.Rational{Num: 60000, Den: 1001}, 60},
		{api.Rational{Num: 480, Den: 1}, 480},
	} {
		clock, err := newTimecodeClock(want.rate, 1)
		if err != nil {
			t.Fatalf("deriving the clock for %d/%d: %v", want.rate.Num, want.rate.Den, err)
		}
		if clock.rate != want.count {
			t.Errorf("%d/%d counts %d labels a second, want %d",
				want.rate.Num, want.rate.Den, clock.rate, want.count)
		}
	}
}

// TestAGridFasterThanNFramesCanStateIsRefused walks the bound GEN-6 states and
// nothing reaches: n_frames is nine bits, so a counting rate above 511 has frame
// labels the syntax cannot carry.
//
// 600 fps rather than 512, because the refusal has to be the timecode's and not
// cadence's: 512 does not divide TIME-1's 240000 timescale, so a Configuration
// at that rate is refused one step earlier for a different reason and would test
// nothing here. 480 does divide it and is under the bound, which is what makes
// the pair a boundary rather than a single case.
func TestAGridFasterThanNFramesCanStateIsRefused(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 176)

	if _, err := prepareHEVC(Options{}, timecodeTarget(sets, api.Rational{Num: 480, Den: 1}, 480000)); err != nil {
		t.Errorf("480 fps is inside the n_frames bound and was refused: %v", err)
	}

	_, err := prepareHEVC(Options{}, timecodeTarget(sets, api.Rational{Num: 600, Den: 1}, 480000))
	if !errors.Is(err, api.ErrUnsupportedCodec) {
		t.Fatalf("600 fps was answered with %v, want an api.ErrUnsupportedCodec", err)
	}
	if !strings.Contains(err.Error(), "n_frames") {
		t.Errorf("the refusal reads %q and does not name the field that cannot hold the label", err)
	}

	// And it is refused at the moment a track can still be reported unfillable,
	// which is the point of taking it here rather than at the first outage.
	if New(Options{}).Supports(timecodeTarget(sets, api.Rational{Num: 600, Den: 1}, 480000)) {
		t.Error("Supports said yes to a grid whose timecode cannot be written")
	}
}

// TestTheOverlayClockAndTheTimeCodeSEIAgree is GEN-6's last criterion, and the
// interesting part of it is where it can be asserted at all.
//
// A live HEVC stream reaches the grey degrade — hi265's pattern encoder codes
// 16-sample coding tree units and x265 writes 64 at every preset (#101) — and a
// degraded slate has no overlay to compare the SEI against. So the pairing is
// testable exactly on hi265-synthesised parameter sets, which is what GEN-5's
// cold start opens a Configuration on, and the second half of this test pins
// that limit rather than leaving it in prose: on a real encoder's sets there is
// no legend, and the SEI is then the *only* clock the picture carries — which is
// an argument for the SEI rather than against the test.
//
// The two clocks measure different things and agree here for a stated reason.
// The overlay counts how long the input has been gone; the SEI says where the
// frame sits in the grid's epoch. They are the same number when the outage began
// at the epoch, which is the span this test asks for, and they tick at the same
// rate always — so the agreement asserted below is the second of the two, taken
// at the frame where the offset between them is zero.
func TestTheOverlayClockAndTheTimeCodeSEIAgree(t *testing.T) {
	const (
		position = 1798
		// Grid position 1798 on a two-second grid is 3596 s into the epoch, so
		// an outage that began at the epoch has been running exactly that long
		// when the segment opens.
		elapsed = 3596 * time.Second
	)

	target := timecodeTarget(synthesisedHEVC(t, 1280, 720), api.Rational{Num: 25, Den: 1}, 480000)
	backend, err := prepareHEVC(Options{}, target)
	if err != nil {
		t.Fatalf("preparing the HEVC backend: %v", err)
	}
	if !backend.drawn {
		t.Fatal("hi265's own parameter sets drew no overlay, so there is no clock to agree with")
	}

	units, err := backend.units(target, api.SlateSpan{
		FirstSegment: position, Segments: 1, Elapsed: elapsed,
	})
	if err != nil {
		t.Fatalf("generating the span: %v", err)
	}

	overlay := backend.text(elapsed)
	burnt, cut := strings.CutPrefix(overlay, backend.label+backend.separator)
	if !cut {
		t.Fatalf("the overlay reads %q, which is not the label and a clock", overlay)
	}
	clock := timeCodeOf(t, units[0].Payload)
	if inband := fmt.Sprintf("%02d:%02d:%02d", clock.Hours, clock.Minutes, clock.Seconds); inband != burnt {
		t.Errorf("the picture reads %q and the Time Code SEI on the same frame reads %q",
			burnt, inband)
	}
	if clock.NFrames != 0 {
		t.Errorf("the segment's first frame is n_frames %d, want 0", clock.NFrames)
	}

	// The limit, asserted: a real encoder's sets have no overlay at all, so this
	// comparison exists only for the synthesised shape above.
	degraded, err := prepareHEVC(Options{}, hevcTarget(hevcRecords(t, x265VPS8, x265SPS8, x265PPS8)))
	if err != nil {
		t.Fatalf("preparing the degraded backend: %v", err)
	}
	if degraded.drawn {
		t.Error("a real encoder's parameter sets drew a legend, and #101 measured that they cannot")
	}
}

// TestTheTimeCodeSEIIsAPureFunctionOfTheGrid is ARC-3 for the timecode: a filler
// span is regenerated on read rather than archived, so the same target and the
// same span must produce the same SEI bytes next week and on another node
// (HA-4). A golden is the only form of that claim that survives a refactor.
//
// One golden per rate, and the whole of one segment in each, because the values
// that are easiest to get wrong are the ones inside a segment rather than at its
// edge: the second rollover, and — at the two NTSC rates — the minute where the
// labels are skipped. The SEI bytes are in the golden rather than only their
// digest, because eleven bytes are readable and a reviewer should be able to see
// counting_type change.
func TestTheTimeCodeSEIIsAPureFunctionOfTheGrid(t *testing.T) {
	sets := synthesisedHEVC(t, 320, 176)

	for name, grid := range timecodeGrids {
		t.Run(name, func(t *testing.T) {
			target := timecodeTarget(sets, grid.rate, grid.segmentDuration)
			units, err := New(Options{}).Generate(target, api.SlateSpan{
				FirstSegment: grid.position, Segments: 1, Elapsed: time.Minute,
			})
			if err != nil {
				t.Fatalf("generating slate: %v", err)
			}
			testgolden.Assert(t, "timecodes", renderTimecodes(t, grid.rate, grid.segmentDuration,
				grid.position, units))
		})
	}
}

// renderTimecodes describes a segment's timecodes the way a golden should read:
// the grid it was laid on, one line per frame, and a digest over the SEI bytes
// alone so that a change nobody looked at still fails.
func renderTimecodes(t *testing.T, rate api.Rational, segmentDuration, position int64,
	units []api.MediaUnit) []byte {

	t.Helper()

	var out strings.Builder
	whole := sha256.New()

	fmt.Fprintf(&out, "%d/%d fps, d=%d/240000, grid position %d, %d frames\n\n%5s  %-13s  %-5s  %-9s  %s\n",
		rate.Num, rate.Den, segmentDuration, position, len(units),
		"frame", "timecode", "drop", "counting", "sei")

	for i, unit := range units {
		nalu := splitSample(t, unit.Payload)[0]
		whole.Write(nalu)
		clock := timeCodeOf(t, unit.Payload)
		fmt.Fprintf(&out, "%5d  %-13s  %-5v  %-9d  %s\n",
			i, formatTimeCode(clock), clock.CntDroppedFlag, clock.CountingType,
			hex.EncodeToString(nalu))
	}

	fmt.Fprintf(&out, "\nsei sha256: %s\n", hex.EncodeToString(whole.Sum(nil)))
	return []byte(out.String())
}
