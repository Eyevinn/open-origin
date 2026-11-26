package timing

import (
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The evidence buffer's tests are written against a fixture that can express
// *disagreement between renditions*, and that is not incidental to them — it is
// the whole reason the fixture exists.
//
// `45a6efd` was this exact defect one field over: observeGOP held one cadence for
// the whole stage where a ladder needs one per encoder, and it passed its test
// because ladderFixture gives every rendition identical timestamps by
// construction. A single evidence buffer for the stage would fail the same way
// and pass the same tests — three renditions interleaved into one run, finding
// agreement wherever the legs happen to share a timestamp, which for a fixture
// built from one encoder is everywhere.
//
// So restartLadder takes a *set* of tracks to restart. A restart of all of them
// is a shared encoder coming back and is a channel-level re-anchor. A restart of
// one of them is one leg's own problem and must not move the grid under the two
// that are still numbering correctly (ADR-0012). The two cases differ only in that
// argument, which is what makes the second one a real test rather than a
// restatement of the first.
//
// internal/channel's reanchor_test.go (same basename) carries this classification
// forward through the real Sink over a hand-built stream, proving stored segments
// and their Configuration agree with what the evidence buffer decided here.

// The ladder's three video legs and its audio track. The names are the ones
// examples/abr-ladder.cue declares, so a reader comparing a failure here against a
// live channel is looking at the same track set.
const (
	legLo  api.TrackID = "v540"
	legMid api.TrackID = "v720"
	legHi  api.TrackID = "v1080"
	legAud api.TrackID = "a-main"
)

// ladderGOP is 2 s at 25 fps: the baseline capture's -g 50, and exactly the
// default segment duration, so every segment opens on an IDR.
const ladderGOP = 50

// ladderPolicy is the policy internal/channel derives for a two-second channel:
// half a segment of drift is the entry trigger, eight frames of it is a verdict.
// Stated here rather than defaulted, because the defaults collapse the entry
// trigger onto the plausibility clamp and these tests are about the gap between
// the two thresholds.
func ladderPolicy() api.ClassificationPolicy {
	return api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8}
}

func ladderTracks() StageOptions {
	return StageOptions{
		SegmentDuration: 2 * VideoTimescale,
		ChunkDuration:   500 * time.Millisecond,
		Classification:  ladderPolicy(),
		Tracks: map[api.TrackID]Track{
			legLo:  {Timescale: VideoTimescale, Video: true},
			legMid: {Timescale: VideoTimescale, Video: true},
			legHi:  {Timescale: VideoTimescale, Video: true},
			legAud: {Timescale: AudioTimescale},
		},
	}
}

// restartLadder builds a three-leg ladder plus audio that runs cleanly for
// restartAt frames and then restarts the named tracks: their PTS returns to zero
// while their arrival stamps carry on, which is what an encoder coming back
// actually looks like on the wire. Tracks not named keep counting.
//
// Units are emitted in arrival order across all four tracks, the way a merged
// trunk delivers them, so a stage holding one run for the whole stage would see
// them interleaved exactly as a live ladder interleaves them.
func restartLadder(restartAt, frames int, restarted ...api.TrackID) []api.MediaUnit {
	return restartLadderLeadingAudio(restartAt, frames, 0, restarted...)
}

// skewedLadder is the same three legs and audio, never restarting, with each leg's
// timestamps offset by its own mux's start phase.
//
// A pre-encoded ladder is N transport streams and not one (ADR-0012), and each of
// them was numbered by its own muxer: the same source picture therefore carries a
// *different* timestamp on each leg, differing by whatever sub-frame offset each
// mux happened to start on. Nothing about that is a fault — every leg's own
// timeline advances by exactly one frame duration per frame — and it is what the
// committed ffmpeg command produces. Measured against it, with three `-f mpegts`
// outputs from one process over one source: the leg carrying the audio numbered its
// video 1920 ticks off its two siblings', which is one AAC frame at 48 kHz on the
// 90 kHz transport clock.
//
// It is a separate constructor rather than a parameter on restartLadder because the
// two fixtures answer different questions and share only their shape: a restart is
// about the anchor moving, and this is about what one leg's timestamps are worth as
// a measurement of another leg's.
func skewedLadder(frames int, skew map[api.TrackID]int64) []api.MediaUnit {
	return ladderUnits(ladderShape{frames: frames, skew: skew})
}

// restartLadderLeadingAudio is restartLadder with the resumed video starting lead
// source ticks after its own zero, so the audio track comes back that far *ahead*
// of the IDR the anchor is snapped from.
//
// That is TIME-4's interleaving as a mux performs it: units go on the wire in
// presentation order across tracks, so the AAC frame whose time falls between the
// last picture of the old run and the first of the new one is emitted first, and
// its timestamp sits below the one ADR-0002 pins the new Interval to. A lead of
// zero is the ordinary fixture, where every track resumes on the same instant and
// the question never comes up.
//
// The lead is put on the video rather than expressed as a negative audio
// timestamp because that is what is on the wire, and because a negative PTS is a
// second thing for a reader of this fixture to keep in their head for no gain.
func restartLadderLeadingAudio(restartAt, frames int, lead int64, restarted ...api.TrackID) []api.MediaUnit {
	return ladderUnits(ladderShape{restartAt: restartAt, frames: frames, lead: lead}, restarted...)
}

// ladderShape is what the three constructors above vary. It is a struct rather than
// three more positional arguments because a call site reading
// (100, 150, 0, nil, legLo) says nothing about which number is which.
type ladderShape struct {
	restartAt int
	frames    int

	// lead is how far the resumed video starts after its own zero. See
	// restartLadderLeadingAudio.
	lead int64

	// skew is each leg's own mux start phase, in source ticks. See skewedLadder.
	skew map[api.TrackID]int64
}

func ladderUnits(shape ladderShape, restarted ...api.TrackID) []api.MediaUnit {
	restartAt, frames, lead := shape.restartAt, shape.frames, shape.lead

	restarting := map[api.TrackID]bool{}
	for _, track := range restarted {
		restarting[track] = true
	}

	// PTS as a function of the frame index, per track: continuous before the
	// restart, and counted from zero again after it for the tracks that restarted.
	// The leg's own mux phase rides on both, because a restart re-uses the mux.
	videoPTS := func(track api.TrackID, frame int) int64 {
		if restarting[track] && frame >= restartAt {
			return int64(frame-restartAt)*videoStep + lead + shape.skew[track]
		}
		return int64(frame)*videoStep + shape.skew[track]
	}

	var units []api.MediaUnit
	for frame := range frames {
		// Arrival is the same instant for every leg: one encoder, one mux, one
		// wall clock. That is what makes the per-leg PTS the only thing that
		// differs between the two cases these tests compare.
		arrival := stageEpoch.Add(time.Duration(int64(frame)*videoStep) * time.Second /
			time.Duration(MPEG2TSTimescale))

		for _, track := range []api.TrackID{legLo, legMid, legHi} {
			// A restart begins on an IDR — a decoder joining the new stream has
			// nowhere else to start — so the restart frame is one whether or not
			// the cadence would have put one there.
			randomAccess := frame%ladderGOP == 0
			if restarting[track] && frame == restartAt {
				randomAccess = true
			}
			units = append(units, api.MediaUnit{
				TrackID:      track,
				PTS:          videoPTS(track, frame),
				DTS:          videoPTS(track, frame),
				ArrivalTS:    arrival,
				RandomAccess: randomAccess,
			})
		}

		// Audio at 48 kHz rides between the video frames. Its own frame cadence
		// does not divide the video's, so the count is derived from elapsed time
		// rather than from the frame index: roughly two AAC frames per video one.
		for _, pts := range audioBetween(frame) {
			source := pts
			if restarting[legAud] && frame >= restartAt {
				source = pts - int64(restartAt)*videoStep
			}
			units = append(units, api.MediaUnit{
				TrackID:      legAud,
				PTS:          source,
				DTS:          source,
				ArrivalTS:    stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)),
				RandomAccess: true,
			})
		}
	}
	return units
}

// audioBetween lists the AAC frame timestamps that fall inside one video frame's
// span, on the 90 kHz transport clock.
func audioBetween(frame int) []int64 {
	from, to := int64(frame)*videoStep, int64(frame+1)*videoStep
	var stamps []int64
	for pts := ((from + audioStep - 1) / audioStep) * audioStep; pts < to; pts += audioStep {
		stamps = append(stamps, pts)
	}
	return stamps
}

// TestTheWholeLadderRestartingReanchorsTheChannel is Phase 4's re-anchor, on the
// shape it exists for: one ffmpeg over a shared source is restarted, so every leg
// and the audio reset their timestamps together. The anchor is re-established, the
// grid does not move, and the boundary lands on the first unit of the run rather
// than on whichever unit the verdict arrived with.
func TestTheWholeLadderRestartingReanchorsTheChannel(t *testing.T) {
	t.Parallel()
	const restartAt = 100 // four seconds in, on a GOP boundary

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	units := restartLadder(restartAt, 150, legLo, legMid, legHi, legAud)
	placed := runStage(t, units, options)

	before, after := splitAtRestart(placed, restartAt)
	if len(before) == 0 || len(after) == 0 {
		t.Fatalf("the fixture placed %d units before the restart and %d after", len(before), len(after))
	}

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v", len(boundaries), describe(boundaries))
	}

	boundary := boundaries[0]
	if boundary.Unit.ParamSets != nil {
		t.Error("the boundary unit restates a parameter set, so the sink would reconfigure; want a plain re-anchor")
	}
	if boundary.Unit.PTS != 0 {
		t.Errorf("the boundary landed on pts %d, want 0 — the first unit of the run, not where the verdict fell",
			boundary.Unit.PTS)
	}
	if !boundary.Unit.RandomAccess {
		t.Error("the boundary landed on a unit that is not a random access point, so no segment can start there")
	}

	// TIME-1: the anchor moves, the grid does not. availabilityStartTime is the
	// grid's origin, and a re-anchor that moved it would renumber every segment
	// the Configuration had already written.
	if got, want := after[0].Grid.Config(), before[0].Grid.Config(); got != want {
		t.Errorf("the grid moved across the re-anchor:\n got %+v\nwant %+v", got, want)
	}
	if before[0].Anchor == after[0].Anchor {
		t.Error("the anchor did not move, so nothing was re-anchored")
	}

	// The re-anchored units land where their own arrival says they belong. That is
	// the whole point of re-anchoring rather than concealing: a restart's PTS reset
	// would otherwise put four seconds of media two segments in the past.
	trackGrid, err := after[0].Grid.Track(VideoTimescale)
	if err != nil {
		t.Fatalf("Track(%d): %v", VideoTimescale, err)
	}
	arrival := after[0].Grid.TicksSince(boundary.Unit.ArrivalTS, VideoTimescale)
	if got, want := boundary.Segment, trackGrid.Segment(arrival); got != want {
		t.Errorf("the re-anchored run opens segment %d, want %d — the position its arrival names", got, want)
	}

	// Nothing was dropped. The held units *are* the tail that would otherwise
	// have had to be un-written, which is what lets "confirm before you boundary"
	// and "boundaries truncate at the change" both hold at once (ADR-0008).
	if len(report.implausible) != 0 {
		t.Errorf("the stage refused %d units across a re-anchor it accepted, want 0", len(report.implausible))
	}
	if got := placedOn(placed, legMid); got != 150 {
		t.Errorf("v720 placed %d units, want all %d — a re-anchor drops nothing", got, 150)
	}
}

// TestOneLegRestartingAloneNeverMovesTheGridUnderTheOthers is the case a single
// evidence buffer for the whole stage cannot get right, and the reason the buffer
// is per track.
//
// An anchor is one per Interval and maps the whole Configuration, so breaking it
// is a channel-level act. One leg of a pre-encoded ladder coming back on its own
// is not a channel-level fact: the other two renditions are still numbering
// correctly against the anchor in force, and moving it for the third would break
// them to fix it. ADR-0012 makes that leg degraded instead.
func TestOneLegRestartingAloneNeverMovesTheGridUnderTheOthers(t *testing.T) {
	t.Parallel()
	const restartAt = 100

	var logged bytes.Buffer
	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	// Small enough that the refusal happens inside the fixture rather than after
	// it. The bound is what turns "held forever" into "this leg produces nothing",
	// and a test that never reached it would be asserting on the holding.
	options.MaxSuspect = 16

	units := restartLadder(restartAt, 150, legLo)
	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("one leg's restart opened %d boundaries, want 0: %v",
			len(boundaries), describe(boundaries))
	}

	// The two healthy legs and the audio are untouched: every unit placed, and
	// none of them refused.
	for _, track := range []api.TrackID{legMid, legHi} {
		if got, want := placedOn(placed, track), 150; got != want {
			t.Errorf("%s placed %d of %d units; a sibling's restart must cost it nothing", track, got, want)
		}
	}

	// The restarted leg stops producing rather than producing at stale positions.
	// Emitting its units against the anchor in force would put them two segments
	// behind, where this Configuration has already written.
	lo := placedOn(placed, legLo)
	if lo == 150 {
		t.Error("v540 placed every unit, so its restarted run was emitted against an anchor that cannot place it")
	}
	if lo < restartAt {
		t.Errorf("v540 placed %d units, want at least the %d before its restart", lo, restartAt)
	}

	// And it is counted, on that track alone, so the degradation is visible rather
	// than silent.
	//
	// On refuse's own series and not on the plausibility clamp's (#233). This
	// leg's timestamps are not implausible — they corroborate each other, which
	// is what made the verdict a re-anchor — and what is being reported is that
	// this *node* would not act on them, because ADR-0012 will not let one leg
	// move the grid under two that still agree. An operator who read that as
	// "corrupt timestamps upstream" would go and look at a working encoder.
	if len(report.unanchorable) == 0 {
		t.Error("the restarted leg's refused units were not reported, so the leg goes quiet without a signal")
	}
	if len(report.implausible) != 0 {
		t.Errorf("the stage called %d of the restarted leg's units implausible; a corroborated "+
			"run this node declined to act on is not a corrupt timestamp",
			len(report.implausible))
	}
	for _, refused := range report.unanchorable {
		if refused.track != legLo {
			t.Errorf("the stage refused a unit on %s; only the restarted leg may lose units", refused.track)
		}
	}

	// One WARN names the leg (#1262, decision O3), with no offset: the run is
	// on another timeline altogether, and its distance to a boundary of this
	// map says nothing (decision 4 of 2026-10-28 on PR #1449).
	if warned := linesNaming(logged.String(), leftBand, legLo); len(warned) != 1 || strings.Contains(warned[0], "offset=") {
		t.Errorf("the restarted leg's refusal wrote %q, want one WARN naming v540 with no offset", warned)
	}
}

