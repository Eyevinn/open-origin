package timing

import (
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A re-anchor does not stop the retired encoder's media arriving, and this file
// is about the few frames of it that land after the new anchor is in force.
//
// The shape is an encoder reconfigured while it is on air: the new encode's
// video restarts its timestamps, the channel re-anchors on it, and the tail of
// the old encode — a mux leads with audio, so it is audio — is read off the
// socket a moment later. Nothing in the unit itself says which encode it came
// from. Mapped through the anchor that replaced the one it was numbered on, it
// lands wherever the two encoders' timestamps happen to sit relative to each
// other: below the new anchor, where place already drops it, or above it, where
// until dev-186 it was placed.
//
// Above is the expensive direction, and it was measured on a live channel
// (dev-186): the tail opened a position the clock had not reached, and the resuming
// feed's real audio for the position *before* it was then refused by the
// packager as a unit for a position already settled. Real media lost, the
// retired encoder's published in its place, and a warning that says only that
// the packager saw the positions in the wrong order.
//
// The rule that drops it has to leave the new timeline's own media alone, and
// the last tests here are that side, each unit continuing within a segment of
// where the closed Interval stopped: a torn return's audio (dev-1102) and the IDR a
// re-anchor was taken from (dev-1121), which the new anchor places behind their
// arrival, and the audio after a splice its encoder signalled (dev-1062), which
// arrives ahead of its video and so is placed ahead of its own arrival too.

// strandingLadder is the ladder restarting with the retired encode's audio tail
// still to come: every leg restarts at restartAt, and tail AAC frames of the old
// audio timeline arrive delayed, after the verdict has replaced the anchor.
//
// The delay is stated in video frames rather than in time because that is how
// far down the fixture's own arrival order the tail is being moved, and the
// verdict it has to land after is Debounce video units past the restart.
func strandingLadder(restartAt, frames, delay, tail int) []api.MediaUnit {
	return strandingLadderAt(restartAt, frames, delay, tail, 0, 0)
}

// strandingLadderAt is strandingLadder with the new encode's timestamps starting
// at offset rather than zero, and every arrival phase later on the grid: the
// two things that decide where the anchor that replaced the old one puts the
// tail against the tail's own arrival.
func strandingLadderAt(restartAt, frames, delay, tail int, offset int64, phase time.Duration) []api.MediaUnit {
	var units []api.MediaUnit
	arrivalAt := func(ticks int64) time.Time {
		return stageEpoch.Add(phase + time.Duration(ticks)*time.Second/time.Duration(MPEG2TSTimescale))
	}
	video := func(frame int) {
		for _, track := range []api.TrackID{legLo, legMid, legHi} {
			pts := int64(frame) * videoStep
			randomAccess := frame%ladderGOP == 0
			if frame >= restartAt {
				pts, randomAccess = offset+int64(frame-restartAt)*videoStep, frame == restartAt || randomAccess
			}
			units = append(units, api.MediaUnit{
				TrackID: track, PTS: pts, DTS: pts,
				ArrivalTS: arrivalAt(int64(frame) * videoStep), RandomAccess: randomAccess,
			})
		}
	}
	audio := func(pts, arrival int64) {
		units = append(units, api.MediaUnit{
			TrackID: legAud, PTS: pts, DTS: pts,
			ArrivalTS: arrivalAt(arrival), RandomAccess: true,
		})
	}

	// The clean run, with audio riding between the video frames the way a mux
	// interleaves it.
	for frame := range restartAt {
		video(frame)
		for _, pts := range audioBetween(frame) {
			audio(pts, pts)
		}
	}

	// The restart: video only, for long enough that the verdict lands and the
	// anchor is replaced before any audio arrives.
	for frame := restartAt; frame < restartAt+delay; frame++ {
		video(frame)
	}

	// The retired encode's tail, numbered on the timeline the verdict abandoned
	// and read off the socket now.
	late := int64(restartAt+delay) * videoStep
	for i := range tail {
		audio(int64(restartAt)*videoStep+int64(i)*audioStep, late)
	}

	// And the new encode's audio, from its own zero, from here on.
	for frame := restartAt + delay; frame < frames; frame++ {
		video(frame)
		for _, pts := range audioBetween(frame - restartAt) {
			audio(offset+pts, int64(frame)*videoStep)
		}
	}
	return units
}

// TestTheRetiredEncodesTailIsNotPlacedThroughTheAnchorThatReplacedIt is dev-186.
//
// The assertion is the packager's own invariant stated where it can be checked:
// one track's grid positions never go backwards. The retired encode's tail maps
// four seconds above where its own arrival puts it, so placing it opens a
// position the resuming feed's next unit then sits below — which is exactly the
// order the packager refuses, one segment of real audio at a time.
func TestTheRetiredEncodesTailIsNotPlacedThroughTheAnchorThatReplacedIt(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100 // four seconds in, on a GOP boundary
		delay     = 12  // past Debounce, so the anchor is already replaced
		tail      = 6   // AAC frames of the old encode still on the wire
	)

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	placed := runStage(t, strandingLadder(restartAt, 200, delay, tail), options)

	var last int64
	var opened bool
	for _, unit := range placed {
		if unit.Unit.TrackID != legAud {
			continue
		}
		if opened && unit.Segment < last {
			t.Fatalf("a-main went back from position %d to %d at pts %d;"+
				" the packager refuses the second one and the media in it is lost",
				last, unit.Segment, unit.Unit.PTS)
		}
		last, opened = unit.Segment, true
	}
	if !opened {
		t.Fatal("the fixture placed no audio at all")
	}

	// The tail is dropped and nothing else is. Both halves matter: dropping the
	// resuming encode's audio with it is dev-176's stranded track, which is what the
	// first bound alone would have cost.
	stale, resumed := 0, 0
	for _, unit := range placed {
		if unit.Unit.TrackID != legAud {
			continue
		}
		if unit.Unit.PTS >= int64(restartAt)*videoStep {
			stale++
		}
		if unit.Unit.ArrivalTS.After(stageEpoch.Add(time.Duration(int64(restartAt+delay)*videoStep) *
			time.Second / time.Duration(MPEG2TSTimescale))) {
			resumed++
		}
	}
	if stale != 0 {
		t.Errorf("%d unit(s) of the retired encode's timeline were placed through the anchor"+
			" that replaced it, want 0", stale)
	}
	if resumed == 0 {
		t.Error("the resuming encode's audio was dropped with the tail, which strands the track")
	}
	if got := len(report.implausible); got != 0 {
		t.Errorf("the stage refused %d units to the plausibility clamp, want 0 —"+
			" the tail is media of a closed Interval, not a corrupt timestamp", got)
	}
}

