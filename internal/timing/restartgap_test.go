package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// --- dev-233: a source that returns with its timeline restarted ---------------
//
// These are the unit-level reproduction of dev-233. They are *investigation*
// tests: they record what the stage does today, including the part of it that
// is the defect, so that a fix has something to move.
//
// **What the issue got wrong, and the reason to read the fixture carefully.**
// dev-233 reads the loss as belonging to the inherited-timeline path, because
// api.SourceInfo.TimelineInherited was true on the input. That field is set
// from the transport name alone (internal/ingest/composite.go), and the lane
// that produced the reading declares no anchorSource — so the channel is on
// the *arrival-time* anchor and timing.StageOptions.InheritedTimeline is
// false. A genuinely inherited channel cannot reach any of this: drift returns
// judgeable=false there, so nothing is anomalous and nothing is clamped.
//
// **What the loss actually needs** is that the audio track comes back and the
// video track does not. ADR-0002 anchors on a GOP-start IDR, so canBreakAnchor
// refuses to act on an audio run however well it corroborates; the run is
// marked refused and held; at defaultMaxSuspect units hold's bound fires and
// refuse counts every one of them under the plausibility clamp's SLI; the next
// unit opens the next buffer. The outage's own length decides nothing.

// issue233Policy is the policy internal/channel builds for a 2 s grid
// (classificationPolicy in internal/channel/stages.go): half a segment of
// drift tolerance and eight units of debounce.
//
// It is emphatically not StageOptions.Classification's zero value, whose
// DriftTolerance falls back to the 60 s clamp — under which a restart of less
// than a minute opens no evidence run at all and the whole of this is
// unreachable.
func issue233Policy() api.ClassificationPolicy {
	return api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8}
}

// restartFixture is one scripted run: a first session, an outage, and a second
// session whose timestamps begin again at zero — test/cmafposter on a fresh
// start, and any encoder that does not carry a wall-clock base.
type restartFixture struct {
	before, gap, after time.Duration

	// videoReturns says the video track comes back with the audio one. False
	// is the seam the live lane reproduced: the attempt bound admitted stream1
	// and went on refusing stream0.
	videoReturns bool

	// resumeAt is the media time the second session's timestamps begin at,
	// on a GOP start; zero begins them again at zero.
	resumeAt time.Duration
}

func (f restartFixture) units() []api.MediaUnit {
	var all []api.MediaUnit
	ticks := func(d time.Duration) int64 {
		return int64(d) * MPEG2TSTimescale / int64(time.Second)
	}
	type track struct {
		id    api.TrackID
		step  int64
		video bool
	}
	session := func(from, span, at time.Duration, tracks []track) {
		for _, tr := range tracks {
			for pts := int64(0); pts < ticks(span); pts += tr.step {
				all = append(all, api.MediaUnit{
					TrackID: tr.id,
					PTS:     ticks(at) + pts,
					DTS:     ticks(at) + pts,
					ArrivalTS: stageEpoch.Add(from +
						time.Duration(pts)*time.Second/time.Duration(MPEG2TSTimescale)),
					// Video is a random-access point once per 2 s segment;
					// every audio frame is one.
					RandomAccess: !tr.video || pts%(2*MPEG2TSTimescale) == 0,
				})
			}
		}
	}
	video := track{"v720", videoStep, true}
	audio := track{"a-main", audioStep, false}

	session(0, f.before, 0, []track{video, audio})
	returning := []track{audio}
	if f.videoReturns {
		returning = []track{video, audio}
	}
	session(f.before+f.gap, f.after, f.resumeAt, returning)

	// Arrival order, stably.
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].ArrivalTS.Before(all[j-1].ArrivalTS); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	return all
}

// issue233Outcome is what became of the returning stream.
type issue233Outcome struct {
	sent, placed, refusedVideo, refusedAudio int

	// worstFromEdge is the furthest any placed unit of the returning stream sat
	// from its own arrival: grid time minus arrival, magnitude. It is what says
	// whether the track came back *at the live edge* or was merely emitted
	// somewhere — a track restored to a timeline a minute in the past is placed
	// and useless.
	worstFromEdge time.Duration

	// boundaries is how many Intervals a unit of the returning stream, on
	// either track, opened.
	boundaries int
}

func (f restartFixture) run(t *testing.T) issue233Outcome {
	t.Helper()
	report := &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.Report = report

	units := f.units()
	seam := stageEpoch.Add(f.before + f.gap)
	var out issue233Outcome
	for _, unit := range units {
		if unit.TrackID == "a-main" && !unit.ArrivalTS.Before(seam) {
			out.sent++
		}
	}
	all := runStage(t, units, options)
	for _, opened := range boundaryUnits(all) {
		if !opened.Unit.ArrivalTS.Before(seam) {
			out.boundaries++
		}
	}
	for _, placed := range all {
		if placed.Unit.TrackID != "a-main" || placed.Unit.ArrivalTS.Before(seam) {
			continue
		}
		out.placed++
		grid, err := placed.Grid.Track(AudioTimescale)
		if err != nil {
			t.Fatalf("Track(%d): %v", AudioTimescale, err)
		}
		from := ticksDuration(magnitude(
			placed.Anchor.GridTime(placed.Grid, placed.Unit.PTS, grid.Timescale)-
				placed.Grid.TicksSince(placed.Unit.ArrivalTS, grid.Timescale)), grid.Timescale)
		if from > out.worstFromEdge {
			out.worstFromEdge = from
		}
	}
	// Both series: the clamp's and refuse's own (dev-233). A repair that moved
	// the loss from one counter to the other would have repaired nothing, and
	// a test reading one of them could not say so.
	for _, refused := range append(report.implausible, report.unanchorable...) {
		if refused.track == "v720" {
			out.refusedVideo++
			continue
		}
		out.refusedAudio++
	}
	return out
}

// TestAnEncoderThatRestartsBothTracksTogetherIsReanchoredAtAnyOutage is the
// control, and it is what refutes dev-233's own reading of the threshold: a
// restart the two tracks make together costs nothing at ten seconds and
// nothing at ninety. The video half breaks the anchor and breakAnchor releases
// the audio half against the new one.
func TestAnEncoderThatRestartsBothTracksTogetherIsReanchoredAtAnyOutage(t *testing.T) {
	t.Parallel()
	for _, gap := range []time.Duration{
		10 * time.Second, 30 * time.Second, 60 * time.Second, 90 * time.Second,
	} {
		got := restartFixture{before: 20 * time.Second, gap: gap, after: 20 * time.Second,
			videoReturns: true}.run(t)
		if got.refusedVideo != 0 || got.refusedAudio != 0 {
			t.Errorf("a %s outage both tracks returned from: video lost %d units and audio %d,"+
				" want none — a restart both tracks make together is a re-anchor",
				gap, got.refusedVideo, got.refusedAudio)
		}
	}
}

// TestAnEncoderThatRestartsInsideTheSnapMarginIsReanchored is dev-253: an encoder
// restarted a couple of seconds into its run replays the timeline it started
// on, so its units map through the anchor in force to where the run began —
// behind their own arrival by the run's length plus the snap. The margin
// anomalous allows behind arrival is a segment plus the tolerance, measured
// from zero, and a run shorter than that fits inside it: nothing re-anchored,
// the replay was placed on the old anchor, and the packager either refused it
// for a position already settled or appended it into the open one. The step
// is measured from the offset this Interval started with, as dev-233 made the
// forward half, so what the tolerance bounds is the step the track took.
func TestAnEncoderThatRestartsInsideTheSnapMarginIsReanchored(t *testing.T) {
	t.Parallel()
	for _, before := range []time.Duration{1500 * time.Millisecond, 2200 * time.Millisecond, 2300 * time.Millisecond} {
		got := restartFixture{before: before, gap: 100 * time.Millisecond, after: 6 * time.Second,
			videoReturns: true}.run(t)
		if got.boundaries != 1 {
			t.Errorf("before=%s: the replayed timeline opened %d Intervals, want 1 — an encoder that "+
				"restarted from the timestamps it began on is a re-anchor", before, got.boundaries)
		}
		if got.worstFromEdge >= 2*time.Second {
			t.Errorf("before=%s: the returning audio sits %s from its own arrival, a whole segment or "+
				"more — it was placed on the anchor the restart abandoned", before, got.worstFromEdge)
		}
	}
}