// TestALoneAnomalyIsConcealedAndNeverBoundaryed is ADR-0008's first row, driven
// through the live buffer rather than through classify alone: one unit's timestamp
// jumped and the stream carried on exactly where it was, so there is nothing to
// corroborate and no boundary to open.
//
// The unit itself is a lone timestamp outlier (#727): its one timestamp left
// the timeline its neighbours agree on by more than DriftTolerance, which is a
// corrupt timestamp, so it is counted implausible and dropped rather than
// placed a position off. It used to be placed, and below the clamp that held
// its track in the pacer behind it; repairing it from its neighbours instead
// would be re-stamping it, which this build never does (the build's choice,
// epic #1254 decision 10).
func TestALoneAnomalyIsConcealedAndNeverBoundaryed(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	units := restartLadder(0, 150)
	// One video frame on one leg, four seconds off its neighbours: past the
	// entry trigger, nowhere near the plausibility clamp.
	moved := 0
	for i := range units {
		if units[i].TrackID == legMid && units[i].PTS == int64(100)*videoStep {
			units[i].PTS += 4 * MPEG2TSTimescale
			units[i].DTS = units[i].PTS
			moved++
		}
	}
	if moved != 1 {
		t.Fatalf("the fixture moved %d units, want exactly 1", moved)
	}

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("a lone anomaly opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if len(report.implausible) != 1 {
		t.Errorf("the lone outlier was counted implausible %d times, want once", len(report.implausible))
	}
	if got, want := placedOn(placed, legMid), 149; got != want {
		t.Errorf("%s placed %d of 150 units, want %d: the outlier alone is dropped", legMid, got, want)
	}
}

// TestATransportFlagWithIntactTimingIsConcealed: internal/demux raises
// Discontinuity on a continuity-counter break, which ordinary datagram loss
// produces on a feed whose timestamps never moved. Such a unit is evidence and is
// held — but for one unit, until the next agreeing one concludes the run — and it
// must never become a boundary.
func TestATransportFlagWithIntactTimingIsConcealed(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	units := restartLadder(0, 60)
	flagged := 0
	for i := range units {
		if units[i].TrackID == legMid && units[i].PTS == int64(30)*videoStep {
			units[i].Discontinuity = true
			flagged++
		}
	}
	if flagged != 1 {
		t.Fatalf("the fixture flagged %d units, want exactly 1", flagged)
	}

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("a continuity break opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if got, want := placedOn(placed, legMid), 60; got != want {
		t.Errorf("v720 placed %d of %d units; a flagged unit whose timing is intact is content", got, want)
	}
	if len(report.implausible) != 0 {
		t.Errorf("a flagged unit was refused %d times, want 0", len(report.implausible))
	}
}

// splice is a 25 fps video track whose timestamps step jump ticks more than a
// frame at frame at, with that unit flagged as the demuxer flags it: a
// signalled one carries both flags, a detected one Discontinuity alone.
func splice(frames, at int, jump int64, signalled bool, offsets ...int64) []api.MediaUnit {
	units := jumpStream(frames, at, jump, offsets...)
	units[at].Discontinuity, units[at].SignalledDiscontinuity = true, signalled
	return units
}

// TestASignalledStepInsideTheToleranceReanchors is #1062's criterion 2: an
// encoder that signals its discontinuity and steps its timestamps 100 ms, well
// inside d/2, opens a new Interval. Before #1062 the step arm and the anchor's
// margin both absorbed it, so the splice was placed 100 ms off the grid and
// never boundaried. On a mid-GOP splice the boundary waits for the next IDR,
// and the frames before it are the old Interval's partial GOP; every frame from
// the IDR on is placed, none of them taken for the closed Interval's tail.
// A step of 1.6 frames re-anchors too: one frame is a step within half of the
// track's previous one (#1062), and TestASignalledNextFrameIsConcealedAndADetectedStepIsJudgedByItsIDRs
// holds the 1.4-frame step on the other side of that half.
func TestASignalledStepInsideTheToleranceReanchors(t *testing.T) {
	t.Parallel()
	const (
		frames = 300
		jump   = MPEG2TSTimescale / 10 // 100 ms, inside d/2 = 1 s
	)
	for _, tc := range []struct {
		name    string
		at      int
		jump    int64
		offsets []int64
	}{
		{"at an IDR", 2 * ladderGOP, jump, nil},
		{"mid-GOP", 2*ladderGOP + 13, jump, nil},
		{"reordered", 2 * ladderGOP, jump, []int64{2, 4, 1, 3}},
		{"a step of 1.6 frames, at an IDR", 2 * ladderGOP, videoStep * 3 / 5, nil},
		{"a step of 1.6 frames, mid-GOP", 2*ladderGOP + 13, videoStep * 3 / 5, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := videoOnly()
			options.Classification = ladderPolicy()
			units := splice(frames, tc.at, tc.jump, true, tc.offsets...)

			placed := runStage(t, units, options)

			boundaries := boundaryUnits(placed)
			if len(boundaries) != 1 {
				t.Fatalf("a signalled step of %d ticks opened %d boundaries, want exactly 1: %v",
					videoStep+tc.jump, len(boundaries), describe(boundaries))
			}
			idr := (tc.at + ladderGOP - 1) / ladderGOP * ladderGOP
			if got, want := boundaries[0].Unit.DTS, units[idr].DTS; got != want {
				t.Errorf("the boundary is at dts %d, want %d: the first IDR from the splice on", got, want)
			}
			if got, want := placedOn(placed, "v720"), frames-(idr-tc.at); got != want {
				t.Errorf("v720 placed %d of %d units, want %d: all but the partial GOP before the IDR",
					got, frames, want)
			}
		})
	}
}

// TestASignalledNextFrameIsConcealedAndADetectedStepIsJudgedByItsIDRs is
// #1062's criterion 3: a signalled unit that is its track's next frame is
// concealed, at a frame rate whose steps are a whole frame and at one whose
// steps alternate by a tick. A step of 1.4 frames, within half of the previous
// step of one frame (#1062's "one frame"), is concealed where it lands, but it
// leaves the next IDR 0.4 frames late and the frame after it as late, a shift
// that persists: that IDR opens the Interval (epic #1254 decision 14, the jump
// wins). And the 100 ms step that re-anchors on its flag
// when signalled does not re-anchor on its flag when only the demuxer's loss
// detection raised it (the case TestATransportFlagWithIntactTimingIsConcealed
// pins at no step). Since #1077's decision it re-anchors on its IDRs instead:
// the step leaves them 100 ms off their boundaries, so the Interval opens at
// the first IDR of the position after it, not at the step.
func TestASignalledNextFrameIsConcealedAndADetectedStepIsJudgedByItsIDRs(t *testing.T) {
	t.Parallel()
	const frames = 300
	// 59.94 fps on the 90 kHz clock, steps of 1501 and 1502 ticks, on the
	// 2.002 s segment that is a whole number of its frames.
	fractional := videoOnly()
	fractional.FrameRate = api.Rational{Num: 60000, Den: 1001}
	fractional.SegmentDuration = 2002 * VideoTimescale / 1000
	var fractionalUnits []api.MediaUnit
	for n := range int64(frames) {
		dts := (n*2*MPEG2TSTimescale*1001/60000 + 1) / 2
		fractionalUnits = append(fractionalUnits, api.MediaUnit{
			TrackID: "v720", PTS: dts, DTS: dts,
			ArrivalTS:    stageEpoch.Add(time.Duration(n) * 1001 * time.Second / 60000),
			RandomAccess: n%60 == 0,
		})
	}
	fractionalUnits[133].Discontinuity, fractionalUnits[133].SignalledDiscontinuity = true, true

	detected := splice(frames, 2*ladderGOP+13, MPEG2TSTimescale/10, false)
	for _, tc := range []struct {
		name    string
		options StageOptions
		units   []api.MediaUnit
		opensAt int // the unit the one Interval opens on, or -1 for none
	}{
		{"signalled, the next frame", videoOnly(), splice(frames, 2*ladderGOP+13, 0, true), -1},
		{"signalled, the next frame at a fractional rate", fractional, fractionalUnits, -1},
		{"signalled, a step of 1.4 frames", videoOnly(), splice(frames, 2*ladderGOP+13, videoStep*2/5, true), 3 * ladderGOP},
		{"detected, 100 ms", videoOnly(), detected, 3 * ladderGOP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := tc.options
			options.Classification = ladderPolicy()

			placed := runStage(t, tc.units, options)

			boundaries := boundaryUnits(placed)
			if want := min(tc.opensAt+1, 1); len(boundaries) != want {
				t.Fatalf("%s opened %d boundaries, want %d: %v", tc.name, len(boundaries), want, describe(boundaries))
			}
			if tc.opensAt >= 0 && boundaries[0].Unit.DTS != tc.units[tc.opensAt].DTS {
				t.Errorf("the Interval opens at dts %d, want %d: the first IDR off its boundary, not the step",
					boundaries[0].Unit.DTS, tc.units[tc.opensAt].DTS)
			}
			if got := placedOn(placed, "v720"); got != frames {
				t.Errorf("v720 placed %d of %d units; a concealed unit is content", got, frames)
			}
		})
	}
}

// spliceLadder is the ladder's three video legs and audio, every track's
// timestamps stepped by jump at frame at and arriving at their cadence
// throughout. Each leg named in flagged carries the signal on its first unit
// from flagged[leg] on, which lets one leg's splice land a few frames late.
func spliceLadder(frames, at int, jump int64, flagged map[api.TrackID]int) []api.MediaUnit {
	var units []api.MediaUnit
	for frame := range frames {
		arrival := stageEpoch.Add(time.Duration(int64(frame)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
		for _, track := range []api.TrackID{legLo, legMid, legHi} {
			splice, signalled := flagged[track]
			if !signalled {
				splice = at
			}
			dts := int64(frame) * videoStep
			if frame >= splice {
				dts += jump
			}
			unit := api.MediaUnit{TrackID: track, PTS: dts, DTS: dts, ArrivalTS: arrival, RandomAccess: frame%ladderGOP == 0}
			unit.Discontinuity = signalled && frame == splice
			unit.SignalledDiscontinuity = unit.Discontinuity
			units = append(units, unit)
		}
		for _, pts := range audioBetween(frame) {
			dts := pts
			if frame >= at {
				dts += jump
			}
			units = append(units, api.MediaUnit{TrackID: legAud, PTS: dts, DTS: dts, RandomAccess: true,
				ArrivalTS: stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale))})
		}
	}
	return units
}

