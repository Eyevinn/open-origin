package timing

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The anchoring stage's discards outside a re-anchor are counted on StageEdge
// (#658): what a channel's first anchor leaves behind, and the pacer's tail a
// stream's end drops. Each test counts the units that went missing itself and
// holds the edge to that number, and ReanchorEdge to none.

// TestAChannelStartingCountsWhatItsFirstAnchorLeavesBehind is #658's (d). The
// feed is joined mid-GOP: the video frames ahead of the first IDR are a
// partial GOP no segment can open on, and the audio timestamped before that
// IDR maps below the anchor taken from it. Both used to be dropped on no
// series.
func TestAChannelStartingCountsWhatItsFirstAnchorLeavesBehind(t *testing.T) {
	t.Parallel()
	const join, frames = 12, 400 // the first IDR is frame 50
	var units []api.MediaUnit
	for frame := join; frame < frames; frame++ {
		units = append(units, videoUnit(frame, frame%50 == 0))
	}
	end := units[len(units)-1].DTS
	for frame := int(units[0].DTS / audioStep); int64(frame)*audioStep <= end; frame++ {
		units = append(units, audioUnit(frame))
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	for _, paced := range []bool{false, true} {
		report := &recordingReporter{}
		options := twoTracks()
		options.PaceToArrival = paced
		options.Report = report
		placed := runStage(t, units, options)
		if len(boundaryUnits(placed)) != 0 {
			t.Fatalf("paced %t: the fixture re-anchored", paced)
		}
		missing := len(units) - len(placed)
		if missing == 0 {
			t.Fatalf("paced %t: nothing went missing, so this asserts nothing", paced)
		}
		if got := report.dropped[StageEdge]; got != missing {
			t.Errorf("paced %t: %d units went missing at the channel's start and %q counted %d",
				paced, missing, StageEdge, got)
		}
		if got := report.dropped[ReanchorEdge]; got != 0 {
			t.Errorf("paced %t: a channel starting counted %d on %q", paced, got, ReanchorEdge)
		}
		// Each on the track it belonged to, video and audio both (#768).
		perTrack := map[api.TrackID]int{}
		for _, unit := range units {
			perTrack[unit.TrackID]++
		}
		for _, unit := range placed {
			perTrack[unit.Unit.TrackID]--
		}
		maps.DeleteFunc(perTrack, func(_ api.TrackID, n int) bool { return n == 0 })
		if len(perTrack) < 2 {
			t.Fatalf("paced %t: only %v went missing, so this asserts nothing about mixed tracks", paced, perTrack)
		}
		if got := report.droppedTracks[StageEdge]; !maps.Equal(got, perTrack) {
			t.Errorf("paced %t: the start's drops were counted per track as %v, want %v", paced, got, perTrack)
		}
	}
}

// TestAStreamsEndCountsThePacersTail is #658's (a). The feed's last second is
// delivered at once, ahead of the wall clock, so the pacer still holds it when
// the input closes, and a stream's end drops what the clock never reached.
func TestAStreamsEndCountsThePacersTail(t *testing.T) {
	t.Parallel()
	const frames, burst = 400, 25
	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		units = append(units, videoUnit(frame, frame%50 == 0))
	}
	for i := frames - burst; i < frames; i++ {
		units[i].ArrivalTS = units[frames-burst].ArrivalTS
	}
	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.Report = report
	placed := runStage(t, units, options)

	missing := len(units) - len(placed)
	if missing == 0 {
		t.Fatal("the pacer held nothing at the end, so this asserts nothing")
	}
	if got := report.dropped[StageEdge]; got != missing {
		t.Errorf("%d units were still paced when the stream ended and %q counted %d", missing, StageEdge, got)
	}
}

