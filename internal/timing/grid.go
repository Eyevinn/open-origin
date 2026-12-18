package timing

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The grid is arithmetic, not state. Everything in this file is a pure function
// of a Configuration's api.GridConfig, which is why two nodes that adopted the
// same Timing lock compute the same segment numbers with nothing to synchronize
// (HA-4).
//
// Every division here is integer division on int64. There is no float anywhere,
// and that is the point: 30000/1001 is not representable in binary floating
// point, so a grid computed from a rounded 29.97 drifts by a frame roughly every
// half hour and two nodes rounding differently produce different bytes (TIME-3).
// A frame rate travels as an api.Rational and a frame duration is derived from
// it exactly or the grid refuses to be built.

// VideoTimescale is TIME-2's number: 240000 units per second, chosen so that
// every broadcast frame rate — 24, 25, 30, 50, 60 and each of them over 1001 —
// has an exact integer frame duration.
const VideoTimescale int64 = 240000

// AudioTimescale is the timescale an AAC track keeps (TIME-2). Audio does not
// move onto the video grid's timescale: one AAC frame is 1024 samples at 48000,
// and rewriting that into 240000 buys nothing while making the sample durations
// inexact.
const AudioTimescale int64 = 48000

// Epoch is the grid's origin: the Unix epoch. CONTEXT.md's identity — "wall-clock
// time, segment number, storage key and group ID are the same number" — is only
// true if the grid counts from a fixed instant that no Configuration, re-anchor
// or restart can move, and the epoch is the one instant every node already
// agrees on. It is therefore what a Configuration publishes as DASH's
// availabilityStartTime (TIME-1).
func Epoch() time.Time { return time.Unix(0, 0).UTC() }

// Grid is one Configuration's wall-clock grid.
//
// It is a value: constructed from the Configuration's grid parameters and the
// channel's chunk target, copied freely, and never mutated. A grid that could be
// adjusted after a Configuration opened would be a grid that bends to the GOP,
// which TIME-1 forbids outright.
type Grid struct {
	cfg   api.GridConfig
	chunk time.Duration
}

// NewGrid builds the grid a Configuration defines.
//
// It fails rather than rounding: a frame rate whose duration is not an integer
// number of timescale units is a rate the grid cannot express, and approximating
// it is what accumulates into a frame of drift every half hour.
//
// It requires that a segment be a whole number of frames, and that is a reversal
// (#189) of the line that stood here until it: "it does not require that a
// segment be a whole number of frames, and that is a deliberate line". The line
// is quoted rather than deleted because the premise it was written against is
// what changed, and a reversal that leaves no trace of itself is re-litigated by
// the next reader.
//
// The old premise. At 30000/1001 fps a two-second segment is 59.94 frames, so
// refusing it looked like refusing the rate most of North American broadcast
// runs at — while the property that actually matters, the encoder's IDR cadence
// landing on grid boundaries, is a fact about the stream and not about the grid
// (PKG-6). Leave the grid arithmetic alone, check the cadence later, and tell the
// operator which two numbers disagree when it arrives.
//
// What #179 measured. An IDR is a frame, so every encoder cadence is a whole
// number of frame durations, and d % gop == 0 therefore implies d % frame == 0:
// a segment that is not a whole number of frames admits no cadence at all, at any
// GOP length, from any encoder — 1800 of them refused in
// TestAGridThatHoldsNoWholeFrameCanHoldNoGOPCadenceEither. So the later check can
// only ever refuse, no stream rescues such a grid, and the filler that had no
// frame positions to land on (GEN-7) was the visible symptom of a grid the
// programme itself could not have been packaged on. What the old line kept
// configurable was therefore not a 1001-rate channel but a channel that could
// carry nothing: 2.002 s is the d that makes 30000/1001 whole, and the refusal
// names it rather than leaving the operator to derive it.
//
// The grid stays what TIME-1 says it is — immutable arithmetic that never bends
// to the GOP. It is the arrival of a d no GOP could ever have divided that is
// refused, before any Configuration is built on it.
//
// The refusal is SegmentHoldsWholeFrames and not a second reading of the same
// remainder, so the sentence an operator meets here, at config load and in the
// generator is one string from one derivation.
//
// Its offer is whole at AudioTimescale as well (#971). A grid does not say
// whether its channel carries audio, and an audio track restates it at 48000
// (Track), so an offer whole in frames alone — 2.1021 s at 30000/1001, 63
// frames — would be refused by the next check it met. A video-only channel is
// offered the coarser d too, which is still one it can run; the loader, which
// knows the tracks, offers the finer one there (config's checkGrid).
func NewGrid(cfg api.GridConfig, chunk time.Duration) (Grid, error) {
	switch {
	case cfg.Timescale <= 0:
		return Grid{}, fmt.Errorf("timing: a grid needs a positive timescale, got %d", cfg.Timescale)
	case cfg.SegmentDuration <= 0:
		return Grid{}, fmt.Errorf("timing: a grid needs a positive segment duration, got %d", cfg.SegmentDuration)
	case cfg.FrameRate.Num <= 0 || cfg.FrameRate.Den <= 0:
		return Grid{}, fmt.Errorf("timing: a grid needs a positive frame rate, got %d/%d",
			cfg.FrameRate.Num, cfg.FrameRate.Den)
	case chunk <= 0:
		return Grid{}, fmt.Errorf("timing: a grid needs a positive chunk duration, got %v", chunk)
	}

	g := Grid{cfg: cfg, chunk: chunk}

	frame, err := g.frameDuration()
	if err != nil {
		return Grid{}, err
	}
	// Shorter than a frame is a strict subset of not-whole — d below frame leaves
	// d over — so this cannot disagree with the refusal below it; it is kept
	// ahead of it because "shorter than one frame" is the sharper sentence for a
	// d that holds no frame at all, where the other would offer a segment
	// duration as advice for what is really a mistyped one.
	if cfg.SegmentDuration < frame {
		return Grid{}, fmt.Errorf(
			"timing: a segment duration of %d ticks at %d/%d fps is shorter than one frame",
			cfg.SegmentDuration, cfg.FrameRate.Num, cfg.FrameRate.Den)
	}
	if err := SegmentHoldsWholeFrames(cfg, AudioTimescale); err != nil {
		return Grid{}, segmentMisfit{fmt.Errorf("timing: %w", err)}
	}
	if err := SegmentHoldsWholeNanoseconds(cfg, AudioTimescale); err != nil {
		return Grid{}, segmentMisfit{fmt.Errorf("timing: %w", err)}
	}
	return g, nil
}