// TestAudioThatNeverRestartedResumesWithinOneSegmentOfTheVideosReanchor is the
// bound on the rule above, on the shape that reaches it in ordinary operation.
//
// Three video legs restart together and the audio does not: one encoder's video
// encode was reconfigured, its audio kept counting, and the channel re-anchors
// on the video because ADR-0002 anchors on an IDR. Every audio unit after the
// verdict then continues a timeline the channel abandoned, and the anchor that
// replaced it maps every one of them the same distance ahead — so the two halves
// of stranded are *both* true, for the rest of the run, on a track whose feed is
// perfectly healthy.
//
// The window is the only thing that ends it. It reaches one segment past where
// the closed Interval stopped, and what arrives after that is placed however the
// new anchor maps it. That is a real cost — a segment of audio this stage would
// otherwise have placed — and it is the price of the bound: without it this
// shape is dev-176's stranded track again, a whole track for the rest of its life.
//
// What is lost is audio the new anchor would have published seconds from where
// its own arrival puts it, which is the same mis-placement the tail above costs
// a position for. The stage cannot re-anchor on it (ADR-0002) and so cannot do
// better here; the bound is what keeps "cannot do better" from becoming "does
// nothing at all".
func TestAudioThatNeverRestartedResumesWithinOneSegmentOfTheVideosReanchor(t *testing.T) {
	t.Parallel()
	const restartAt = 100

	units := restartLadder(restartAt, 200, legLo, legMid, legHi)
	placed := runStage(t, units, ladderTracks())

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v", len(boundaries), describe(boundaries))
	}
	if boundaries[0].Unit.TrackID == legAud {
		t.Fatal("the audio opened the Interval; ADR-0002 anchors on a video IDR")
	}

	// Counted by arrival and not by timestamp: the audio's own timestamps run on
	// either side of the restart's, so a count by PTS would be counting units
	// that reached this stage before the verdict did.
	at := boundaries[0].Unit.ArrivalTS
	var offered, kept int
	for _, unit := range units {
		if unit.TrackID == legAud && unit.ArrivalTS.After(at) {
			offered++
		}
	}
	for _, unit := range placed {
		if unit.Unit.TrackID == legAud && unit.Unit.ArrivalTS.After(at) {
			kept++
		}
	}
	if kept == 0 {
		t.Fatal("the audio placed nothing after the video's re-anchor, so the track is stranded")
	}
	// One segment of AAC frames, plus the one the division's remainder hides.
	if budget := int(2*MPEG2TSTimescale/audioStep) + 1; offered-kept > budget {
		t.Errorf("the audio lost %d of the %d units that arrived after the re-anchor,"+
			" want at most %d — one segment, which is as far as the window reaches",
			offered-kept, offered, budget)
	}
}