// TestASignalledSpliceOnALadderOpensOneInterval is #1062 on one transport
// stream carrying a ladder, where every leg steps 100 ms at one splice.
// Flagged on every video leg, it opens one Interval: also when one leg's flag
// lands later than Debounce frames after the others' but before their IDR,
// since a signalled run is concealed only once it holds an IDR (lead's
// decision, 2026-10-15).
// Flagged on one leg alone, the PCR PID's, as ISO/IEC 13818-1 gives the
// indicator its time-base meaning, or on two legs and not the third, it opens
// one Interval too: the unflagged legs' step moves their IDRs off their
// boundaries, which re-anchors since #1073, and a flagged leg that cannot break
// the anchor waits for the leg that can rather than being concealed under it.
// Before #1073 those two were concealed, and the splice cost every later video
// position at the output. Refused instead, the flagged leg lost its whole
// evidence buffer, 256 units of one rendition (#1072's review).
func TestASignalledSpliceOnALadderOpensOneInterval(t *testing.T) {
	t.Parallel()
	const (
		frames = 900
		at     = 2*ladderGOP + 13
		jump   = MPEG2TSTimescale / 10
	)
	every := map[api.TrackID]int{legLo: at, legMid: at, legHi: at}
	for _, tc := range []struct {
		name    string
		flagged map[api.TrackID]int
		// signalled: the Interval opens on the signal, so each leg drops the
		// partial GOP from its flag to the first IDR, as one track's signalled
		// step does (TestASignalledStepInsideTheToleranceReanchors). A leg
		// concealed before its run held that IDR places those frames instead,
		// 100 ms off, and only its misplaced IDR re-anchors (#1073).
		signalled bool
	}{
		{"every video leg", every, true},
		{"every video leg, one a frame late", map[api.TrackID]int{legLo: at, legMid: at, legHi: at + 1}, true},
		{"every video leg, one 7 frames late", map[api.TrackID]int{legLo: at, legMid: at, legHi: at + 7}, true},
		{"every video leg, one 20 frames late", map[api.TrackID]int{legLo: at, legMid: at, legHi: at + 20}, true},
		{"one leg", map[api.TrackID]int{legMid: at}, false},
		{"two legs, the third unflagged", map[api.TrackID]int{legLo: at, legHi: at + 3}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			report := &recordingReporter{}
			options := ladderTracks()
			options.Report = report

			placed := runStage(t, spliceLadder(frames, at, jump, tc.flagged), options)

			if boundaries := boundaryUnits(placed); len(boundaries) != 1 {
				t.Fatalf("the splice opened %d boundaries, want 1: %v", len(boundaries), describe(boundaries))
			}
			for leg, flag := range tc.flagged {
				idr := (flag + ladderGOP - 1) / ladderGOP * ladderGOP
				if got, want := placedOn(placed, leg), frames-(idr-flag); tc.signalled && got != want {
					t.Errorf("%s placed %d of %d units, want %d: all but the partial GOP from its flag to the IDR",
						leg, got, frames, want)
				}
			}
			if len(report.unanchorable) != 0 {
				t.Errorf("%d units were refused as unanchorable, want none", len(report.unanchorable))
			}
		})
	}
}

// TestASignalledSpliceOnOneLegAloneIsRefusedNotReanchored is #1062's concealment of a
// splice one ladder leg cannot break the anchor for: that leg alone steps
// 100 ms and signals it, while the other legs and the audio stay on the
// anchor's timeline. The flagged leg is not the reference, so it may not move
// the map (ADR-0012; #1262), and once its run holds an IDR it is concealed as
// before #1062: no Interval opens, and its run is not refused as a whole
// evidence buffer, 256 units (probe A5 of epic #1060's coverage audit, #1113).
// 100 ms is more than a frame late, so its keyframes open no position on the
// map: from the first that persists a segment, the leg is outside the band, and
// its media is refused and counted on its own series, where it was placed into
// positions the packager dropped whole. Nothing is lost silently, and no other
// track loses a unit.
func TestASignalledSpliceOnOneLegAloneIsRefusedNotReanchored(t *testing.T) {
	t.Parallel()
	const (
		frames = 900
		at     = 2*ladderGOP + 13
	)
	continuous := spliceLadder(frames, at, 0, nil)
	stepped := spliceLadder(frames, at, MPEG2TSTimescale/10, map[api.TrackID]int{legMid: at})
	units := continuous
	for i := range units {
		if units[i].TrackID == legMid {
			units[i] = stepped[i]
		}
	}
	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("one leg's splice opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if got, refused := placedOn(placed, legMid), len(report.unanchorable); refused == 0 || got+refused != frames {
		t.Errorf("%s placed %d and refused %d of %d units, want the rest refused once outside the band",
			legMid, got, refused, frames)
	}
	if got := placedOn(placed, legMid); got < at {
		t.Errorf("%s placed %d units, want at least the %d before its splice", legMid, got, at)
	}
	for _, refused := range report.unanchorable {
		if refused.track != legMid {
			t.Errorf("a unit of %s was refused; only the leg outside the band may lose units", refused.track)
		}
	}
	for _, leg := range []api.TrackID{legLo, legHi} {
		if got := placedOn(placed, leg); got != frames {
			t.Errorf("%s placed %d of %d units", leg, got, frames)
		}
	}
}

// TestASignalledRestartKeepsTheRetiredTailOut is #186's retired audio tail
// with the restart signalled on every video leg. The restart's timeline goes
// back, not a step inside the tolerance, so breakAnchor still sets the
// abandoned timeline aside and the tail is dropped, not placed through the new
// anchor: the continues() half of holdingSplice.
func TestASignalledRestartKeepsTheRetiredTailOut(t *testing.T) {
	t.Parallel()
	const restartAt, delay, tail = 100, 12, 6
	units := strandingLadder(restartAt, 200, delay, tail)
	for i := range units {
		if units[i].TrackID != legAud && units[i].DTS == 0 && units[i].ArrivalTS.After(stageEpoch) {
			units[i].Discontinuity, units[i].SignalledDiscontinuity = true, true
		}
	}

	placed := runStage(t, units, ladderTracks())

	stale := 0
	for _, unit := range placed {
		if unit.Unit.TrackID == legAud && unit.Unit.PTS >= int64(restartAt)*videoStep {
			stale++
		}
	}
	if stale != 0 {
		t.Errorf("%d units of the retired audio tail were placed through the new anchor, want 0", stale)
	}
}

// TestARestartRestatingItsParameterSetsIsAReconfigureBoundary: which of ADR-0008's
// two boundaries a corroborated run is depends on whether a parameter set rode in
// with it — and whether that epoch is *new* is a question only the open
// Configuration can answer, so the stage states what arrived and stops there.
func TestARestartRestatingItsParameterSetsIsAReconfigureBoundary(t *testing.T) {
	t.Parallel()
	const restartAt = 100

	units := restartLadder(restartAt, 150, legLo, legMid, legHi, legAud)
	stated := 0
	for i := range units {
		if units[i].PTS == 0 && units[i].RandomAccess && i > 10 {
			units[i].ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
			stated++
		}
	}
	if stated == 0 {
		t.Fatal("the fixture restated no parameter sets")
	}

	placed := runStage(t, units, ladderTracks())

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v", len(boundaries), describe(boundaries))
	}
	if boundaries[0].Unit.ParamSets == nil {
		t.Error("the boundary unit carries no parameter-set epoch, so the sink would re-anchor; want a reconfigure")
	}
}

// wrapped puts units ahead of the 33-bit rollover by base ticks and folds them
// onto the modulus, as a transport stream carries them: a unit whose timeline
// would read t reads (t + base) mod 2^33 on the wire.
func wrapped(units []api.MediaUnit, base int64) []api.MediaUnit {
	for i := range units {
		units[i].PTS = (units[i].PTS + base) % ptsWrap
		units[i].DTS = (units[i].DTS + base) % ptsWrap
	}
	return units
}

// wrapStream is a 25 fps video track crossing the rollover at frame wrapAt,
// mid-GOP, which is where a real wrap lands. jump is added to every unit from
// wrapAt on, and offsets, cycled, put each PTS that many frames ahead of its DTS.
func wrapStream(frames, wrapAt int, jump int64, offsets ...int64) []api.MediaUnit {
	return wrapped(jumpStream(frames, wrapAt, jump, offsets...), ptsWrap-int64(wrapAt)*videoStep)
}

// jumpStream is wrapStream before the fold: a 25 fps video track whose
// timestamps step by jump more than a frame at frame at, arriving at its frame
// cadence throughout, as a splice's do.
func jumpStream(frames, at int, jump int64, offsets ...int64) []api.MediaUnit {
	if len(offsets) == 0 {
		offsets = []int64{0}
	}
	var units []api.MediaUnit
	for frame := range frames {
		dts := int64(frame) * videoStep
		if frame >= at {
			dts += jump
		}
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     dts + offsets[frame%len(offsets)]*videoStep,
			DTS:     dts,
			ArrivalTS: stageEpoch.Add(time.Duration(int64(frame)*videoStep) * time.Second /
				time.Duration(MPEG2TSTimescale)),
			RandomAccess: frame%ladderGOP == 0,
		})
	}
	return units
}

// TestAThirtyThreeBitWrapContinuesTheInterval is TIME-8's wrap made a
// continuation (#1061): a track whose PTS and DTS cross 2^33 mid-GOP places every
// unit, opens no boundary, and hands the packager timestamps that keep counting
// past 2^33, since it maps each unit through the anchor again from its own.
//
// It was TestAThirtyThreeBitWrapReanchorsRatherThanGoingSilent: the wrap
// re-anchored, at the cost of one Interval and the partial GOP up to the next
// IDR every 26.5 hours.
func TestAThirtyThreeBitWrapContinuesTheInterval(t *testing.T) {
	t.Parallel()
	const (
		frames = 200
		wrapAt = 113 // mid-GOP: the nearest IDR is at frame 150
	)

	options := videoOnly()
	options.Classification = ladderPolicy()

	units := wrapStream(frames, wrapAt, 0)
	if units[wrapAt].PTS != 0 || units[wrapAt].RandomAccess {
		t.Fatalf("the fixture wraps to pts %d (IDR %t), want 0 mid-GOP",
			units[wrapAt].PTS, units[wrapAt].RandomAccess)
	}

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("a wrap opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if got := placedOn(placed, "v720"); got != frames {
		t.Errorf("v720 placed %d of %d units across the wrap", got, frames)
	}
	assertUnwrapped(t, placed)
	if last := placed[len(placed)-1].Unit; last.DTS <= ptsWrap {
		t.Errorf("the last unit left the stage at dts %d, want it past 2^33", last.DTS)
	}
}

// TestAReorderedThirtyThreeBitWrapContinuesTheInterval is the wrap on a stream
// with B-frames, where PTS leads DTS and so crosses 2^33 a few units before DTS
// does: PTS is unwound against the unwrapped DTS, not on DTS's counter alone.
func TestAReorderedThirtyThreeBitWrapContinuesTheInterval(t *testing.T) {
	t.Parallel()
	const (
		frames = 200
		wrapAt = 113
	)

	options := videoOnly()
	options.Classification = ladderPolicy()

	units := wrapStream(frames, wrapAt, 0, 2, 4, 1, 3)
	if units[wrapAt-1].PTS >= units[wrapAt-1].DTS {
		t.Fatalf("the fixture's PTS does not wrap ahead of its DTS: pts %d, dts %d",
			units[wrapAt-1].PTS, units[wrapAt-1].DTS)
	}

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("a reordered wrap opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if got := placedOn(placed, "v720"); got != frames {
		t.Errorf("v720 placed %d of %d units across the wrap", got, frames)
	}
	assertUnwrapped(t, placed)
}

// TestAWrapPlusAJumpStillReanchors is the other half of the rule: a step that is
// not one frame modulo 2^33, here the wrap plus five seconds, is the
// discontinuity it would be without the wrap, and re-anchors.
func TestAWrapPlusAJumpStillReanchors(t *testing.T) {
	t.Parallel()
	const (
		frames = 300
		wrapAt = 113
	)

	options := videoOnly()
	options.Classification = ladderPolicy()

	placed := runStage(t, wrapStream(frames, wrapAt, 5*MPEG2TSTimescale), options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("a wrap plus 5 s opened %d boundaries, want exactly 1: %v",
			len(boundaries), describe(boundaries))
	}
	if !boundaries[0].Unit.RandomAccess {
		t.Error("the boundary landed on a non-IDR, so no segment can start there")
	}
}

// TestALadderWrappingAtDifferentUnitsKeepsOneInterval crosses the rollover on a
// ladder whose tracks reach it at different units: the audio first, then two
// legs, then a frame later the leg whose mux phase puts it behind. Each track's
// counter is its own, so none of them reads its neighbour's wrap as a break.
func TestALadderWrappingAtDifferentUnitsKeepsOneInterval(t *testing.T) {
	t.Parallel()
	const (
		frames = 200
		wrapAt = 113
	)

	units := wrapped(skewedLadder(frames, wrapSkew), ptsWrap-int64(wrapAt)*videoStep+wrapPast)

	// The first unit of each track past the wrap, in arrival order.
	first := map[api.TrackID]int{}
	for i, unit := range units {
		if _, seen := first[unit.TrackID]; !seen && unit.DTS < ptsWrap/2 {
			first[unit.TrackID] = i
		}
	}
	inOrder := first[legAud] < first[legMid] && first[legMid] < first[legLo] &&
		units[first[legAud]].ArrivalTS.Before(units[first[legMid]].ArrivalTS) &&
		units[first[legMid]].ArrivalTS.Before(units[first[legLo]].ArrivalTS)
	if !inOrder {
		t.Fatalf("the fixture's tracks do not wrap audio first, then a leg a frame ahead of another: %v", first)
	}

	placed := runStage(t, units, ladderTracks())

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("a ladder wrap opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	for _, track := range []api.TrackID{legLo, legMid, legHi, legAud} {
		want := 0
		for _, unit := range units {
			if unit.TrackID == track {
				want++
			}
		}
		if got := placedOn(placed, track); got != want {
			t.Errorf("%s placed %d of %d units across the wrap", track, got, want)
		}
	}
	assertUnwrapped(t, placed)
}