// Config is the grid as the timeline records it and a follower adopts it.
func (g Grid) Config() api.GridConfig { return g.cfg }

// ChunkDuration is the CMAF chunk target the channel was configured with. It is
// delivery-only: it decides how often bytes become readable at the live edge, and
// never which segment a sample belongs to (PKG-2, TIME-9).
func (g Grid) ChunkDuration() time.Duration { return g.chunk }

// FrameDuration is one video frame in grid timescale units, exactly.
//
// It errors when the rate does not divide the timescale, because the alternative
// is a rounded duration that accumulates: TIME-2 picked 240000 precisely so that
// this division is exact for every rate a broadcast feed carries, and a rate that
// fails here is one the grid cannot express rather than one to approximate.
func (g Grid) frameDuration() (int64, error) {
	product := g.cfg.Timescale * g.cfg.FrameRate.Den
	if product%g.cfg.FrameRate.Num != 0 {
		return 0, fmt.Errorf(
			"timing: %d/%d fps has no integer frame duration in timescale %d (%d/%d is not whole)",
			g.cfg.FrameRate.Num, g.cfg.FrameRate.Den, g.cfg.Timescale, product, g.cfg.FrameRate.Num)
	}
	return product / g.cfg.FrameRate.Num, nil
}

// WithinHalfFrame reports whether ticks, counted in timescale, is at most half
// of one video frame at the grid's rate, either way. It is the cut rule's one
// threshold (epic #1254, decisions 10 and 12, from the grid's own frame
// duration halved): a keyframe that close to a boundary opens that boundary's
// position, and a keyframe whose offset moved that far is judged by the frames
// after it. The comparison is exact, so a tie at half a frame is inside on any
// timescale. False when the rate has no whole frame duration.
func (g Grid) WithinHalfFrame(ticks, timescale int64) bool {
	frame, err := g.frameDuration()
	if err != nil || frame <= 0 || timescale <= 0 || magnitude(ticks) > timescale {
		return false
	}
	return 2*magnitude(ticks)*g.cfg.Timescale <= frame*timescale
}