// TestARetiredTailInsideTheToleranceIsNotPlaced is the tail of dev-186 on the side
// the plausibility margin does not reach. The new encode starts its timestamps
// 1.38 to 1.68 s below where the old one stopped, so the anchor that replaced the
// old one puts the retired tail up to one DriftTolerance ahead of its own
// arrival: inside the margin, and still media of the closed Interval. Placed,
// it is the first a-main unit of the new Interval, so the Interval's offset for
// the track is read off it, and the new encode's audio, re-mapped onto that
// offset, sits about a second off its video for the rest of the Interval.
func TestARetiredTailInsideTheToleranceIsNotPlaced(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100
		delay     = 12
		tail      = 6
		phase     = 1600 * time.Millisecond
	)
	for offsetMS := 2320; offsetMS <= 2620; offsetMS += 20 {
		offset := int64(offsetMS) * MPEG2TSTimescale / 1000
		placed := runStage(t, strandingLadderAt(restartAt, 300, delay, tail, offset, phase), ladderTracks())

		// The tail is the old timeline's next units, read off the socket at one
		// instant; the new encode's own audio can share a timestamp with it, but
		// not that arrival as well.
		retiredFrom := int64(restartAt) * videoStep
		late := stageEpoch.Add(phase + time.Duration(int64(restartAt+delay)*videoStep)*time.Second/
			time.Duration(MPEG2TSTimescale))
		var lastAudio, lastVideo *GridUnit
		for i, unit := range placed {
			switch unit.Unit.TrackID {
			case legAud:
				if unit.Unit.ArrivalTS.Equal(late) && unit.Unit.PTS >= retiredFrom &&
					unit.Unit.PTS < retiredFrom+int64(tail)*audioStep {
					t.Errorf("offset %d ms: the retired encode's a-main pts %d was placed", offsetMS, unit.Unit.PTS)
				}
				lastAudio = &placed[i]
			case legMid:
				lastVideo = &placed[i]
			}
		}
		if lastAudio == nil || lastVideo == nil {
			t.Fatalf("offset %d ms: the fixture placed no audio or no video", offsetMS)
		}

		// Where the last audio and video units sit on the grid against where
		// their own timestamps put them apart: the A/V offset the Interval ends on.
		grid := func(unit *GridUnit, timescale int64) time.Duration {
			return ticksDuration(unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, timescale), timescale)
		}
		media := ticksDuration(lastAudio.Unit.PTS-lastVideo.Unit.PTS, MPEG2TSTimescale)
		skew := grid(lastAudio, AudioTimescale) - grid(lastVideo, VideoTimescale) - media
		if frame := ticksDuration(audioStep, MPEG2TSTimescale); skew >= frame || -skew >= frame {
			t.Errorf("offset %d ms: a-main ends the Interval %v off its video, want under one audio frame (%v)",
				offsetMS, skew, frame)
		}
	}
}

// tornReturn is one encoder, video and audio on the same clock, cut and
// restored while it keeps running: the filler lane's gap (dev-1088). Each track's
// feed lags its own lag0 behind the wall clock until the anchor is in, the
// first half second; the lag then closes linearly to lag1 by media 20 s; the
// cut drops the media from 4 s to toIDR ahead of the IDR at media 46 s; and the
// first unit of each track after it is flagged as a resumed session. The
// timestamps start 1.4 s in, as a transport stream's do.
type tornReturn struct {
	phase, videoLag0, audioLag0, lag1, toIDR time.Duration
}

