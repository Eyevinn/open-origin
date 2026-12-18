//go:build live

package live

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Concern: a feed whose clock runs 30 ppm off is reported, not corrected (#1259
// criterion 3), on a real tsfeed sender.

// tsfeedDone is tsfeed's last line: datagrams sent and the seconds they took at
// the send rate tsfeed fitted on its own monotonic clock (tsfeed.py's SendRate),
// which give the ppm it realised.
var tsfeedDone = regexp.MustCompile(`done: (\d+) datagrams sent, (\d+) dropped, .* ([0-9.]+)s at the fitted send rate`)

// tsfeedPeriod is send_period(0): one 7-packet datagram at MUXRATE_BPS.
const tsfeedPeriod = 7 * 188 * 8 / 1_500_000.0

// TestAThirtyPpmFeedIsReportedNotCorrected is #1259's criterion 3: a source
// clock 30 ppm fast, and one 30 ppm slow, H.222.0 §2.4.2.2's budget, each on its
// own node for ten minutes. The node corrects nothing (ADR-0008's 2026-10-12
// addendum): no Interval opens, and the skew gauge walks at the source's rate
// against this host's wall clock, which is the rate tsfeed realised on the
// host's monotonic clock less the wall clock's own slew on it
// (open_origin_node_clock_slew_ppm, +9 to +27 ppm on this kind of machine, the
// size of the signal).
//
// The gauge is the last unit placed, unsmoothed, and a unit's arrival against
// its PTS moves with the mux's buffering through each GOP, ±67 ms here. A
// reading at a fixed cadence lands on a GOP phase that the source's own rate
// slides, so a fit to the readings walks with whichever frames it happens to
// sample: on #1420's probe, a 2 Hz fit read anything from 50 ppm under to 66
// over, by reading phase alone. So the gauge is read once a frame (25 fps,
// encode25's) and the slope is fitted to each segment's maximum, which is the
// same frame of every GOP: on the probe, 1.4 ppm or less from the asked rate on
// all three arms (#1420).
//
// The slope is held to the tool's accuracy, 2 ppm, widened by three times the
// slope's scatter over a ten-minute run. That is measured, not the fit's own
// standard error, which the GOP's slow wander leaves 2 to 4 times short: on the
// probe the scatter was 4.45 ppm at worst over 300 s, 2.2 scaled to 600 s by
// 1/T, so the tolerance is 2 + 3·2.2 ≈ 9 ppm.
//
// An arm whose expected slope is within twice that of 0 cannot tell a reported
// clock from a corrected one, and does not decide. Twice 9 is under 30, so one of
// the two arms always decides, whatever this host's slew. Reading the gauge once
// a frame fills open_origin_node_clock_slew_ppm's 4096 samples in 164 s, so the
// lane fits its own clocks' slew over the run beside it; where the two differ by
// more than the accuracy the slew moved during the run, and the arm does not
// decide either. A16's 5 s ticket stays quiet: 30 ppm reaches it in 46 h.
func TestAThirtyPpmFeedIsReportedNotCorrected(t *testing.T) {
	t.Parallel()
	const (
		feedFor   = 10 * time.Minute
		segment   = 2 * time.Second
		frame     = 40 * time.Millisecond // encode25's 25 fps
		accuracy  = 2.0                   // ppm, tsfeed's realised accuracy (tsfeed.py:156-158)
		tolerance = 9.0                   // ppm: accuracy + 3 × the slope's measured scatter (#1420)
	)
	file := filepath.Join(t.TempDir(), "drift.ts")
	encode25(t, file, int((feedFor+time.Minute)/time.Second))

	var decided atomic.Int32
	t.Run("arms", func(t *testing.T) {
		// The arms run side by side in this test's own slot. An arm that
		// called t.Parallel would give the slot back and queue for another
		// behind every lane still waiting, past make live's timeout (#1777).
		var arms sync.WaitGroup
		alongside := func(name string, f func(*testing.T)) { arms.Go(func() { t.Run(name, f) }) }
		for _, arm := range []struct {
			channel string
			ppm     float64
		}{{"fast", 30}, {"slow", -30}} {
			alongside(arm.channel, func(t *testing.T) {
				h := newHarnessFromBody(t, "drift-"+arm.channel,
					[]byte(fmt.Sprintf(residualDocument, arm.channel)), feedChoice{coldStart: true})
				h.feed = startProcess(t, "tsfeed "+arm.channel, "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
					"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
					"--plan", fmt.Sprintf("clean:%d", int((feedFor+time.Minute)/time.Second)), "--ppm", fmt.Sprint(arm.ppm))
				h.WaitFor(15*time.Second, "tsfeed sending", func() (bool, string, error) {
					log := processText(h.feed)
					return strings.Contains(log, "-> clean"), log, nil
				})
				waitForLiveChannel(t, h, arm.channel, "v1080", "a-main")
				before := readReanchors(t, h, arm.channel)

				series := fmt.Sprintf(`open_origin_ingest_clock_skew_seconds{channel=%q,track="v1080"}`, arm.channel)
				start := time.Now()
				startWall := start.Round(0)
				var at, divergence []float64
				peaks := map[int][]float64{}
				worst, slew := 0.0, math.NaN()
				for read := start; time.Since(start) < feedFor; read = read.Add(frame) {
					time.Sleep(time.Until(read))
					body, err := h.metrics()
					if err != nil {
						t.Fatalf("reading the metrics: %v\n%s", err, body)
					}
					// One instant on both clocks, as nodeclock.go reads them.
					now := time.Now()
					mono := now.Sub(start).Seconds()
					at, divergence = append(at, mono), append(divergence, now.Round(0).Sub(startWall).Seconds()-mono)
					metrics := ParseMetrics(body)
					value, ok := metrics[series]
					if !ok {
						continue
					}
					window := int(mono / segment.Seconds())
					peaks[window] = append(peaks[window], value)
					worst = math.Max(worst, math.Abs(value))
					if s, ok := metrics["open_origin_node_clock_slew_ppm"]; ok {
						slew = s
					}
				}
				reanchors := readReanchors(t, h, arm.channel) - before

				// The ppm tsfeed realised over its whole run, from its own count and fitted send rate.
				h.WaitFor(2*time.Minute, "tsfeed done", func() (bool, string, error) {
					log := processText(h.feed)
					return tsfeedDone.MatchString(log), log, nil
				})
				done := tsfeedDone.FindStringSubmatch(processText(h.feed))
				sent, _ := strconv.ParseFloat(done[1], 64)
				dropped, _ := strconv.ParseFloat(done[2], 64)
				elapsed, _ := strconv.ParseFloat(done[3], 64)
				realised := ((sent+dropped)*tsfeedPeriod/elapsed - 1) * 1e6

				// Each segment's maximum, from a window read at least 80 % of
				// its frames: one the reads fell behind in may have missed the
				// frame that is its maximum.
				var mid, peak []float64
				for window, values := range peaks {
					if float64(len(values)) < 0.8*float64(segment/frame) {
						continue
					}
					mid = append(mid, (float64(window)+0.5)*segment.Seconds())
					peak = append(peak, slices.Max(values))
				}
				own, _ := fitSlope(at, divergence)
				slope, stderr := fitSlope(mid, peak)
				ownPPM, slopePPM, stderrPPM := own*1e6, slope*1e6, stderr*1e6
				want := realised - slew
				t.Logf("asked %+.1f ppm, tsfeed realised %+.2f ppm, node wall clock slew %+.2f ppm (this test's own over the run "+
					"%+.2f): want %+.2f ppm; the skew gauge's segment maxima walked %+.2f ± %.2f ppm over %d of %d segments; "+
					"|skew| at most %.3f s; %.0f re-anchors; tolerance %.0f ppm",
					arm.ppm, realised, slew, ownPPM, want, slopePPM, stderrPPM, len(mid), len(peaks), worst, reanchors, tolerance)

				if math.IsNaN(slew) {
					t.Fatal("open_origin_node_clock_slew_ppm was never exported; the slope cannot be corrected for this host's clock")
				}
				if len(mid) < int(feedFor/segment)*9/10 {
					t.Fatalf("only %d of %d segments were read at 80 %% of their frames", len(mid), int(feedFor/segment))
				}
				if reanchors != 0 {
					t.Errorf("%.0f Intervals opened on a clock %+.0f ppm off, want 0: the node corrects no source clock", reanchors, arm.ppm)
				}
				if worst >= 5 {
					t.Errorf("|skew| reached %.3f s, past A16's 5 s ticket", worst)
				}
				switch {
				case math.Abs(slew-ownPPM) > accuracy:
					t.Skipf("inconclusive-harness: the node's slew %+.2f ppm, over its last 4096 readings, is not this "+
						"run's %+.2f ppm: the host's slew moved during the run", slew, ownPPM)
				case math.Abs(want) < 2*tolerance:
					// A node that tracked the source would read a slope near 0,
					// and so does want when this host's wall clock slews near
					// the source's own rate (review r1 N5 on #1413).
					t.Skipf("inconclusive-harness: want %+.2f ppm is within twice the %.0f ppm tolerance of 0, so a "+
						"corrected skew would pass too; the other arm decides", want, tolerance)
				default:
					decided.Add(1)
					if math.Abs(slopePPM-want) > tolerance {
						t.Errorf("the skew gauge walked %+.2f ppm, want %+.2f within %.0f ppm", slopePPM, want, tolerance)
					}
				}
			})
		}
		arms.Wait()
	})
	if decided.Load() == 0 && !t.Failed() {
		t.Skip("inconclusive-harness: neither arm decided the slope; each arm's log says why")
	}
}

// fitSlope is the least-squares slope of y on x and its standard error.
func fitSlope(x, y []float64) (slope, stderr float64) {
	n := float64(len(x))
	var mx, my float64
	for i := range x {
		mx, my = mx+x[i], my+y[i]
	}
	mx, my = mx/n, my/n
	var sxx, sxy float64
	for i := range x {
		sxx += (x[i] - mx) * (x[i] - mx)
		sxy += (x[i] - mx) * (y[i] - my)
	}
	slope = sxy / sxx
	var sse float64
	for i := range x {
		r := y[i] - my - slope*(x[i]-mx)
		sse += r * r
	}
	return slope, math.Sqrt(sse / (n - 2) / sxx)
}
