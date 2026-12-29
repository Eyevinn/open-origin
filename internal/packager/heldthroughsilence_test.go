package packager

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// --- dev-818: paced units held through a silence ------------------------------
//
// A feed that leads its anchor (a sender at a little over 1x, as ffmpeg -re
// after a slow encoder start) goes silent for longer than the deadline grace.
// The paced stage holds the units its clock has not reached; the clock does
// not move through the silence, so they stay held while the backstop concludes
// their position short. The return's first arrival moves the clock and they
// come out, past their position's deadline. Audio units are all sync samples,
// so before dev-818 they reopened the concluded position and the archive refused
// it (runbook A7).

// TestAUnitHeldThroughASilenceDoesNotReopenThePositionTheBackstopConcluded runs
// the shape through the real paced stage and into this package, with the
// backstop run at every arrival and a writer that refuses an append to a
// position it already completed, as the store does. A lead of 0.45 s at the
// cut on a snap residual of 0.27 s puts pre-cut units of both tracks past
// their deadline; a lead of 0.2 s puts none there. In both, nothing is
// refused and every unit the stage emitted is either written or counted on
// the packager's edge.
func TestAUnitHeldThroughASilenceDoesNotReopenThePositionTheBackstopConcluded(t *testing.T) {
	for _, c := range []struct {
		lead time.Duration
		late bool
	}{
		{450 * time.Millisecond, true},
		{200 * time.Millisecond, false},
	} {
		t.Run(fmt.Sprintf("lead %v", c.lead), func(t *testing.T) {
			got := runHeldThroughSilence(t, 270*time.Millisecond, c.lead)
			t.Logf("past their deadline %v; emitted %d, written %d, counted on %q %d",
				got.late, got.emitted, got.written, StageEdge, got.dropped)
			if lateUnits := got.late["a-main"] + got.late["v720"]; c.late != (lateUnits > 0) {
				t.Fatalf("the stage delivered %v units past their position's deadline; this fixture is "+
					"built to deliver some exactly when the lead is 0.45 s", got.late)
			}
			if c.late && got.late["a-main"] == 0 {
				t.Fatalf("no audio unit came out past its deadline (%v), so the fixture asks nothing "+
					"of the sync-sample path", got.late)
			}
			if len(got.refused) != 0 {
				t.Errorf("the archive refused %v (runbook A7): a unit held through the silence reopened "+
					"a position the backstop had concluded", got.refused)
			}
			if got.emitted != got.written+got.dropped {
				t.Errorf("the stage emitted %d units; the packager wrote %d and counted %d on %q, "+
					"so %d are on no series", got.emitted, got.written, got.dropped, StageEdge,
					got.emitted-got.written-got.dropped)
			}
		})
	}
}

// heldThroughSilence is what one run cost.
type heldThroughSilence struct {
	emitted, written, dropped int
	late                      map[api.TrackID]int
	refused                   []string
}