// TestAStageStoppedByItsContextCountsWhatItHeld is #658's review: a channel
// stopped by cancelling its pipeline's context, as a stop or a reload does,
// returned without flushing, so what the pacer still held ahead of the clock
// went on no series. The last second of a paced feed is delivered at once and
// the context is cancelled with the input still open; every unit the stage
// did not emit is counted on StageEdge.
func TestAStageStoppedByItsContextCountsWhatItHeld(t *testing.T) {
	t.Parallel()
	const frames, burst = 400, 25
	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		units = append(units, videoUnit(frame, frame%50 == 0))
	}
	for i := frames - burst; i < frames; i++ {
		units[i].ArrivalTS = units[frames-burst].ArrivalTS
	}
	report := &recordingReporter{}
	options := videoOnly()
	options.PaceToArrival = true
	options.Report = report

	ctx, cancel := context.WithCancel(t.Context())
	in := make(chan api.MediaUnit)
	out, err := Stage(ctx, in, options)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	emitted := make(chan int)
	go func() {
		n := 0
		for range out {
			n++
		}
		emitted <- n
	}()
	for _, unit := range units {
		in <- unit
	}
	cancel()
	placed := <-emitted

	missing := len(units) - placed
	if missing == 0 {
		t.Fatal("the pacer held nothing when the context ended, so this asserts nothing")
	}
	if got := report.dropped[StageEdge]; got != missing {
		t.Errorf("%d units were still held when the context ended and %q counted %d", missing, StageEdge, got)
	}
}

// TestAStreamThatEndsBeforeItsFirstAnchorCountsWhatItHeld is #658's review: a
// stream that ends before any IDR could anchor it leaves what the stage held
// waiting for one, and that was dropped on no series.
func TestAStreamThatEndsBeforeItsFirstAnchorCountsWhatItHeld(t *testing.T) {
	t.Parallel()
	var units []api.MediaUnit
	for frame := range 100 {
		units = append(units, audioUnit(frame))
	}
	report := &recordingReporter{}
	options := twoTracks()
	options.Report = report
	if placed := runStage(t, units, options); len(placed) != 0 {
		t.Fatalf("a stream with no IDR emitted %d units", len(placed))
	}
	if got := report.dropped[StageEdge]; got != len(units) {
		t.Errorf("%d units were held for an anchor that never came and %q counted %d", len(units), StageEdge, got)
	}
}

// TestAStageWhoseSendFailsCountsWhatWasInFlight is #658's review: a stage
// blocked handing a unit downstream when its context ends stops mid-send, and
// what it held and what was in flight — the unit it could not hand on, the rest
// of the run or replay it was part of, and the pacer's queue — used to go on no
// series. Downstream reads a few units and stops reading; the context is then
// cancelled with the stage blocked. Every unit the stage took in and did not
// hand on is counted on StageEdge, paced and unpaced.
func TestAStageWhoseSendFailsCountsWhatWasInFlight(t *testing.T) {
	t.Parallel()
	const frames, read = 400, 30
	for _, paced := range []bool{false, true} {
		units := make([]api.MediaUnit, 0, frames)
		for frame := range frames {
			units = append(units, videoUnit(frame, frame%50 == 0))
		}
		report := &recordingReporter{}
		options := videoOnly()
		options.PaceToArrival = paced
		options.Report = report

		ctx, cancel := context.WithCancel(t.Context())
		in := make(chan api.MediaUnit)
		out, err := Stage(ctx, in, options)
		if err != nil {
			t.Fatalf("Stage: %v", err)
		}
		sent := make(chan int)
		go func() {
			n := 0
			defer func() { sent <- n }()
			for _, unit := range units {
				select {
				case in <- unit:
					n++
				case <-ctx.Done():
					return
				}
			}
		}()
		delivered := 0
		for range read {
			<-out
			delivered++
		}
		// The stage now blocks on its next send, with nobody reading. Give it
		// the input it can take, then end it there.
		time.Sleep(50 * time.Millisecond)
		cancel()
		took := <-sent
		for range out {
			delivered++
		}

		lost := took - delivered
		if lost == 0 {
			t.Fatalf("paced %t: nothing was in flight when the context ended, so this asserts nothing", paced)
		}
		if got := report.dropped[StageEdge]; got != lost {
			t.Errorf("paced %t: the stage took %d units, handed on %d, and counted %d on %q",
				paced, took, delivered, got, StageEdge)
		}
	}
}