// offFrame is how far ticks, counted in timescale, is from the nearest whole
// number of video frames at the grid's rate: signed, early negative, and a tie at
// exactly half a frame read as late, on a scale that compares exactly between two
// calls with the same timescale. False when the rate has no whole frame
// duration.
func (g Grid) offFrame(ticks, timescale int64) (int64, bool) {
	frame, err := g.frameDuration()
	if err != nil || frame <= 0 || timescale <= 0 {
		return 0, false
	}
	period := frame * timescale
	r := (ticks*g.cfg.Timescale%period + period) % period
	if 2*r > period {
		r -= period
	}
	return r, true
}

// FramesPerSegment is how many whole video frames fit in a segment, and how many
// timescale ticks are left over.
//
// On any grid NewGrid returned, the remainder is zero — that is what it now
// refuses a d for (#189). The pair is still computed rather than the frame count
// alone because the remainder is the number the refusal is stated in, and the
// golden beside it prints both so a reader can check the arithmetic that decides
// which (rate, d) pairs exist at all (PKG-6, TIME-9).
//
// At the rates that matter it is zero: 25 fps against 2 s is exactly 50 frames.
// At 30000/1001 it is not, and 2.002 s is the segment duration that makes it so.
func (g Grid) framesPerSegment() (frames, remainder int64, err error) {
	frame, err := g.frameDuration()
	if err != nil {
		return 0, 0, err
	}
	return g.cfg.SegmentDuration / frame, g.cfg.SegmentDuration % frame, nil
}

// FramesPerChunk is the chunk boundary as a frame count, derived from the exact
// ratio chunkDuration / frameDuration and never from wall time. Two nodes
// packaging the same stream therefore cut chunks at the same frames (HA-4).
//
// A chunk target that is not a whole number of frames — 500 ms at 25 fps is 12.5
// — floors, so the frames are cut 12 at a time and the segment's last chunk is
// short. Flooring is deterministic and rounding is not any more correct: the
// chunk target is a latency knob, and the only property that matters beyond
// determinism is that a chunk is never empty.
func (g Grid) framesPerChunk() int64 {
	// chunk / frame == (chunkNanos · rateNum) / (rateDen · 1e9), computed as one
	// integer division so nothing is rounded on the way.
	frames := (g.chunk.Nanoseconds() * g.cfg.FrameRate.Num) /
		(g.cfg.FrameRate.Den * int64(time.Second))
	if frames < 1 {
		return 1
	}
	return frames
}

// TicksIn restates a duration in a timescale, exactly for any timescale that
// divides a second — which 240000 and 48000 both do. It is how a configured
// duration such as the chunk target enters a track's own arithmetic.
func TicksIn(d time.Duration, timescale int64) int64 {
	return nanosToTicks(d.Nanoseconds(), timescale)
}

// SegmentAt is the grid position of a wall-clock instant:
// floor((at - availabilityStart) / d), ADR-0002's formula read forwards from an
// instant rather than from a placed unit.
//
// It is package-level and takes an api.GridConfig rather than being a Grid method
// because its callers have a Configuration's grid and no chunk duration to build a
// Grid with — the writer seeding a watermark from an Interval's anchor is the
// first of them. Grid.Segment is the same arithmetic from a grid time already in
// ticks, and the two must not drift: this converts and defers to it.
//
// The division rounds towards negative infinity, which Go's / does not: an instant
// one tick before the grid's origin belongs to segment -1, and truncation would
// put it in segment 0 beside the tick after it.
func SegmentAt(grid api.GridConfig, at time.Time) int64 {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return 0
	}
	ticks := TicksIn(at.Sub(grid.AvailabilityStart), grid.Timescale)
	return Grid{cfg: grid}.Segment(ticks)
}

// InstantOfSegment is SegmentAt inverted: the wall-clock instant grid position
// seg begins at, availabilityStart + seg·d.
//
// It is package-level and takes an api.GridConfig for the same reason SegmentAt
// is: its callers are the manifest renderers, which hold a Configuration's grid
// and no chunk duration to build a Grid with. A DASH Period@start and an HLS
// EXT-X-PROGRAM-DATE-TIME are both this instant, stated to clients that will do
// their own arithmetic against it — so both protocols must derive it from one
// function, or each document would stay self-consistent while the pair drifted
// apart, which is exactly the disagreement a per-protocol golden cannot see.
// Grid.InstantOf is the same conversion from a tick already in hand; the two
// share ticksToNanos so they cannot diverge.
//
// The whole seconds are scaled separately from the sub-second remainder
// (ticksToNanos) because the obvious one-line form overflows an int64 for any
// instant within decades of now: an epoch-anchored position is ~4e14 grid
// ticks, and multiplying that by 1e9 nanoseconds before dividing is not a
// number an int64 holds.
//
// A grid that states no arithmetic names no instant beyond its own origin —
// the same silent floor SegmentAt's zero is, and equally unreachable from the
// renderers, which refuse such a grid before any position exists to invert.
func InstantOfSegment(grid api.GridConfig, seg int64) time.Time {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return grid.AvailabilityStart
	}
	return grid.AvailabilityStart.Add(time.Duration(ticksToNanos(seg*grid.SegmentDuration, grid.Timescale)))
}