func (c tornReturn) units() []api.MediaUnit {
	const (
		total, cutFrom = 60 * time.Second, 4 * time.Second
		anchored       = 500 * time.Millisecond // the lag holds at lag0 until the anchor is in
		lagClosed      = 20 * time.Second       // and has closed to lag1 by here
		base           = 126000
	)
	cutTo := 46*time.Second - c.toIDR
	type timed struct {
		media time.Duration
		unit  api.MediaUnit
	}
	var all []timed
	add := func(track api.TrackID, step int64, randomAccess func(int) bool, lag0 time.Duration) {
		lag := func(media time.Duration) time.Duration {
			switch {
			case media < anchored:
				return lag0
			case media > lagClosed:
				return c.lag1
			}
			return lag0 + (c.lag1-lag0)*(media-anchored)/(lagClosed-anchored)
		}
		for i := 0; ; i++ {
			ts := int64(i) * step
			media := time.Duration(ts) * time.Second / time.Duration(MPEG2TSTimescale)
			if media >= total {
				return
			}
			if media >= cutFrom && media < cutTo {
				continue
			}
			all = append(all, timed{media, api.MediaUnit{TrackID: track, PTS: base + ts, DTS: base + ts,
				RandomAccess: randomAccess(i), ArrivalTS: stageEpoch.Add(c.phase + media + lag(media))}})
		}
	}
	add("v720", videoStep, func(i int) bool { return i%ladderGOP == 0 }, c.videoLag0)
	add("a-main", audioStep, func(int) bool { return true }, c.audioLag0)
	sort.SliceStable(all, func(i, j int) bool { return all[i].unit.ArrivalTS.Before(all[j].unit.ArrivalTS) })

	units := make([]api.MediaUnit, len(all))
	resumed := map[api.TrackID]bool{}
	for i, x := range all {
		units[i] = x.unit
		if !resumed[x.unit.TrackID] && x.media >= cutTo {
			units[i].Discontinuity, resumed[x.unit.TrackID] = true, true
		}
	}
	return units
}

// TestATornReturnsAudioResumesAtTheVideosPosition is dev-1102. A return the feed's
// closing lag moved off its anchor is re-anchored on its video's IDR (dev-471,
// dev-198), channel-wide (ADR-0012), and the audio that follows is the same
// encoder's, on the same clock: it belongs at the new Interval's first
// position, beside the video, and is not the closed Interval's tail. The two
// arms are the two shapes dev-1099 measured off the filler lane's runs.
func TestATornReturnsAudioResumesAtTheVideosPosition(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name  string
		shape tornReturn
	}{
		{"the audio re-mapped onto a map of its own before the video re-anchored",
			tornReturn{phase: 700 * time.Millisecond, videoLag0: 1200 * time.Millisecond,
				audioLag0: 1200 * time.Millisecond, lag1: -200 * time.Millisecond, toIDR: 1440 * time.Millisecond}},
		{"the audio's return agreed with the anchor the video's broke",
			tornReturn{phase: 500 * time.Millisecond, videoLag0: 1100 * time.Millisecond,
				toIDR: 760 * time.Millisecond}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			options := lateReturnOptions(true)
			options.Resumed = func(unit api.MediaUnit) bool { return unit.Discontinuity }
			report := &recordingReporter{}
			options.Report = report
			placed := runStageClocked(t, arm.shape.units(), options)

			// In output order from the boundary: an audio track with a map of
			// its own may have placed units of the return before the video
			// re-anchored, and those say nothing about where it resumed after.
			var boundary []GridUnit
			first := map[api.TrackID]int64{}
			for _, unit := range placed {
				if unit.Boundary {
					boundary = append(boundary, unit.GridUnit)
				}
				if _, seen := first[unit.Unit.TrackID]; !seen && len(boundary) > 0 {
					first[unit.Unit.TrackID] = unit.Segment
				}
			}
			if opened := boundaryUnits(boundary); len(opened) != 1 {
				t.Fatalf("the stage opened %d Intervals, want the return's one: %v", len(opened), describe(opened))
			}
			if first["a-main"] != first["v720"] {
				t.Errorf("a-main resumed at position %d and v720 at %d: the audio lost the new Interval's first"+
					" position beside video that lost none", first["a-main"], first["v720"])
			}

			// A position of each track, in its own units. What the re-anchor
			// may discard is the video ahead of its IDR and what the pacer held
			// for the old anchor, and neither reaches a whole position here.
			segment := time.Duration(options.SegmentDuration) * time.Second / time.Duration(VideoTimescale)
			for track, step := range map[api.TrackID]int64{"v720": videoStep, "a-main": audioStep} {
				unit := time.Duration(step) * time.Second / time.Duration(MPEG2TSTimescale)
				position := int((segment + unit - 1) / unit)
				if got := report.droppedTracks[ReanchorEdge][track]; got >= position {
					t.Errorf("the re-anchor discarded %d units of %s, a position or more (%d)", got, track, position)
				}
			}
		})
	}
}

