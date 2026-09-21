package monitor

import (
	"math"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// nodeClockCollector exports how fast this host's wall clock is running against
// its monotonic clock (#193, MON-11's clock-skew family, MON-12).
//
// It exists because every drift reading this node publishes is taken on the wall
// clock and none of them said so in a series. `timing.Grid.TicksSince`
// differences a unit's `ArrivalTS` against an `AvailabilityStart` that carries
// no monotonic reading, so Go falls back to wall-clock arithmetic and
// `fluxpackr_ingest_clock_skew_ppm` is a difference between the encoder's clock
// and *this host's wall clock* — the one `chronyd` or `ntpd` disciplines. An
// operator reading twenty parts per million there had no way, from this node's
// own series, to tell an encoder that needs fixing from a time daemon on this
// machine doing its job. The two call for opposite actions.
//
// That is not a theoretical margin. Measured on the machine #182 ran on, across
// four 1500 s lanes: a background slew of +9 to +27 ppm, which is 20 to 44 % of
// the ±50 ppm signal those lanes ran at, with hundred-second excursions to +83,
// +155, +185 and **−621**. One lane averaged −21.45 ppm over the run and +31.76
// over the window `clock_skew_ppm` reports — a swing of 53 ppm and a change of
// sign, inside one run, with nothing about the source clock moving.
//
// The reading is exported and wired into nothing. #169's `clockPastCorrection`
// re-anchors a channel on the published slope, so a node whose own clock is
// badly behaved can take re-anchors the feed never earned; correcting the gate
// with this gauge is a separate decision about what the gate decides against,
// and is deliberately not taken here (#193's scope, and see the note in
// docs/runbook.md A16).
//
// The arithmetic is the one #182 validated rather than a new one: a Go
// `time.Time` carries a wall reading and a monotonic one, `Round(0)` strips the
// monotonic reading, and `Clock.Since` measures on it — so one instant read both
// ways gives two elapsed times whose difference is the slew. The live drift lane
// computes exactly this in four lines (`internal/live/drift_live_test.go`,
// `driftSkewSample.wall`) and was checked against an independent external
// sampler over the same 1502 s: in-process +17.63 ppm, external +17.63 ppm.
//
// Sampled on scrape rather than by a goroutine of its own, which is the rule
// every collector in this package is under: nothing is pushed, so a series
// cannot freeze at a value the node stopped believing. It costs one `time.Now`
// per scrape and needs no lifecycle, which is also why it can be registered from
// a node's composition root before anything else exists — the host's clock is
// available from the first scrape, unlike a hub or a health store.
type nodeClockCollector struct {
	clk timing.Clock

	// anchor is the instant both elapsed times are measured from. It carries a
	// monotonic reading, which is what Since reads; anchorWall is the same
	// instant with that reading stripped, which is what Now's later results are
	// differenced against.
	anchor     time.Time
	anchorWall time.Time

	mu      sync.Mutex
	samples []nodeClockSample

	slew *prometheus.Desc
}

// nodeClockSample is one reading of both of this host's clocks, taken at one
// instant: at is seconds since the anchor on the monotonic clock, and divergence
// is how many seconds the wall clock has gained on it by then.
type nodeClockSample struct {
	at         float64
	divergence float64
}

// nodeSlewWindow is how far back the fit reaches.
//
// Ten minutes, chosen to be the same order as the window the reading beside it
// reports: `fluxpackr_ingest_clock_skew_ppm` publishes one estimator window of
// 16384 inter-frame steps, which is 655 s at 25 fps and 273 s at 60. It is a
// round number rather than that number because the node has one clock and many
// channels, and a window derived from one channel's frame rate would be the
// wrong window for every other channel on the node.
//
// Bounded at all — rather than fitted over the whole uptime — because what an
// operator needs is what the time daemon is doing *now*. A lifetime average is
// the reading #182 measured hiding a sign change: −21.45 ppm over a run whose
// reported window was +31.76.
const nodeSlewWindow = 600 * time.Second

// nodeSlewMinimumSpan is how much of that window must be in hand before the
// gauge is published at all.
//
// A minute, because the reading is a rate and a rate over a short span is the
// last correction the time daemon made rather than the slew: one millisecond of
// step is 16.7 ppm across a minute and 1000 ppm across a second. Below this the
// series is absent, which is this package's ordinary way of saying a reading is
// not yet worth anything — and an absent series is visibly absent on a
// dashboard, where a published 900 ppm would look like a finding.
const nodeSlewMinimumSpan = 60 * time.Second

// nodeSlewMaxSamples bounds the history a pathological scrape cadence can build.
// The window prunes by age and this prunes by count, because the scrape interval
// is the scraper's choice and not this node's: one scraper per second fills the
// window with 600, and nothing stops ten of them.
const nodeSlewMaxSamples = 4096

func newNodeClockCollector(clk timing.Clock) *nodeClockCollector {
	anchor := clk.Now()
	return &nodeClockCollector{
		clk:        clk,
		anchor:     anchor,
		anchorWall: anchor.Round(0),
		slew: prometheus.NewDesc(
			"fluxpackr_node_clock_slew_ppm",
			"How fast this host's wall clock is running against its monotonic clock, in parts per million, fitted over the last ten minutes of scrapes. Signed: positive is a wall clock gaining on monotonic time, which is what a time daemon correcting a slow clock looks like. It is a property of this machine and not of any feed, so it carries no labels (MON-12) — one host has one clock, and a per-channel copy of it would be the same number many times. Read it beside fluxpackr_ingest_clock_skew_ppm, which is where it earns its place: that series is measured against this host's wall clock, so it already carries this slew with the sign flipped, and the two added together are what the encoder's clock is actually doing. A sum near zero is a healthy encoder and a node whose own clock is moving — fix chronyd/ntpd here, not the feed. A sum that stays at the reading while this gauge sits near zero is an encoder to fix, and the feed is where to go. Neither reading is small enough to ignore: measured across four 1500 s lanes on one machine, the background slew ran +9 to +27 ppm with hundred-second excursions to +155 and -621, and one lane changed sign inside a single run — the same size as a 50 ppm drift signal. Absent until sixty seconds of scrapes are in hand, because a rate over a shorter span is the last step the time daemon took rather than a slew. Wired into no guard and no re-anchor decision on purpose: it is a reading for an operator, not an input to the clock-past correction (#193).",
			nil, nil,
		),
	}
}

// Describe delegates to Collect (prometheus.DescribeByCollect), the rule every
// collector in this package is under.
func (c *nodeClockCollector) Describe(out chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, out)
}