// TestAnEncoderRestartedInsideTheToleranceIsReanchored is dev-269: an encoder
// restarted less than DriftTolerance into its run replays the timestamps it
// began on, so its units step back by less than the tolerance — a step the
// step arm read as a continuation, which let the replay past the anchor check
// altogether. Placed on the abandoned anchor, the replay sat behind media
// already placed and behind its own arrival by the run plus the outage, and
// the packager refused it or the sink dropped it behind the fill, with no
// boundary published. A unit decoding before the last one its track placed is
// not continuing that timeline, so it is held, and the run it opens is judged
// on the anchor once it steps forward again.
//
// The cases span both halves. Where the outage is short the replay sits less
// than the tolerance from the Interval's offset, so only the backward step
// says it is a new timeline (the UDP shape: an encoder bounced in 0.1 s). A
// 0.2 s run is five frames, fewer than the eight a verdict needs before the
// replay passes the old timeline's last timestamp, so there the anchor decides
// the rest of the run, which it can only do past the tolerance.
func TestAnEncoderRestartedInsideTheToleranceIsReanchored(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ before, gap time.Duration }{
		{500 * time.Millisecond, 100 * time.Millisecond},
		{900 * time.Millisecond, 100 * time.Millisecond},
		{200 * time.Millisecond, time.Second},
		{500 * time.Millisecond, time.Second},
		{900 * time.Millisecond, time.Second},
		{200 * time.Millisecond, 3 * time.Second},
		{500 * time.Millisecond, 3 * time.Second},
		{900 * time.Millisecond, 3 * time.Second},
	} {
		got := restartFixture{before: c.before, gap: c.gap, after: 6 * time.Second, videoReturns: true}.run(t)
		if got.boundaries != 1 {
			t.Errorf("before=%s gap=%s: the replayed timeline opened %d Intervals, want 1 — an "+
				"encoder that restarted from the timestamps it began on is a re-anchor, however "+
				"short its run", c.before, c.gap, got.boundaries)
		}
		if got.worstFromEdge >= 2*time.Second || got.refusedVideo != 0 || got.refusedAudio != 0 {
			t.Errorf("before=%s gap=%s: the returning audio sits %s from its own arrival and %d/%d "+
				"units were refused — it was placed on the anchor the restart abandoned",
				c.before, c.gap, got.worstFromEdge, got.refusedVideo, got.refusedAudio)
		}
	}
}

// TestAnEncoderRestartedAFewFramesBehindItsRunIsReanchored is dev-755: an
// encoder restarted a few frames behind the last unit placed, as ffmpeg 9
// is when the live scenario starts it 0.5 s behind its reported out_time: the
// node had received 0.37 s less than that, so the step back was 0.13 s, three
// frames (ffmpeg 6.1.1's step back is the whole 0.5 s). Its run steps back for fewer
// units than the Debounce a verdict needs, and then steps forward past the
// old timeline's last timestamp, so the anchor decided it: a step back plus a
// short outage is inside the tolerance, and the restart was placed on the
// anchor it abandoned, its IDR behind media already placed and its GOPs off
// the old boundaries, so the next positions went missing.
func TestAnEncoderRestartedAFewFramesBehindItsRunIsReanchored(t *testing.T) {
	t.Parallel()
	const before = 3 * time.Second
	// Off the old timeline's frames as well as on them: ffmpeg 9's replay
	// stepped forward past the last unit placed by 2490 ticks, not a frame.
	for _, c := range []struct {
		frames int
		off    time.Duration
	}{{2, 0}, {4, 0}, {7, 0}, {3, 12 * time.Millisecond}} {
		frames := c.frames
		back := time.Duration(frames)*40*time.Millisecond + c.off
		got := restartFixture{before: before, gap: 100 * time.Millisecond, after: 6 * time.Second,
			videoReturns: true, resumeAt: before - back}.run(t)
		if got.boundaries != 1 {
			t.Errorf("begun %d frames before the first run's end: the restarted timeline opened %d "+
				"Intervals, want 1 — an encoder begun again on a GOP start behind what was placed is a "+
				"re-anchor", frames, got.boundaries)
		}
		if got.refusedVideo != 0 || got.refusedAudio != 0 {
			t.Errorf("begun %d frames before the first run's end: %d/%d units were refused — the restart "+
				"was placed on the anchor it abandoned", frames, got.refusedVideo, got.refusedAudio)
		}
	}
}

// TestAnEncoderRestartedOnTheWallClockContinuesOnItsAnchor is the third way a
// restart can move a timeline: forward, by the outage, as an encoder whose
// timestamps follow the wall clock begins again where the clock now is. Its
// step is the outage: inside the tolerance the step arm conceals it, and past
// it the anchor in force still places each unit where its arrival says, so
// nothing is held either way and the outage's positions are any input loss's
// (developer-guide §8.16). The restart's cadence begins on its first IDR, so
// unless the outage ends on a whole number of GOPs, its IDRs miss their
// positions' boundaries, and the channel re-anchors at the first IDR of the
// first position that opened off a sync unit (dev-1073, dev-1077): one Interval.
// Before those two it continued on the old anchor, and every later video
// position opened on the previous GOP's last frames and was lost at the
// packager. Every unit is placed either way.
func TestAnEncoderRestartedOnTheWallClockContinuesOnItsAnchor(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		before, gap time.Duration
		boundaries  int
	}{
		{20 * time.Second, 100 * time.Millisecond, 1},
		{20520 * time.Millisecond, 120 * time.Millisecond, 1}, // mid-GOP
		{20 * time.Second, 3 * time.Second, 1},
		{20 * time.Second, 10 * time.Second, 0},
		{20 * time.Second, 60 * time.Second, 0},
	} {
		before, gap := c.before, c.gap
		got := restartFixture{before: before, gap: gap, after: 10 * time.Second,
			videoReturns: true, resumeAt: before + gap}.run(t)
		if got.boundaries != c.boundaries {
			t.Errorf("a %s outage on the wall clock opened %d Intervals, want %d", gap, got.boundaries, c.boundaries)
		}
		if got.refusedVideo != 0 || got.refusedAudio != 0 || got.placed != got.sent {
			t.Errorf("a %s outage on the wall clock: %d/%d units refused and %d of %d audio placed, "+
				"want every unit placed", gap, got.refusedVideo, got.refusedAudio, got.placed, got.sent)
		}
		if got.worstFromEdge >= 2*time.Second {
			t.Errorf("a %s outage on the wall clock: the returning audio sits %s from its own arrival, "+
				"a whole segment or more", gap, got.worstFromEdge)
		}
	}
}

// TestARepeatedIDRIsNotARestart is the other side of
// TestAnEncoderRestartedAFewFramesBehindItsRunIsReanchored: an IDR delivered
// again, on the decode time it was placed at or one frame behind the last
// unit placed, with the original timeline carrying on after it. It begins on
// a GOP start behind what was placed, as a restart does, but the unit after
// it continues the last unit placed: it opens no Interval, nothing but the
// repeat is refused, and every original unit stays on the anchor.
func TestARepeatedIDRIsNotARestart(t *testing.T) {
	t.Parallel()
	const at = 1500 // a GOP start: skewedVideoUnits' GOP is 50
	for _, c := range []struct {
		name  string
		after int // the repeat follows units[after]
	}{
		{"on-its-own-decode-time", at},
		{"one-frame-behind", at + 1},
	} {
		for _, paced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paced=%t", c.name, paced), func(t *testing.T) {
				units := skewedVideoUnits(3000, 0)
				if !units[at].RandomAccess {
					t.Fatal("the repeated unit is not an IDR")
				}
				again := units[at]
				again.ArrivalTS = units[c.after].ArrivalTS
				again.Payload = []byte{1}
				feed := append(slices.Clone(units[:c.after+1]), again)
				feed = append(feed, units[c.after+1:]...)

				report := &recordingReporter{}
				options := videoOnly()
				options.PaceToArrival = paced
				options.Classification = issue233Policy()
				options.Report = report
				placed := runStage(t, feed, options)

				var anchor *Anchor
				originals := 0
				for _, p := range placed {
					if p.Boundary && p.Unit.DTS > units[0].DTS {
						t.Errorf("a boundary opened at DTS %d: a repeated IDR is not a restart", p.Unit.DTS)
					}
					if len(p.Unit.Payload) == 1 {
						continue
					}
					originals++
					if anchor == nil {
						anchor = &p.Anchor
					} else if p.Anchor != *anchor {
						t.Fatalf("the unit at DTS %d is on anchor %+v, not the channel's %+v",
							p.Unit.DTS, p.Anchor, *anchor)
					}
				}
				if originals != len(units) {
					t.Errorf("%d of the feed's %d original units were placed, want all", originals, len(units))
				}
				if refused := len(report.implausible) + len(report.unanchorable); refused > 1 {
					t.Errorf("%d units refused, want at most the repeat", refused)
				}
			})
		}
	}
}