// TrackSegmentDuration is d restated in a track's own timescale.
//
// It is a package-level function rather than a method because two callers need the
// same number and must not compute it twice. The packager derives a segment's tfdt
// from it, and internal/dash declares it as SegmentTemplate@duration beside
// @timescale — and once SegmentTimeline lands, S@t is a tfdt value read through
// that same @timescale. Two derivations of one number would be two chances for the
// bytes and the manifest to disagree about where a segment starts, which is the
// same reason the writer's Manifest and the HTTP handler share one render function.
//
// It errors rather than rounding. 48000 divides into 240000 exactly, so a 2 s
// segment is 96000 audio ticks; 44100 also happens to work at 2 s (88200 ticks),
// but a d that left a remainder would give a manifest a segment duration the media
// does not have, and the drift would be invisible until a conformance run.
func TrackSegmentDuration(grid api.GridConfig, timescale int64) (int64, error) {
	switch {
	case timescale <= 0:
		return 0, fmt.Errorf("timing: a track needs a positive timescale, got %d", timescale)
	case grid.Timescale <= 0:
		return 0, fmt.Errorf("timing: the grid needs a positive timescale, got %d", grid.Timescale)
	case timescale == grid.Timescale:
		return grid.SegmentDuration, nil
	}

	if err := SegmentHoldsWholeTicks(grid, timescale); err != nil {
		return 0, segmentMisfit{fmt.Errorf("timing: %w", err)}
	}
	return grid.SegmentDuration * timescale / grid.Timescale, nil
}

// SegmentHoldsWholeTicks reports whether a grid's d is a whole number of ticks at
// another timescale, and names a segment duration that is when it is not.
//
// It is SegmentHoldsWholeFrames' sibling, and it exists for the same reason: a grid
// alone decides it, so the loader can say it against the operator's document
// rather than a channel discovering it at runtime (#744). The case that found it is
// audio. A 30000/1001 frame is 8008 ticks of 240000 and a 48000 tick is 5 of them,
// so a d of n frames is whole at AudioTimescale only when n is a multiple of five —
// 2.1021 s (63 frames) builds a grid that no audio track can end a segment on.
//
// The duration offered is segmentOffer's: the nearest d that survives every check
// it will meet when typed back — whole at both timescales, a writable number of
// nanoseconds and, when the grid carries a rate, whole frames — so 2.1021 s at
// 30000/1001 is offered 2.002 s, the nearer of the two either side of it.
func SegmentHoldsWholeTicks(grid api.GridConfig, timescale int64) error {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 || timescale <= 0 {
		return nil
	}
	whole := grid.Timescale / gcd(grid.Timescale, timescale)
	remainder := grid.SegmentDuration % whole
	if remainder == 0 {
		return nil
	}

	return fmt.Errorf(
		"a %s segment is %d ticks at timescale %d, which is not a whole number of ticks at %d — "+
			"that needs a multiple of %d and it leaves %d over — so a track counted at %d "+
			"cannot end a segment where the grid does (TIME-2); use %s",
		renderTicks(grid.SegmentDuration, grid.Timescale), grid.SegmentDuration, grid.Timescale,
		timescale, whole, remainder, timescale,
		renderTicks(segmentOffer(grid, segmentStep(grid, timescale)), grid.Timescale))
}

