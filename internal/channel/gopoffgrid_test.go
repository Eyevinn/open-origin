package channel

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// These rows are #1258's proof of TIME-9's decided case (REQUIREMENTS.md, the note
// of 2026-10-14 kept 2026-10-27): an encoder whose keyframe interval does not divide
// d is refused by name, at once, and one whose interval does is not.
//
// ladder_test.go already pins the refusal's two halves on the ladder: a 2 s cadence
// into a 3 s grid (TestAMisalignedGOPFailsTheChannelNamingBothNumbers) and a 1.92 s
// leg (TestOneRenditionWithItsOwnCadenceFailsTheChannel). What these add is the
// other direction on one encoder: a cadence *longer* than d, the 3 s GOP into a 2 s
// grid that leaves every second position with no keyframe to open on. They add when
// the refusal lands (on the third cadence keyframe, which locks the cadence), that
// nothing after it is published, the accept arm at startup, and the two scene-cut
// shapes, of which only one is a cadence.
//
// The feed is the capture (25 fps, IDR every 50 frames) played three times, 18 s,
// with v720's random-access points re-marked; nothing in the trunk reads the
// payload's own slice type (ladderFixture's note).

// gopFeed is the single-track capture, 18 s long, with v720's keyframes on the
// given frames and nowhere else.
func gopFeed(t *testing.T, keyframe func(frame int) bool) []fixtureUnit {
	t.Helper()
	units := repeated(readFixture(t), 3)
	frame := 0
	for i := range units {
		if units[i].track == "v720" {
			units[i].randomAccess = keyframe(frame)
			frame++
		}
	}
	return units
}

// every is a cadence of n frames from frame 0.
func every(n int) func(int) bool {
	return func(frame int) bool { return frame%n == 0 }
}

// drainGOP runs one feed through a fresh single-track sink and returns what Drain
// returned and every position v720 published, in every Configuration the run
// opened.
func drainGOP(t *testing.T, units []fixtureUnit) ([]int64, error) {
	t.Helper()
	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	err := drainInto(t, NewSink(sinkOptions(segments, events, sinkEpoch)), units)

	var published []int64
	for _, event := range channelEvents(t, events) {
		if opened, ok := event.(api.ConfigurationOpened); ok {
			published = append(published, segments.SegmentNumbers(api.TrackRef{
				Channel: "ch-a", ConfigID: opened.ConfigID, Track: "v720",
			})...)
		}
	}
	return published, err
}

// assertGOPRefused is criterion 1's reason: a permanent defect, so the supervisor
// fails the channel at once without a restart (internal/hub/supervise.go), whose
// words name the track and both numbers.
func assertGOPRefused(t *testing.T, err error, gop string) {
	t.Helper()
	if err == nil {
		t.Fatalf("a %s cadence into a 2s grid ran to the end of the feed", gop)
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want hub.ErrPermanentDefect so the channel fails at once", err)
	}
	for _, want := range []string{"track v720", "GOP " + gop + " does not divide segmentDuration 2s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not name %q", err.Error(), want)
		}
	}
}

// TestAThreeSecondGOPIntoATwoSecondGridIsRefusedOnItsThirdKeyframe is criterion 1.
//
// The keyframes land at 0, 3, 6, 9 … s against boundaries at 0, 2, 4, 6 …, so the
// positions at 2, 6, 10 … s have none to open on. The stage locks a cadence when two
// consecutive keyframe steps agree, so the third keyframe is where 3 s becomes
// known, and the refusal lands there: the feed cut one unit after it is refused
// with the same reason. The whole 18 s feed publishes exactly what the cut feed
// published, so nothing after the refusal reaches the store.
//
// Fixture claim: cadence-longer-than-d.
func TestAThreeSecondGOPIntoATwoSecondGridIsRefusedOnItsThirdKeyframe(t *testing.T) {
	t.Parallel()
	const gop = 75 // frames: 3 s at 25 fps
	whole := gopFeed(t, every(gop))

	publishedWhole, errWhole := drainGOP(t, whole)
	assertGOPRefused(t, errWhole, "3s")

	// The cut: every unit up to and including v720's third keyframe (frame 150).
	cut, frame := len(whole), 0
	for i, unit := range whole {
		if unit.track != "v720" {
			continue
		}
		if frame == 2*gop {
			cut = i + 1
			break
		}
		frame++
	}
	if cut == len(whole) {
		t.Fatal("the feed has no third keyframe to cut after")
	}
	publishedCut, errCut := drainGOP(t, whole[:cut])
	assertGOPRefused(t, errCut, "3s")

	t.Logf("v720 published %v before the refusal", publishedCut)
	if !slices.Equal(publishedWhole, publishedCut) {
		t.Errorf("the 18 s feed published v720 positions %v, the feed cut at the refusal published %v: "+
			"positions were published after the refusal", publishedWhole, publishedCut)
	}
}