// wrapSkew and wrapPast are the wrap fixtures' mux phases and how far past the
// rollover the unwrapped timeline sits at wrapAt: the audio frame before wrapAt
// crosses first, v720 and v1080 at wrapAt, and v540, 19.4 ms behind, a frame
// later. Every leg keeps inside the band of the map whichever of them gives it,
// its keyframes opening their positions (#1262): v540 33 ms behind, as these
// fixtures had it, sat in the position before and was refused.
var wrapSkew = map[api.TrackID]int64{legHi: 1500, legLo: -1750}

const wrapPast = 1720

// wrapLadder is TestALadderWrappingAtDifferentUnitsKeepsOneInterval's fixture
// with v540's units kept only where keep says so, by arrival since the start,
// and the number kept.
func wrapLadder(keep func(arrival time.Duration) bool) ([]api.MediaUnit, int) {
	const (
		frames = 500
		wrapAt = 113 // 4.52 s in
	)
	var units []api.MediaUnit
	kept := 0
	for _, unit := range wrapped(skewedLadder(frames, wrapSkew), ptsWrap-int64(wrapAt)*videoStep+wrapPast) {
		if unit.TrackID == legLo {
			if !keep(unit.ArrivalTS.Sub(stageEpoch)) {
				continue
			}
			kept++
		}
		units = append(units, unit)
	}
	return units, kept
}

// TestALegWhoseInputDropsAcrossTheWrapComesBack is a leg whose input is lost
// from 4.0 s to 5.6 s, across the wrap at 4.52 s, longer than the step
// tolerance: its first unit back continues its own last one by neither a frame
// nor a frame modulo 2^33. It comes back on its siblings' counter, and the
// outage is the hole it is rather than a leg refused for good.
func TestALegWhoseInputDropsAcrossTheWrapComesBack(t *testing.T) {
	t.Parallel()
	units, kept := wrapLadder(func(arrival time.Duration) bool {
		return arrival < 4*time.Second || arrival >= 5600*time.Millisecond
	})

	placed := runStage(t, units, ladderTracks())

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Errorf("a leg back across the wrap opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if got := placedOn(placed, legLo); got != kept {
		t.Errorf("%s placed %d of the %d units it was sent", legLo, got, kept)
	}
	assertUnwrapped(t, placed)
}

// TestALegThatJoinsAfterTheWrapIsPlaced is a leg whose first unit arrives 2 s
// after its siblings crossed the wrap: it has placed nothing to measure a step
// from, so it takes the counter the newest placed unit is on.
func TestALegThatJoinsAfterTheWrapIsPlaced(t *testing.T) {
	t.Parallel()
	units, kept := wrapLadder(func(arrival time.Duration) bool { return arrival >= 6520*time.Millisecond })

	placed := runStage(t, units, ladderTracks())

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Errorf("a leg joining after the wrap opened %d boundaries, want 0: %v", len(boundaries), describe(boundaries))
	}
	if got := placedOn(placed, legLo); got != kept {
		t.Errorf("%s placed %d of the %d units it was sent", legLo, got, kept)
	}
	assertUnwrapped(t, placed)
}

// TestALegAwayForMoreThanHalfAWrapComesBack is a leg whose input is lost for
// 14 hours, more than half a wrap, with no wrap at all, while its sibling keeps
// placing: its first unit back is more than 2^32 ahead of its own last one, and
// it must come back on its sibling's counter rather than a wrap behind it.
//
// Fourteen hours of frames are generated as the stage takes them, not built
// up front.
func TestALegAwayForMoreThanHalfAWrapComesBack(t *testing.T) {
	t.Parallel()
	const (
		away  = 14 * time.Hour
		frame = 40 * time.Millisecond
		after = 500 // frames after the leg is back
	)
	lostAt := 10 * time.Second
	backAt := lostAt + away
	frames := int(backAt/frame) + after

	options := ladderTracks()
	delete(options.Tracks, legHi)
	delete(options.Tracks, legAud)
	in := make(chan api.MediaUnit, 1024)
	out, err := Stage(t.Context(), in, options)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	go func() {
		defer close(in)
		for f := range frames {
			at := time.Duration(f) * frame
			for _, track := range []api.TrackID{legLo, legMid} {
				if track == legLo && at >= lostAt && at < backAt {
					continue
				}
				pts := int64(f)*videoStep + MPEG2TSTimescale
				if track == legLo {
					pts -= 3000 // its own mux phase
				}
				in <- api.MediaUnit{TrackID: track, PTS: pts, DTS: pts, ArrivalTS: stageEpoch.Add(at),
					RandomAccess: f%ladderGOP == 0}
			}
		}
	}()

	back, boundaries := 0, 0
	for unit := range out {
		if unit.Boundary {
			boundaries++
		}
		if unit.Unit.TrackID == legLo && !unit.Unit.ArrivalTS.Before(stageEpoch.Add(backAt)) {
			back++
		}
	}
	if boundaries != 0 {
		t.Errorf("a leg back after %s opened %d boundaries, want 0", away, boundaries)
	}
	if back != after {
		t.Errorf("%s placed %d of the %d units it sent after %s away", legLo, back, after, away)
	}
}

// assertUnwrapped checks what the packager reads off GridUnit.Unit: per track,
// decode times that only move forward, and a presentation time within a GOP of
// its decode time, so neither is left 2^33 behind.
func assertUnwrapped(t *testing.T, placed []GridUnit) {
	t.Helper()
	last := map[api.TrackID]int64{}
	for _, unit := range placed {
		u := unit.Unit
		if previous, ok := last[u.TrackID]; ok && u.DTS <= previous {
			t.Fatalf("%s left the stage at dts %d after %d, want it unwrapped", u.TrackID, u.DTS, previous)
		}
		last[u.TrackID] = u.DTS
		if gap := u.PTS - u.DTS; gap < 0 || gap > ladderGOP*videoStep {
			t.Fatalf("%s left the stage at pts %d, dts %d, want the pts unwrapped against the dts",
				u.TrackID, u.PTS, u.DTS)
		}
	}
}

// TestARestartOnAReorderedStreamStillReanchors is the same fact as classify's
// B-frame row, driven through the live buffer, because that is where it actually
// cost something.
//
// Every other fixture in this tree carries PTS == DTS — the committed capture's
// encoder emits no B-frames — so the whole suite was blind to picture reordering.
// The live channel was not: libx264 at its defaults emits three B-frames, the PTS
// steps swung either side of the frame duration, no two consecutive ones agreed,
// and a real encoder restart was concealed instead of re-anchored. Seven segments
// were refused by the store and the re-anchor counter never moved.
func TestARestartOnAReorderedStreamStillReanchors(t *testing.T) {
	t.Parallel()
	const restartAt = 100

	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.Report = report

	// Decode order throughout, with the presentation stamp running ahead of decode
	// by up to two frames and back again — the pattern the live encoder was
	// measured producing.
	offsets := []int64{2, 4, 1, 3}
	var units []api.MediaUnit
	for frame := range 200 {
		dts := int64(frame) * videoStep
		if frame >= restartAt {
			dts = int64(frame-restartAt) * videoStep
		}
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     dts + offsets[frame%len(offsets)]*videoStep,
			DTS:     dts,
			ArrivalTS: stageEpoch.Add(time.Duration(int64(frame)*videoStep) * time.Second /
				time.Duration(MPEG2TSTimescale)),
			RandomAccess: frame%ladderGOP == 0 || frame == restartAt,
		})
	}

	placed := runStage(t, units, options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("a restart on a reordered stream opened %d boundaries, want exactly 1: %v",
			len(boundaries), describe(boundaries))
	}
	if boundaries[0].Unit.DTS != 0 {
		t.Errorf("the boundary landed on dts %d, want 0 — the first unit of the restarted run",
			boundaries[0].Unit.DTS)
	}
	if len(report.implausible) != 0 {
		t.Errorf("the stage refused %d units across a re-anchor it accepted, want 0",
			len(report.implausible))
	}
	if got, want := placedOn(placed, "v720"), 200; got != want {
		t.Errorf("v720 placed %d of %d units", got, want)
	}
}

// TestATrackThatWasNotYetHoldingRecoversWithTheReanchor is the defect a live
// channel found and no fixture here could, because every other fixture in this
// file interleaves its tracks tightly enough that they all hold a run at once.
//
// The order matters and it is not under anyone's control. A re-anchor is decided
// by whichever video track corroborates first, and a track whose own first
// post-restart unit arrives a few milliseconds *after* that verdict was holding
// nothing when it landed — so there is no run of its own to be flushed against
// the new anchor. What it does still have is a lastPlaced from before the restart,
// and every unit it ever receives afterwards reads as a step break against it. An
// audio track cannot break the anchor itself (ADR-0002 anchors on a GOP-start
// IDR), so its run is refused at the bound and starts over, indefinitely, on
// units that were placeable all along.
//
// Measured live before the fix: the video leg recovered inside one segment while
// the audio track dropped 512 units over eleven seconds at a drift of 0.28s.
func TestATrackThatWasNotYetHoldingRecoversWithTheReanchor(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100
		frames    = 200
	)

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report
	// Small, so a track that failed to recover would exhaust its buffer inside the
	// fixture rather than merely be holding at the end of it.
	options.MaxSuspect = 16

	// Every track restarts together — one mux, one restart — and the audio track's
	// datagrams arrive half a second behind their own timestamps, which is ordinary
	// mux and network delay. That is all it takes: the video legs reach their
	// verdict 320 ms after the restart, and the audio track's first post-restart
	// unit has not arrived yet, so it is holding nothing when the anchor moves.
	//
	// The delay is on *arrival* rather than on the timestamps, because arrival order
	// is what decides who is holding what when a verdict lands. An earlier draft of
	// this test moved the audio restart later in PTS instead, which reproduces a
	// different scenario entirely and passes whether or not the fix is present.
	const audioDelay = 500 * time.Millisecond

	units := restartLadder(restartAt, frames, legLo, legMid, legHi, legAud)
	for i := range units {
		if units[i].TrackID == legAud {
			units[i].ArrivalTS = units[i].ArrivalTS.Add(audioDelay)
		}
	}
	sortByArrival(units)

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v",
			len(boundaries), describe(boundaries))
	}

	// Split by *arrival*, which is the one ordering a PTS reset does not disturb.
	// Counting by PTS would count the pre-restart units too, since the restarted
	// stream reuses their numbers — which is exactly how this assertion was
	// vacuous on its first draft.
	_, after := splitAtRestart(placed, restartAt)

	audioAfter := 0
	for _, unit := range after {
		if unit.Unit.TrackID == legAud {
			audioAfter++
		}
	}
	// Two AAC frames ride between each pair of video frames, and the fixture runs
	// for as many frames after the restart as before it, so a recovered audio track
	// places hundreds of units here. A stuck one places none.
	if audioAfter < frames-restartAt {
		t.Errorf("the audio track placed %d units after the re-anchor, want at least %d — "+
			"a track still measuring against the broken anchor holds and refuses every unit forever",
			audioAfter, frames-restartAt)
	}

	// And it loses at most the handful of units between the restart and the
	// verdict, rather than a whole buffer over and over.
	if len(report.implausible) > options.MaxSuspect {
		t.Errorf("the stage refused %d units, want no more than one buffer's worth (%d)",
			len(report.implausible), options.MaxSuspect)
	}
}

// TestABurstDeliveredFeedIsNotADiscontinuity is the other false positive, and the
// one that shows why anchor disagreement alone cannot be the trigger.
//
// A feed can arrive arbitrarily faster than real time — a capture replayed as fast
// as a socket will take it, a receiver catching up after a network stall — and its
// timestamps still march forward one frame at a time. Nothing about it is a break:
// the timeline is intact and the grid positions it implies are the correct ones.
// But its drift from arrival grows without bound, one frame duration per unit, so
// a stage that judged only whether the anchor still agreed with arrival would read
// the whole burst as one continuous discontinuity and re-anchor every debounce
// window.
//
// That is not hypothetical either: it is what internal/channel's socket test does
// on every run, and it is how the first draft of this was caught.
func TestABurstDeliveredFeedIsNotADiscontinuity(t *testing.T) {
	t.Parallel()
	const frames = 400 // sixteen seconds of media, so the drift dwarfs any margin

	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.Report = report

	var units []api.MediaUnit
	for frame := range frames {
		pts := int64(frame) * videoStep
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     pts,
			DTS:     pts,
			// A hundred times faster than real time: sixteen seconds of media
			// delivered in a hundred and sixty milliseconds.
			ArrivalTS: stageEpoch.Add(time.Duration(pts) * time.Second /
				time.Duration(MPEG2TSTimescale*100)),
			RandomAccess: frame%ladderGOP == 0,
		})
	}

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 0 {
		t.Fatalf("a burst-delivered feed opened %d boundaries, want 0: %v",
			len(boundaries), describe(boundaries))
	}
	if got, want := placedOn(placed, "v720"), frames; got != want {
		t.Errorf("v720 placed %d of %d units; nothing about a burst is a break", got, want)
	}
	if len(report.implausible) != 0 {
		t.Errorf("the stage refused %d units of an intact timeline, want 0", len(report.implausible))
	}
}