// TestARedeliveredSpanKeepsEveryOriginalUnitWhereItWas (dev-955): a span of frames
// shorter than a GOP delivered again, as one burst, beginning on an IDR and
// ending at the last unit placed, with the original timeline carrying on after
// it. By its decode times it is an encoder restarted that many frames behind
// with no outage, the shape
// TestAnEncoderRestartedAFewFramesBehindItsRunIsReanchored re-anchors: each unit
// of the span is its predecessor's next frame, and so is the first original
// after it, so holdingRestart (dev-755) holds it as a restart and it may open an
// Interval. What it must not do is move or lose the original timeline: the new
// anchor snaps to the same grid boundary the old one placed the IDR on, so
// every original unit is placed, at the grid time it had, and nothing is
// refused. The span's own units are handed on again, as without dev-755.
func TestARedeliveredSpanKeepsEveryOriginalUnitWhereItWas(t *testing.T) {
	t.Parallel()
	const at = 1500 // a GOP start: skewedVideoUnits' GOP is 50
	for _, span := range []int{2, 5, 8, 20} {
		for _, paced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%d-frames/paced=%t", span, paced), func(t *testing.T) {
				units := skewedVideoUnits(3000, 0)
				if !units[at].RandomAccess {
					t.Fatal("the span does not begin on an IDR")
				}
				last := at + span - 1 // the last unit placed before the span arrives again
				feed := slices.Clone(units[:last+1])
				for _, unit := range units[at : last+1] {
					unit.ArrivalTS = units[last].ArrivalTS
					unit.Payload = []byte{1}
					feed = append(feed, unit)
				}
				feed = append(feed, units[last+1:]...)

				report := &recordingReporter{}
				options := videoOnly()
				options.PaceToArrival = paced
				options.Classification = issue233Policy()
				options.Report = report
				placed := runStage(t, feed, options)

				var first *GridUnit
				originals, again, boundaries, moved := 0, 0, 0, 0
				for _, p := range placed {
					if p.Boundary && p.Unit.DTS > units[0].DTS {
						boundaries++
					}
					if len(p.Unit.Payload) == 1 {
						again++
						continue
					}
					originals++
					if first == nil {
						first = &p
					}
					offset := p.Anchor.GridTime(p.Grid, p.Unit.PTS, MPEG2TSTimescale) - p.Unit.PTS
					if offset != first.Anchor.GridTime(first.Grid, first.Unit.PTS, MPEG2TSTimescale)-first.Unit.PTS {
						moved++
					}
				}
				refused := len(report.implausible) + len(report.unanchorable)
				t.Logf("span %d: %d boundaries, %d originals placed (%d moved), %d of the span placed again, %d refused",
					span, boundaries, originals, moved, again, refused)
				if originals != len(units) || moved != 0 {
					t.Errorf("%d of the feed's %d original units were placed and %d of them moved, want "+
						"all placed and none moved", originals, len(units), moved)
				}
				if refused != 0 || boundaries > 1 {
					t.Errorf("%d units refused and %d Intervals opened, want none and at most one",
						refused, boundaries)
				}
			})
		}
	}
}

// TestAnAudioTrackThatReturnsAloneKeepsItsMediaWithNoVideoAtAll is dev-233's
// outcome after the gate came off, and it is the case that cost the most.
//
// The track's timeline restarts from zero while the channel's video is gone
// entirely — the shape a door produces when it readmits one track of a
// two-track encoder and the other has spent its reconnect attempts. Before the
// repair the track was destroyed 256 units at a time for as long as it kept
// sending, and every one of those units was real media the node was holding.
//
// The repair needs no video to be correct, and that is settledDrift's doing:
// the track is put back on the offset its *own* Interval established, so it
// lands at the live edge rather than on the timeline it restarted from. What is
// given up is the absolute A/V guarantee for the span where there is no video
// to be in sync with — a trade taken deliberately, because a node that will not
// place the one track it has reports FILLER when it should report DEGRADED, so
// the refusal lost the media and made the channel state lie about it.
func TestAnAudioTrackThatReturnsAloneKeepsItsMediaWithNoVideoAtAll(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ before, gap time.Duration }{
		{20 * time.Second, 10 * time.Second},
		{20 * time.Second, 30 * time.Second},
		{40 * time.Second, 10 * time.Second},
		// Past defaultPlausibilityTolerance, which used to make the loss total
		// rather than partial. The repair intercepts the run before place ever
		// judges it, so the clamp's own threshold no longer governs a returning
		// track at all.
		{20 * time.Second, 90 * time.Second},
	} {
		got := restartFixture{before: c.before, gap: c.gap, after: 60 * time.Second}.run(t)
		if got.refusedVideo != 0 {
			t.Errorf("the video track lost %d units without sending any", got.refusedVideo)
		}
		if got.refusedAudio != 0 {
			t.Errorf("before=%s gap=%s: the audio track returned alone and lost %d units; a track "+
				"whose own timeline moved takes a map of its own, and needs no video to do it",
				c.before, c.gap, got.refusedAudio)
		}
		if got.placed != got.sent {
			t.Errorf("before=%s gap=%s: the audio track delivered %d of the %d units it sent",
				c.before, c.gap, got.placed, got.sent)
		}
		// And it came back at the live edge, not on the timeline it restarted
		// from: one segment is the whole of ADR-0002's snap residue, so
		// anything inside it is where the track belongs.
		if got.worstFromEdge > 2*time.Second {
			t.Errorf("before=%s gap=%s: a returning unit was placed %v from its own arrival; the "+
				"track was restored to a timeline rather than to the live edge",
				c.before, c.gap, got.worstFromEdge)
		}
		t.Logf("before=%s gap=%s: the audio track returned alone onto a channel with no video, "+
			"kept all %d units and landed within %v of its own arrival",
			c.before, c.gap, got.placed, got.worstFromEdge)
	}
}

// TestAReturningTrackNeverReachesThePlausibilityClamp records what became of
// the threshold the issue went looking for.
//
// It was real and it was defaultPlausibilityTolerance, but the distance it
// measured was the age of the anchor plus the outage rather than the outage:
// measured before the repair, a returning audio track was partly placed at 59 s since
// the anchor and wholly refused at 60 s. That boundary is no longer reachable
// by such a track, because the run is repaired before place is ever asked to
// judge it — which is worth a test of its own, since a threshold nobody can
// reach is a threshold that will be documented long after it stopped applying.
//
// The clamp itself is untouched and still guards what it was written for: a
// single corrupt timestamp with no corroboration behind it, on a track that has
// placed something for it to be judged against.
func TestAReturningTrackNeverReachesThePlausibilityClamp(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ before, gap time.Duration }{
		{50 * time.Second, 9 * time.Second},  // 59 s since the anchor: partly refused, once
		{50 * time.Second, 11 * time.Second}, // 61 s: wholly refused, once
		{20 * time.Second, 39 * time.Second},
		{20 * time.Second, 40 * time.Second},
	} {
		got := restartFixture{before: c.before, gap: c.gap, after: 60 * time.Second}.run(t)
		if got.placed != got.sent {
			t.Errorf("before=%s gap=%s (%s since the anchor): %d of %d returning units were "+
				"placed; nothing of a repaired track should reach the %s clamp",
				c.before, c.gap, c.before+c.gap, got.placed, got.sent,
				defaultPlausibilityTolerance)
		}
	}
}

// jumpFixture is the other half of dev-233's seam, and the one the live lane
// caught on its second run: both tracks keep running, and the audio track
// alone steps its own timeline — a reconnecting feeder that skipped the
// fragment its last request died in (test/cmafposter's feeder.run does exactly
// that, and so does a source that does not resend).
type jumpFixture struct {
	before, after time.Duration

	// by is how far the audio timeline steps forward at the seam.
	by time.Duration

	// onVideo puts the same step on the video track instead, which is the
	// comparison that makes the asymmetry a fact about canBreakAnchor rather
	// than about audio.
	onVideo bool

	// originOffset shifts every arrival, which is the only way a test can
	// choose the Interval's *snap residue*: ADR-0002 snaps the anchor down to
	// the grid boundary containing the first IDR's arrival, so how far behind
	// their own arrivals this Interval's units sit is decided by where in a
	// segment the channel happened to start. It is the accident dev-233's forward
	// margin used to hand a step as extra headroom.
	originOffset time.Duration
}