// SegmentHoldsWholeNanoseconds reports whether every position of a grid begins
// at a whole nanosecond, and names the segment duration that does when one does
// not (#1239).
//
// A tick is 1/240000 s, 12500/3 ns, so only every third tick is an instant a
// time.Time can hold. InstantOfSegment and Grid.InstantOf floor a position's
// start N·d that is not one, and SegmentAt and TicksSince floor it again, so that
// position is read back as N-1 (TIME-1). The arrival anchor is such an instant:
// every unit it places lands one tick early, each IDR on the last tick of the
// position before its own, and the channel fails with a misalignment its encoder
// did not cause in two arrival positions of three. A d that is a multiple of
// three ticks puts every N·d on one, and every exactly typed d is (2 s, 2.002 s,
// 1.05 s), so what is refused is a d the loader floored to ticks, such as
// 2.083334 s at 24 fps. The offer is the whole-frames refusal's, from the same
// step, so it is whole in frames and at timescales as well.
func SegmentHoldsWholeNanoseconds(grid api.GridConfig, timescales ...int64) error {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return nil
	}
	whole := grid.Timescale / gcd(grid.Timescale, int64(time.Second))
	remainder := grid.SegmentDuration % whole
	if remainder == 0 {
		return nil
	}

	return fmt.Errorf(
		"a %s segment is %d ticks at timescale %d, which is not a whole number of nanoseconds — "+
			"that needs a multiple of %d and it leaves %d over — so the instant a segment begins at "+
			"is read back as the segment before it (TIME-1); use %s",
		renderTicks(grid.SegmentDuration, grid.Timescale), grid.SegmentDuration, grid.Timescale,
		whole, remainder,
		renderTicks(segmentOffer(grid, segmentStep(grid, timescales...)), grid.Timescale))
}

// segmentStep is the smallest increment of d that an operator can write — a tick
// is 1/240000 s, not a whole number of nanoseconds (see SegmentHoldsWholeFrames) —
// that is whole frames when the grid carries a rate, and whole at each of
// timescales.
func segmentStep(grid api.GridConfig, timescales ...int64) int64 {
	step := grid.Timescale / gcd(grid.Timescale, int64(time.Second))
	if grid.FrameRate.Num > 0 && grid.FrameRate.Den > 0 {
		if frame, err := (Grid{cfg: grid}).frameDuration(); err == nil {
			step = lcm(step, frame)
		}
	}
	for _, timescale := range timescales {
		step = lcm(step, grid.Timescale/gcd(grid.Timescale, timescale))
	}
	return step
}

// segmentOffer is the multiple of step nearest d, the later one on a tie or when
// the earlier would be no segment at all (#881). Nearest rather than next because
// an audio-aware step is coarse — half a second at 30000/1001 — and the next one
// past 2.1 s is 2.5025 s when 2.002 s is the d the operator almost typed.
func segmentOffer(grid api.GridConfig, step int64) int64 {
	lower := grid.SegmentDuration / step * step
	upper := lower + step
	if lower > 0 && grid.SegmentDuration-lower < upper-grid.SegmentDuration {
		return lower
	}
	return upper
}

func lcm(a, b int64) int64 { return a / gcd(a, b) * b }

// ErrSegmentMisfit is what a grid refused for its segment duration matches: d is
// not a whole number of the stream's frames, not a whole number of a track's
// ticks, or not a multiple of the ticks that make a whole nanosecond (#1239). It
// is how a reader that only holds the wrapped cause — the channel's
// failure reason — tells "retype segmentDuration" apart from "the feed is wrong".
var ErrSegmentMisfit = errors.New("timing: the segment duration does not fit the stream")

// segmentMisfit marks a refusal as ErrSegmentMisfit without changing its words.
type segmentMisfit struct{ error }

func (segmentMisfit) Is(target error) bool { return target == ErrSegmentMisfit }
func (m segmentMisfit) Unwrap() error      { return m.error }

// Track is the grid as one track's own timescale sees it. Video counts in the
// Configuration's timescale; audio keeps 48000 (TIME-2), so the segment duration
// has to be restated in the track's units before a sample can be placed.
func (g Grid) Track(timescale int64) (TrackGrid, error) {
	duration, err := TrackSegmentDuration(g.cfg, timescale)
	if err != nil {
		return TrackGrid{}, err
	}
	return TrackGrid{Timescale: timescale, SegmentDuration: duration}, nil
}

// Segment is the grid position of a presentation time in the Configuration's own
// timescale: floor(tGrid / d), ADR-0002's formula.
func (g Grid) Segment(tGrid int64) int64 {
	return floorDiv(tGrid, g.cfg.SegmentDuration)
}

// PresentationStart is segment N's grid presentation start, d·N — the value
// tfdt.baseMediaDecodeTime carries for a video segment (TIME-3).
func (g Grid) PresentationStart(seg int64) int64 { return g.cfg.SegmentDuration * seg }

// TicksSince converts the span between the grid's origin and an instant into
// grid ticks. It is how a wall-clock arrival enters the grid's arithmetic
// (ADR-0002) and is exact for any timescale that divides a second, which 240000
// and 48000 both do.
func (g Grid) TicksSince(t time.Time, timescale int64) int64 {
	return nanosToTicks(t.Sub(g.cfg.AvailabilityStart).Nanoseconds(), timescale)
}