func (c *nodeClockCollector) Collect(out chan<- prometheus.Metric) {
	// One instant, read on both clocks. now.Round(0) drops the monotonic reading
	// time.Now put there, so differencing it against anchorWall is wall-clock
	// arithmetic; Since is monotonic because the anchor kept its reading. Their
	// difference is what the time daemon has done since the node started.
	now := c.clk.Now()
	elapsed := c.clk.Since(c.anchor).Seconds()
	sample := nodeClockSample{
		at:         elapsed,
		divergence: now.Round(0).Sub(c.anchorWall).Seconds() - elapsed,
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	c.samples = append(c.samples, sample)
	c.prune()

	ppm, ok := fitSlewPPM(c.samples)
	if !ok {
		return
	}
	out <- prometheus.MustNewConstMetric(c.slew, prometheus.GaugeValue, ppm)
}

// prune drops everything the window has moved past, and then anything left over
// the count bound. Both are measured from the newest sample rather than from the
// anchor, so the window follows the scrapes and not the uptime.
func (c *nodeClockCollector) prune() {
	newest := c.samples[len(c.samples)-1].at
	floor := newest - nodeSlewWindow.Seconds()

	first := 0
	for first < len(c.samples) && c.samples[first].at < floor {
		first++
	}
	if excess := len(c.samples) - first - nodeSlewMaxSamples; excess > 0 {
		first += excess
	}
	c.samples = append(c.samples[:0:0], c.samples[first:]...)
}

// fitSlewPPM is the least-squares slope of the divergence against monotonic
// time, in parts per million, and whether the samples span enough time to be
// worth publishing.
//
// A fit and not a difference of the two endpoints, which is the same choice
// #182's lane made after measuring what the alternative costs: a step of S
// seconds in the middle of the window moves a fitted slope by 1.5·S/T and an
// endpoint difference by S/T, so the two disagree by half of every correction
// the time daemon makes — 21 ppm for the −62 ms step one lane measured. A fit
// also averages away the moment a scrape happened to land on, which an endpoint
// difference reports whole.
func fitSlewPPM(samples []nodeClockSample) (ppm float64, ok bool) {
	if len(samples) < 2 {
		return 0, false
	}
	span := samples[len(samples)-1].at - samples[0].at
	if span < nodeSlewMinimumSpan.Seconds() {
		return 0, false
	}

	var meanAt, meanDivergence float64
	for _, s := range samples {
		meanAt, meanDivergence = meanAt+s.at, meanDivergence+s.divergence
	}
	meanAt /= float64(len(samples))
	meanDivergence /= float64(len(samples))

	var covariance, variance float64
	for _, s := range samples {
		covariance += (s.at - meanAt) * (s.divergence - meanDivergence)
		variance += (s.at - meanAt) * (s.at - meanAt)
	}
	if variance == 0 || math.IsNaN(covariance) {
		return 0, false
	}
	return covariance / variance * 1e6, true
}