// snapResidue is how far behind its own arrivals this fixture's Interval sits:
// the distance from the first video IDR's arrival down to the grid boundary
// below it.
func (f jumpFixture) snapResidue() time.Duration {
	start := stageEpoch.Add(f.originOffset)
	const d = 2 * time.Second
	return time.Duration(start.UnixNano() % int64(d))
}

// run reports what each track lost and the worst A/V offset the run ever
// reached: how far an audio unit was placed from where the video track's own
// units sit, measured on the grid both were placed on.
func (f jumpFixture) run(t *testing.T) (video, audio int, worstAV time.Duration) {
	t.Helper()
	ticks := func(d time.Duration) int64 {
		return int64(d) * MPEG2TSTimescale / int64(time.Second)
	}
	var all []api.MediaUnit
	for _, tr := range []struct {
		id    api.TrackID
		step  int64
		video bool
	}{{"v720", videoStep, true}, {"a-main", audioStep, false}} {
		jump := int64(0)
		if tr.video == f.onVideo {
			jump = ticks(f.by)
		}
		for pts := int64(0); pts < ticks(f.before+f.after); pts += tr.step {
			stamp := pts
			if pts >= ticks(f.before) {
				stamp += jump
			}
			all = append(all, api.MediaUnit{
				TrackID: tr.id,
				PTS:     stamp,
				DTS:     stamp,
				ArrivalTS: stageEpoch.Add(f.originOffset +
					time.Duration(pts)*time.Second/time.Duration(MPEG2TSTimescale)),
				RandomAccess: !tr.video || pts%(2*MPEG2TSTimescale) == 0,
			})
		}
	}
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].ArrivalTS.Before(all[j-1].ArrivalTS); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}

	report := &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.Report = report
	placed := runStage(t, all, options)
	for _, refused := range append(report.implausible, report.unanchorable...) {
		if refused.track == "v720" {
			video++
			continue
		}
		audio++
	}
	worstAV = worstAVOffset(t, placed)
	return video, audio, worstAV
}

// lipSyncBound is the promise worstAV is held to, written as its number and not
// as maxTrackAnchorAVSkew: no map more than max(20 ms, half a frame) off the
// audio, 20 ms at these fixtures' 25 fps (law 5, the user guide's "Input
// requirements"). Compared by the constant's name, widening the constant
// widened every row with it (dev-1478).
const lipSyncBound = 20 * time.Millisecond

// worstAVOffset is the furthest the audio track was ever placed from where the
// video track sits, in wall-clock terms.
//
// Both readings are a unit's own distance from its arrival — grid time minus
// arrival — so their difference is what an A/V gauge would show and does not
// depend on the two tracks carrying units at the same instants. It is the
// quantity maxTrackAnchorAVSkew bounds, read off the output rather than off
// the branch that was supposed to bound it.
func worstAVOffset(t *testing.T, placed []GridUnit) time.Duration {
	t.Helper()
	if len(placed) == 0 {
		return 0
	}
	video, audio := time.Duration(0), time.Duration(0)
	seen := false
	worst := time.Duration(0)
	for _, unit := range placed {
		if unit.Unit.ArrivalTS.IsZero() {
			continue
		}
		timescale := int64(VideoTimescale)
		if unit.Unit.TrackID == "a-main" {
			timescale = AudioTimescale
		}
		grid, err := unit.Grid.Track(timescale)
		if err != nil {
			t.Fatalf("Track: %v", err)
		}
		at := ticksDuration(
			unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, grid.Timescale)-
				unit.Grid.TicksSince(unit.Unit.ArrivalTS, grid.Timescale), grid.Timescale)
		if unit.Unit.TrackID == "a-main" {
			audio, seen = at, true
		} else {
			video = at
		}
		if !seen {
			continue
		}
		if off := video - audio; off > worst || -off > worst {
			if off < 0 {
				off = -off
			}
			worst = off
		}
	}
	return worst
}

// TestOneFragmentOfForwardStepOnTheAudioTrackAloneIsAbsorbed is dev-233's
// regression gate, and it is the test that inverted.
//
// Before the repair, the *same* step cost zero on the track ADR-0002 can
// anchor from and destroyed the track it cannot — 2560 units over a minute,
// ten whole evidence buffers, with no end to it while the feed kept sending.
// Now both cost nothing: the video track re-anchors the channel and the audio
// track takes a map of its own (reanchorTrack), and the A/V offset that second
// map introduces is inside maxTrackAnchorAVSkew.
//
// Two seconds is one fragment of this grid, and it is over the margin for a
// reason worth naming: anomalous gives a unit *ahead* of its own arrival the
// tolerance alone and no segment with it (dev-198, dev-186), so the forward margin
// on this channel is DriftTolerance — 1 s — and one skipped fragment clears it.
//
// **The headroom is not exactly 1 s, and that is why this is intermittent.**
// ADR-0002 snaps an anchor down to the grid boundary containing the anchoring
// unit's arrival, so every unit of the Interval already sits up to a whole d
// *behind* its own arrival. A forward step has to spend that residue before it
// reaches the margin, so what a skipped fragment costs depends on where the
// channel's anchor happened to snap: measured against this file's stageEpoch,
// whose residue is 0.6 s, 1.1 s of forward step is absorbed and 2 s is not.
func TestOneFragmentOfForwardStepOnTheAudioTrackAloneIsAbsorbed(t *testing.T) {
	t.Parallel()
	const by = 2 * time.Second

	video, audio, worstAV := jumpFixture{before: 20 * time.Second, after: 60 * time.Second,
		by: by}.run(t)
	if video != 0 || audio != 0 {
		t.Errorf("a %s forward step on the audio track alone cost %d video and %d audio units,"+
			" want none: the channel anchor is not the track's to move, but its own map is",
			by, video, audio)
	}
	if worstAV > lipSyncBound {
		t.Errorf("the audio track was placed %v from the video track, past the %v a second"+
			" anchor may introduce", worstAV, lipSyncBound)
	}
	t.Logf("a %s forward step on the audio track alone cost nothing and left the tracks %v apart",
		by, worstAV)

	onVideo, alsoAudio, _ := jumpFixture{before: 20 * time.Second, after: 60 * time.Second,
		by: by, onVideo: true}.run(t)
	if onVideo != 0 || alsoAudio != 0 {
		t.Errorf("the same %s step taken by the video track cost %d video and %d audio units;"+
			" the track that can break the anchor loses nothing", by, onVideo, alsoAudio)
	}
}

// TestTheSecondAnchorNeedsNoVideoToBeCorrect is the bound restated after the
// gate came off, and it is still a bound — it is just not a gate any more.
//
// The repair used to require a fresh reading from a placing video track and
// refuse without one. What made that safe to drop is that the arithmetic stopped
// needing another track at all: settledDrift restores this track to the offset
// its own Interval gave it, so the A/V relationship the Interval established is
// preserved by construction. The bound that remains is the residue check —
// twenty milliseconds, which is one integer rescale's worth — and it is checked
// against that same offset.
//
// This asserts the part a reader would otherwise have to take on trust: with
// the video track running and with it absent, the repaired track lands in the
// same place relative to its own arrivals.
func TestTheSecondAnchorNeedsNoVideoToBeCorrect(t *testing.T) {
	t.Parallel()
	withVideo := jumpFixture{before: 20 * time.Second, after: 40 * time.Second,
		by: 2 * time.Second}
	video, audio, worstAV := withVideo.run(t)
	if video != 0 || audio != 0 {
		t.Fatalf("with the video half running, a 2s step cost %d video and %d audio units",
			video, audio)
	}
	if worstAV > lipSyncBound {
		t.Errorf("with the video half running the tracks ended %v apart, past %v",
			worstAV, lipSyncBound)
	}

	// The same track, with no video on the channel at all. The reading that
	// matters here is its distance from its own arrival, because there is no
	// video to be measured against — and it is the same small residue.
	alone := restartFixture{before: 20 * time.Second, gap: 30 * time.Second,
		after: 60 * time.Second}.run(t)
	if alone.refusedAudio != 0 || alone.placed != alone.sent {
		t.Fatalf("with no video the track lost %d units and delivered %d of %d",
			alone.refusedAudio, alone.placed, alone.sent)
	}
	if alone.worstFromEdge > 2*time.Second {
		t.Errorf("with no video the track was placed %v from its own arrival; the offset it is "+
			"restored to is its own Interval's, which is the live edge", alone.worstFromEdge)
	}
	t.Logf("with video the repaired track sits %v from it; with no video at all it sits %v from "+
		"its own arrival", worstAV, alone.worstFromEdge)
}

