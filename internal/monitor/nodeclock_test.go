package monitor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// The host-slew gauge is the easiest metric in this package to test vacuously:
// a fixture that advances both clocks together reads zero, and zero is what a
// broken collector reads too. So every test here drives the two clocks *apart*
// by a known amount and asserts the number, the sign and the scale — a reading
// of −50 for a +50 ppm host, or of 5e-5 for a +50 ppm host, fails here rather
// than looking like a healthy node.
//
// The double is where that is possible at all. timing.ScriptedClock derives
// Since from Now, so its two readings cannot diverge and it cannot express a
// slewing host; slewingClock advances the two independently, which is exactly
// what a time daemon does to a machine.

// slewingClock is a timing.Clock whose wall reading and monotonic reading are
// moved separately, the way `chronyd` moves a real host's.
//
// It honours the contract timing.Clock states: Now is the wall clock, which may
// step, and Since is elapsed time measured on the source that produced its
// argument. The monotonic reading beside each instant Now hands out is recorded
// here rather than carried in the time.Time, because a time.Time can only carry
// the process's real monotonic clock and this fixture is not on it.
type slewingClock struct {
	epoch time.Time

	mono time.Duration
	wall time.Duration

	taken map[time.Time]time.Duration
}

func newSlewingClock() *slewingClock {
	return &slewingClock{
		epoch: healthEpoch,
		taken: map[time.Time]time.Duration{},
	}
}

func (c *slewingClock) Now() time.Time {
	now := c.epoch.Add(c.wall)
	c.taken[now] = c.mono
	return now
}

func (c *slewingClock) Since(t time.Time) time.Duration {
	at, ok := c.taken[t]
	if !ok {
		panic(fmt.Sprintf("slewingClock.Since(%v): that instant did not come from this clock", t))
	}
	return c.mono - at
}

// advance moves monotonic time forward by d and the wall clock forward by d
// scaled by ppm — so ppm is what the collector should read back.
func (c *slewingClock) advance(d time.Duration, ppm float64) {
	c.mono += d
	c.wall += d + time.Duration(float64(d)*ppm/1e6)
}

// step moves the wall clock alone, which is what a time daemon's correction is.
func (c *slewingClock) step(d time.Duration) { c.wall += d }

// scrapeSlew drives the collector through a scrape and returns the gauge's
// value, or ok=false when the series is absent.
func scrapeSlew(t *testing.T, metrics *Metrics) (float64, bool) {
	t.Helper()

	exported := exposition(t, metrics)
	for _, line := range strings.Split(exported, "\n") {
		if !strings.HasPrefix(line, "open_origin_node_clock_slew_ppm") {
			continue
		}
		// No labels at all is the MON-12 half of this assertion: the family name
		// is followed by a space and the value, never by a brace.
		name, value, found := strings.Cut(line, " ")
		if !found || name != "open_origin_node_clock_slew_ppm" {
			t.Fatalf("the host-slew gauge is labelled, and a host has one clock (MON-12): %q", line)
		}
		var ppm float64
		if _, err := fmt.Sscanf(value, "%g", &ppm); err != nil {
			t.Fatalf("parsing %q: %v", line, err)
		}
		return ppm, true
	}
	return 0, false
}