// InstantOf is TicksSince inverted: the wall-clock instant a grid tick names.
func (g Grid) InstantOf(ticks, timescale int64) time.Time {
	return g.cfg.AvailabilityStart.Add(time.Duration(ticksToNanos(ticks, timescale)))
}

// TrackGrid is the grid restated in one track's media timescale: the same
// wall-clock boundaries, counted in the units that track's samples are measured
// in.
//
// TIME-4's audio rule needs no separate expression here. Assigning a frame to
// floor(tGrid / d) already puts audio segment N's first frame at the first audio
// frame whose grid time is at or past the video segment start, which is why the
// per-segment audio duration varies while the boundaries do not.
type TrackGrid struct {
	// Timescale is the track's media timescale — the mdhd timescale its samples
	// are measured in.
	Timescale int64

	// SegmentDuration is d in Timescale units.
	SegmentDuration int64
}

// Segment is the grid position of a presentation time in this track's timescale.
func (t TrackGrid) Segment(tGrid int64) int64 { return floorDiv(tGrid, t.SegmentDuration) }

// PresentationStart is segment N's start in this track's timescale, d·N.
func (t TrackGrid) PresentationStart(seg int64) int64 { return t.SegmentDuration * seg }

// broadcastRates is every frame rate a contribution feed carries: TIME-2's 24,
// 25, 30, 50 and 60, and each of the three that have one over 1001. It is the
// set TIME-2 chose the 240000 timescale for — every one of these has an exact
// integer frame duration in it — and the set the rate fit below is allowed to
// name.
//
// It lives here rather than in a test so that the golden which checks TIME-2's
// claim and the fit which relies on it read the same list. A rate added to one
// and not the other is the defect this placement removes.
var broadcastRates = []api.Rational{
	{Num: 24, Den: 1},
	{Num: 24000, Den: 1001},
	{Num: 25, Den: 1},
	{Num: 30, Den: 1},
	{Num: 30000, Den: 1001},
	{Num: 50, Den: 1},
	{Num: 60, Den: 1},
	{Num: 60000, Den: 1001},
}

// isBroadcastRate reports whether a rate is one of them, compared as the exact
// reduced ratio RateFromStep produces rather than as a float.
func isBroadcastRate(rate api.Rational) bool {
	return slices.Contains(broadcastRates, rate)
}

// timestampQuantisation is the coarsest timestamp granularity the rate fit
// admits, and the whole derivation of its tolerance.
//
// One millisecond, because that is what the contribution formats count in:
// FLV and Enhanced RTMP timestamps are milliseconds, and CMAF-Ingest arrives on
// whatever timescale its encoder chose. At 90 kHz a millisecond is 90 ticks
// against a 3003-tick step at 29.97 fps, which is where the fit's tolerance
// comes from — the quantisation, and not a guess about how wrong a feed may be.
const timestampQuantisation = time.Millisecond

// stepFits reports whether one observed inter-frame step is the rate's, to
// within the quantisation tolerance: |step − T·Den/Num| <= tolerance, cleared
// of denominators.
//
// It is the one-step form of fitBroadcastRate's first condition, for the
// declared-rate check — where there is a rate to test rather than a set to
// search, and where the answer must not depend on how many steps have been seen
// (TIME-3 keeps the operator's declaration either way; what this decides is
// whether to say so).
func stepFits(sourceTimescale, step int64, rate api.Rational) bool {
	if sourceTimescale <= 0 || step <= 0 || rate.Num <= 0 || rate.Den <= 0 {
		return false
	}
	off := step*rate.Num - sourceTimescale*rate.Den
	if off < 0 {
		off = -off
	}
	return off <= TicksIn(timestampQuantisation, sourceTimescale)*rate.Num
}