// TestAForwardStepIsJudgedTheSameWhereverTheAnchorSnapped is repair (b), and it
// is the half that has nothing to do with audio.
//
// anomalous gives a unit ahead of its own arrival the tolerance alone and no
// segment with it (dev-198, dev-186). Measured from zero that is not one rule but a
// family of them: ADR-0002 snaps an anchor *down*, so the Interval starts up to
// a whole d behind its own arrivals, and a forward step has to spend that
// residue before it reaches the margin. The same one-and-a-half-second step was
// therefore noticed on a channel whose anchor snapped by 0.2 s and silently
// placed on one whose anchor snapped by 1.8 s — leaving that track a second and
// a half from the video with no counter, no log line and no repair.
//
// Measuring the forward half from the Interval's own offset makes the rule the
// one its documentation already claimed: a step past DriftTolerance is
// evidence, wherever the channel started.
func TestAForwardStepIsJudgedTheSameWhereverTheAnchorSnapped(t *testing.T) {
	t.Parallel()
	// A step comfortably past the 1 s tolerance and comfortably short of the
	// segment the old margin could add to it, so that the two rules disagree on
	// every residue below rather than on a boundary case.
	const by = 1500 * time.Millisecond

	for _, offset := range []time.Duration{
		-400 * time.Millisecond, 0, 400 * time.Millisecond, 1200 * time.Millisecond,
	} {
		f := jumpFixture{before: 20 * time.Second, after: 40 * time.Second, by: by,
			originOffset: offset}
		video, audio, worstAV := f.run(t)
		if video != 0 || audio != 0 {
			t.Errorf("snap residue %v: a %v forward step cost %d video and %d audio units",
				f.snapResidue(), by, video, audio)
		}
		if worstAV > lipSyncBound {
			t.Errorf("snap residue %v: a %v forward step left the tracks %v apart, past the %v "+
				"bound — a step past the tolerance is evidence wherever the channel started",
				f.snapResidue(), by, worstAV, lipSyncBound)
		}
		t.Logf("snap residue %v: a %v forward step left the tracks %v apart",
			f.snapResidue(), by, worstAV)
	}
}

// TestAForwardStepInsideTheToleranceIsStillContent is the other side of the
// same rule, and it is what stops repair (b) from turning DriftTolerance into
// a hair trigger: a step the policy says is absorbable is still absorbed, and
// the track is left where its own timestamps put it rather than being held,
// judged and re-anchored for a drift the channel chose to allow.
func TestAForwardStepInsideTheToleranceIsStillContent(t *testing.T) {
	t.Parallel()
	const by = 900 * time.Millisecond

	f := jumpFixture{before: 20 * time.Second, after: 40 * time.Second, by: by}
	video, audio, worstAV := f.run(t)
	if video != 0 || audio != 0 {
		t.Errorf("a %v step inside the %v tolerance cost %d video and %d audio units",
			by, issue233Policy().DriftTolerance, video, audio)
	}
	if worstAV < by {
		t.Errorf("a %v step inside the tolerance was repaired to %v apart; a policy that says "+
			"half a segment of drift is absorbable has to absorb it", by, worstAV)
	}
}

// orderingFixture is the interleaving the live seam produced and the unit
// tests above did not: one track steps its own timeline alone and is given a
// map of its own, and then the *channel's* anchor is replaced under it.
//
// It exists because breakAnchor deliberately throws every per-track override
// away — an override is an offset from the anchor being replaced — so the
// question it leaves open is whether the track that was repaired is repaired
// again, or whether it falls back into the refusing path with its own timeline
// now twice removed from the channel's.
type orderingFixture struct {
	audioStepsAt, videoBreaksAt, total time.Duration

	// by is how far the audio timeline steps at audioStepsAt.
	by time.Duration

	// sibling, when set, is a second video leg of the same encoder beside the
	// reference v720, restarting with it, whose units arrive siblingLate after
	// the reference's. worstAV is then measured against the reference alone.
	sibling     api.TrackID
	siblingLate time.Duration
}

func (f orderingFixture) run(t *testing.T) (sent, placed, refused int, worstAV time.Duration) {
	t.Helper()
	out, sent, report := f.place(t)
	var measured []GridUnit
	for _, unit := range out {
		if unit.Unit.TrackID == "a-main" {
			placed++
		}
		if unit.Unit.TrackID != f.sibling {
			measured = append(measured, unit)
		}
	}
	refused = len(report.implausible) + len(report.unanchorable)
	return sent, placed, refused, worstAVOffset(t, measured)
}

// place runs the fixture's feed through the stage: what it placed, how many
// audio units it sent, and what it reported.
func (f orderingFixture) place(t *testing.T) (out []GridUnit, sent int, report *recordingReporter) {
	t.Helper()
	ticks := func(d time.Duration) int64 {
		return int64(d) * MPEG2TSTimescale / int64(time.Second)
	}
	type track struct {
		id    api.TrackID
		step  int64
		video bool
		late  time.Duration
	}
	tracks := []track{{"v720", videoStep, true, 0}, {"a-main", audioStep, false, 0}}
	if f.sibling != "" {
		tracks = append(tracks, track{f.sibling, videoStep, true, f.siblingLate})
	}
	var all []api.MediaUnit
	for _, tr := range tracks {
		for pts := int64(0); pts < ticks(f.total); pts += tr.step {
			stamp := pts
			switch {
			case !tr.video && pts >= ticks(f.audioStepsAt):
				stamp += ticks(f.by)
			case tr.video && pts >= ticks(f.videoBreaksAt):
				// The video encoder restarts: its timeline begins again at
				// zero while its arrivals carry on, which is what breaks the
				// channel anchor.
				stamp = pts - ticks(f.videoBreaksAt)
			}
			all = append(all, api.MediaUnit{
				TrackID: tr.id, PTS: stamp, DTS: stamp,
				ArrivalTS: stageEpoch.Add(tr.late +
					time.Duration(pts)*time.Second/time.Duration(MPEG2TSTimescale)),
				RandomAccess: !tr.video || pts%(2*MPEG2TSTimescale) == 0,
			})
			if !tr.video {
				sent++
			}
		}
	}
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].ArrivalTS.Before(all[j-1].ArrivalTS); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}

	report = &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.Report = report
	if f.sibling != "" {
		options.Tracks[f.sibling] = Track{Timescale: VideoTimescale, Video: true}
	}
	return runStage(t, all, options), sent, report
}

// TestAChannelReanchorUnderARepairedTrackRepairsItAgain is the ordering the
// live run put the question to, written down.
//
// breakAnchor throws every per-track override away, which is right — an
// override is an offset from the anchor being replaced, and one measured
// against an abandoned anchor means nothing. What that leaves to prove is that
// the track it was repairing does not fall back into the refusing path: its own
// timeline is now two steps from the channel's, and nothing about the new
// channel anchor describes it.
func TestAChannelReanchorUnderARepairedTrackRepairsItAgain(t *testing.T) {
	t.Parallel()
	sent, placed, refused, worstAV := orderingFixture{
		audioStepsAt: 20 * time.Second, videoBreaksAt: 40 * time.Second,
		total: 80 * time.Second, by: 2 * time.Second,
	}.run(t)

	if refused != 0 {
		t.Errorf("a channel re-anchor under a repaired track cost it %d units; the override is "+
			"thrown away with the anchor it was measured against and has to be re-established",
			refused)
	}
	if placed != sent {
		t.Errorf("the audio track delivered %d of the %d units it sent across a step of its own "+
			"and a channel re-anchor over it", placed, sent)
	}
	if worstAV > lipSyncBound {
		t.Errorf("the tracks ended %v apart, past the %v a second anchor may introduce",
			worstAV, lipSyncBound)
	}
	t.Logf("the audio track stepped alone, the channel re-anchored over it, and the track kept "+
		"all %d of its units %v from the video", placed, worstAV)
}

// TestOnlyAMapABreakSetIsMarkedAsAnIntervals is dev-1956: GridUnit.OnInterval,
// the mark the packager reads to tell a re-anchor's seam inside a position from
// a track's own re-map (dev-1632), is true on a map a break set and on nothing
// else. The ordering above places on all three kinds: the channel's first map,
// set by no break; the map the video's restart breaks it onto; and the audio's
// own re-map, before the break and again after it. A unit a later break
// carries on the map it replaced is markedByBreak's other caller's, in
// band_test.go.
func TestOnlyAMapABreakSetIsMarkedAsAnIntervals(t *testing.T) {
	t.Parallel()
	const breaksAt = 40 * time.Second
	out, _, _ := orderingFixture{
		audioStepsAt: 20 * time.Second, videoBreaksAt: breaksAt,
		total: 80 * time.Second, by: 2 * time.Second,
	}.place(t)

	first, broken := markedByBreak(t, out, "v720")
	var onBreak, remapped int
	for _, p := range out {
		switch {
		case broken[p.Anchor]:
			onBreak++
		case p.Anchor != first && !p.Unit.ArrivalTS.Before(stageEpoch.Add(breaksAt)):
			remapped++
		}
	}
	if onBreak == 0 || remapped == 0 {
		t.Fatalf("placed %d units on a map a break set and %d on the audio's re-map after it; "+
			"the test needs both", onBreak, remapped)
	}
	t.Logf("%d units on a map a break set marked, %d on a track's re-map after it not", onBreak, remapped)
}