// TestNothingIsPlacedBeforeTheIntervalItBelongsTo is the rule the runt segment
// at a re-anchor turned out to be a missing case of.
//
// An Interval opens at its anchor's grid boundary, and the Interval before it
// closes at exactly that instant — api.IntervalClosed.Closed and the next
// api.IntervalOpened.Opened are asserted equal in internal/channel — so the two
// partition the timeline. ADR-0002 snaps that boundary *down* from the anchoring
// IDR's arrival, so a unit whose own timestamp precedes that IDR's maps below it,
// into an Interval that has closed and whose anchor this stage has abandoned.
// Nothing can place such a unit, so nothing does.
//
// Measured, before the guard existed: the first AAC frame of a restart landed one
// grid cell below the new Interval's first position, the packager wrote it there
// as a one-sample segment, and the playlist advertised 21 ms as two seconds on
// the old side of the discontinuity. hls.js fetched it once and never asked for
// that rendition again.
//
// Audio is the track that reaches it in practice, because a mux interleaves by
// presentation time and audio frames are shorter than pictures. The guard is not
// about audio: it is applied to every unit place handles, so a rendition of a
// multi-encoder ladder that resumed a frame behind the leg that anchored reaches
// it by the same path.
func TestNothingIsPlacedBeforeTheIntervalItBelongsTo(t *testing.T) {
	t.Parallel()
	const restartAt = 100

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report

	// One AAC frame of lead, on the 90 kHz transport clock: the measured case.
	units := restartLadderLeadingAudio(restartAt, 150, audioStep, legLo, legMid, legHi, legAud)
	placed := runStage(t, units, options)

	boundaries := boundaryUnits(placed)
	if len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v", len(boundaries), describe(boundaries))
	}
	opened := boundaries[0]

	for _, unit := range placed {
		if !unit.Anchor.At.Equal(opened.Anchor.At) {
			// A unit of the Interval before the restart, placed on the anchor that
			// was in force then.
			continue
		}
		trackGrid, err := unit.Grid.Track(options.Tracks[unit.Unit.TrackID].Timescale)
		if err != nil {
			t.Fatalf("Track(%s): %v", unit.Unit.TrackID, err)
		}
		first := trackGrid.Segment(unit.Grid.TicksSince(unit.Anchor.At, trackGrid.Timescale))
		if unit.Segment < first {
			t.Errorf("%s placed a unit at pts %d in segment %d, below segment %d — "+
				"the position the Interval it was placed by opened at",
				unit.Unit.TrackID, unit.Unit.PTS, unit.Segment, first)
		}
	}

	// The dropped frame is not counted as an implausible one. It is media from
	// before the Interval opened, which is the same thing replay drops at a
	// channel start and reanchor drops ahead of its own IDR — and a track that is
	// producing normally must not be made to look like one whose timestamps cannot
	// be trusted.
	if len(report.implausible) != 0 {
		t.Errorf("the stage reported %d implausible units across a re-anchor it accepted, want 0",
			len(report.implausible))
	}

	// And every track goes on producing. A guard that dropped more than the frames
	// below the boundary would show up here first.
	for _, track := range []api.TrackID{legLo, legMid, legHi} {
		if got := placedOn(placed, track); got != 150 {
			t.Errorf("%s placed %d units, want all %d — only the audio track leads the anchor", track, got, 150)
		}
	}
	if got := placedOn(placed, legAud); got < 280 {
		t.Errorf("a-main placed %d units, want all but the frames that lead the new anchor", got)
	}
}

// --- helpers --------------------------------------------------------------

func placedOn(placed []GridUnit, track api.TrackID) int {
	count := 0
	for _, unit := range placed {
		if unit.Unit.TrackID == track {
			count++
		}
	}
	return count
}

// boundaryUnits is, for each Interval the stage opened, the first unit in
// output order that carries its Boundary. Every track's first unit on the new
// anchor carries one (law 2), and those after the first are the same opening;
// a track's second Boundary, or one on another anchor, is the next Interval's.
func boundaryUnits(placed []GridUnit) []GridUnit {
	var found []GridUnit
	var marked map[api.TrackID]bool
	for _, unit := range placed {
		if !unit.Boundary {
			continue
		}
		if len(found) == 0 || marked[unit.Unit.TrackID] || unit.Anchor != found[len(found)-1].Anchor {
			found, marked = append(found, unit), map[api.TrackID]bool{}
		}
		marked[unit.Unit.TrackID] = true
	}
	return found
}

// splitAtRestart partitions the placed units by which side of the restart their
// own arrival stamp puts them on, which is the one ordering that survives a PTS
// reset.
func splitAtRestart(placed []GridUnit, restartAt int) (before, after []GridUnit) {
	at := stageEpoch.Add(time.Duration(int64(restartAt)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))
	for _, unit := range placed {
		if unit.Unit.ArrivalTS.Before(at) {
			before = append(before, unit)
			continue
		}
		after = append(after, unit)
	}
	return before, after
}

// sortByArrival puts the fixture in the order a merged trunk delivers it, which
// is the order that decides which tracks are holding a run when a verdict lands.
func sortByArrival(units []api.MediaUnit) {
	sort.SliceStable(units, func(i, j int) bool {
		return units[i].ArrivalTS.Before(units[j].ArrivalTS)
	})
}

func describe(units []GridUnit) []string {
	out := make([]string, 0, len(units))
	for _, unit := range units {
		kind := "reanchor"
		if unit.Unit.ParamSets != nil {
			kind = "reconfigure"
		}
		out = append(out, string(unit.Unit.TrackID)+"/"+kind)
	}
	return out
}

// TestTheUnitAfterAReanchorDroppedAWholeBurstIsStillChecked is the hole
// `anomalous`'s two-half rule had at the one instant a track has no first half
// (#184), and the fixture is the state #176's instruments found the live lane in
// rather than a state invented for it.
//
// A re-anchor pins the new anchor to the first video IDR after the break
// (ADR-0002). Audio needs no random-access point and resumes at once, so every
// audio frame between the break and that IDR maps below the new anchor and is
// dropped by place's Interval guard — 12 to 56 AAC frames, measured. breakAnchor
// has cleared lastPlaced besides, so when the whole burst goes that way the track
// is left with no step to measure anything against, and `anomalous` used to read
// that absence as a step inside tolerance.
//
// What it costs is not the one unit it looks like. The unit that goes out
// unchecked *becomes* lastPlaced, so every unit after it has a small step against
// a position nothing ever judged, and the whole track follows it. And the cost is
// not the track's either: s.paced is one queue for the stage, so a unit sitting
// on a position the clock has not reached holds every other track's output behind
// it. Measured here before the fix — one re-anchor, a paced stage, and a later
// audio-only break — 619 audio units placed 8.4 s above where their own arrival
// put them, all three video legs delivering 491 of 700 units and staying 8.39 s
// behind the feed for the rest of it, and nothing counted.
//
// The second break is audio-only on purpose, and it is what makes this a product
// defect rather than a lane's. An audio track may not break the anchor itself
// (ADR-0012), so nothing re-anchors a second time, and it is the second re-anchor
// — its discardPaced — that hides this in the failover lane. A channel that
// re-anchors once and then runs is where it shows.
//
// TestATrackThatWasNotYetHoldingRecoversWithTheReanchor is the opposite error and
// the reason the answer here is the anchor rather than a retained lastPlaced:
// a stale step strands a track that was placing correctly all along.
func TestTheUnitAfterAReanchorDroppedAWholeBurstIsStillChecked(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100
		frames    = 700
		// A second of audio leads the anchoring IDR, inside the 0.26 s to 1.19 s
		// #176 measured, so the whole burst maps below the new anchor.
		lead = 90000
		// The returning audio is on another source's clock, ten seconds out. It is
		// what the failover lane switches between.
		skew = 900000
	)
	// The audio track stops just after the re-anchor's verdict and returns two
	// seconds later, so it never climbs past the new anchor in between and the
	// window stays open for the break to land in.
	cutAfter, cutFor := 400*time.Millisecond, 2*time.Second

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report
	// What a live channel runs (cmd/open-origin sets Live), and the pacer is where
	// the cost of a unit placed above the live edge is actually paid.
	options.PaceToArrival = true

	restart := stageEpoch.Add(time.Duration(int64(restartAt)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))
	cutFrom := restart.Add(cutAfter)
	cutTo := cutFrom.Add(cutFor)

	var units []api.MediaUnit
	for _, unit := range restartLadderLeadingAudio(restartAt, frames, lead,
		legLo, legMid, legHi, legAud) {
		if unit.TrackID == legAud {
			if !unit.ArrivalTS.Before(cutFrom) && unit.ArrivalTS.Before(cutTo) {
				continue
			}
			if !unit.ArrivalTS.Before(cutTo) {
				unit.PTS, unit.DTS = unit.PTS+skew, unit.DTS+skew
			}
		}
		units = append(units, unit)
	}
	sortByArrival(units)

	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v",
			len(boundaries), describe(boundaries))
	}

	// Nothing is placed further above its own arrival than anomalous's own margin
	// — one segment for ADR-0002's snap, plus the tolerance. That is the check the
	// missing step skipped, stated on the result rather than on the branch.
	trackGrid, err := placed[0].Grid.Track(AudioTimescale)
	if err != nil {
		t.Fatalf("Track(%d): %v", AudioTimescale, err)
	}
	margin := trackGrid.SegmentDuration +
		TicksIn(options.Classification.DriftTolerance, trackGrid.Timescale)
	unchecked, worst := 0, int64(0)
	for _, unit := range placed {
		if unit.Unit.TrackID != legAud {
			continue
		}
		above := unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, trackGrid.Timescale) -
			unit.Grid.TicksSince(unit.Unit.ArrivalTS, trackGrid.Timescale)
		if above > margin {
			unchecked++
			worst = max(worst, above)
		}
	}
	if unchecked != 0 {
		t.Errorf("a-main placed %d units above where their arrival puts them, the worst by %v, "+
			"want none past the %v margin — a track with no step is judged on the anchor",
			unchecked, ticksDuration(worst, trackGrid.Timescale),
			ticksDuration(margin, trackGrid.Timescale))
	}

	// And the video legs, which did nothing wrong, are not held behind them. One
	// queue for the stage means one unit above the live edge stalls the channel.
	for _, track := range []api.TrackID{legLo, legMid, legHi} {
		if got := placedOn(placed, track); got != frames {
			t.Errorf("%s delivered %d of %d units; a unit the pacer cannot release holds "+
				"every other track's output behind it", track, got, frames)
		}
	}

	// And since #233 the audio is not lost for it. The channel anchor is not
	// this track's to move, so it is given one of its own — synced to where the
	// video legs sit, which is why the worst reading above is 0 and not merely
	// inside the margin — and nothing is refused on either series.
	audioUnanchorableIsEmpty(t, report)
	trackDeliversInFull(t, units, placed, legAud)
}

// TestAReanchorDoesNotHandTheTracksItLeftBehindAFreePass is the same hole
// (#184) reached without a second break at all, and it is the answer to whether
// the defect needs the failover lane's conditions to bite. It does not: one
// encoder restart is enough.
//
// The three video legs restart behind a shared mux and the audio passthrough does
// not. The video re-anchors, which is right — and breakAnchor clears lastPlaced on
// every track, which is also right (a stale step strands a track that was placing
// correctly, which is what
// TestATrackThatWasNotYetHoldingRecoversWithTheReanchor closed). The audio track's
// own timeline never broke, so it has no held run to be released against the new
// anchor and nothing at all to measure its next unit against. That unit is four
// seconds of restarted video above where its own arrival puts it, and it used to
// go out as though it were in tolerance and *become* the baseline the rest of the
// track was measured against.
//
// Measured here before the fix, paced as a live channel is: 952 audio units placed
// 3.4 s above their own arrival, none counted, and all three video legs delivering
// 615 of 700 units and running a permanent 3.41 s behind the feed, because one
// queue serves the whole stage and its head was a position the clock had not
// reached. After it: the audio is refused and counted — ADR-0012's degraded track,
// which the filler covers — and the video legs deliver in full.
func TestAReanchorDoesNotHandTheTracksItLeftBehindAFreePass(t *testing.T) {
	t.Parallel()
	const (
		restartAt = 100
		frames    = 700
	)

	report := &recordingReporter{}
	options := ladderTracks()
	options.Report = report
	options.PaceToArrival = true

	units := restartLadder(restartAt, frames, legLo, legMid, legHi)
	placed := runStage(t, units, options)

	if boundaries := boundaryUnits(placed); len(boundaries) != 1 {
		t.Fatalf("the stage opened %d boundaries, want exactly 1: %v",
			len(boundaries), describe(boundaries))
	}
	for _, track := range []api.TrackID{legLo, legMid, legHi} {
		if got := placedOn(placed, track); got != frames {
			t.Errorf("%s delivered %d of %d units; the pacer is one queue, so a unit "+
				"placed above the live edge holds every track's output behind it",
				track, got, frames)
		}
	}

	trackGrid, err := placed[0].Grid.Track(AudioTimescale)
	if err != nil {
		t.Fatalf("Track(%d): %v", AudioTimescale, err)
	}
	margin := trackGrid.SegmentDuration +
		TicksIn(options.Classification.DriftTolerance, trackGrid.Timescale)
	for _, unit := range placed {
		if unit.Unit.TrackID != legAud {
			continue
		}
		above := unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, trackGrid.Timescale) -
			unit.Grid.TicksSince(unit.Unit.ArrivalTS, trackGrid.Timescale)
		if above > margin {
			t.Fatalf("a-main placed a unit %v above where its arrival puts it, past the %v "+
				"margin — the anchor that moved is not this track's to be placed by",
				ticksDuration(above, trackGrid.Timescale),
				ticksDuration(margin, trackGrid.Timescale))
		}
	}
	audioUnanchorableIsEmpty(t, report)
	trackDeliversInFull(t, units, placed, legAud)
}