// signalledSpliceAhead is the feed of
// TestASignalledSplicesAudioAheadOfItsVideoIsNotTheTail: 300 frames at GOP 1 s,
// a 100 ms splice signalled at frame 113, mid-GOP, so the IDR anchored on is a
// second on, and the audio arriving 500 ms ahead of same-PTS video, at grid
// phase 400 ms.
func signalledSpliceAhead() []api.MediaUnit {
	const (
		frames, gop, at = 300, 25, 113
		jump            = MPEG2TSTimescale / 10
		lead            = 500 * time.Millisecond
		phase           = 400 * time.Millisecond
	)
	arrival := func(pts int64) time.Time {
		return stageEpoch.Add(phase + time.Duration(pts)*time.Second/time.Duration(MPEG2TSTimescale))
	}
	var units []api.MediaUnit
	for frame := range frames {
		step := int64(0)
		if frame >= at {
			step = jump
		}
		src := int64(frame) * videoStep
		video := api.MediaUnit{TrackID: "v720", PTS: src + step, DTS: src + step, ArrivalTS: arrival(src),
			RandomAccess: frame%gop == 0}
		video.Discontinuity, video.SignalledDiscontinuity = frame == at, frame == at
		units = append(units, video)
		for _, pts := range audioBetween(frame) {
			units = append(units, api.MediaUnit{TrackID: "a-main", PTS: pts + step, DTS: pts + step,
				RandomAccess: true, ArrivalTS: arrival(pts).Add(-lead)})
		}
	}
	sort.SliceStable(units, func(i, j int) bool { return units[i].ArrivalTS.Before(units[j].ArrivalTS) })
	return units
}

// TestASignalledSplicesAudioAheadOfItsVideoIsNotTheTail is a splice its
// encoder signalled inside the step tolerance (dev-1062) on a paced two-track
// feed at GOP 1 s, with the audio arriving 500 ms ahead of its video. The
// channel re-anchors on the video's IDR, and the audio after it continues the
// timeline it was on, a step on: the same encode. The new anchor places that
// audio ahead of its arrival by its lead, and the abandoned anchor, only the
// step off, explains it better, so read as the closed Interval's tail a
// segment of it was dropped on the re-anchor's edge.
func TestASignalledSplicesAudioAheadOfItsVideoIsNotTheTail(t *testing.T) {
	t.Parallel()
	units := signalledSpliceAhead()
	options := lateReturnOptions(true)
	report := &recordingReporter{}
	options.Report = report
	placed := runStageClocked(t, units, options)

	var out []GridUnit
	for _, unit := range placed {
		out = append(out, unit.GridUnit)
	}
	if opened := boundaryUnits(out); len(opened) != 1 {
		t.Fatalf("the splice opened %d Intervals, want 1: %v", len(opened), describe(opened))
	}
	if got := report.droppedTracks[ReanchorEdge]["a-main"]; got != 0 {
		t.Errorf("the splice's re-anchor discarded %d units of a-main, want 0: the audio after it is the same encode's", got)
	}
}