// TestAReturnOntoABreaksMapAfterAnOwnOverrideIsNotMarked is dev-1963: the audio
// rides the break's map A_1, leaves it for an own override, and returns onto
// A_1. The return opens no Interval, as a return onto A_0 opens none, so its
// units are unmarked until the next break; the audio's units on A_1 before the
// override stay marked.
func TestAReturnOntoABreaksMapAfterAnOwnOverrideIsNotMarked(t *testing.T) {
	t.Parallel()
	run := runOracle(t, timingshapes.ReturnAfterOwnOverride())
	var broke Anchor
	var before, own, back, wrong int
	for _, p := range run.placed {
		if p.Unit.TrackID != timingshapes.Audio {
			continue
		}
		var want bool
		switch {
		case before == 0 && !p.Boundary:
			continue
		case before == 0 || own == 0 && p.Anchor == broke:
			broke, want = p.Anchor, true
			before++
		case p.Anchor != broke:
			own++
		default:
			back++
		}
		if p.OnInterval != want {
			if wrong++; wrong <= 3 {
				t.Errorf("a-main at PTS %d: OnInterval %v, want %v", p.Unit.PTS, p.OnInterval, want)
			}
		}
	}
	if before == 0 || own == 0 || back == 0 {
		t.Fatalf("the audio placed %d units on the break's map, %d on its own override, %d back on the break's map; "+
			"the test needs all three", before, own, back)
	}
	t.Logf("%d units on the break's map marked, %d on the override and %d back on the map not", before, own, back)
}

// TestABreaksBoundaryOwedPastAFollowIsMarked is dev-1963's other side (2157 r1):
// the video steps 500 ms inside the drift tolerance with the audio unstepped,
// so after the stall's break the audio's first units follow on its own map and
// still owe the break's Boundary. The unit that pays it opens the audio's
// Interval on the break's map, a real seam, so it is marked, and so is every
// audio unit after it on that map.
func TestABreaksBoundaryOwedPastAFollowIsMarked(t *testing.T) {
	t.Parallel()
	f := timingshapes.ReturnAfterOwnOverride()
	f.Step, f.StepAudio = timingshapes.MPEGTS/2, false
	run := runOracle(t, f)
	// The break is read off the video, which only the channel's maps place.
	var first, broke Anchor
	var boundaries, after, followed, wrong int
	for _, p := range run.placed {
		switch {
		case p.Unit.TrackID == timingshapes.V720 && first == (Anchor{}):
			first = p.Anchor
		case p.Unit.TrackID == timingshapes.V720 && broke == (Anchor{}) && p.Anchor != first:
			broke = p.Anchor
		}
		if p.Unit.TrackID != timingshapes.Audio || broke == (Anchor{}) {
			continue
		}
		switch {
		case p.Anchor != broke && boundaries == 0:
			followed++
			continue
		case p.Anchor != broke:
			continue
		case p.Boundary:
			boundaries++
		default:
			after++
		}
		if !p.OnInterval {
			if wrong++; wrong <= 3 {
				t.Errorf("a-main at PTS %d (Boundary %v): OnInterval false, want true", p.Unit.PTS, p.Boundary)
			}
		}
	}
	if boundaries != 1 || followed == 0 || after == 0 {
		t.Fatalf("after the break the audio placed %d units on its own map, %d Boundaries and %d units after it "+
			"on the break's map; the test needs some, one and some", followed, boundaries, after)
	}
	if wrong > 3 {
		t.Errorf("and %d more", wrong-3)
	}
	t.Logf("%d audio units followed on the audio's own map, then a Boundary and %d units on the break's map",
		followed, after)
}

// markedByBreak fails t unless every unit in out carries OnInterval exactly
// when its map is one a break set. Which map that is is read off the reference
// leg, which only the channel's maps place: the first it rode is the channel's
// first, set by no break, every later one a break's, and any other a track's
// own re-map. It returns the first and the set a break set. Maps are told
// apart by value, so it does not apply to a break onto a map equal in value to
// the first (dev-1821), where it wants false on units the stage rightly marks, nor
// to a track's return onto a break's map after its own override (dev-1963), where
// it wants true on units the stage rightly leaves unmarked.
func markedByBreak(t *testing.T, out []GridUnit, reference api.TrackID) (first Anchor, broken map[Anchor]bool) {
	t.Helper()
	broken = map[Anchor]bool{}
	rode := false
	for _, p := range out {
		switch {
		case p.Unit.TrackID != reference:
		case !rode:
			first, rode = p.Anchor, true
		case p.Anchor != first:
			broken[p.Anchor] = true
		}
	}
	if !rode {
		t.Fatalf("%s placed nothing, so no map can be read off it", reference)
	}
	wrong := 0
	for _, p := range out {
		if want := broken[p.Anchor]; p.OnInterval != want {
			if wrong++; wrong <= 3 {
				t.Errorf("%s at PTS %d: OnInterval %v, want %v", p.Unit.TrackID, p.Unit.PTS, p.OnInterval, want)
			}
		}
	}
	if wrong > 3 {
		t.Errorf("and %d more of %d units marked wrong", wrong-3, len(out))
	}
	return first, broken
}

// TestARepairedTrackIsRestoredToTheReferenceLegsOffsetWhereASiblingSortsFirst
// is dev-1455: the same ordering on a ladder whose reference, v720, does not sort
// first by name. After the channel re-anchor the audio track has no reading of
// its own, so it takes the offset the Interval gave a video leg, and only
// ReferenceVideo holds the map (dev-1262, decision O1). v1080 sorts first and its
// units arrive 100 ms after the reference's, so adopting its offset puts the
// audio 100 ms off the reference, past the 20 ms bound.
func TestARepairedTrackIsRestoredToTheReferenceLegsOffsetWhereASiblingSortsFirst(t *testing.T) {
	t.Parallel()
	sent, placed, refused, worstAV := orderingFixture{
		audioStepsAt: 20 * time.Second, videoBreaksAt: 40 * time.Second,
		total: 80 * time.Second, by: 2 * time.Second,
		sibling: legHi, siblingLate: 100 * time.Millisecond,
	}.run(t)
	if refused != 0 || placed != sent {
		t.Errorf("the audio track delivered %d of %d units and %d units were refused", placed, sent, refused)
	}
	if worstAV > lipSyncBound {
		t.Errorf("the audio track ended %v from the reference leg, past the %v a second anchor "+
			"may introduce: it took the offset of %s, which sorts first, not of ReferenceVideo",
			worstAV, lipSyncBound, legHi)
	}
	t.Logf("the audio track kept all %d units, %v from the reference leg", placed, worstAV)
}

// TestARepairedTrackIsRepairedAgainWhenItsVideoIsGone is the live seam's own
// shape, and it is the case the gate used to refuse.
//
// A track steps its own timeline and is repaired; the video half then goes away
// entirely — which on a live channel is the filler taking over, invisible to
// this stage, because a filled segment is synthesised below it. A further step
// of the track's own is repaired just the same, because what it is restored to
// is its own offset and not a reading from a track that is no longer there.
func TestARepairedTrackIsRepairedAgainWhenItsVideoIsGone(t *testing.T) {
	t.Parallel()
	// The control: the video half runs throughout, so the two cases differ in
	// one fact and not two.
	withVideo := orderingFixture{audioStepsAt: 20 * time.Second,
		videoBreaksAt: time.Hour, total: 60 * time.Second, by: 2 * time.Second}
	sent, placed, refused, _ := withVideo.run(t)
	if refused != 0 || placed != sent {
		t.Fatalf("with the video half running the audio step cost %d units and delivered %d of %d",
			refused, placed, sent)
	}

	alone := restartFixture{before: 20 * time.Second, gap: 10 * time.Second,
		after: 60 * time.Second}.run(t)
	if alone.refusedAudio != 0 {
		t.Errorf("with no video placing, the track's own step cost it %d units; the offset it is "+
			"restored to is its own and needs no other track", alone.refusedAudio)
	}
	if alone.placed != alone.sent {
		t.Errorf("with no video placing the track delivered %d of the %d units it sent",
			alone.placed, alone.sent)
	}
}