// audioUnanchorableIsEmpty is #233's half of the two #184 lanes: a track the
// channel anchor cannot place is given a map of its own rather than refused,
// so neither series moves.
func audioUnanchorableIsEmpty(t *testing.T, report *recordingReporter) {
	t.Helper()
	if len(report.unanchorable) != 0 || len(report.implausible) != 0 {
		t.Errorf("the stage refused %d audio units as unanchorable and %d as implausible; a "+
			"track whose own timeline moved takes an anchor of its own (#233)",
			len(report.unanchorable), len(report.implausible))
	}
}

// trackDeliversInFull is the assertion #184's lanes could not make before
// #233: the track keeps its media instead of being refused in whole evidence
// buffers for as long as it keeps sending.
//
// The budget is one segment's worth of audio frames and it is not slack. A
// break costs the units that map *below* the anchor that replaced the one they
// were numbered on — audio needs no random-access point and resumes at once,
// so the frames between the break and the IDR ADR-0002 pins the new anchor to
// are all below it (#176 measured 0.26 s to 1.19 s of them). That is a bounded
// cost at the seam; being refused 256 units at a time for ever is not, and it
// is the difference the number here has to be able to see.
func trackDeliversInFull(t *testing.T, sent []api.MediaUnit, placed []GridUnit, track api.TrackID) {
	t.Helper()
	want := 0
	for _, unit := range sent {
		if unit.TrackID == track {
			want++
		}
	}
	budget := 2 * AudioTimescale / 1024
	if got := placedOn(placed, track); int64(want-got) > budget {
		t.Errorf("%s delivered %d of the %d units it sent, losing %d — more than the %d frames "+
			"one segment's worth of seam can account for", track, got, want, want-got, budget)
	}
}

// authorityLeg is one video leg of authorityLadder: double is a 50 fps leg
// (GOP 100) beside 25 fps ones, stepped moves its timestamps from the step's
// source instant on, and jitter, when set, is added to frame n's timestamps.
type authorityLeg struct {
	id      api.TrackID
	double  bool
	stepped bool
	jitter  func(n int64) int64
}

// authorityLadder is 500 frames of 25 fps legs and audio, each unit arriving
// at its source instant, with order deciding which leg's unit comes first
// among the same instant's, and the audio after them. ms stamps every
// timestamp on a 1 kHz clock, as an RTMP publish per rung does (#1106).
func authorityLadder(legs []authorityLeg, step int64, ms bool, order []api.TrackID) []api.MediaUnit {
	const frames, at = 500, 263 * videoStep
	rank := map[api.TrackID]int{legAud: len(order)}
	for i, id := range order {
		rank[id] = i
	}
	stamp := func(v int64) int64 {
		if ms {
			return (v + 45) / 90 * 90
		}
		return v
	}
	arrival := func(src int64) time.Time {
		return stageEpoch.Add(time.Duration(src) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	var units []api.MediaUnit
	for _, leg := range legs {
		frame, gop := int64(videoStep), int64(ladderGOP)
		if leg.double {
			frame, gop = videoStep/2, 2*ladderGOP
		}
		for n := int64(0); n*frame < frames*videoStep; n++ {
			src := n * frame
			pts := src
			if leg.stepped && src >= at {
				pts += step
			}
			if leg.jitter != nil {
				pts += leg.jitter(n)
			}
			pts = stamp(pts)
			units = append(units, api.MediaUnit{TrackID: leg.id, PTS: pts, DTS: pts, RandomAccess: n%gop == 0,
				ArrivalTS: arrival(src)})
		}
	}
	for src := int64(0); src < frames*videoStep; src += audioStep {
		units = append(units, api.MediaUnit{TrackID: legAud, PTS: stamp(src), DTS: stamp(src), RandomAccess: true,
			ArrivalTS: arrival(src)})
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int {
		if c := a.ArrivalTS.Compare(b.ArrivalTS); c != 0 {
			return c
		}
		return rank[a.TrackID] - rank[b.TrackID]
	})
	return units
}

// arrivalOrders is every order of ids.
func arrivalOrders(ids []api.TrackID) [][]api.TrackID {
	if len(ids) <= 1 {
		return [][]api.TrackID{slices.Clone(ids)}
	}
	var orders [][]api.TrackID
	for i, first := range ids {
		rest := append(slices.Clone(ids[:i]), ids[i+1:]...)
		for _, order := range arrivalOrders(rest) {
			orders = append(orders, append([]api.TrackID{first}, order...))
		}
	}
	return orders
}

// TestOnlyTheReferenceLegMovesTheMapInEveryArrivalOrder is #1262's criterion 1
// (epic #1254 decision 3; #1262's decisions O1 to O3 of 2026-10-28): only
// ReferenceVideo, read from the declaration, moves the channel's map, and a
// leg outside the band, its keyframes opening no position the map gives them,
// is refused and counted on its own series, never arbitrated by its siblings.
// Every row gives the same verdict under every order of the legs' units of
// one instant (law 6), where the sibling veto read that order:
//
//   - #1100: one leg other than the reference stepping alone moves nothing,
//     judged first or last; 100 ms off, it is refused, and the rest lose no
//     position; 10 ms off, inside the band, nothing is refused or lost.
//   - #1104: a 50 fps leg stepping alone by more than one of its frames and
//     less than one 25 fps frame re-anchored the channel when its units came
//     first, and the 25 fps reference lost positions.
//   - #1086: legs stepping together, by 30 ms or by 100 ms, open one Interval
//     on the reference's IDR, refuse nothing, and lose no later position.
//   - The reference stepping alone opens one Interval, and its siblings,
//     100 ms off the new map, are refused (decision O1).
//   - The band's late edge is one of the leg's own frames, its early edge half
//     a frame, the cut rule's (decision 2 of 2026-10-28 on PR #1449, as revised
//     on #1262 the same day): on 40 ms frames a leg 30 ms late, or 15 ms early
//     on the map the reference moved, is inside it and loses nothing; a frame
//     late, or 30 ms early, it is outside and refused.
//
// #1106's legs stamped on their own millisecond clocks are
// TestLegsOnTheirOwnMillisecondClocksGetOneVerdictInEveryOrder.
func TestOnlyTheReferenceLegMovesTheMapInEveryArrivalOrder(t *testing.T) {
	t.Parallel()
	mixed := func(stepped ...api.TrackID) []authorityLeg {
		return []authorityLeg{
			{id: legHi, stepped: slices.Contains(stepped, legHi)},
			{id: legLo, double: true, stepped: slices.Contains(stepped, legLo)},
		}
	}
	three := func(stepped ...api.TrackID) []authorityLeg {
		var legs []authorityLeg
		for _, id := range []api.TrackID{legLo, legMid, legHi} {
			legs = append(legs, authorityLeg{id: id, stepped: slices.Contains(stepped, id)})
		}
		return legs
	}
	for _, tc := range []struct {
		name      string
		legs      []authorityLeg
		step      int64
		ms        bool
		intervals int
		refused   []api.TrackID // the legs whose media is refused, outside the band
		unharmed  []api.TrackID // the legs that lose no position
	}{
		{"#1100: one leg alone, 100 ms", three(legMid), 9000, false, 0, []api.TrackID{legMid}, []api.TrackID{legLo, legHi}},
		{"#1100: one leg alone, 10 ms", three(legLo), 900, false, 0, nil, []api.TrackID{legLo, legMid, legHi}},
		{"#1104: the 50 fps leg alone, 20 ms", mixed(legLo), 1800, false, 0, []api.TrackID{legLo}, []api.TrackID{legHi}},
		{"#1104: the 50 fps leg alone, 25 ms", mixed(legLo), 2250, false, 0, []api.TrackID{legLo}, []api.TrackID{legHi}},
		{"#1104: the 50 fps leg alone, 30 ms", mixed(legLo), 2700, false, 0, []api.TrackID{legLo}, []api.TrackID{legHi}},
		{"#1104: the 50 fps leg alone, 35 ms", mixed(legLo), 3150, false, 0, []api.TrackID{legLo}, []api.TrackID{legHi}},
		{"#1086: both legs, 30 ms", mixed(legHi, legLo), 2700, false, 1, nil, []api.TrackID{legHi, legLo}},
		{"#1086: every leg, 100 ms", three(legLo, legMid, legHi), 9000, false, 1, nil, []api.TrackID{legLo, legMid, legHi}},
		{"the reference alone, 100 ms", three(legHi), 9000, false, 1, []api.TrackID{legLo, legMid}, nil},
		{"one leg alone, 30 ms late", three(legMid), 2700, false, 0, nil, []api.TrackID{legLo, legMid, legHi}},
		{"one leg alone, a frame late", three(legMid), 3600, false, 0, []api.TrackID{legMid}, []api.TrackID{legLo, legHi}},
		{"the reference alone, 15 ms: its siblings 15 ms early", three(legHi), 1350, false, 1, nil, []api.TrackID{legLo, legMid}},
		// The early edge's tie: exactly half a frame early is inside, a tick
		// further is outside.
		{"the reference alone, 20 ms less a tick: its siblings inside", three(legHi), 1799, false, 1, nil,
			[]api.TrackID{legLo, legMid}},
		{"the reference alone, 20 ms: its siblings half a frame early, inside", three(legHi), 1800, false, 1, nil,
			[]api.TrackID{legLo, legMid}},
		{"the reference alone, 20 ms and a tick: its siblings outside", three(legHi), 1801, false, 1,
			[]api.TrackID{legLo, legMid}, nil},
		{"the reference alone, 30 ms: its siblings 30 ms early", three(legHi), 2700, false, 1, []api.TrackID{legLo, legMid}, nil},
		{"the reference alone, a frame: its siblings a frame early", three(legHi), 3600, false, 1, []api.TrackID{legLo, legMid}, nil},
	} {
		var ids []api.TrackID
		for _, leg := range tc.legs {
			ids = append(ids, leg.id)
		}
		for _, order := range arrivalOrders(ids) {
			t.Run(fmt.Sprintf("%s/%v first", tc.name, order), func(t *testing.T) {
				report := &recordingReporter{}
				options := ladderTracks()
				for id := range options.Tracks {
					if id != legAud && !slices.Contains(ids, id) {
						delete(options.Tracks, id)
					}
				}
				options.ReferenceVideo, options.ReferenceAudio, options.Report = legHi, legAud, report
				placed := runStage(t, authorityLadder(tc.legs, tc.step, tc.ms, order), options)

				after := int64(math.MinInt64)
				if got := boundaryUnits(placed); len(got) != tc.intervals {
					t.Errorf("opened %d Intervals, want %d: %v", len(got), tc.intervals, describe(got))
				} else if len(got) > 0 {
					after = got[0].Segment
				}
				refused := map[api.TrackID]bool{}
				for _, unit := range report.unanchorable {
					refused[unit.track] = true
				}
				for _, id := range ids {
					if refused[id] != slices.Contains(tc.refused, id) {
						t.Errorf("%s refused: %t, want %t", id, refused[id], !refused[id])
					}
				}
				for _, id := range tc.unharmed {
					heads := map[int64]bool{}
					for _, gu := range placed {
						if _, seen := heads[gu.Segment]; gu.Unit.TrackID == id && !seen {
							heads[gu.Segment] = gu.Unit.RandomAccess
						}
					}
					for segment, sync := range heads {
						if segment > after && !sync {
							t.Errorf("%s: position %d opens off an IDR", id, segment)
						}
					}
					if got := lostPositions(placed, id); after == math.MinInt64 && got != 0 {
						t.Errorf("%s lost %d positions, want 0", id, got)
					}
				}
			})
		}
	}
}

// TestLegsOnTheirOwnMillisecondClocksGetOneVerdictInEveryOrder is #1106's
// residual (#1262 criterion 1): two legs stamped independently on a 1 kHz
// clock, one RTMP publish per rung, each frame of each leg ±1 ms on its own
// draw from the third frame on, as PR #1105's W probe drew them. #1257's
// nearest-slot placement took the half where an IDR stamped 1 ms early lost
// its position; what was left was the sibling veto reading which leg's units
// of one instant came first, so the same feed opened a different number of
// Intervals and lost different positions in each order (W at 13488d4a: 2,681
// of 6,880 row pairs). Only the reference moving the map, the channel's
// Intervals, each leg's lost positions and its refused units are the same
// whichever leg's units come first. The jitter itself is #1101's trade
// (JudgeFrames one frame), not this row's.
func TestLegsOnTheirOwnMillisecondClocksGetOneVerdictInEveryOrder(t *testing.T) {
	t.Parallel()
	independent := func(r *rand.Rand) func(n int64) int64 {
		j := make([]int64, 1000)
		for i := 3; i < len(j); i++ {
			j[i] = (r.Int63n(3) - 1) * 90
		}
		return func(n int64) int64 { return j[n] }
	}
	for seed := int64(1); seed <= 3; seed++ {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			r := rand.New(rand.NewSource(seed))
			legs := []authorityLeg{{id: legHi, jitter: independent(r)}, {id: legLo, jitter: independent(r)}}
			verdicts := map[string][]api.TrackID{}
			for _, order := range arrivalOrders([]api.TrackID{legHi, legLo}) {
				report := &recordingReporter{}
				options := ladderTracks()
				delete(options.Tracks, legMid)
				options.ReferenceVideo, options.ReferenceAudio, options.Report = legHi, legAud, report
				placed := runStage(t, authorityLadder(legs, 0, true, order), options)
				refused := map[api.TrackID]int{}
				for _, unit := range report.unanchorable {
					refused[unit.track]++
				}
				verdict := fmt.Sprintf("%d Intervals; v1080 lost %d, refused %d; v540 lost %d, refused %d",
					len(boundaryUnits(placed)), lostPositions(placed, legHi), refused[legHi],
					lostPositions(placed, legLo), refused[legLo])
				verdicts[verdict] = order
			}
			if len(verdicts) != 1 {
				t.Errorf("the verdict depends on which leg's units come first: %v", verdicts)
			}
		})
	}
}