// TestAReanchorsOwnIDRIsNotTheClosedIntervalsTail is dev-1121. An encoder step of
// about a second at GOP 1 s re-anchors on the next IDR, which lands within a
// segment of the last frame the old anchor placed, and the old anchor puts it
// nearer its arrival than the new anchor's snap does. Read as the closed
// Interval's tail, the IDR the new anchor was taken from was dropped, and its
// boundary with it: the anchor moved with no Interval opened, and the frames
// after it were published against an IDR that never was. The anchoring IDR and
// the frames after it are the new timeline's, at every grid phase.
func TestAReanchorsOwnIDRIsNotTheClosedIntervalsTail(t *testing.T) {
	t.Parallel()
	const frames, at = 500, 263
	for _, tc := range []struct {
		name string
		feed feed
		idr  int // the first IDR after the step: the one the Interval opens on
	}{
		{"+1.001 s at GOP 1 s", feed{gop: 25, at: at, step: 90090}, 275},
		{"+1.04 s at GOP 1 s", feed{gop: 25, at: at, step: 93600}, 275},
		{"+1.04 s on an IDR at GOP 1 s", feed{gop: 25, at: 275, step: 93600}, 275},
		{"+1.1 s at GOP 1 s", feed{gop: 25, at: at, step: 99000}, 275},
		{"+1.2 s at GOP 400 ms", feed{gop: 10, at: at, step: 108000}, 270},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.feed
			f.frames = frames
			idrDTS := int64(tc.idr)*videoStep + f.step
			segment := time.Duration(twoTracks().SegmentDuration) * time.Second / time.Duration(VideoTimescale)
			for phase := time.Duration(0); phase < segment; phase += segment / 20 {
				units := f.units()
				for i := range units {
					units[i].ArrivalTS = units[i].ArrivalTS.Add(phase)
				}
				options := twoTracks()
				options.Classification = ladderPolicy()
				placed := runStage(t, units, options)

				// Or none, where the IDR lands on the map in force: a judged
				// step keeps the position the old map puts its IDR in, and an
				// IDR on that position's start snaps to the anchor in force,
				// which opens no Interval (dev-1421). The IDR is placed either way.
				boundaries := boundaryUnits(placed)
				idrPlaced := slices.ContainsFunc(placed, func(unit GridUnit) bool {
					return unit.Unit.TrackID == "v720" && unit.Unit.DTS == idrDTS
				})
				if !idrPlaced || len(boundaries) > 1 || len(boundaries) == 1 && boundaries[0].Unit.DTS != idrDTS {
					t.Errorf("phase %v: the step opened %v (IDR placed: %v), want one boundary on the IDR at dts %d,"+
						" or none on the map in force", phase, describe(boundaries), idrPlaced, idrDTS)
					continue
				}
				var previous *GridUnit
				for i, unit := range placed {
					if unit.Unit.TrackID != "v720" {
						continue
					}
					if previous != nil && previous.Anchor != unit.Anchor && !unit.Boundary {
						t.Errorf("phase %v: v720 dts %d moved to a new anchor with no boundary", phase, unit.Unit.DTS)
						break
					}
					previous = &placed[i]
				}
			}
		})
	}
}