// perFragmentArrival is the arrival model every other fixture in this file does
// not have, and the one the live seam actually runs on.
//
// A receiver that delivers whole CMAF fragments learns one arrival instant per
// fragment and stamps every sample of it with that instant (internal/ingest's
// CMAF-Ingest door). So a drift reading — grid time minus arrival — is not a
// number, it is a sawtooth: at its peak on a fragment's first sample and a
// whole fragment lower on its last.
//
// Every fixture above stamps each sample with its own arrival, which is what an
// MPEG-2 transport stream gives and what makes drift a flat line. That is why
// they could not see dev-233's repair mis-phasing itself: it compared a reading
// taken at one phase of that sawtooth with one taken at another.
type perFragmentArrival struct {
	stepAt, by, total time.Duration
}

func (f perFragmentArrival) run(t *testing.T) (sent, placed, refused int, worstAV time.Duration) {
	t.Helper()
	ticks := func(d time.Duration) int64 {
		return int64(d) * MPEG2TSTimescale / int64(time.Second)
	}
	const fragment = 2 * time.Second
	var all []api.MediaUnit
	for _, tr := range []struct {
		id    api.TrackID
		step  int64
		video bool
	}{{"v720", videoStep, true}, {"a-main", audioStep, false}} {
		for pts := int64(0); pts < ticks(f.total); pts += tr.step {
			stamp := pts
			if !tr.video && pts >= ticks(f.stepAt) {
				stamp += ticks(f.by)
			}
			// The whole fragment lands when its last sample does.
			delivered := (pts/ticks(fragment) + 1) * ticks(fragment)
			all = append(all, api.MediaUnit{
				TrackID: tr.id, PTS: stamp, DTS: stamp,
				ArrivalTS: stageEpoch.Add(
					time.Duration(delivered) * time.Second / time.Duration(MPEG2TSTimescale)),
				RandomAccess: !tr.video || pts%ticks(fragment) == 0,
			})
			if !tr.video {
				sent++
			}
		}
	}
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].ArrivalTS.Before(all[j-1].ArrivalTS); j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	report := &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.Report = report
	out := runStage(t, all, options)
	for _, unit := range out {
		if unit.Unit.TrackID == "a-main" {
			placed++
		}
	}
	return sent, placed, len(report.implausible) + len(report.unanchorable), worstAVOffset(t, out)
}

// TestTheRepairCostsNoAlignmentWhenArrivalIsStampedPerFragment is the unit-level
// counterpart of the live run that caught this.
//
// The claim is a *comparison* and it has to be: on this arrival model the A/V
// reading is never near zero, because a whole fragment's samples share one
// arrival and the reading sawtooths across the fragment whatever the stage
// does. So the question is not what the number is, it is whether the repair
// changed it — and it must not, because a track put back on its own offset is
// a track that has not moved relative to anything.
//
// Measured before the phase fix: the control read 1.9947 s and the repaired run
// 2.5947 s, six hundred milliseconds of misalignment introduced by the repair
// itself, which the live lane then read as 2.042 s of A/V drift on a channel
// whose baseline was 2 s.
func TestTheRepairCostsNoAlignmentWhenArrivalIsStampedPerFragment(t *testing.T) {
	t.Parallel()
	const total = 60 * time.Second

	// The control: the same feed with no step at all, so what differs between
	// the two runs is one fact.
	_, quietPlaced, quietRefused, quiet := perFragmentArrival{
		stepAt: 20 * time.Second, by: 0, total: total}.run(t)
	if quietRefused != 0 {
		t.Fatalf("the control feed lost %d units without stepping anything", quietRefused)
	}

	sent, placed, refused, repaired := perFragmentArrival{
		stepAt: 20 * time.Second, by: 2 * time.Second, total: total}.run(t)
	if refused != 0 {
		t.Errorf("a one-fragment step cost the track %d units on a receiver that stamps arrival "+
			"per fragment", refused)
	}
	if placed < quietPlaced-1 {
		t.Errorf("the repaired track delivered %d units against the control's %d, of %d sent",
			placed, quietPlaced, sent)
	}
	if repaired != quiet {
		t.Errorf("the repair moved the A/V reading from %v to %v; a track put back on its own "+
			"offset has not moved relative to anything, and a difference here is the repair "+
			"mis-phasing itself against a sawtooth (dev-233)", quiet, repaired)
	}
	t.Logf("a one-fragment step cost nothing and left the A/V reading at the control's %v", repaired)
}

// --- dev-73's second route, found by a lane that only fails sometimes ----------

// periodicOutage is the shape the hysteresis lane feeds a channel: a free
// running encoder the node hears for two seconds in every eight, because a tap
// is cut for six and restored for two, three times over.
//
// The surviving random-access points are therefore exactly one period apart,
// every cycle, by construction — which is dev-73 exactly: "a 6 s off / 2 s on
// relay put the surviving IDRs 8 s apart, twice, and locked that as an 8 s
// GOP", and GOPDividesSegment then fails the channel permanently against a 2 s
// grid.
type periodicOutage struct {
	on, off, gop, run time.Duration

	// flagged says the demux reported the transport break on the first unit
	// after each gap, which is what dev-73's original fix relies on.
	flagged bool
}

