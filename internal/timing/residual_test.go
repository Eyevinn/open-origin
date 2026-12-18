package timing

import (
	"bytes"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Mirror of residual.go. internal/monitor/residual_test.go shares this basename:
// this file proves the stage's residual arithmetic, noise gauge and shadow
// counter at the timing stage; that file proves the monitor exports the same
// quantities from zero. Neither repeats the other's assertions.

func (r *recordingReporter) PTSResidual(track api.TrackID, residual time.Duration) {
	if r.residuals == nil {
		r.residuals = map[api.TrackID][]time.Duration{}
	}
	r.residuals[track] = append(r.residuals[track], residual)
}

func (r *recordingReporter) FrameNoise(track api.TrackID, sigma time.Duration) {
	if r.noise == nil {
		r.noise = map[api.TrackID]time.Duration{}
	}
	r.noise[track] = sigma
}

func (r *recordingReporter) JumpWithinNoise(track api.TrackID) {
	if r.withinNoise == nil {
		r.withinNoise = map[api.TrackID]int{}
	}
	r.withinNoise[track]++
}

// The ±1 ms jitter feed's σ: a draw of -1, 0 or +1 ms has variance 2/3 ms².
var oneMillisecondJitter = time.Duration(math.Sqrt(2.0/3.0) * float64(time.Millisecond))

// TestTheResidualIsTheFramesSignedDistanceFromItsLatticeSlot pins the arithmetic
// (#1259): early negative, late positive, a whole frame off reads 0, and a tie at
// half a frame reads late, at 25 fps and at 29.97, where a frame is not a whole
// number of milliseconds.
func TestTheResidualIsTheFramesSignedDistanceFromItsLatticeSlot(t *testing.T) {
	t.Parallel()
	const (
		ms    = VideoTimescale / 1000
		frame = VideoTimescale / 25
		ntsc  = VideoTimescale * 1001 / 30000
	)
	ticks := func(n int64) time.Duration { return time.Duration(n) * time.Second / time.Duration(VideoTimescale) }
	for _, c := range []struct {
		name      string
		num, den  int64
		ticks     int64
		timescale int64
		want      time.Duration
	}{
		{"on the slot", 25, 1, 3 * frame, VideoTimescale, 0},
		{"a millisecond early", 25, 1, 3*frame - ms, VideoTimescale, -time.Millisecond},
		{"a millisecond late", 25, 1, frame + ms, VideoTimescale, time.Millisecond},
		{"half a frame is late", 25, 1, frame / 2, VideoTimescale, 20 * time.Millisecond},
		{"just under half a frame early", 25, 1, frame/2 + 1, VideoTimescale, ticks(-(frame/2 - 1))},
		{"before the boundary", 25, 1, -ms, VideoTimescale, -time.Millisecond},
		{"on a 90 kHz track", 25, 1, 3600 + 90, MPEG2TSTimescale, time.Millisecond},
		{"29.97, three ticks late", 30000, 1001, ntsc + 3, VideoTimescale, ticks(3)},
	} {
		t.Run(c.name, func(t *testing.T) {
			grid := mustGridWith(t, 60*VideoTimescale*c.den/c.num, api.Rational{Num: c.num, Den: c.den})
			got, ok := grid.residual(c.ticks, c.timescale)
			if !ok || got != c.want {
				t.Errorf("residual(%d) = %v, %v; want %v", c.ticks, got, ok, c.want)
			}
		})
	}
}

// TestACleanFeedHasNoResidualAndNoNoise is criterion 4's first clause and
// criterion 1's at unit level: every frame on its slot, σ 0, and nothing for the
// shadow counter. The gauge is reported at 0 before the first frame, for every
// declared video track and no audio one (decision 1 on #1259).
func TestACleanFeedHasNoResidualAndNoNoise(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := twoTracks()
	options.Report = report
	runStage(t, feed{frames: 500, gop: 50}.units(), options)

	if len(report.residuals["v720"]) == 0 {
		t.Fatal("no residual was reported for v720")
	}
	for i, r := range report.residuals["v720"] {
		if r != 0 {
			t.Fatalf("residual %d is %v on a clean feed, want 0", i, r)
		}
	}
	if sigma, known := report.noise["v720"]; !known || sigma != 0 {
		t.Errorf("the noise gauge reads %v (reported %v), want 0", sigma, known)
	}
	if _, audio := report.noise["a-main"]; audio || len(report.residuals["a-main"]) > 0 {
		t.Error("an audio track was given a residual series; no source defines its lattice")
	}
	if n := report.withinNoise["v720"]; n != 0 {
		t.Errorf("%d jumps counted within the noise of a clean feed", n)
	}
}

// TestTheNoiseGaugeReadsTheInjectedSigma is criterion 4's second clause: on ±1 ms
// jitter on every frame, σ is within 10 % of the draw's √(2/3) ms, on every seed,
// and every residual is inside ±2 ms: the frame's own jitter against the
// anchoring IDR's.
func TestTheNoiseGaugeReadsTheInjectedSigma(t *testing.T) {
	t.Parallel()
	for seed := int64(1); seed <= 10; seed++ {
		report := &recordingReporter{}
		options := twoTracks()
		options.Report = report
		runStage(t, feed{frames: 4500, gop: 50, jitter: seed}.units(), options)

		sigma := report.noise["v720"]
		if off := math.Abs(float64(sigma-oneMillisecondJitter)) / float64(oneMillisecondJitter); off > 0.10 {
			t.Errorf("seed %d: σ reads %v, %.0f %% off the injected %v", seed, sigma, 100*off, oneMillisecondJitter)
		}
		for _, r := range report.residuals["v720"] {
			if r < -2*time.Millisecond || r > 2*time.Millisecond {
				t.Errorf("seed %d: a residual of %v on ±1 ms jitter", seed, r)
				break
			}
		}
	}
}

// TestTheShadowCounterCountsOnlyJumpsInsideTheBand is criterion 4's third clause
// (decision 15): under ±1 ms jitter the stage judges some keyframes' offsets as
// jumps, and the band, 3σ over the one frame judged, holds them; a −10 ms step on
// a clean feed is a jump the stage judges and the band, 0 there, does not. The
// jump stands either way: the counter decides nothing.
func TestTheShadowCounterCountsOnlyJumpsInsideTheBand(t *testing.T) {
	t.Parallel()
	t.Run("jitter", func(t *testing.T) {
		counted, opened := 0, 0
		for seed := int64(1); seed <= 10; seed++ {
			report := &recordingReporter{}
			options := twoTracks()
			options.Report = report
			placed := runStage(t, feed{frames: 4500, gop: 50, jitter: seed}.units(), options)
			counted += report.withinNoise["v720"]
			opened += len(boundaryUnits(placed))
		}
		if counted == 0 {
			t.Errorf("no jump counted within the noise over 10 seeds of ±1 ms jitter (%d Intervals opened)", opened)
		}
		if counted > opened {
			t.Errorf("%d jumps counted within the noise, more than the %d Intervals opened", counted, opened)
		}
		t.Logf("±1 ms jitter, 10 seeds × 3 min: %d Intervals opened, %d within the noise", opened, counted)
	})
	t.Run("a -10 ms step on a clean feed", func(t *testing.T) {
		report := &recordingReporter{}
		options := twoTracks()
		options.Report = report
		const step = -10 * MPEG2TSTimescale / 1000
		placed := runStage(t, feed{frames: 600, gop: 50, at: 300, step: step}.units(), options)
		if len(boundaryUnits(placed)) == 0 {
			t.Fatal("the step opened no Interval; nothing was judged")
		}
		if n := report.withinNoise["v720"]; n != 0 {
			t.Errorf("a −10 ms step on a clean feed counted %d times within the noise, want 0", n)
		}
	})
}

// TestTheNoiseAlarmFiresAtHalfAFrame is criterion 4's last clause and decision 3
// on #1259: one WARN when 3σ reaches half a frame and one when it falls back, and
// none for a track whose 3σ stays below. Residuals alternating ±a have σ → a√2,
// so at 25 fps (half a frame 20 ms) a = 4.8 ms reaches it and a = 4.6 ms never
// does.
func TestTheNoiseAlarmFiresAtHalfAFrame(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		amplitude time.Duration
		fires     bool
	}{{4800 * time.Microsecond, true}, {4600 * time.Microsecond, false}} {
		t.Run(c.amplitude.String(), func(t *testing.T) {
			logged := &bytes.Buffer{}
			options := videoOnly()
			options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
			s, err := newStage(options)
			if err != nil {
				t.Fatal(err)
			}
			s.grid = mustGrid(t, 25, 1)
			track, err := s.grid.Track(VideoTimescale)
			if err != nil {
				t.Fatal(err)
			}
			a := TicksIn(c.amplitude, VideoTimescale)
			for k := range int64(3000) {
				r := a
				if k%2 == 1 {
					r = -a
				}
				s.observeResidual("v720", track, 10*track.SegmentDuration+k*VideoTimescale/25+r)
			}
			reached := strings.Count(logged.String(), "reached half a frame")
			if c.fires && reached != 1 || !c.fires && reached != 0 {
				t.Fatalf("3σ → %v: %d alarms, want fires=%v once\n%s",
					3*s.noise["v720"].sigma(), reached, c.fires, logged)
			}
			for k := range int64(3000) {
				s.observeResidual("v720", track, 20*track.SegmentDuration+k*VideoTimescale/25)
			}
			if fell := strings.Count(logged.String(), "fell back below half a frame"); fell != reached {
				t.Errorf("%d alarms and %d recoveries, want as many of each", reached, fell)
			}
		})
	}
}
