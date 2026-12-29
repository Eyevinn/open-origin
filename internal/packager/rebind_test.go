package packager

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// --- dev-471: a source that returns after a lost session ----------------------
//
// This file runs a rebind's stamp through the real anchoring stage and into
// the packager on a stepped clock, with the writer refusing an append to a
// position it already completed — the store's replay check — so what is
// asserted is what the archive would say. It is one of three rebind_test.go
// files (same basename): internal/ingest's proves the stamp is made, on each
// track's first unit of a session that followed a lost one and nowhere else;
// internal/timing's proves every *other* source of the same flag is still
// judged on its own unit.

// lateOutage is past the packager backstop's 2·d on the fixture's 2 s grid,
// which is what makes a late return cost positions rather than headroom:
// measured in dev-471's package-level reproduction, audio 3.9 s behind its grid
// positions refused nothing and 4.1 s refused every one of them.
const lateOutage = 4500 * time.Millisecond

// shortOutage is inside the fixture policy's 1 s DriftTolerance, so a timeline
// that ran on through it steps by less than the tolerance and reaches the
// anchor only because its first unit is flagged.
const shortOutage = 520 * time.Millisecond

// rebindUnits is ten seconds of video and audio, an outage, and ten seconds
// more from a fresh session whose first unit per track carries the stamp.
// continuing says the source's timeline kept running through the outage, so
// its step matches the outage; otherwise the timeline resumes where it
// stopped and arrives the whole outage late on the wall clock — dev-469's relay,
// which dialled with the sender's last timestamps.
func rebindUnits(outage time.Duration, continuing bool) []api.MediaUnit {
	const span = 10 * time.Second
	ticks := func(d time.Duration) int64 { return int64(d) * timing.MPEG2TSTimescale / int64(time.Second) }
	idr := 2 * timing.MPEG2TSTimescale

	var units []api.MediaUnit
	session := func(arrivalFrom time.Duration, ptsFrom int64, rebound bool) {
		for _, track := range []struct {
			id    api.TrackID
			step  int64
			video bool
		}{{"v720", videoStep, true}, {"a-main", audioStep, false}} {
			start := ptsFrom + (track.step-ptsFrom%track.step)%track.step
			for pts := start; pts < ptsFrom+ticks(span); pts += track.step {
				units = append(units, api.MediaUnit{
					TrackID: track.id,
					Payload: payload(0x21, 64),
					PTS:     pts,
					DTS:     pts,
					ArrivalTS: packagerEpoch.Add(arrivalFrom +
						time.Duration(pts-ptsFrom)*time.Second/time.Duration(timing.MPEG2TSTimescale)),
					// A session's video begins on an IDR, as a fresh encoder
					// session or a relay's does; its audio at once.
					RandomAccess:  !track.video || pts == start || pts%idr == 0,
					Discontinuity: rebound && pts == start,
				})
			}
		}
	}
	session(0, 0, false)
	from := ticks(span)
	if continuing {
		from = ticks(span + outage)
	}
	session(span+outage, from, true)

	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// rebindOutcome is what the returning session cost.
type rebindOutcome struct {
	boundaries int
	refused    []string
	returned   int
	anchors    map[timing.Anchor]bool

	// asked is every track whose stamped unit reached the stage's Resumed
	// check, which is what says the path under test was taken at all.
	asked map[api.TrackID]bool
}

// runRebind places units through the real stage with the policy
// internal/channel builds for a 2 s grid, then packages what it placed on a
// clock that never runs behind the newest arrival. The stage's Resumed answers
// yes for exactly the units the fixture stamped, which is what
// internal/ingest's Resumptions answers for a rebind.
func runRebind(t *testing.T, units []api.MediaUnit, outage time.Duration) rebindOutcome {
	t.Helper()

	seam := packagerEpoch.Add(10*time.Second + outage)
	var mu sync.Mutex
	asked := map[api.TrackID]bool{}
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
		ReferenceAudio: "a-main",
		Classification: api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8},
		Resumed: func(unit api.MediaUnit) bool {
			stamped := unit.Discontinuity && !unit.ArrivalTS.Before(seam)
			if stamped {
				mu.Lock()
				asked[unit.TrackID] = true
				mu.Unlock()
			}
			return stamped
		},
	})
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()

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
	clock := &steppedClock{at: packagerEpoch}
	media, err := New(Options{Writer: written, Tracks: []TrackSpec{videoSpec(), audioSpec()},
		Clock: clock, Report: reported, Missing: written, Concealed: written})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	outcome := rebindOutcome{anchors: map[timing.Anchor]bool{}}
	opened := map[timing.Anchor]bool{}
	poll := packagerEpoch.Add(time.Second)
	for placed := range out {
		if arrival := placed.Unit.ArrivalTS; arrival.After(clock.at) {
			for !poll.After(arrival) {
				clock.at = poll
				if err := media.CheckDeadlines(poll); err != nil {
					t.Fatalf("CheckDeadlines: %v", err)
				}
				poll = poll.Add(time.Second)
			}
			clock.at = arrival
		}
		if err := media.Push(placed); err != nil {
			t.Fatalf("Push: %v", err)
		}
		outcome.anchors[placed.Anchor] = true
		if placed.Unit.ArrivalTS.Before(seam) {
			continue
		}
		outcome.returned++
		// Every track's first unit on the new anchor carries its Boundary (the
		// stage's law 2): one Interval per anchor they open.
		if placed.Boundary && !opened[placed.Anchor] {
			opened[placed.Anchor] = true
			outcome.boundaries++
		}
	}
	outcome.refused = reported.refused
	mu.Lock()
	outcome.asked = asked
	mu.Unlock()
	return outcome
}