// TestAGOPRefusalIsCountedOnceOnItsTrack is #1640's criterion 1: the refusal is
// counted on open_origin_units_unanchorable_total{reason="gop-off-grid"}, once, on
// the channel and track it names, and a cadence that divides d counts nothing.
func TestAGOPRefusalIsCountedOnceOnItsTrack(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name string
		gop  int
		want []string
	}{
		{"3s refused", 75, []string{`open_origin_units_unanchorable_total{channel="ch-a",reason="gop-off-grid",track="v720"} 1`}},
		{"2s accepted", 50, nil},
	} {
		t.Run(arm.name, func(t *testing.T) {
			health := monitor.NewHealth(timing.NewScriptedClock(sinkEpoch))
			options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
			options.Report = health.Channel("ch-a")
			err := drainInto(t, NewSink(options), gopFeed(t, every(arm.gop)))
			if arm.want != nil {
				assertGOPRefused(t, err, "3s")
			} else if err != nil {
				t.Fatalf("a 2s cadence divides d = 2s; Drain: %v", err)
			}

			var counted []string
			for line := range strings.Lines(scrapeHealth(t, health)) {
				if strings.HasPrefix(line, "open_origin_units_unanchorable_total{") && strings.Contains(line, `reason="gop-off-grid"`) {
					counted = append(counted, strings.TrimSpace(line))
				}
			}
			if !slices.Equal(counted, arm.want) {
				t.Errorf("the GOP refusals counted are %q, want %q", counted, arm.want)
			}
		})
	}
}

// TestGOPsThatDivideTheGridAreAccepted is criterion 2's accept arm at startup: a
// 1 s and a 2 s cadence into the 2 s grid run the whole feed and publish.
// TestAMidRunCadenceThatStillDividesDRuns is the 1 s case arriving mid-run; this is
// the channel starting on it.
func TestGOPsThatDivideTheGridAreAccepted(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name string
		gop  int
	}{{"1s", 25}, {"2s", 50}} {
		t.Run(arm.name, func(t *testing.T) {
			published, err := drainGOP(t, gopFeed(t, every(arm.gop)))
			if err != nil {
				t.Fatalf("a %s cadence divides d = 2s; Drain: %v", arm.name, err)
			}
			if len(published) == 0 {
				t.Fatalf("a %s cadence ran but published no v720 position, so nothing was judged", arm.name)
			}
		})
	}
}

// TestAnIrregularSceneCutBetweenCadenceKeyframesChangesNothing is criterion 2's
// first scene-cut case. The 2 s cadence locks on frame 100; from there each GOP
// carries one extra keyframe at an offset that moves GOP to GOP, so no two
// consecutive keyframe steps agree (13, 37, 29, 21, 41, 9, 7, 43 …) and nothing new is
// locked. The run publishes exactly the positions the plain 2 s feed does.
//
// Fixture claim: scene-cut-irregular.
func TestAnIrregularSceneCutBetweenCadenceKeyframesChangesNothing(t *testing.T) {
	t.Parallel()
	offsets := []int{13, 29, 41, 7, 22, 31, 18}
	cuts := map[int]bool{}
	for i, offset := range offsets {
		cuts[100+50*i+offset] = true
	}
	keyframe := func(frame int) bool { return frame%50 == 0 || cuts[frame] }

	// The row's premise, held rather than read off the list: from the lock on, no
	// keyframe step agrees with the step before it.
	previous, step := 100, 0
	for frame := 101; frame <= 100+50*len(offsets); frame++ {
		if !keyframe(frame) {
			continue
		}
		if frame-previous == step {
			t.Fatalf("the steps either side of frame %d are both %d frames: that is a regular pair, "+
				"which locks a cadence", previous, step)
		}
		previous, step = frame, frame-previous
	}

	published, err := drainGOP(t, gopFeed(t, keyframe))
	if err != nil {
		t.Fatalf("scene cuts at irregular offsets inside a 2s cadence failed the channel: %v", err)
	}
	plain, _ := drainGOP(t, gopFeed(t, every(50)))
	if !slices.Equal(published, plain) {
		t.Errorf("with the scene cuts v720 published %v, without them %v", published, plain)
	}
}

// TestARegularPairOfSceneCutsIsTheShorterCadenceAndIsRefused is criterion 2's
// second scene-cut case, and the row says which case it pins: the refusal.
//
// Two scene cuts 0.8 s apart inside one 2 s GOP (frames 120 and 140, after the 2 s
// cadence locked on frame 100) make two consecutive keyframe steps of 20 frames.
// Two agreeing steps are what locks a cadence, so the stage reads a cadence change
// to 0.8 s, and 0.8 s does not divide 2 s. align.go's GOPDividesSegment doc accepts
// this: the measured cadence is judged, not the configured -g, and a feed with a
// regular mid-GOP keyframe genuinely has the shorter cadence. Decision 2's "scene
// cuts never trigger it" holds for irregular cuts (the row above), not for a
// regular pair.
//
// Fixture claim: scene-cut-regular-pair.
func TestARegularPairOfSceneCutsIsTheShorterCadenceAndIsRefused(t *testing.T) {
	t.Parallel()
	_, err := drainGOP(t, gopFeed(t, func(frame int) bool { return frame%50 == 0 || frame == 120 || frame == 140 }))
	assertGOPRefused(t, err, "800ms")
}