// TestAStepAtTheToleranceOnACutClockKeepsTheAudioWithItsVideo is #1926: video
// and audio stepped back together by d/2 inside a GOP, on a clock cut to 1 ms.
// The reference's step, read off three cut timestamps, came to -22590 ticks,
// past the tolerance of 22522, so the audio took a map of its own (#1923),
// while its video, judging its own units, was concealed onto the anchor in
// force a step off until its next IDR: -250.32 ms in one position. The audio
// waits for its video's verdict instead of reading it off the step. Where the
// video re-anchors, the audio keeps a map of its own and never steps back over
// audio already placed: a step just past d/2 on an exact clock, read with two
// quanta of slack, concealed the audio while its video waited for its IDR, and
// the packager cut the eleven units that went back (review B1 on #1928).
func TestAStepAtTheToleranceOnACutClockKeepsTheAudioWithItsVideo(t *testing.T) {
	for _, row := range []struct {
		clock      int64
		step       int64
		jitter     map[int]int64
		reanchored bool
	}{
		// The issue's shape, seed 1256's draw.
		{90, -22522, map[int]int64{61: -1502}, false},
		// Half a tick past d/2, which the cut puts back inside it.
		{90, -22523, nil, false},
		// Past d/2 by less than two quanta, on an exact clock.
		{0, -22560, nil, true},
	} {
		f := timingshapes.Feed{
			Name: fmt.Sprintf("step %d from frame 43 on clock %d", row.step, row.clock), Family: "step",
			Source: timingshapes.MPEGTS, Clock: row.clock, Round: row.clock > 0, Rate: api.Rational{Num: 24000, Den: 1001}, Declared: true,
			GOP: 12, Segment: 500500 * time.Microsecond, Frames: 120, Phase: 202 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true, Jitter: row.jitter}},
			Audio: true, StepAt: 43, Step: row.step, StepAudio: true,
		}
		t.Run(f.Name, func(t *testing.T) {
			if out := f.Outside(); out != "" {
				t.Fatalf("outside the contract: %s", out)
			}
			r := runOracle(t, f)
			for _, gap := range lipSyncHolds(t, r) {
				t.Error(gap)
			}
			sent, placed, last := 0, 0, time.Duration(-1)
			for _, u := range r.units {
				if u.TrackID == timingshapes.Audio {
					sent++
				}
			}
			for _, gu := range r.placed {
				if gu.Unit.TrackID != timingshapes.Audio {
					continue
				}
				at := ticksDuration(gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, gu.Anchor.Timescale), gu.Anchor.Timescale)
				if placed++; row.reanchored && at < last {
					t.Errorf("audio went back from %v to %v on the grid under a video that re-anchored", last, at)
				}
				last = at
			}
			if placed != sent {
				t.Errorf("%d of %d audio units placed", placed, sent)
			}
		})
	}
}

// TestVideoAndAudioSteppedBackTogetherStayOnOneMap is #1470: video and audio
// stepped back together inside a GOP. The audio's debounce corroborated the
// step first and took a map of its own (#233), while its video, concealed
// onto the anchor in force by its own continuation, stayed there until its
// next IDR moved the map: one position held the two a step apart, -291.97 ms
// on the issue's example. Law 5 bounds the gap at max(20 ms, half a frame).
// Concealed with its video, the audio is placed where its video is, and none
// of it that arrived before the map moved is lost: held for the move instead,
// audio a second behind its video was dropped below the new boundary, seconds
// of it (review r1 on #1897).
func TestVideoAndAudioSteppedBackTogetherStayOnOneMap(t *testing.T) {
	for _, row := range []struct {
		fps, gop int
		segment  time.Duration
		phase    time.Duration
		from     int
		step     int64
		lead     time.Duration
	}{
		// The issue's example: 292 ms.
		{25, 50, 2 * time.Second, 1858 * time.Millisecond, 147, -26276, 0},
		// 200 ms.
		{25, 50, 2 * time.Second, 1858 * time.Millisecond, 130, -18000, 0},
		// 400 ms: the video's own debounce corroborates it, and breaks the anchor.
		{25, 50, 2 * time.Second, 1858 * time.Millisecond, 160, -36000, 0},
		// 200 ms over the IDR at frame 180, which is concealed with the step:
		// the map moves at 210.
		{30, 30, time.Second, 472 * time.Millisecond, 178, -18000, 0},
		// The issue's example with the audio 900 ms behind its video, inside
		// the contract's half a segment.
		{25, 50, 2 * time.Second, 1858 * time.Millisecond, 147, -26276, -900 * time.Millisecond},
		// The issue's example with the audio 100 ms ahead of its video, under
		// its debounce of 8 AAC frames (171 ms); past it is #1898's shape.
		{25, 50, 2 * time.Second, 1858 * time.Millisecond, 147, -26276, 100 * time.Millisecond},
	} {
		f := timingshapes.Feed{
			Name:   fmt.Sprintf("%d fps, step %d from frame %d, audio %v ahead", row.fps, row.step, row.from, row.lead),
			Family: "named", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: int64(row.fps), Den: 1}, Declared: true,
			GOP: row.gop, Segment: row.segment, Frames: 10 * row.gop, Phase: row.phase,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
			Audio: true, StepAt: row.from, Step: row.step, StepAudio: true, AudioLead: row.lead,
		}
		t.Run(f.Name, func(t *testing.T) {
			if out := f.Outside(); out != "" {
				t.Fatalf("outside the contract: %s", out)
			}
			r := runOracle(t, f)
			for _, gap := range lipSyncHolds(t, r) {
				t.Error(gap)
			}
			var moved time.Time
			placed := map[oracleKey]bool{}
			for _, gu := range r.placed {
				placed[keyOf(gu.Unit)] = true
				if gu.Boundary && gu.Unit.TrackID == timingshapes.V720 {
					moved = gu.Unit.ArrivalTS
				}
			}
			lost := 0
			for _, u := range r.units {
				if u.TrackID == timingshapes.Audio && u.ArrivalTS.Before(moved) && !placed[keyOf(u.MediaUnit)] {
					lost++
				}
			}
			if lost > 0 {
				t.Errorf("lost %d audio units that arrived before the map last moved", lost)
			}
		})
	}
}

// TestAudioSteppedAloneAfterTheMapMovedTakesItsOwnMap holds where
// TestVideoAndAudioSteppedBackTogetherStayOnOneMap's step ends: once the map
// moves, the reference's step is gone, and a later step of the audio alone,
// as far, takes a map of its own as any audio-only step does (#233), rather
// than being concealed onto its video's.
func TestAudioSteppedAloneAfterTheMapMovedTakesItsOwnMap(t *testing.T) {
	f := timingshapes.Feed{
		Name: "#1470's example, then the audio alone as far from frame 350", Family: "named",
		Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
		GOP: 50, Segment: 2 * time.Second, Frames: 500, Phase: 1858 * time.Millisecond,
		Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
		Audio: true, StepAt: 147, Step: -26276, StepAudio: true,
	}
	r := oracleRun{feed: f, options: oracleOptions(t, f), units: f.Units(), report: &recordingReporter{}}
	var from int64
	for _, u := range r.units {
		if u.TrackID == timingshapes.V720 && u.Frame == 350 {
			from = u.PTS
		}
	}
	for i := range r.units {
		if u := &r.units[i]; u.TrackID == timingshapes.Audio && u.PTS >= from {
			u.PTS += f.Step
			u.DTS += f.Step
		}
	}
	r.options.Report = r.report
	s, err := newStage(r.options)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan GridUnit, 4*len(r.units)+16)
	for _, u := range r.units {
		if !s.forward(t.Context(), u.MediaUnit, out) {
			break
		}
	}
	s.flush(t.Context(), out)
	for len(out) > 0 {
		r.placed = append(r.placed, <-out)
	}
	// The audio's own map puts it back where it was: the step off its video's.
	step := ticksDuration(f.Step, MPEG2TSTimescale)
	anchors := map[api.TrackID]map[int64]Anchor{}
	for _, gu := range r.placed {
		if anchors[gu.Unit.TrackID] == nil {
			anchors[gu.Unit.TrackID] = map[int64]Anchor{}
		}
		anchors[gu.Unit.TrackID][gu.Segment] = gu.Anchor
	}
	for position, video := range anchors[timingshapes.V720] {
		if audio, held := anchors[timingshapes.Audio][position]; held && (mapGap(video, audio)-step).Abs() <= lipSync(f) {
			return
		}
	}
	t.Errorf("the audio stepped alone by %v stayed on its video's map", step)
}

// TestAudioSteppedPastTheClampWithItsVideoIsNotRefused is #1920: video and
// audio stepped together inside a GOP by 2^32 ticks, half a wrap, which the
// unwrap reads as a step back (TestAPTSWrapKeepsOneInterval's broken arm).
// The anchor in force cannot place a unit 13 hours off, so its video waits for
// its IDR to move the map, and the audio concealed onto it with its video
// (#1470) was refused whole as implausible: eight AAC frames, one debounce.
func TestAudioSteppedPastTheClampWithItsVideoIsNotRefused(t *testing.T) {
	f := timingshapes.Feed{
		Name: "#1470's example stepped by 2^32", Family: "named",
		Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
		GOP: 50, Segment: 2 * time.Second, Frames: 500, Phase: 1858 * time.Millisecond,
		Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
		Audio: true, StepAt: 147, Step: 1 << 32, StepAudio: true,
	}
	r := runOracle(t, f)
	if n := len(r.report.implausible); n > 0 {
		t.Errorf("%d units refused as implausible, the first on %s", n, r.report.implausible[0].track)
	}
}

// TestAudioEpochSteppedWithItsVideoIsNotRefused is #1922, the live clean
// swap: a second encode takes over with video and audio 6 s back, and its
// audio restates its parameter sets on its first unit. Out of band, that
// epoch is a reconfiguration on its first unit (classify), a run of one, and
// concealed onto the anchor in force with its video (#1470) it was screened
// from the unit before the step as a lone outlier and refused as implausible.
// Released unscreened, it was placed 6 s back, at positions its video had
// already left, which the packager refuses as settled: a video stepped past
// the step tolerance waits for its IDR, so the audio takes its own map.
func TestAudioEpochSteppedWithItsVideoIsNotRefused(t *testing.T) {
	f := timingshapes.Feed{
		Name: "video and audio stepped 6 s back from frame 260, the audio's epoch on its first unit", Family: "named",
		Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
		GOP: 50, Segment: 2 * time.Second, Frames: 500, Phase: 1858 * time.Millisecond,
		Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
		Audio: true, StepAt: 260, Step: -6 * MPEG2TSTimescale, StepAudio: true,
	}
	r := oracleRun{feed: f, options: oracleOptions(t, f), units: f.Units(), report: &recordingReporter{}}
	for i := range r.units {
		if u := &r.units[i]; u.TrackID == timingshapes.Audio && u.Offset == float64(f.Step) {
			u.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}}
			break
		}
	}
	r.options.Report = r.report
	s, err := newStage(r.options)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan GridUnit, 4*len(r.units)+16)
	for _, u := range r.units {
		if !s.forward(t.Context(), u.MediaUnit, out) {
			break
		}
	}
	s.flush(t.Context(), out)
	if n := len(r.report.implausible); n > 0 {
		t.Errorf("%d units refused as implausible, the first on %s", n, r.report.implausible[0].track)
	}
	video, behind := int64(-1), 0
	for len(out) > 0 {
		g := <-out
		switch {
		case g.Unit.TrackID == timingshapes.V720:
			video = max(video, g.Segment)
		case g.Segment < video-1:
			behind++
		}
	}
	if behind > 0 {
		t.Errorf("%d audio units placed more than one position behind the video's newest", behind)
	}
}