// TestASourceThatReturnsLateWithItsTimelineIntactReanchors is dev-471's defect. The
// returning session's timeline continues the old one exactly, so every step is
// one frame and inside DriftTolerance, while its arrival is 4.5 s later than
// those timestamps say. On the old anchor the whole return sits past the
// backstop's 2·d, so every position is completed short at its deadline and the
// tail is refused by the archive (runbook A7). The fresh session's first unit
// is stamped, and the run it opens is judged on the anchor: it re-anchors at
// the return and refuses nothing.
func TestASourceThatReturnsLateWithItsTimelineIntactReanchors(t *testing.T) {
	got := runRebind(t, rebindUnits(lateOutage, false), lateOutage)
	if got.returned == 0 {
		t.Fatal("the returning session placed nothing, so the fixture asks nothing")
	}
	if len(got.refused) != 0 {
		t.Errorf("the archive refused %d segments of the late return, want none: %v",
			len(got.refused), got.refused)
	}
	if got.boundaries != 1 {
		t.Errorf("the late return opened %d Intervals, want 1 — its timeline no longer "+
			"agrees with the anchor it left", got.boundaries)
	}
}

// TestASourceThatReallyContinuedKeepsItsAnchor is the other half of option 1,
// on the path the stamp opens: an outage shorter than DriftTolerance, and a
// timeline that ran on through it, so each track's first unit steps by less
// than the tolerance and is judged on the anchor only because it is stamped.
// That anchor still places it where it arrives, so the stamp costs nothing —
// no Interval, no refusal, one anchor.
func TestASourceThatReallyContinuedKeepsItsAnchor(t *testing.T) {
	got := runRebind(t, rebindUnits(shortOutage, true), shortOutage)
	if got.returned == 0 {
		t.Fatal("the returning session placed nothing, so the fixture asks nothing")
	}
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if !got.asked[track] {
			t.Errorf("%s's stamped unit never reached the stage's Resumed check, so this "+
				"asks nothing of the path the stamp opens", track)
		}
	}
	if got.boundaries != 0 || len(got.anchors) != 1 {
		t.Errorf("a source that continued opened %d Intervals across %d anchors, want 0 and 1",
			got.boundaries, len(got.anchors))
	}
	if len(got.refused) != 0 {
		t.Errorf("the archive refused %d segments of a continuing source, want none: %v",
			len(got.refused), got.refused)
	}
}
