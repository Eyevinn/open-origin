package timing

import (
	"math"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Values the constants audit at f60b28ae found no test holding (#2673): each
// test below fails if the value it names moves in either direction, and states
// the source the value comes from as a literal, so a test that read the symbol on
// both sides would not do.

// noiseSeries is a recordingReporter that keeps every σ it is told of v720, not
// the last one.
type noiseSeries struct {
	recordingReporter
	sigmas []time.Duration
}

func (r *noiseSeries) FrameNoise(track api.TrackID, sigma time.Duration) {
	r.recordingReporter.FrameNoise(track, sigma)
	if track == "v720" {
		r.sigmas = append(r.sigmas, sigma)
	}
}

// TestTheNoiseGaugeSettlesOverTheWindowOfTheEstimatorsWeight pins noiseWeight's
// 1/256 (KBP2: 128 survived, because residual_test.go accepts any σ within 10 %
// of the injected one and the steady state does not depend on the weight).
//
// What does is how fast σ moves. A step of s moves the residual once, so the
// estimator takes one moving range of s: variance rises by (s²/2)/256 and σ
// reads s/√512 on the frame after it. With nothing more moving it then falls as
// variance falls, by 255/256 a frame, so σ falls by √(255/256) a frame: 256
// frames on, it stands at (255/256)^128 = 0.606 of where it was. Both numbers
// are the 256 of decision 2 on #1259 and decision 15 on #1254, written here as
// the literals they derive from.
//
// The feed is clean 25 fps with one −10 ms step at frame 301, mid-GOP: σ rises
// there, rises again when the stage re-anchors at the next IDR (a −10 ms step
// back to the lattice, the same range), and falls after it with no event left.
func TestTheNoiseGaugeSettlesOverTheWindowOfTheEstimatorsWeight(t *testing.T) {
	t.Parallel()
	const (
		step     = 10 * time.Millisecond
		window   = 256
		settling = 256 // frames of fall observed after the last rise
	)
	report := &noiseSeries{}
	options := twoTracks()
	options.Report = report
	runStage(t, feed{frames: 900, gop: 50, at: 301, step: -10 * MPEG2TSTimescale / 1000}.units(), options)

	sigmas := report.sigmas
	first, last := -1, -1
	for i := 1; i < len(sigmas); i++ {
		if sigmas[i] > sigmas[i-1] {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 || last+settling >= len(sigmas) {
		t.Fatalf("σ rose first at frame %d and last at %d of %d reported; want a step and room to observe the fall",
			first, last, len(sigmas))
	}

	// The rise: the first range the estimator ever takes is the step itself.
	wantRise := float64(step) / math.Sqrt(2*window)
	if got := float64(sigmas[first]); math.Abs(got-wantRise)/wantRise > 0.01 {
		t.Errorf("the step of %v moved σ to %v, want %v (s/√(2·%d)) within 1 %%", step, sigmas[first],
			time.Duration(wantRise), window)
	}

	// The fall: nothing moves after the last rise, so σ's only change is the
	// estimator forgetting.
	wantFall := math.Pow(1-1.0/window, settling/2.0)
	if got := float64(sigmas[last+settling]) / float64(sigmas[last]); math.Abs(got-wantFall)/wantFall > 0.005 {
		t.Errorf("σ stood at %.4f of its last value %d frames after it, want (1-1/%d)^%d = %.4f within 0.5 %%",
			got, settling, window, settling/2, wantFall)
	}
}

// TestAUnitThirtyOneSecondsAheadIsTakenAndOneSixtyOneSecondsAheadIsRefused pins
// defaultPlausibilityTolerance's 60 s (group B of the audit; KBP3: 30 s
// survived). The clamp refuses a unit whose PTS-implied grid position sits more
// than that from its own arrival, and the only way to put an ordinary unit
// there without a step is a source clock that runs fast: the same timestamps
// delivered sooner in wall time, so each unit leads its arrival by a little more
// than the last (skewedVideoUnits, which is how test/tsfeed.py --ppm does it).
//
// Two feeds of 9000 frames, 360 s, with the skew set so that the last unit leads
// its arrival by about 31 s and about 61 s. The grid puts the map somewhere in a
// segment of the first IDR's arrival, so a unit's drift is its lead plus a
// constant, which the test reads off the first unit placed by the clamp's own
// formula. The first feed is taken whole. In the second every unit whose drift
// passes 60 s is refused as implausible and every one before it placed: the
// counts are exact, and each feed must reach past the bound it is there to
// tell from (30 s, 60 s) or the test says it could not.
func TestAUnitThirtyOneSecondsAheadIsTakenAndOneSixtyOneSecondsAheadIsRefused(t *testing.T) {
	t.Parallel()
	const frames = 9000
	span := time.Duration(frames) * time.Second / 25 // the feed's 360 s of media
	for _, tc := range []struct {
		name    string
		lead    time.Duration // the last unit's, over its arrival, to within one segment
		exceeds time.Duration // the drift the feed must reach to tell the clamp from a lower one
		refused bool
	}{
		{"31 s ahead", 31 * time.Second, 30 * time.Second, false},
		{"61 s ahead", 61 * time.Second, 60 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// arrival = media / (1 + ppm/1e6), so the lead at the end is
			// span·(1 - 1/(1+ppm/1e6)).
			ppm := 1e6 * (1/(1-float64(tc.lead)/float64(span)) - 1)
			units := skewedVideoUnits(frames, ppm)
			report := &recordingReporter{}
			options := videoOnly()
			options.Report = report
			placed := runStage(t, units, options)
			if len(placed) == 0 {
				t.Fatal("nothing was placed")
			}

			first := placed[0]
			drift := func(u api.MediaUnit) time.Duration {
				ticks := first.Anchor.GridTime(first.Grid, u.PTS, VideoTimescale) -
					first.Grid.TicksSince(u.ArrivalTS, VideoTimescale)
				return time.Duration(ticks) * time.Second / time.Duration(VideoTimescale)
			}
			beyond, widest := 0, time.Duration(0)
			for _, u := range units {
				widest = max(widest, drift(u))
				if drift(u) > 60*time.Second {
					beyond++
				}
			}
			if widest <= tc.exceeds {
				t.Fatalf("the feed's widest drift is %v, not past %v: it cannot tell the clamp from a lower bound", widest, tc.exceeds)
			}
			if tc.refused && beyond == 0 {
				t.Fatalf("the feed never drifts past 60 s (widest %v)", widest)
			}
			if got := len(report.implausible); got != beyond || len(placed) != frames-beyond {
				t.Errorf("widest drift %v: %d placed and %d refused of %d, want %d refused (the units past 60 s), the rest placed",
					widest, len(placed), got, frames, beyond)
			}
		})
	}
}

// TestACadenceThatAgreesOnlyAfterEightStepsLocksAndAfterNineDoesNot pins
// maxGOPSteps' 8 (group B of the audit; KBP1: 16 survived, and gop_live_test.go
// would catch a lowering only). The stage measures at most eight steps between
// random-access points looking for two that agree, and past them a cadence that
// never repeated is not looked for again, so the check that reads it stays quiet.
//
// The feed's IDRs sit at frame gaps that differ from each neighbour, so nothing
// locks, until one gap repeats: the 8th step repeats the 7th and locks, the 9th
// repeats the 8th after the search is over and does not. A gop of 10 000 frames
// puts none of them on the cadence of the feed's own helper.
func TestACadenceThatAgreesOnlyAfterEightStepsLocksAndAfterNineDoesNot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		gaps  []int // frames between consecutive IDRs, the first IDR being frame 0
		locks bool
	}{
		{"the 8th step repeats the 7th", []int{10, 11, 12, 13, 14, 15, 16, 16}, true},
		{"the 9th step repeats the 8th", []int{10, 11, 12, 13, 14, 15, 16, 17, 17}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cut, at := map[int]bool{}, 0
			for _, gap := range tc.gaps {
				at += gap
				cut[at] = true
			}
			// Frames enough after the last IDR for the stage to have placed it.
			placed := runStage(t, feed{frames: at + 20, gop: 10_000, cut: cut}.units(), twoTracks())
			var gop int64
			for _, gu := range placed {
				if gu.Unit.TrackID == "v720" {
					gop = gu.GOP
				}
			}
			if locked := gop != 0; locked != tc.locks {
				t.Errorf("IDRs %v frames apart: the stage's cadence reads %d ticks, locked %t, want locked %t",
					tc.gaps, gop, locked, tc.locks)
			}
		})
	}
}

// TestTheTimestampClockAndTheAnchorsResidueBoundAreTheirSources pins two values
// every other test reads through the symbol on both sides, so a change to either
// moved the test with it (the audit's item 6).
//
// FLVTimescale is the millisecond clock of an FLV tag's timestamp (FLV E.4.1:
// the timestamp is in milliseconds), 1000 ticks a second. maxTrackAnchorAVSkew
// is half the tighter side of EBU R37's window, audio 40 ms early and 60 ms
// late: 20 ms.
func TestTheTimestampClockAndTheAnchorsResidueBoundAreTheirSources(t *testing.T) {
	t.Parallel()
	if FLVTimescale != 1000 {
		t.Errorf("FLVTimescale = %d, want 1000: an FLV tag's timestamp counts milliseconds (FLV E.4.1)", FLVTimescale)
	}
	if maxTrackAnchorAVSkew != 20*time.Millisecond {
		t.Errorf("maxTrackAnchorAVSkew = %v, want 20ms", maxTrackAnchorAVSkew)
	}
}
