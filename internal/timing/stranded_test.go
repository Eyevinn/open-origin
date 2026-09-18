package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// until #186 it was placed.
//
// Above is the expensive direction, and it was measured on a live channel
// (#186): the tail opened a position the clock had not reached, and the resuming
// feed's real audio for the position *before* it was then refused by the
// packager as a unit for a position already settled. Real media lost, the
// retired encoder's published in its place, and a warning that says only that
// the packager saw the positions in the wrong order.

// strandingLadder is the ladder restarting with the retired encode's audio tail
// still to come: every leg restarts at restartAt, and tail AAC frames of the old
// audio timeline arrive delayed, after the verdict has replaced the anchor.
//
// The delay is stated in video frames rather than in time because that is how
// far down the fixture's own arrival order the tail is being moved, and the
// verdict it has to land after is Debounce video units past the restart.
func strandingLadder(restartAt, frames, delay, tail int) []api.MediaUnit {
	var units []api.MediaUnit
	arrivalAt := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(ticks) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	video := func(frame int) {
		for _, track := range []api.TrackID{legLo, legMid, legHi} {
			pts := int64(frame) * videoStep
			randomAccess := frame%ladderGOP == 0
			if frame >= restartAt {
				pts, randomAccess = int64(frame-restartAt)*videoStep, frame == restartAt || randomAccess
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
			audio(pts, int64(frame)*videoStep)
		}
	}
	return units
}

// TestTheRetiredEncodesTailIsNotPlacedThroughTheAnchorThatReplacedIt is #186.
//
// The assertion is the packager's own invariant stated where it can be checked:
// one track's grid positions never go backwards. The retired encode's tail maps
// four seconds above where its own arrival puts it, so placing it opens a
// position the resuming feed's next unit then sits below — which is exactly the
// order the packager refuses, one segment of real audio at a time.
func TestTheRetiredEncodesTailIsNotPlacedThroughTheAnchorThatReplacedIt(t *testing.T) {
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
	// resuming encode's audio with it is #176's stranded track, which is what the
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
// shape is #176's stranded track again, a whole track for the rest of its life.
//
// What is lost is audio the new anchor would have published seconds from where
// its own arrival puts it, which is the same mis-placement the tail above costs
// a position for. The stage cannot re-anchor on it (ADR-0002) and so cannot do
// better here; the bound is what keeps "cannot do better" from becoming "does
// nothing at all".
func TestAudioThatNeverRestartedResumesWithinOneSegmentOfTheVideosReanchor(t *testing.T) {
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