// fitBroadcastRate fits a run of inter-frame steps to the nearest rate a
// broadcast feed carries, for a feed whose timestamps are too coarse to state
// one exactly.
//
// span is how far the run's decode timestamps travelled and steps is how many
// steps it took, so span/steps is the mean step — exactly, as a rational. The
// arithmetic is integer throughout and deliberately: a mean in float64 compared
// against a bound derived from integers is two kinds of number in one
// comparison, and the two candidates this has to separate are one part in a
// thousand apart.
//
// Two conditions, both from the quantisation.
//
// The mean step must be within timestampQuantisation of the candidate's exact
// step. The mean of n quantised steps is within one quantum of the true mean by
// construction, because the span it is taken over is a difference of two
// rounded values, so a candidate the feed really is will always pass and one it
// is not will pass only if it is within a quantum — which is why the *nearest*
// passing candidate is the answer and not the first.
//
// And every individual step must be within a slack of one of the two quantised
// values the candidate admits: its exact step rounded down and up to the
// quantum, timestampQuantisation in source ticks. That is the floor and ceiling
// of the step on a clock that counts in the quantum itself (1 kHz), and on a
// finer clock that counts a whole number of ticks to the quantum carrying such
// stamps (90 ticks at 90 kHz: 3003 admits 2970 and 3060, a 1 kHz publish
// remuxed to TS, #1467). The slack is one source tick plus a millisecond stamp
// that crossed another clock on the way (#1934): written into a 15360 or
// 12800 Hz mdhd and rescaled by the CMAF-Ingest door to 90 kHz, each stamp is
// off its millisecond by under one tick of the mdhd and one of the door's
// floor. One tick of an mdhd of about 10 kHz or finer is at most 9 ticks of
// 90 kHz, so the slack is 9 plus the floor's 1, capped at half a quantum (the
// furthest a step can be off and still round to the value it was stamped with),
// which leaves it 1 at 1 kHz (user, 2026-11-16, on #1934). The slack is sized
// for an mdhd of about 10 kHz or finer; an mdhd that counts whole ticks per
// millisecond rescales exactly and needs none, and a coarser one that does not
// (2400, 4800 or 7680 Hz) may still have some rates refused.
//
// This is the condition that keeps genuine variable frame rate out, and an
// exact clock's own rate more than the slack off a broadcast step: 48 fps
// (1875 ticks at 90 kHz, 75 from 50 fps's 1800) and 49 fps (36.7 off) are not
// fitted to a broadcast rate, while an exact 90 kHz feed inside 49.73-50.27 fps, or the
// like band around each broadcast rate, locks that rate. A feed whose steps
// swing by ten milliseconds has a mean like everything else and is not a
// constant frame rate at any tolerance.
func fitBroadcastRate(sourceTimescale, span int64, steps int, minStep, maxStep int64) (api.Rational, bool) {
	if sourceTimescale <= 0 || span <= 0 || steps <= 0 {
		return api.Rational{}, false
	}
	tolerance := TicksIn(timestampQuantisation, sourceTimescale)
	quantum := max(tolerance, 1)

	var best api.Rational
	var bestNum, bestDen int64
	for _, candidate := range broadcastRates {
		// The candidate's exact step, as stepNum/stepDen ticks.
		stepNum, stepDen := sourceTimescale*candidate.Den, candidate.Num

		// Every step within the slack of the exact step rounded down or up to
		// the quantum.
		floor := stepNum / (stepDen * quantum) * quantum
		ceiling := floor
		if stepNum%(stepDen*quantum) != 0 {
			ceiling += quantum
		}
		if slack := min(quantum/2, 9) + 1; minStep < floor-slack || maxStep > ceiling+slack {
			continue
		}

		// |span/steps - stepNum/stepDen| as num/den, and the tolerance check
		// num/den <= tolerance as num <= tolerance*den.
		num := span*stepDen - stepNum*int64(steps)
		if num < 0 {
			num = -num
		}
		den := int64(steps) * stepDen
		if num > tolerance*den {
			continue
		}
		// Nearer than the best so far: num/den < bestNum/bestDen.
		if best.Num == 0 || num*bestDen < bestNum*den {
			best, bestNum, bestDen = candidate, num, den
		}
	}
	return best, best.Num != 0
}

// nearestBroadcastRate is the broadcast rate whose exact step is nearest the
// run's mean step, span/steps: observeRate's fallback on a quantised clock
// when fitBroadcastRate fits none (#1467, user 2026-11-10). In float64, unlike the fit, because it
// claims no rate the feed is proved to be, and a span with a gap in it would
// overflow the fit's cross-multiplication.
func nearestBroadcastRate(sourceTimescale, span int64, steps int) api.Rational {
	mean := float64(span) / float64(steps)
	best, bestOff := broadcastRates[0], math.Inf(1)
	for _, candidate := range broadcastRates {
		if off := math.Abs(mean - float64(sourceTimescale*candidate.Den)/float64(candidate.Num)); off < bestOff {
			best, bestOff = candidate, off
		}
	}
	return best
}