// TestTheHostSlewIsAFittedRateWithTheSignAndScaleOfTheWallClock is the whole
// point of dev-193 as an assertion: a host whose wall clock gains on monotonic time
// reads positive, one that loses reads negative, and both read in parts per
// million rather than in seconds per second.
//
// The scale arm is not decoration. The reading an operator adds to the rate of
// open_origin_ingest_clock_skew_seconds has to be in ppm, the units the runbook
// reads that rate in, and a
// collector that forgot the 1e6 exports 5e-5 for the same host — a number that
// looks like a node whose clock is perfect.
func TestTheHostSlewIsAFittedRateWithTheSignAndScaleOfTheWallClock(t *testing.T) {
	for _, host := range []float64{+50, -50, +621} {
		t.Run(fmt.Sprintf("%+.0f_ppm", host), func(t *testing.T) {
			clock := newSlewingClock()
			metrics := NewMetrics()
			metrics.RegisterNodeClock(clock)

			// Ten minutes of scrapes at the cadence a Prometheus server keeps.
			for i := 0; i < 40; i++ {
				clock.advance(15*time.Second, host)
				exposition(t, metrics)
			}

			ppm, ok := scrapeSlew(t, metrics)
			if !ok {
				t.Fatalf("the host-slew gauge is absent after ten minutes of scrapes")
			}
			if diff := ppm - host; diff < -0.5 || diff > 0.5 {
				t.Errorf("a host whose wall clock runs %+.0f ppm against monotonic reads %+.4f ppm.\n"+
					"The sign says which clock is fast and the scale is the one "+
					"the runbook reads the seconds gauge's rate in; both have to be right for the two to be added.",
					host, ppm)
			}
		})
	}
}

// TestTheHostSlewIsAbsentUntilItHasASpanWorthFitting: a rate over a few seconds
// is the last correction the time daemon made, not a slew — one millisecond of
// step is 1000 ppm across a second and 16.7 across a minute. An absent series is
// visibly absent on a dashboard; a published 1000 ppm looks like a finding.
func TestTheHostSlewIsAbsentUntilItHasASpanWorthFitting(t *testing.T) {
	clock := newSlewingClock()
	metrics := NewMetrics()
	metrics.RegisterNodeClock(clock)

	// A whole millisecond of step, which is what the guard is protecting the
	// reader from: over these five seconds it is 200 ppm.
	exposition(t, metrics)
	clock.advance(5*time.Second, 0)
	clock.step(time.Millisecond)

	if ppm, ok := scrapeSlew(t, metrics); ok {
		t.Errorf("the gauge published %+.2f ppm from five seconds of samples; "+
			"below %v the reading is the time daemon's last correction and not a slew",
			ppm, nodeSlewMinimumSpan)
	}

	// Past the minimum span it appears, and it is the same node.
	for i := 0; i < 8; i++ {
		clock.advance(10*time.Second, 0)
		exposition(t, metrics)
	}
	if _, ok := scrapeSlew(t, metrics); !ok {
		t.Errorf("the gauge is still absent after %v of samples", nodeSlewMinimumSpan)
	}
}

// TestTheHostSlewFollowsItsWindowAndNotTheWholeUptime is the reason the fit is
// bounded. dev-182 measured a lane averaging −21.45 ppm over its run while the
// window beside it read +31.76: a lifetime average hides exactly the correction
// an operator is trying to see. A node that slewed hard an hour ago and is quiet
// now must read quiet now.
func TestTheHostSlewFollowsItsWindowAndNotTheWholeUptime(t *testing.T) {
	clock := newSlewingClock()
	metrics := NewMetrics()
	metrics.RegisterNodeClock(clock)

	// Ten minutes at +200 ppm, then ten quiet ones.
	for i := 0; i < 40; i++ {
		clock.advance(15*time.Second, 200)
		exposition(t, metrics)
	}
	for i := 0; i < 40; i++ {
		clock.advance(15*time.Second, 0)
		exposition(t, metrics)
	}

	ppm, ok := scrapeSlew(t, metrics)
	if !ok {
		t.Fatalf("the host-slew gauge is absent")
	}
	if ppm < -1 || ppm > 1 {
		t.Errorf("a host quiet for the whole of the last %v reads %+.2f ppm; "+
			"the fit is still carrying the +200 ppm hour before it, which is the "+
			"lifetime average dev-182 measured hiding a change of sign",
			nodeSlewWindow, ppm)
	}
}