// runHeldThroughSilence is a minute of 25 fps video and AAC, paced, whose
// sender leads its media by lead at the cut 30 s in, silent for 6 s, then
// on at 1x on its own continuing timeline: the shape of dev-812. The
// return comes on a new session, stamped as a datagram door stamps it (dev-471),
// so the stage re-anchors at it.
//
// The stage and the packager run in one goroutine. A unit is handed to the
// stage only once it has finished the one before, so everything that unit
// emitted has been pushed; the backstop is then run at the new unit's arrival,
// the latest instant it could have fired before the stage's next output.
func runHeldThroughSilence(t *testing.T, residual, lead time.Duration) heldThroughSilence {
	t.Helper()
	const (
		cut     = 30 * time.Second
		silence = 6 * time.Second
		frames  = 25 * 60
		d       = 2 * time.Second
	)
	ticks := func(pts int64) time.Duration {
		return time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)
	}
	arrives := func(media time.Duration) time.Duration {
		if media < cut {
			return media - time.Duration(float64(lead)*float64(media)/float64(cut))
		}
		return cut - lead + silence + (media - cut)
	}
	// The anchor snaps the first IDR's arrival down to its cell (ADR-0002), so
	// starting it residual into one gives the anchor that residual.
	start := packagerEpoch.Add(((residual-packagerEpoch.Sub(timing.Epoch())%d)%d + d) % d)

	var units []api.MediaUnit
	for _, track := range []struct {
		id    api.TrackID
		step  int64
		video bool
	}{{"v720", videoStep, true}, {"a-main", audioStep, false}} {
		stamped := false
		for pts := int64(0); pts < frames*videoStep; pts += track.step {
			returned := !stamped && ticks(pts) >= cut
			stamped = stamped || returned
			units = append(units, api.MediaUnit{
				TrackID: track.id, Payload: payload(0x21, 64), PTS: pts, DTS: pts,
				ArrivalTS:     start.Add(arrives(ticks(pts))),
				RandomAccess:  !track.video || pts%(2*timing.MPEG2TSTimescale) == 0,
				Discontinuity: returned,
			})
		}
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, timing.StageOptions{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		ChunkDuration:     500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(),
		Tracks: map[api.TrackID]timing.Track{
			"v720":   {Timescale: timing.VideoTimescale, Video: true},
			"a-main": {Timescale: timing.AudioTimescale},
		},
		ReferenceVideo: "v720",
		ReferenceAudio: "a-main",
		Classification: api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8},
		PaceToArrival:  true,
		Resumed:        func(u api.MediaUnit) bool { return u.Discontinuity },
	})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}

	written := newRecordingWriter()
	replaying := map[segmentKey]bool{}
	written.refuse = func(track api.TrackID, seg int64, op string) error {
		key := segmentKey{track: track, seg: seg}
		if recorded, known := written.segments[key]; op == "begin" && known && recorded.complete {
			replaying[key] = true
		}
		if op == "append" && replaying[key] {
			return fmt.Errorf("store: replayed bytes differ from the completed segment at offset 0: %w",
				api.ErrUnwritable)
		}
		return nil
	}
	reported := &recordingReporter{}
	clock := &steppedClock{at: start}
	media, err := New(Options{Writer: written, Tracks: []TrackSpec{videoSpec(), audioSpec()},
		Clock: clock, Report: reported, Missing: written, Concealed: written, GOPPolicy: PolicyShort})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got := heldThroughSilence{late: map[api.TrackID]int{}}
	anchored := false
	next := 0
	for open := true; open; {
		var send chan<- api.MediaUnit
		var unit api.MediaUnit
		if next < len(units) {
			send, unit = in, units[next]
		}
		select {
		case send <- unit:
			next++
			if next == len(units) {
				close(in)
			}
			clock.at = unit.ArrivalTS
			if err := media.CheckDeadlines(clock.at); err != nil {
				t.Fatalf("CheckDeadlines: %v", err)
			}
		case placed, more := <-out:
			if open = more; !more {
				break
			}
			trackGrid, err := placed.Grid.Track(videoOrAudio(placed.Unit.TrackID))
			if err != nil {
				t.Fatal(err)
			}
			if !anchored && placed.Unit.TrackID == "v720" {
				anchored = true
				at := placed.Unit.ArrivalTS.Sub(placed.Grid.InstantOf(
					trackGrid.PresentationStart(placed.Segment), trackGrid.Timescale))
				if at != residual {
					t.Fatalf("the anchor's snap residual is %v, want %v", at, residual)
				}
			}
			deadline := placed.Grid.InstantOf(trackGrid.PresentationStart(placed.Segment+1)+
				timing.DeadlineGraceSegments*trackGrid.SegmentDuration, trackGrid.Timescale)
			if clock.at.After(deadline) {
				got.late[placed.Unit.TrackID]++
			}
			got.emitted++
			if err := media.Push(placed); err != nil {
				t.Fatalf("Push: %v", err)
			}
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for _, track := range []api.TrackID{"v720", "a-main"} {
		for _, position := range written.completed(track) {
			if replaying[segmentKey{track: track, seg: position}] {
				continue
			}
			body, _ := written.segment(track, position)
			got.written += len(allSamples(t, body))
		}
	}
	got.dropped, got.refused = reported.dropped[StageEdge], reported.refused
	return got
}

// videoOrAudio is a fixture track's timescale.
func videoOrAudio(track api.TrackID) int64 {
	if track == "v720" {
		return timing.VideoTimescale
	}
	return timing.AudioTimescale
}
