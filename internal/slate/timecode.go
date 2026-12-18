package slate

import (
	"encoding/binary"
	"fmt"

	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/hi265/pkg/timecode"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// maxNFrames is the largest value HEVC's n_frames field can carry: it is nine
// bits wide in the clock timestamp of ISO/IEC 23008-2 D.2.27, so a counting rate
// above 511 has frame labels the syntax cannot state. hi265 validates the field
// at exactly this bound and would refuse the SEI one frame into a fill; the
// refusal is taken here instead, when the Configuration opens, so that Supports
// answers it rather than the first outage.
//
// No broadcast grid comes near it — 512 fps is four times the fastest rate this
// packager's timescale was chosen for — and the bound is stated rather than
// assumed for that reason: an unstated limit that nothing reaches is a limit
// nobody discovers until something does.
const maxNFrames = 511

// dropFrameDenominator is the 1001 of the NTSC family. Drop-frame counting is
// defined only for the two rates below, so it is spelt as a denominator and two
// numerators rather than as "anything with a 1001 in it": 24000/1001 and
// 48000/1001 are equally fractional and are *not* drop-frame, because dropping
// two labels a minute corrects a 30/1.001 clock and corrects nothing else.
const dropFrameDenominator = 1001

// timecodeClock is the SMPTE clock one Configuration's grid implies: the
// integer rate its labels are counted at, whether those labels are dropped, and
// how many frames a segment of the grid holds.
//
// It exists as a value prepared once per Configuration rather than as arithmetic
// repeated per frame because every field of it is a property of the grid, and
// the grid is immutable for the life of a Configuration (TIME-1). Deriving the
// counting rate per frame would be the same answer sixty times a second, and —
// more to the point — the refusal above would then be discovered per frame
// rather than at the one moment a track can still be reported unfillable.
//
// It is not a clock in the sense the rest of this package uses the word. The
// overlay's clock() renders how long an input has been gone; this one renders
// where a frame sits on the grid, which is a position and not a duration.
// Nothing here reads time.Now, and nothing here can: both numbers arrive as
// arguments (AD-3).
type timecodeClock struct {
	// rate is the timecode counting rate — frames per timecode-second — which
	// is the *rounded* frame rate for the 1001-denominator families: 29.97
	// counts thirty labels a second and drops two of them a minute, which is
	// precisely what makes drop-frame counting necessary.
	rate int

	// dropFrame selects NTSC drop-frame counting: counting_type 4 rather than
	// 1, and cnt_dropped_flag set on the frames whose labels are skipped.
	dropFrame bool

	// framesPerSegment is how many frames a grid segment holds, which is what
	// turns a grid position into a frame number in the grid's epoch.
	framesPerSegment int64
}

// newTimecodeClock derives the counting a grid implies, or refuses the grid.
//
// The rounding is the interesting line. ISO/IEC 23008-2 D.3.27 counts n_frames
// in *timecode* seconds, not in wall-clock seconds, so a 30000/1001 grid counts
// thirty labels to the second and stays honest by dropping two of them a
// minute — which is why the rate handed to the library is the rounded 30 and
// never the 29.97 the grid actually runs at. Rounding to nearest rather than
// truncating is what makes 30000/1001 thirty and not twenty-nine.
func newTimecodeClock(rate api.Rational, framesPerSegment int64) (timecodeClock, error) {
	if rate.Num <= 0 || rate.Den <= 0 {
		// Unreachable through prepareHEVC, which takes cadence's refusal first.
		// It is here because this function is also the one a test and a future
		// second caller reach, and a zero denominator would divide by zero.
		return timecodeClock{}, fmt.Errorf("slate: the grid states no frame rate: %w",
			api.ErrUnsupportedCodec)
	}

	counting := int((rate.Num + rate.Den/2) / rate.Den)
	if counting > maxNFrames {
		return timecodeClock{}, fmt.Errorf(
			"slate: %d/%d fps counts %d frame labels a second, and n_frames states at most %d: %w",
			rate.Num, rate.Den, counting, maxNFrames, api.ErrUnsupportedCodec)
	}

	return timecodeClock{
		rate:      counting,
		dropFrame: rate.Den == dropFrameDenominator && (rate.Num == 30000 || rate.Num == 60000),

		framesPerSegment: framesPerSegment,
	}, nil
}

// timecodeFor derives the timecode of one generated frame: HH:MM:SS:FF at
// `FirstSegment × d + frameIndex / rate` in the grid's epoch, which is what
// GEN-6 asks a monitoring probe to be able to read off a filled picture.
//
// The criterion states that expression in seconds and this states it in frames,
// and the two are the same number because cadence() already refused every grid
// where they would not be: a segment holds a whole number of frames or the
// Configuration is unfillable, so `d × rate` is exactly framesPerSegment and the
// frame number in the epoch is exactly `position × framesPerSegment +
// frameIndex`. Counting in frames rather than in seconds is not a convenience —
// it is what keeps the arithmetic exact at 30000/1001, where the seconds are not
// representable and TIME-3 forbids the float that would hide it.
//
// The label arithmetic itself is hi265's, deliberately. Drop-frame counting is
// four lines of easily-plausible and easily-wrong code (labels are skipped, not
// frames; at the top of every minute *except every tenth*), the library ships it
// with the SEI builder that consumes it, and internal/slate/hi265floor_test.go
// pins the one worked example that separates a correct implementation from a
// convincing one.
//
// What this is not: a wall-clock time of day. The epoch is the grid's own
// origin — the Configuration's availabilityStartTime, which every Configuration
// sets to the Unix epoch (timing.Epoch) — so at a whole-number rate the label
// happens to read UTC, and a channel that started at 09:00 UTC reads about
// 09:00:00:00 on its first frame. At the ×1001 rates it does not, because the
// labels are counted at the rounded rate: drop-frame gains about 86 ms a day on
// UTC, which since 1970 puts it about half an hour ahead, and 24000/1001 loses
// about 86 s a day and is hours adrift. What the origin buys is that two nodes
// filling the same position agree without having to agree about a clock (HA-4).
// A probe that wants the time of day computes it from the position and the
// origin the manifest already states, not from these labels.
func timecodeFor(clock timecodeClock, position, frameIndex int64) h265.TimeCode {
	hours, minutes, seconds, frames, dropped := timecode.Components(
		position*clock.framesPerSegment+frameIndex, clock.rate, clock.dropFrame)

	return h265.TimeCode{
		Hours:   uint8(hours),
		Minutes: uint8(minutes),
		Seconds: uint8(seconds),
		Frames:  uint16(frames),

		// Dropped is cnt_dropped_flag: true on the frames where a label was
		// skipped, and only ever true when the counting drops labels at all.
		// It is per frame where DropFrame is per stream, which is the pair's
		// whole subtlety — a decoder reads counting_type to learn how to
		// display the clock and cnt_dropped_flag to learn that this particular
		// picture is where the discontinuity in the labels happened.
		Dropped:   dropped,
		DropFrame: clock.dropFrame,
	}
}

// timecodedSample is the frame as it goes on the wire: its Time Code SEI as a
// length-prefixed prefix-SEI NAL unit, followed by the coded slice.
//
// The slice arrives as bytes and leaves untouched, and that is the point of the
// whole design rather than an implementation detail. A filler span is one
// encode repeated across every position it covers — the IDR costs hi265 tens of
// milliseconds and the P-skips are cached for the life of the Configuration — so
// a timecode that had to be *inside* the slice would turn a sixty-second fill
// from one encode into fifteen hundred of them. HEVC allows the alternative
// because the Time Code SEI is a picture-level message carried in its own NAL
// unit (ISO/IEC 23008-2 D.2.27) with no parameter-set prerequisite, unlike
// H.264's pic_timing, which needs the SPS VUI to have promised it.
//
// The four-byte length is the one an hvcC with lengthSizeMinusOne=3 declares,
// which is what internal/packager writes for this track and what internal/demux
// writes for a live access unit — so a filled sample is framed exactly like an
// ingested one, SEI included, and the sink cannot tell them apart (AD-1).
//
// What this is not: a copy the caller may write into. The returned slice is
// fresh, but the bytes after the SEI were copied out of the cache and every
// other unit of the span holds the same coded picture, so the payload is
// read-only by api.SlateGenerator's contract like any other.
func timecodedSample(clock timecodeClock, position, frameIndex int64, slice []byte) ([]byte, error) {
	nalu, err := h265.BuildTimeCodeSEINALU(timecodeFor(clock, position, frameIndex))
	if err != nil {
		// Unreachable while newTimecodeClock holds the rate under maxNFrames,
		// which is the only field of a derived timecode that can be out of
		// range: hours, minutes and seconds come back from Components already
		// wrapped. It is still returned rather than dropped, because a silent
		// frame with no timecode on a monitoring wall is worse than a fill that
		// says why it stopped.
		return nil, fmt.Errorf("slate: the Time Code SEI for grid position %d frame %d: %w",
			position, frameIndex, err)
	}

	out := make([]byte, 0, lengthPrefix+len(nalu)+len(slice))
	out = binary.BigEndian.AppendUint32(out, uint32(len(nalu)))
	out = append(out, nalu...)
	return append(out, slice...), nil
}