// TestAStepInsideTheWindowWeighsTheWayAFitWeighsIt pins the computation to the
// one dev-182 validated against an external sampler, rather than to an endpoint
// difference that would be simpler and would disagree with it.
//
// A step of S seconds at the middle of a window of T moves a least-squares slope
// by 1.5·S/T and an endpoint difference by S/T. The two are not both "the slew":
// the lane that fitted one and differenced the other disagreed with itself by
// half of every correction the time daemon made, 21 ppm for a −62 ms step.
func TestAStepInsideTheWindowWeighsTheWayAFitWeighsIt(t *testing.T) {
	clock := newSlewingClock()
	metrics := NewMetrics()
	metrics.RegisterNodeClock(clock)

	const samples = 40
	const period = 15 * time.Second
	const step = 60 * time.Millisecond

	for i := 0; i < samples; i++ {
		clock.advance(period, 0)
		if i == samples/2 {
			clock.step(step)
		}
		exposition(t, metrics)
	}

	ppm, ok := scrapeSlew(t, metrics)
	if !ok {
		t.Fatalf("the host-slew gauge is absent")
	}

	span := (samples * period).Seconds()
	fitted := 1.5 * step.Seconds() / span * 1e6
	endpoints := step.Seconds() / span * 1e6
	// A tenth of the fitted value, which is a quarter of the distance to the
	// endpoint reading: the reading this test has to separate from is a third
	// below the one it asserts, and the samples themselves carry a little slack
	// because the scrape that reads the gauge is also a sample.
	if diff := ppm - fitted; diff < -0.1*fitted || diff > 0.1*fitted {
		t.Errorf("a %v step in the middle of the window reads %+.2f ppm; a fit reads %+.2f "+
			"and a difference of the two endpoints reads %+.2f. The fit is the computation "+
			"dev-182 validated against an external sampler to two decimal places (+17.63 both).",
			step, ppm, fitted, endpoints)
	}
}

// TestTheHostSlewIsFittedOverItsWholeWindowAtAFastScrapeCadence pins the bound on
// the history as a spacing and not a count (dev-2677): however often the node is
// scraped, the samples kept are at least nodeSlewSampleSpacing apart and still
// span the whole window, and the gauge is published.
//
// A count of 4096 fails both settings: at 10 scrapes a second it fits the last
// 410 s, and at 100 a second the last 41 s, under nodeSlewMinimumSpan, so the
// gauge is absent on a node scraped that hard.
func TestTheHostSlewIsFittedOverItsWholeWindowAtAFastScrapeCadence(t *testing.T) {
	for _, cadence := range []time.Duration{100 * time.Millisecond, 10 * time.Millisecond} {
		t.Run(cadence.String(), func(t *testing.T) {
			clock := newSlewingClock()
			collector := newNodeClockCollector(clock)
			out := make(chan prometheus.Metric, 1)

			published := false
			for elapsed := time.Duration(0); elapsed < nodeSlewWindow+time.Minute; elapsed += cadence {
				clock.advance(cadence, 50)
				collector.Collect(out)
				select {
				case <-out:
					published = true
				default:
					published = false
				}
			}

			samples := collector.samples
			for i := 1; i < len(samples); i++ {
				if gap := samples[i].at - samples[i-1].at; gap < nodeSlewSampleSpacing.Seconds() {
					t.Errorf("samples %d and %d are %.3f s apart at one scrape every %v; "+
						"the history keeps at most one per %v", i-1, i, gap, cadence, nodeSlewSampleSpacing)
					break
				}
			}
			// A kept sample is the first scrape at least the spacing after the last, so
			// two kept samples are less than spacing + cadence apart, and the oldest is
			// at most that inside the window.
			if span := samples[len(samples)-1].at - samples[0].at; span < (nodeSlewWindow - nodeSlewSampleSpacing - cadence).Seconds() {
				t.Errorf("at one scrape every %v the fit spans %.1f s of its %v window", cadence, span, nodeSlewWindow)
			}
			if !published {
				t.Errorf("at one scrape every %v the gauge is absent after %v", cadence, nodeSlewWindow+time.Minute)
			}
		})
	}
}
