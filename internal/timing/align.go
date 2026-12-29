package timing

import (
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Two facts about a channel are invisible from inside one track or one GOP, and
// both of them are reasons a channel cannot be packaged as configured. They live
// beside the anchor because the anchor is what they concern: the grid is immutable
// arithmetic that never bends to the GOP (TIME-1), so when the stream and the
// configured grid disagree the only honest thing to do is say which two numbers
// did and stop.
//
// Neither is transient, and that is the whole reason they are checked. A GOP that
// does not divide d will not divide it on the next attempt either, and a track set
// whose timescales put segment N at two different instants will keep doing so.
// Restarting into the same defect once per backoff would spend the storm counter
// and then report a flapping input, which is the one thing this is not — so
// internal/channel turns both of these into hub.ErrPermanentDefect.
//
// The checks are pure functions of the grid and one measured number, so both are
// testable with no fMP4, no store, and no stream in the loop.

// GOPDividesSegment reports whether an encoder's IDR cadence can ever land on a
// grid boundary.
//
// A segment can only begin on a random-access point, and the grid's boundaries are
// fixed multiples of d from the epoch. So an IDR falls on every boundary exactly
// when d is an integer multiple of the observed cadence: at d = 2 s a 2 s GOP lands
// on every boundary and a 1 s GOP lands on every second one, while a 1.92 s GOP
// lands on a boundary once every 48 seconds and nowhere in between. PKG-6's
// encoder contract is that first case; the third is a defect the operator has to
// fix upstream or by changing d, and there is no third option this process could
// take on their behalf.
//
// The cadence is what was *measured*, not what the encoder was configured with. A
// feed with a regular mid-GOP IDR genuinely has the shorter cadence — a boundary
// may land on any real random-access point — so measuring is not an approximation
// of the configured GOP, it is the more correct number of the two.
//
// gop is in the grid's own timescale, which is where the stage that measured it
// works.
func GOPDividesSegment(g Grid, gop int64) error {
	if gop <= 0 {
		return fmt.Errorf("timing: a GOP cadence must be positive, got %d ticks", gop)
	}
	if g.cfg.SegmentDuration%gop == 0 {
		return nil
	}
	return fmt.Errorf("GOP %s does not divide segmentDuration %s",
		renderTicks(gop, g.cfg.Timescale), renderTicks(g.cfg.SegmentDuration, g.cfg.Timescale))
}

// SegmentInstantsAgree is PKG-6 as a check: the same grid position must name
// the same wall-clock instant in every variant.
//
// It is what makes a ladder switchable. A player that drops from v1080 to v540
// fetches the same segment number from the new rendition and expects the media to
// continue where the old one stopped; if segment 946684800 means one instant on one
// track and a different instant on another, the switch is a gap or an overlap
// rather than a switch. The same identity is what CONTEXT.md means by "wall-clock
// time, segment number, storage key and group ID are the same number".
//
// The property reduces to one exact division per track. Segment N of a track
// counting in timescale T starts at N·d_T where d_T is d restated in T, so every
// track agrees about N's instant exactly when every d_T is exact — and it is
// TrackSegmentDuration that either produces d_T or says which two numbers left a
// remainder. A track whose timescale does not divide cleanly is therefore reported
// with both, rather than as a mismatch at some segment number the operator would
// have to work backwards from.
//
// TrackSegmentDuration is called rather than reimplemented on purpose: the packager
// derives a tfdt from that same number and internal/dash declares it as
// SegmentTemplate@duration, so a second derivation here would be a third place for
// the manifest and the media to disagree about where a segment starts.
func SegmentInstantsAgree(g Grid, timescales map[api.TrackID]int64) error {
	if len(timescales) == 0 {
		return fmt.Errorf("timing: an alignment check needs at least one track")
	}

	// Sorted, because this error reaches an operator as a channel's stated reason
	// and a reason that named a different track on each restart would read as two
	// different faults.
	tracks := make([]api.TrackID, 0, len(timescales))
	for track := range timescales {
		tracks = append(tracks, track)
	}
	slices.Sort(tracks)

	for _, track := range tracks {
		if _, err := TrackSegmentDuration(g.cfg, timescales[track]); err != nil {
			return fmt.Errorf(
				"track %s cannot carry segment numbers that mean the same instant as the other tracks': %w",
				track, err)
		}
	}
	return nil
}

// renderTicks states a tick count as the duration an operator wrote, so a reason
// reads "1.92s" and not "460800 ticks at timescale 240000". The conversion is the
// grid's own, and it is exact for every timescale that divides a second.
func renderTicks(ticks, timescale int64) time.Duration {
	return time.Duration(ticksToNanos(ticks, timescale))
}

// SegmentHoldsWholeFrames reports whether a grid's d is a whole number of video
// frames, and names the segment duration that is when it is not.
//
// It is the third fact in this file's family and the only one that needs no
// measurement: a grid alone decides it, so it can be answered before a channel
// has a stream, before it has a Configuration, and at the moment an operator's
// document is loaded.
//
// The consequence is two requirements at once, which is why it is here rather
// than inside the generator that first noticed it. A segment boundary can only
// fall on a random access point, an IDR is a frame, and a whole number of frames
// is what an IDR cadence is a whole number of — so a d that is not a whole number
// of frames is a d that GOPDividesSegment above can never accept either, for any
// encoder (PKG-6). And the slate generator lays its frames on the same lattice,
// so the same d leaves it no frame positions to fill and the channel has no
// filler at all (GEN-7). One arithmetic fact, two guarantees that quietly stop
// applying, and the operator was told about neither.
//
// The family is wider than the case that found it. It is every 1001-rate against
// every integer-second d — at 30000/1001 the frame is 8008 ticks and no segment
// duration in whole seconds under 1001 of them is a multiple of it — and its
// mirror image, every integer rate against a 1.001-family d, and ordinary misfits
// such as 25 fps against 1.5 s. So the message names the numbers rather than the
// case, and offers the next d that works instead of a rate-specific rule.
//
// It takes an api.GridConfig rather than a Grid because its earliest caller holds
// a configuration document and no chunk duration to build a Grid with, which is
// SegmentAt's reason in grid.go.
//
// timescales are the other timescales the channel's tracks count in — the loader
// passes AudioTimescale for a channel that declares audio (dev-881). The offer is
// then also whole at each of them, and the nearest such d rather than the next:
// at 30000/1001 the next whole-frame d past 2.1 s is 2.1021 s, which no audio
// track can end a segment on, and the next past that is 2.5025 s, where 2.002 s
// is nearer than either.
func SegmentHoldsWholeFrames(grid api.GridConfig, timescales ...int64) error {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return nil
	}
	frame, err := (Grid{cfg: grid}).frameDuration()
	if err != nil {
		return err
	}
	frames, remainder := grid.SegmentDuration/frame, grid.SegmentDuration%frame
	if remainder == 0 {
		return nil
	}

	// The duration offered has to be one the operator can type back in, and a
	// whole number of frames is not enough for that on its own: a tick is
	// 1/240000 s, which is not a whole number of nanoseconds, so a tick count is
	// a writable duration only when it is also a whole number of them. 361
	// frames at 60 fps is 1444000 ticks and 6.01666…s, which is not — and
	// offering it would be advice that fails this very check when typed. step is
	// the smallest increment that is both at once (and whole at timescales), and
	// with no other timescale the offer is the first multiple of it past d.
	step := segmentStep(grid, timescales...)
	whole := (grid.SegmentDuration/step + 1) * step
	if len(timescales) > 0 {
		whole = segmentOffer(grid, step)
	}

	return fmt.Errorf(
		"a %s segment at %s fps is not a whole number of frames — at %d ticks to a frame it holds "+
			"%d and leaves %d over — so no encoder's IDR cadence can divide it (PKG-6) and the "+
			"slate generator has no frame positions to fill, which is a channel with no filler at "+
			"all (GEN-7); use %s, which is %d whole %s",
		renderTicks(grid.SegmentDuration, grid.Timescale), renderRate(grid.FrameRate),
		frame, frames, remainder,
		renderTicks(whole, grid.Timescale), whole/frame, frameWord(whole/frame))
}

// frameWord is the plural the message above needs. A grid shorter than one frame
// reaches it — NewGrid refuses that, but this check runs at load time, before any
// grid is built — and "1 frames" would be the loader misspelling its own advice.
func frameWord(frames int64) string {
	if frames == 1 {
		return "frame"
	}
	return "frames"
}

// renderRate spells a frame rate the way an operator wrote it in the document —
// "25" when the denominator is one, "30000/1001" otherwise — because the message
// above offers a segmentDuration to type and has to name the field it belongs
// with in the same spelling the schema accepts.
func renderRate(rate api.Rational) string {
	if rate.Den <= 1 {
		return fmt.Sprintf("%d", rate.Num)
	}
	return fmt.Sprintf("%d/%d", rate.Num, rate.Den)
}