func (f periodicOutage) cadence(t *testing.T) (gop time.Duration, steps int) {
	t.Helper()
	ticks := func(d time.Duration) int64 {
		return int64(d) * MPEG2TSTimescale / int64(time.Second)
	}
	options := videoOnly()
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	s.options.SourceTimescale = MPEG2TSTimescale

	period := f.on + f.off
	gapped := false
	for pts := int64(0); pts < ticks(f.run); pts += videoStep {
		if time.Duration(pts)*time.Second/time.Duration(MPEG2TSTimescale)%period >= f.on {
			// The tap is cut: the encoder produced this frame and the node
			// never saw it.
			gapped = true
			continue
		}
		unit := api.MediaUnit{
			TrackID: "v720", PTS: pts, DTS: pts,
			ArrivalTS: stageEpoch.Add(
				time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess:  pts%ticks(f.gop) == 0,
			Discontinuity: gapped && f.flagged,
		}
		gapped = false
		s.observeGOP(unit)
	}
	c := s.cadences["v720"]
	return ticksDuration(c.gop, s.options.Timescale), c.steps
}

// TestAPeriodicOutageNeverLocksItsOwnPeriodAsTheCadence is the regression test
// for an outage whose breaks the demux does not flag.
//
// dev-73's fix is `torn`, set from the demux's discontinuity flag — and over
// MPEG-2 transport stream that flag comes from a **four-bit** continuity
// counter. A cut that loses a multiple of sixteen payload packets on a PID
// advances the counter exactly as an unbroken stream would, so the break is
// invisible and the outage's period is measured as the encoder's cadence.
//
// It is not a rare corner. Instrumented on the hysteresis lane's own cuts on
// 2026-09-21: the break was detected on three of three cuts for every PSI and
// audio PID, and on **one of three** for the video PID that decides the check —
// so two consecutive misses, which is all it takes, are an ordinary outcome.
// That is why the lane failed twice and then passed six times on the same tree,
// and why it was attributed to whichever change happened to be under test.
//
// The unflagged half of this test fails before the fix and is the whole point of
// it; the flagged half pins dev-73's original defence so that neither can be
// removed believing the other covers it.
func TestAPeriodicOutageNeverLocksItsOwnPeriodAsTheCadence(t *testing.T) {
	t.Parallel()
	for _, flagged := range []bool{true, false} {
		f := periodicOutage{on: 2 * time.Second, off: 6 * time.Second,
			gop: 2 * time.Second, run: 80 * time.Second, flagged: flagged}
		gop, steps := f.cadence(t)
		if gop != 0 {
			t.Errorf("a %s-on %s-off relay with the break flagged=%t locked a %s cadence over %d "+
				"steps; the period of an outage is not an encoder's GOP (dev-73)",
				f.on, f.off, flagged, gop, steps)
		}
	}
}

// TestAnUninterruptedFeedStillLocksItsCadence is the other side, and it is what
// stops the arrival-gap half of the defence from being a rule that never lets a
// cadence lock at all: the same encoder, heard continuously, locks the GOP it
// actually has.
func TestAnUninterruptedFeedStillLocksItsCadence(t *testing.T) {
	t.Parallel()
	// on == run, so the tap is never cut.
	f := periodicOutage{on: time.Hour, off: 6 * time.Second,
		gop: 2 * time.Second, run: 20 * time.Second}
	gop, steps := f.cadence(t)
	if gop != 2*time.Second {
		t.Errorf("an uninterrupted feed with a %s GOP locked %s over %d steps", f.gop, gop, steps)
	}
}

// restartAfterAnOutage is dev-2496's feed: an encoder that stops for gap and
// starts again with both timelines begun again where its first run began, as
// ffmpeg does, its video arriving behind its audio of the same instant: by
// before in the first run, by after in the second.
func restartAfterAnOutage(gap, before, after time.Duration) []api.MediaUnit {
	const start = 126000 // ffmpeg's 1.4 s
	ticks := func(d time.Duration) int64 { return int64(d) * MPEG2TSTimescale / int64(time.Second) }
	var all []api.MediaUnit
	session := func(from, span, lag time.Duration) {
		for _, tr := range []struct {
			id    api.TrackID
			step  int64
			video bool
		}{{"v720", videoStep, true}, {"a-main", audioStep, false}} {
			for pts := int64(0); pts < ticks(span); pts += tr.step {
				at := stageEpoch.Add(from + time.Duration(pts)*time.Second/time.Duration(MPEG2TSTimescale))
				if tr.video {
					at = at.Add(lag)
				}
				all = append(all, api.MediaUnit{TrackID: tr.id, PTS: start + pts, DTS: start + pts, ArrivalTS: at,
					RandomAccess: !tr.video || pts%(2*MPEG2TSTimescale) == 0})
			}
		}
	}
	session(0, 26*time.Second, before)
	session(26*time.Second+gap, 10*time.Second, after)
	slices.SortStableFunc(all, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return all
}

// TestAnEncoderRestartedAfterAnOutageKeepsItsAudioWholeInEachPosition is
// dev-2496: an encoder stops past the loss, and its audio's debounce corroborates
// the restart while its video still holds the run its IDR opened. The audio
// took a map of its own at once (dev-233), on the closed Interval's offset, and
// the video's break moved it to the new anchor a moment later, so its next unit
// stepped inside the position by the difference of the two Intervals' snaps:
// on the live HEVC filler lane 5696 ticks where the feed stepped 1024, which
// the packager read as a hole and ended the position at (lostFrames), 85
// units of a-main dropped. A step back is the overlap it drops instead (dev-264).
// The audio waits for its video's verdict and is placed on the break's map, so
// every unit that continues its predecessor in the feed continues it on the
// grid.
//
// Swept over the restart's arrival phase in d, at 37 ms, and over video
// arriving with its audio and up to 100 ms behind it, inside the 149 ms the
// audio's debounce takes to corroborate (its eighth unit, seven AAC frames on).
// Audio further ahead of its video is dev-2711's, below.
func TestAnEncoderRestartedAfterAnOutageKeepsItsAudioWholeInEachPosition(t *testing.T) {
	t.Parallel()
	audioWholeInEachPosition(t, 0, 40*time.Millisecond, 100*time.Millisecond)
}

// TestAnEncoderRestartedWithItsAudioFarAheadKeepsItWholeInEachPosition is
// dev-2711: the same restart with its audio 200 to 500 ms ahead of its video, as
// it was before the outage. That audio's run corroborates before its video's
// run opens, so it took a map of its own on the closed Interval's offset, and
// the break moved it a moment later, by the two snaps' difference inside a
// position. It waits instead as long as the closed Interval measured it ahead
// of its video, plus a frame, and its video's IDR run opens in that wait.
func TestAnEncoderRestartedWithItsAudioFarAheadKeepsItWholeInEachPosition(t *testing.T) {
	t.Parallel()
	audioWholeInEachPosition(t, 200*time.Millisecond, 300*time.Millisecond, 500*time.Millisecond)
}

// TestARestartedAudioFurtherAheadThanItsMeasuredLeadTakesItsOwnMap is the
// bound on dev-2711's wait: audio that comes back further ahead of its video than
// the closed Interval measured, 500 ms where it was 200 ms, waits that lead and
// a frame, then takes a map of its own as before (dev-233) and is placed before
// its video's run arrives, rather than waiting for a video that may not come.
func TestARestartedAudioFurtherAheadThanItsMeasuredLeadTakesItsOwnMap(t *testing.T) {
	t.Parallel()
	const gap = 4 * time.Second
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	restart := stageEpoch.Add(26*time.Second + gap)
	for _, p := range runStage(t, restartAfterAnOutage(gap, 200*time.Millisecond, 500*time.Millisecond), options) {
		if p.Unit.ArrivalTS.Before(restart) {
			continue
		}
		if p.Unit.TrackID != "a-main" {
			t.Fatal("the restart's video was placed before its audio, 500 ms ahead of it: the audio waited " +
				"past the 200 ms lead its closed Interval measured and a frame")
		}
		return
	}
	t.Fatal("no unit of the restart was placed")
}

// TestARestartedAudioWhoseVideoNeverComesIsPlacedOnceItsDeadlinePasses is the
// same bound with no arrival to end the wait: the restart's audio, 200 ms
// ahead of its video as measured, corroborates and stops before its deadline,
// and its video never comes. Held for a unit that is not coming, it would sit
// until the stage closed; the tick that reads the session as lost (releaseLost)
// gives it its own map instead.
func TestARestartedAudioWhoseVideoNeverComesIsPlacedOnceItsDeadlinePasses(t *testing.T) {
	t.Parallel()
	const gap, kept = 4 * time.Second, 10 // ten AAC frames, 213 ms: past the debounce, inside 240 ms
	restart := stageEpoch.Add(26*time.Second + gap)
	var units []api.MediaUnit
	audio := 0
	for _, u := range restartAfterAnOutage(gap, 200*time.Millisecond, 200*time.Millisecond) {
		if u.ArrivalTS.Before(restart) || u.TrackID == "a-main" && audio < kept {
			if !u.ArrivalTS.Before(restart) {
				audio++
			}
			units = append(units, u)
		}
	}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit, 4*len(units))
	placed := func() (n int) {
		for len(out) > 0 {
			if u := <-out; !u.Unit.ArrivalTS.Before(restart) {
				n++
			}
		}
		return n
	}
	for _, u := range units {
		if !s.forward(t.Context(), u, out) {
			t.Fatal("the stage stopped")
		}
	}
	if n := placed(); n != 0 {
		t.Fatalf("%d of the restart's %d audio units were placed before its deadline; want them waiting", n, kept)
	}
	if !s.releaseLost(t.Context(), units[len(units)-1].ArrivalTS.Add(s.lostAfter()), out) {
		t.Fatal("the stage stopped")
	}
	if n := placed(); n != kept {
		t.Errorf("the tick past its deadline placed %d of the restart's %d audio units; want all, on a map of its own", n, kept)
	}
}

// audioWholeInEachPosition sweeps restartAfterAnOutage over the restart's
// arrival phase in d, at 37 ms, for each lag of the video behind its audio,
// the same in both runs, and fails on every a-main step inside a position where
// the feed stepped one frame and the grid did not.
func audioWholeInEachPosition(t *testing.T, lags ...time.Duration) {
	t.Helper()
	const frame = 1024 // one AAC frame at AudioTimescale
	var shapes, stepped int
	for gap := 3 * time.Second; gap < 5*time.Second; gap += 37 * time.Millisecond {
		for _, lag := range lags {
			options := twoTracks()
			options.PaceToArrival = true
			options.Classification = issue233Policy()
			var last GridUnit
			placed := 0
			for _, p := range runStage(t, restartAfterAnOutage(gap, lag, lag), options) {
				if p.Unit.TrackID != "a-main" {
					continue
				}
				placed++
				if placed > 1 && p.Segment == last.Segment && p.Unit.DTS-last.Unit.DTS == audioStep {
					step := p.Anchor.GridTime(p.Grid, p.Unit.DTS, AudioTimescale) -
						last.Anchor.GridTime(last.Grid, last.Unit.DTS, AudioTimescale)
					if step != frame {
						if stepped++; stepped <= 3 {
							t.Errorf("gap %v, video %v behind: a-main stepped %d ticks inside position %d where "+
								"the feed stepped one frame (%d)", gap, lag, step, p.Segment, frame)
						}
					}
				}
				last = p
			}
			shapes++
		}
	}
	if stepped > 3 {
		t.Errorf("and %d more steps", stepped-3)
	}
	t.Logf("%d restarts, %d steps inside a position", shapes, stepped)
}