// TestEveryTrackOpensTheIntervalItsAnchorMovedTo is law 2 on the re-anchored
// shapes above: an anchor never moves without a Boundary on each track's first
// emitted unit on it (TIME-8; RFC 8216 §4.3.2.3 puts a DISCONTINUITY on every
// rendition's first segment after a timestamp-sequence change). A Boundary on
// the anchoring run's first emitted unit alone fails it twice over. Every other
// track reached the packager on a map no unit of its own said had opened. And
// when the anchoring run emitted nothing (its IDR stranded as the closed
// Interval's tail, dev-1121), the anchor moved with no Boundary at all.
func TestEveryTrackOpensTheIntervalItsAnchorMovedTo(t *testing.T) {
	t.Parallel()
	type shape struct {
		name      string
		units     []api.MediaUnit
		options   StageOptions
		reference api.TrackID
	}
	var shapes []shape
	for _, arm := range []tornReturn{
		{phase: 700 * time.Millisecond, videoLag0: 1200 * time.Millisecond, audioLag0: 1200 * time.Millisecond,
			lag1: -200 * time.Millisecond, toIDR: 1440 * time.Millisecond},
		{phase: 500 * time.Millisecond, videoLag0: 1100 * time.Millisecond, toIDR: 760 * time.Millisecond},
	} {
		options := lateReturnOptions(true)
		options.Resumed = func(unit api.MediaUnit) bool { return unit.Discontinuity }
		shapes = append(shapes, shape{fmt.Sprintf("dev-1102 %+v", arm), arm.units(), options, "v720"})
	}
	shapes = append(shapes, shape{"dev-1062 splice, audio ahead", signalledSpliceAhead(), lateReturnOptions(true), "v720"})
	segment := time.Duration(twoTracks().SegmentDuration) * time.Second / time.Duration(VideoTimescale)
	for _, step := range []feed{{gop: 25, at: 263, step: 90090}, {gop: 10, at: 263, step: 108000}} {
		for phase := time.Duration(0); phase < segment; phase += segment / 20 {
			step.frames = 500
			units := step.units()
			for i := range units {
				units[i].ArrivalTS = units[i].ArrivalTS.Add(phase)
			}
			options := twoTracks()
			options.Classification = ladderPolicy()
			shapes = append(shapes, shape{fmt.Sprintf("dev-1121 step %d gop %d phase %v", step.step, step.gop, phase),
				units, options, "v720"})
		}
	}
	for offsetMS := -1000; offsetMS <= 4000; offsetMS += 500 {
		for _, phase := range []time.Duration{0, 600 * time.Millisecond, 1200 * time.Millisecond, 1800 * time.Millisecond} {
			offset := int64(offsetMS) * MPEG2TSTimescale / 1000
			shapes = append(shapes, shape{fmt.Sprintf("dev-186 ladder offset %d ms phase %v", offsetMS, phase),
				strandingLadderAt(100, 300, 12, 6, offset, phase), ladderTracks(), legMid})
		}
	}

	reanchored := 0
	for _, c := range shapes {
		var placed []GridUnit
		for _, unit := range runStageClocked(t, c.units, c.options) {
			placed = append(placed, unit.GridUnit)
		}
		opened := map[Anchor]bool{}
		for _, unit := range boundaryUnits(placed) {
			opened[unit.Anchor] = true
		}
		if len(opened) > 0 {
			reanchored++
		}
		first := map[Anchor]map[api.TrackID]bool{}
		var channel *Anchor
		for i, unit := range placed {
			if unit.Unit.TrackID == c.reference {
				if channel != nil && unit.Anchor != *channel && !opened[unit.Anchor] {
					t.Errorf("%s: %s dts %d moved to an anchor no Boundary opened", c.name, c.reference, unit.Unit.DTS)
				}
				channel = &placed[i].Anchor
			}
			if !opened[unit.Anchor] || first[unit.Anchor][unit.Unit.TrackID] {
				continue
			}
			if first[unit.Anchor] == nil {
				first[unit.Anchor] = map[api.TrackID]bool{}
			}
			first[unit.Anchor][unit.Unit.TrackID] = true
			if !unit.Boundary {
				t.Errorf("%s: %s's first unit on the new anchor, dts %d, carries no Boundary",
					c.name, unit.Unit.TrackID, unit.Unit.DTS)
			}
		}
	}
	if reanchored == 0 {
		t.Fatal("no shape re-anchored, so nothing here was tested")
	}
	t.Logf("%d of %d shapes re-anchored", reanchored, len(shapes))
}

// TestARetiredTailBeyondTheToleranceIsNotPlaced is dev-1137: the retired encode's
// tail landing more than DriftTolerance ahead of its own arrival under the new
// anchor, which a rule asking only "placed ahead, and better explained by the
// abandoned anchor" places, because the new encode's offset puts it nearer the
// new anchor's map. Placed, it opens a position the clock has not reached and
// the resuming audio for the position before it goes backwards, which the
// packager refuses (dev-186's harm). The track did not lead its video in the
// closed Interval, so its own lead does not explain the placement.
func TestARetiredTailBeyondTheToleranceIsNotPlaced(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100
		delay     = 12
		tail      = 6
		phase     = 1100 * time.Millisecond
	)
	for offsetMS := -360; offsetMS <= 800; offsetMS += 20 {
		offset := int64(offsetMS) * MPEG2TSTimescale / 1000
		placed := runStage(t, strandingLadderAt(restartAt, 300, delay, tail, offset, phase), ladderTracks())

		retiredFrom := int64(restartAt) * videoStep
		late := stageEpoch.Add(phase + time.Duration(int64(restartAt+delay)*videoStep)*time.Second/
			time.Duration(MPEG2TSTimescale))
		var last int64
		opened := false
		for _, unit := range placed {
			if unit.Unit.TrackID != legAud {
				continue
			}
			if unit.Unit.ArrivalTS.Equal(late) && unit.Unit.PTS >= retiredFrom &&
				unit.Unit.PTS < retiredFrom+int64(tail)*audioStep {
				t.Errorf("offset %d ms: the retired encode's a-main pts %d was placed", offsetMS, unit.Unit.PTS)
			}
			if opened && unit.Segment < last {
				t.Errorf("offset %d ms: a-main went back from position %d to %d", offsetMS, last, unit.Segment)
			}
			last, opened = unit.Segment, true
		}
	}
}