// RateFromStep reads the frame rate off the bitstream: the exact reduced ratio
// of the source timescale to the observed inter-frame timestamp step.
//
// Exactness falls out of the reduction rather than out of a lookup table. A
// 29.97 fps feed on a 90 kHz clock steps 3003 ticks per frame, and 90000/3003
// reduces to exactly 30000/1001 — the ratio a table would have had to contain,
// arrived at without one, and therefore correct for the rates no table lists.
func RateFromStep(sourceTimescale, step int64) (api.Rational, error) {
	if sourceTimescale <= 0 || step <= 0 {
		return api.Rational{}, fmt.Errorf(
			"timing: a frame rate needs a positive timescale and step, got %d and %d",
			sourceTimescale, step)
	}
	divisor := gcd(sourceTimescale, step)
	return api.Rational{Num: sourceTimescale / divisor, Den: step / divisor}, nil
}

// Rescale converts ticks from one timescale to another, flooring the remainder.
//
// The remainder is zero everywhere it matters: a frame-aligned 90 kHz PTS
// converts exactly into 240000 and into 48000, which is the property TIME-2's
// timescales were chosen for. Flooring rather than erroring is deliberate — a
// single sample whose timestamp is off by a fraction of a tick must not fail a
// channel, and the grid arithmetic that decides segment numbers is done on the
// converted value either way.
//
// It takes a media timestamp or a difference between two, never a grid position
// counted from the epoch: 33 bits of 90 kHz PTS scaled to 240000 is comfortably
// inside an int64, and a grid tick since 1970 scaled again is not.
func Rescale(ticks, from, to int64) int64 {
	if from == to {
		return ticks
	}
	// The whole quotient is scaled separately from the remainder, which is the
	// same split nanosToTicks and ticksToNanos below make and for the same
	// reason — the obvious one-line form, ticks·to/from, overflows an int64 on
	// an *absolute* timestamp rather than a difference. It was the one-line form
	// until ING-14, because every timestamp that reached it was a 33-bit
	// transport-stream value or a difference between two of them. An inherited
	// timeline carries the encoder's own absolute decode time
	// (m3-contribution AD-6), and a
	// wall-clock-derived tfdt is ~1.6e14 ticks at 90 kHz: times 240000 that is
	// 3.9e19, which an int64 does not hold. Splitting keeps every intermediate
	// far inside it and changes no result the one-line form computed correctly —
	// the remainder is below `from` by construction, so the two halves are
	// exact.
	quotient := floorDiv(ticks, from)
	remainder := ticks - quotient*from
	return quotient*to + floorDiv(remainder*to, from)
}

// floorDiv is integer division that rounds towards negative infinity. Go's /
// truncates towards zero, which would put a presentation time one tick before
// the grid origin into segment 0 alongside the tick after it.
func floorDiv(a, b int64) int64 {
	quotient := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		quotient--
	}
	return quotient
}

// nanosToTicks converts a nanosecond span into timescale ticks, flooring.
//
// The whole seconds are scaled separately from the sub-second remainder. The
// obvious one-line form, nanos·timescale/1e9, overflows an int64 for any instant
// within decades of now: 1.8e18 nanoseconds since the epoch times 240000 is
// 4e23. Splitting the multiplication keeps every intermediate under 1e18 while
// staying exact, since the remainder is by construction below one second.
func nanosToTicks(nanos, timescale int64) int64 {
	seconds := floorDiv(nanos, int64(time.Second))
	remainder := nanos - seconds*int64(time.Second)
	return seconds*timescale + floorDiv(remainder*timescale, int64(time.Second))
}

// ticksToNanos is nanosToTicks inverted, split for the same overflow reason.
func ticksToNanos(ticks, timescale int64) int64 {
	seconds := floorDiv(ticks, timescale)
	remainder := ticks - seconds*timescale
	return seconds*int64(time.Second) + floorDiv(remainder*int64(time.Second), timescale)
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	if a < 0 {
		return -a
	}
	return a
}

// PositionPast is the first position of grid that starts at or past to: a
// programme's positions are the ones below it, so one whose To is off the grid
// ends on the position holding To, listed and served trimmed at To (decision,
// user, 2026-11-02, #1577).
//
// It is the one definition for every place that bounds a programme: the HLS
// EXTINF and DASH S@d lists, and the bytes' cut in internal/output. They must
// name the same position, so none of them keeps a copy.
func PositionPast(grid api.GridConfig, to time.Time) int64 {
	end := SegmentAt(grid, to)
	if InstantOfSegment(grid, end).Before(to) {
		end++
	}
	return end
}