// TestATrackOnItsOwnMapIsCarriedOnItAcrossAJudgedJump is #2125's shape, the
// 100,000-shape draw's law 2 red: a reordered 50 fps feed stepped +88200 ticks
// at frame 306 with its audio not stepped, so the audio takes a map of its own
// at the 8 s re-anchor, and a jump judged at 10 s replaces the channel anchor.
// The audio's first unit after it maps below the new boundary on the override
// it re-maps to, so the closed Interval carries it. Carried on the channel's
// replaced anchor, a map the audio was never on, it landed about one step back
// (9.007 s after 9.965 s) on an anchor a Boundary had opened, without one; on
// its own replaced map it continues at 9.987 s.
func TestATrackOnItsOwnMapIsCarriedOnItAcrossAJudgedJump(t *testing.T) {
	f := timingshapes.Feed{Family: "step", Source: 90000, Rate: api.Rational{Num: 50, Den: 1},
		Declared: true, GOP: 100, Segment: 2 * time.Second, Frames: 1000, Phase: 1998 * time.Millisecond,
		Legs:  []timingshapes.Leg{{ID: "v720", Stepped: true, Jitter: map[int]int64{500: -450, 501: -870}}},
		Audio: true, StepAt: 306, Step: 88200, Reorder: 2}
	r := runOracle(t, f)
	if len(r.placed) == 0 {
		t.Fatalf("%s: nothing placed (fault %v)", f, r.fault)
	}
	last := map[api.TrackID]int64{}
	for _, gu := range r.placed {
		if gu.Unit.TrackID == r.feed.Reference() {
			continue // the reference presents out of decode order
		}
		at := gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, f.Source)
		if prev, seen := last[gu.Unit.TrackID]; seen && at <= prev {
			t.Errorf("%s pts %d placed at grid tick %d on %v, at or before its last at %d",
				gu.Unit.TrackID, gu.Unit.PTS, at, gu.Anchor, prev)
		}
		last[gu.Unit.TrackID] = at
	}
	for _, law := range oracleLaws {
		if law.applies(f) {
			if v := law.holds(t, r); len(v) > 0 {
				t.Errorf("%s: law %s: %v", f, law.name, v)
			}
		}
	}
}

// pulledFeed is an hls-pull feed: segments of perSeg frames, frame ticks
// apart. Every unit of a segment carries the one arrival its fetch had. Video
// and audio are fetched apart, and the audio arrives 200 ms before its video.
// A segment in a track's lost map is given up at its deadline and never
// delivered. That track's segments after it come late by its lateness, then
// catch up one fetch a second. The lateness and the catch-up are parameters
// of the fixture, not read from hlspull.go. By hlspull.go's deadline rule
// (listed + 2·EXTINF), one given-up segment releases the next fetch about a
// segment late, so about d. The trial's nhk read 11.567 s, near 2·d.
func pulledFeed(segments, perSeg int, frame int64, lost, audioLost map[int]time.Duration) []api.MediaUnit {
	const aac = 1920
	segLen := int64(perSeg) * frame
	d := time.Duration(segLen) * time.Second / 90000
	arrivals := func(lead time.Duration, lost map[int]time.Duration) map[int]time.Time {
		out := map[int]time.Time{}
		var behind time.Time // where the catch-up after the last loss stands
		for n := range segments {
			at := stageEpoch.Add(time.Duration(n+1)*d + lead)
			if late, given := lost[n]; given {
				behind = stageEpoch.Add(time.Duration(n+2)*d + lead + late - time.Second)
				continue
			}
			if behind = behind.Add(time.Second); behind.After(at) {
				at = behind
			}
			out[n] = at
		}
		return out
	}
	video, audio := arrivals(400*time.Millisecond, lost), arrivals(200*time.Millisecond, audioLost)
	var units []api.MediaUnit
	for n := range segments {
		at, delivered := video[n]
		for f := 0; delivered && f < perSeg; f++ {
			pts := int64(n*perSeg+f) * frame
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts, RandomAccess: f == 0, ArrivalTS: at})
		}
	}
	for pts := int64(0); pts < int64(segments)*segLen; pts += aac {
		if at, delivered := audio[int(pts/segLen)]; delivered {
			units = append(units, api.MediaUnit{TrackID: "a-main", PTS: pts, DTS: pts, RandomAccess: true, ArrivalTS: at})
		}
	}
	sortByArrival(units)
	return units
}

// TestAVideoSegmentGivenUpAndAReturnLateLeavesItsAudioOnItsVideo covers #2355,
// the two pulled channels of the 2026-11-24 feeds trial.
//
// A video segment timed out and was given up at its deadline. The next one
// came back later than the drift tolerance, while the audio, fetched apart,
// kept arriving on time. The video's skip in timestamps is the lost segment,
// not a step: its timeline went on, and its audio had already been placed
// past the IDR the video returned on. Before the fix, the new anchor was
// snapped from the late arrival, so the map took on the stall. The audio then
// either took a map of its own, shifted by the lateness, or followed the lost
// segment as a step. Either way video and audio stayed apart, by the lateness
// or by a segment, for as long as the feed ran.
//
// When the audio loses the same segment and comes back late with its video,
// the whole feed returned late, and the channel still re-anchors (#253). The
// check reads the audio unit at the IDR's decode time, not the newest audio
// unit. A pulled segment stamps one arrival on all its units, so the newest
// audio unit can sit up to a segment past the IDR with the same arrival, and
// read against the IDR it looked a segment early, as on time (review of #2407).
//
// A video whose timeline steps forward on its own, with nothing lost, is still
// followed by its audio (PKG-6), across a step between the tolerance and a
// segment too: there its audio, fetched a segment at a time, is also placed
// past the step's end, and only the video's arrival tells the two apart. A lost
// segment's return keeps pace with the video before it; a step's arrives early
// by the step (review of #2407).
func TestAVideoSegmentGivenUpAndAReturnLateLeavesItsAudioOnItsVideo(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name            string
		frame           int64
		perSeg          int
		lost, audioLost map[int]time.Duration
		reanchors       bool
		step            int64 // the video's own forward step from segment 21 on, nothing lost
	}{
		// nhk: 29.97 fps, d 6.006 s, tolerance 3.003 s, back 11.567 s late.
		{"nhk, one segment given up, back 11.567 s late", 3003, 180, map[int]time.Duration{20: 11567 * time.Millisecond}, nil, false, 0},
		// The same feed, back later than the tolerance but by less than a segment.
		{"nhk, one segment given up, back 5.6 s late", 3003, 180, map[int]time.Duration{20: 5600 * time.Millisecond}, nil, false, 0},
		// npo1: 25 fps, d 4 s, tolerance 2 s, three timeouts. A video and an
		// audio segment are given up together, and a second video segment
		// 28 s later. Each video return is 3.7075 s late.
		{"npo1, two breaks 28 s apart", 3600, 100,
			map[int]time.Duration{20: 3707500 * time.Microsecond, 27: 3707500 * time.Microsecond}, map[int]time.Duration{20: 0}, false, 0},
		// Both tracks lose the segment and come back late together.
		{"nhk, both tracks back 11.567 s late", 3003, 180,
			map[int]time.Duration{20: 11567 * time.Millisecond}, map[int]time.Duration{20: 11567 * time.Millisecond}, true, 0},
		{"nhk, both tracks back 20 s late", 3003, 180,
			map[int]time.Duration{20: 20 * time.Second}, map[int]time.Duration{20: 20 * time.Second}, true, 0},
		// nhk with nothing lost: the video steps 4.004 s and 5.005 s, between
		// the tolerance and a segment, and 8.008 s, past a segment.
		{"nhk, the video steps 4.004 s", 3003, 180, nil, nil, false, 120 * 3003},
		{"nhk, the video steps 5.005 s", 3003, 180, nil, nil, false, 150 * 3003},
		{"nhk, the video steps 8.008 s", 3003, 180, nil, nil, false, 240 * 3003},
		// Two segments given up in one window: the second return comes while
		// the first one's catch-up is still in the window, and those units
		// arrived late against their decode time (review of #2407).
		{"nhk, two segments given up, back 11.567 s then 2 s late", 3003, 180,
			map[int]time.Duration{18: 11567 * time.Millisecond, 22: 2 * time.Second}, nil, false, 0},
		{"nhk, two segments given up, back 11.567 s then 5.6 s late", 3003, 180,
			map[int]time.Duration{18: 11567 * time.Millisecond, 21: 5600 * time.Millisecond}, nil, false, 0},
		{"nhk, two segments given up, each back 5.6 s late", 3003, 180,
			map[int]time.Duration{17: 5600 * time.Millisecond, 19: 5600 * time.Millisecond}, nil, false, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			d := time.Duration(int64(row.perSeg)*row.frame) * time.Second / 90000
			options := twoTracks()
			options.SegmentDuration = int64(row.perSeg) * row.frame * VideoTimescale / 90000
			options.PaceToArrival = true
			options.NoTSFraming = true
			options.Classification = api.ClassificationPolicy{DriftTolerance: d / 2, Debounce: 8, JudgeFrames: 1}

			units := pulledFeed(60, row.perSeg, row.frame, row.lost, row.audioLost)
			for i := range units {
				if units[i].TrackID == "v720" && units[i].DTS >= 21*int64(row.perSeg)*row.frame {
					units[i].PTS += row.step
					units[i].DTS += row.step
				}
			}
			placed := runStage(t, units, options)

			// Where each track's last unit sits on the grid against its own PTS.
			// This is what a sample match of source against output reads.
			offset := map[api.TrackID]time.Duration{}
			boundaries := 0
			for _, unit := range placed {
				timescale := int64(VideoTimescale)
				if unit.Unit.TrackID == "a-main" {
					timescale = AudioTimescale
				} else if unit.Boundary {
					boundaries++
				}
				grid, err := unit.Grid.Track(timescale)
				if err != nil {
					t.Fatalf("Track: %v", err)
				}
				offset[unit.Unit.TrackID] = ticksDuration(unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, grid.Timescale), grid.Timescale) -
					time.Duration(unit.Unit.PTS)*time.Second/90000
			}
			// A step the audio followed leaves the video's content the step behind
			// its own timestamps against its audio.
			if off := offset["v720"] - offset["a-main"] + time.Duration(row.step)*time.Second/90000; off > lipSyncBound || -off > lipSyncBound {
				t.Errorf("the video ends %v off its audio, want within %v", off, lipSyncBound)
			}
			if row.reanchors && boundaries == 0 {
				t.Errorf("the feed came back late on both tracks and the video opened no boundary: the map kept the stall")
			}
		})
	}
}

// TestAStepWhoseReturnIsLateByMoreThanTheStepLessHalfASegmentReadsAsLoss pins
// ADR-0015's known limit (#2355, review of #2407): a genuine forward video
// step of X, shorter than a segment, whose return arrives late by L arrives
// early against the video before it by X − L. Early by more than the drift
// tolerance (d/2) it is a step and the audio follows it (keptPace tells it
// from a lost stretch); early by less it reads as loss, as base reads it, and
// the audio, already placed past the step's end, stays the step off its video.
// That side is decided first by the evidence buffer's misplaced read
// (evidence.go), with keptPace behind it. The limit is X − d/2, so a frame
// either side of it decides it.
func TestAStepWhoseReturnIsLateByMoreThanTheStepLessHalfASegmentReadsAsLoss(t *testing.T) {
	t.Parallel()
	const (
		frame  = 3003 // nhk: 29.97 fps
		perSeg = 180  // d 6.006 s
		step   = 120 * frame
	)
	d := time.Duration(perSeg*frame) * time.Second / 90000
	x := time.Duration(step) * time.Second / 90000
	f := time.Duration(frame) * time.Second / 90000
	for _, row := range []struct {
		name   string
		late   time.Duration
		asLoss bool
	}{
		{"back a frame inside X − d/2 late, a step", x - d/2 - f, false},
		{"back a frame past X − d/2 late, read as loss", x - d/2 + f, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			options := twoTracks()
			options.SegmentDuration = perSeg * frame * VideoTimescale / 90000
			options.PaceToArrival = true
			options.NoTSFraming = true
			options.Classification = api.ClassificationPolicy{DriftTolerance: d / 2, Debounce: 8, JudgeFrames: 1}

			units := pulledFeed(60, perSeg, frame, nil, nil)
			for i := range units {
				if u := &units[i]; u.TrackID == "v720" && u.DTS >= 21*perSeg*frame {
					u.PTS += step
					u.DTS += step
					u.ArrivalTS = u.ArrivalTS.Add(row.late)
				}
			}
			sortByArrival(units)
			placed := runStage(t, units, options)

			offset := map[api.TrackID]time.Duration{}
			for _, unit := range placed {
				timescale := int64(VideoTimescale)
				if unit.Unit.TrackID == "a-main" {
					timescale = AudioTimescale
				}
				grid, err := unit.Grid.Track(timescale)
				if err != nil {
					t.Fatalf("Track: %v", err)
				}
				offset[unit.Unit.TrackID] = ticksDuration(unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, grid.Timescale), grid.Timescale) -
					time.Duration(unit.Unit.PTS)*time.Second/90000
			}
			// Followed, the video's content ends the step behind its own
			// timestamps against its audio; read as loss, it ends on them.
			off := offset["v720"] - offset["a-main"] + x
			t.Logf("late %v: the video ends %v off its audio, step-corrected", row.late, off)
			want := time.Duration(0)
			if row.asLoss {
				want = x
			}
			if (off - want).Abs() > lipSyncBound {
				t.Errorf("the video ends %v off its audio (step-corrected), want %v within %v", off, want, lipSyncBound)
			}
		})
	}
}
