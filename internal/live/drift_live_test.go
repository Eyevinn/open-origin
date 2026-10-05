//go:build live

package live

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// TIME-5's drift lanes: a source clock that is merely fast or slow must never
// move the grid and must cost no content either — the channel lets it lead or
// lag, and the gauges say by how much (#560).
//
// The feed is hack/tsfeed/tsfeed.py --ppm, and pacing is the only way to
// reproduce a clock skew against this packager at all: internal/timing's drift
// compares a unit's PTS-implied grid position against the instant
// internal/ingest stamped it with as it read the socket, so a fast source clock
// is the same timestamps delivered sooner and never a rewritten PTS (TIME-8).
//
// The lane does not loop its capture. Looping restarts the timestamps, which is
// a discontinuity every few seconds and the one thing a lane asserting zero
// re-anchors cannot have — so the feed is a long, 1.5 Mbit/s transport stream
// generated once. An hour of it is ~700 MB at the mux rate tsfeed assumes,
// which is not something to commit, so LIVE_DRIFT_FEED names a pre-generated
// one and the lane builds a short one itself when it is unset.

const (

	// driftFrameRate is the feed's own rate, which is what turns the
	// estimator's window from a count of units into seconds of media.
	driftFrameRate = 25

	// driftMuxRateBps is hack/tsfeed/tsfeed.py's MUXRATE_BPS and
	// driftDatagramBytes is its DGRAM. The lane derives the source time one
	// datagram is worth from them, which is what turns tsfeed's own "N
	// datagrams in Y seconds" into a realised ppm.
	driftMuxRateBps    = 1_500_000
	driftDatagramBytes = 7 * 188
	driftSettleSeconds = 20

	// driftSegmentSeconds is hack/live/drift.cue.tmpl's segmentDuration: the
	// accumulated offset at which the channel re-anchors (#609).
	driftSegmentSeconds = 2
)

// TestAFastSourceClockMovesNeitherTheGridNorTheContent is the +ppm lane.
func TestAFastSourceClockMovesNeitherTheGridNorTheContent(t *testing.T) {
	driftLane(t, +driftLaneMagnitudePPM())
}

// TestASlowSourceClockMovesNeitherTheGridNorTheContent is the −ppm lane.
func TestASlowSourceClockMovesNeitherTheGridNorTheContent(t *testing.T) {
	driftLane(t, -driftLaneMagnitudePPM())
}

// driftLaneMagnitudePPM is *how far out* the lanes run their clock, unsigned:
// the criterion's 50, or LIVE_DRIFT_PPM.
//
// A magnitude and not a signed value, which the name says. LIVE_DRIFT_PPM was
// read as signed and the slow lane negates what it returns, so
// `LIVE_DRIFT_PPM=-50` ran the *fast* lane at +50 — an hour of machine spent
// measuring one sign twice. It must also stay inside internal/timing's
// maxCorrectablePPM to measure the band at all: past it the channel
// re-anchors, which is the +1 % lane's question and not this one's.
func driftLaneMagnitudePPM() float64 {
	if ppm := os.Getenv("LIVE_DRIFT_PPM"); ppm != "" {
		if value, err := strconv.ParseFloat(ppm, 64); err == nil {
			return math.Abs(value)
		}
	}
	return 50
}

// driftLaneSeconds is how long a lane runs, and it is also the switch that
// admits these lanes at all: unset, they skip.
//
// They are soak lanes and this repository keeps soak lanes outside `make live`
// — live-corruption-soak, filler-soak and scale-soak are all their own target
// for the same reason. `make drift-soak` is theirs, and the skip message names
// it so a reader of a `make live` run knows what was not measured.
func driftLaneSeconds(t *testing.T) int {
	t.Helper()

	seconds := os.Getenv("LIVE_DRIFT_SECONDS")
	if seconds == "" {
		t.Skip("drift lanes are a soak: run `make drift-soak`, which sets " +
			"LIVE_DRIFT_SECONDS and the matching go test deadline")
	}
	value, err := strconv.Atoi(seconds)
	if err != nil || value <= 0 {
		t.Fatalf("LIVE_DRIFT_SECONDS=%q is not a positive number of seconds", seconds)
	}
	return value
}

// driftPercentLaneSeconds is how long the +1 % lane runs, from
// LIVE_DRIFT_PERCENT_SECONDS, default 1500.
//
// It is a knob because the thing being measured is a *duration*, and the default
// is twenty-five minutes because that is the shortest window in which the thing
// now being measured happens twice. The escalation for a clock past the
// correctable band is a re-anchor per estimator window (#169), and a window is
// SlopeWarmUp units of placed media — 696 s at this feed's 25 fps — so
// a lane of three minutes, which is what this was while the lane asserted the
// refutation, reaches no window at all and asserts only that nothing has
// happened yet. Two windows is what distinguishes "it re-anchored once" from "it
// re-anchors at the cadence the estimator sets". Since #609 the offset bound
// re-anchors sooner, about seven times in the same twenty-five minutes, which
// tells the two cadences apart as well.
func driftPercentLaneSeconds(t *testing.T) int {
	t.Helper()

	seconds := os.Getenv("LIVE_DRIFT_PERCENT_SECONDS")
	if seconds == "" {
		return 1500
	}
	value, err := strconv.Atoi(seconds)
	if err != nil || value <= 0 {
		t.Fatalf("LIVE_DRIFT_PERCENT_SECONDS=%q is not a positive number of seconds", seconds)
	}
	return value
}

func driftLane(t *testing.T, ppm float64) {
	seconds := driftLaneSeconds(t)
	feed := driftFeedPath(t, seconds)

	h := newHarnessWith(t, "drift", feedChoice{
		driftPPM:     ppm,
		driftSeconds: seconds,
		driftFeed:    feed,
	})
	// The feed stops when its plan elapses, which is the lane's own clock, and
	// a channel whose input stopped says so on the way down.
	h.expectsWarning("input lost", "the lane ends by letting the feeder's plan elapse")
	h.expectsWarning("channel has been on filler", "the lane ends by letting the feeder's plan elapse")

	h.WaitFor(60*time.Second, "the drifting channel producing segments", func() (bool, string, error) {
		value, ok, body, err := h.metric(`fluxpackr_segments_produced_total{channel="drift",track="v1080"}`)
		return ok && value > 0, body, err
	})

	// The skew *at the start*, because the gauge is not zero there and the
	// distance it holds is not all drift: ADR-0002 snaps an anchor down to the
	// grid boundary containing the anchoring IDR's arrival, so every unit of
	// the Interval inherits up to a whole d of that offset, uniformly and by
	// design. What this lane measures is the change.
	opening, measured, exported, openErr := h.metric(
		`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`)
	if openErr != nil || !measured {
		t.Fatalf("reading the opening clock skew: %v\n%s", openErr, exported)
	}

	// Both of this machine's clocks, read at the same instant. Go's time.Time
	// carries a monotonic reading and Round(0) strips it, so `openedWall` and
	// `opened` are the same instant on the two clocks and differencing each
	// against its own later reading gives two elapsed times — the wall clock's
	// and the monotonic clock's. How far they diverge across the run is the
	// clock-domain term this lane argued for a milestone and never measured
	// (#182); each sample below carries it, and it is fitted like the skew.
	opened := time.Now()
	openedWall := opened.Round(0)

	// The node's reading, sampled across the run rather than scraped twice
	// (#182). fluxpackr_ingest_clock_skew_seconds is an instantaneous distance
	// off whichever unit was placed last, so a scrape of it carries the arrival
	// stamp of one variable-size access unit — measured on this lane's own feed
	// as a 58 ms excursion, peak to peak, with the mux CBR at tsfeed's
	// 1.5 Mbit/s. Two scrapes differenced therefore read that whole excursion as
	// a rate: 16 ppm over an hour and 39 ppm over a 1500 s lane, against a
	// signal this lane runs at 50. A fit over the run averages it away instead.
	var sampled []driftSkewSample
	sample := func() {
		value, measured, _, err := h.metric(
			`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`)
		if err != nil || !measured {
			return
		}
		monotonic := time.Since(opened).Seconds()
		sampled = append(sampled, driftSkewSample{
			at:   monotonic,
			skew: value,
			wall: time.Now().Round(0).Sub(openedWall).Seconds() - monotonic,
		})
	}
	sample()
	due := time.Now().Add(driftSkewSamplePeriod)

	// Let the feeder's plan elapse. Its own last line is the measurement: how
	// many datagrams it sent and how long that took.
	h.WaitFor(time.Duration(seconds+driftSettleSeconds)*time.Second,
		"the drift feeder's plan to elapse", func() (bool, string, error) {
			if time.Now().After(due) {
				sample()
				due = time.Now().Add(driftSkewSamplePeriod)
			}
			return strings.Contains(processText(h.feed), "done:"), processText(h.feed), nil
		})
	sample()
	// The instant the feed ended, which is where this lane's claim about
	// content ends: past it the input is lost by design, and the position the
	// feed stopped inside is cut short and concealed as a hole, which is what a
	// hole is and not something a clock did.
	fed := time.Now()

	sent, elapsed := driftFeederTotals(t, processText(h.feed))
	// The source time those datagrams carried, against the wall time they took.
	media := float64(sent) * float64(driftDatagramBytes) * 8 / driftMuxRateBps
	realised := (media/elapsed - 1) * 1e6
	t.Logf("drift lane: requested %+.1f ppm, realised %+.2f ppm (%d datagrams = %.3fs of media in %.3fs)",
		ppm, realised, sent, media, elapsed)

	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(body)

	// The drift the node observed is not the drift the feeder delivered. They
	// are not the same number, and the first one-hour lane is where that
	// stopped being a detail: the feeder realised +50.82 ppm and the node's own
	// gauge read +26.7.
	//
	// Neither reading is wrong, and #182 is where why stopped being an argument
	// and became a measurement. They are on different clocks: tsfeed paces and
	// reports on `time.monotonic`, which on macOS is `mach_absolute_time` and is
	// never slewed, while the node stamps ArrivalTS from `time.Now()` and
	// `timing.Grid.TicksSince` differences it against an `AvailabilityStart`
	// carrying no monotonic reading — so Go falls back to wall-clock arithmetic
	// and the node's whole reading is on the clock NTP disciplines. `slew` above
	// is that difference, measured on this run rather than assumed: on the
	// machine #182 was settled on it ran a background of +9 to +22 ppm — the
	// whole-run figure came to +24.43, +19.28, −21.45 and +27.35 across four
	// 1500 s lanes — with steps from `timed` reading +155, +185 and −621 ppm
	// across a hundred seconds, against a signal this lane runs at 50. The grid
	// is wall-clock time (TIME-1), so the clock the skew is *defined* on is the
	// node's.
	//
	// The feeder's number is not discarded: it is reported beside this one, and
	// the three are required to *decompose* — the gap between them has to be the
	// slew, within driftReadingEnvelope. That is the check that catches a
	// genuine drift-measurement defect, where the sign check it replaces caught
	// nothing: with the slew larger than the skew, as it is on any lane run near
	// 20 ppm, the two readings disagree in sign with nothing wrong at all.
	skew := values[`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`]
	observed, fitted := driftFitPPM(sampled, func(s driftSkewSample) float64 { return s.skew })
	slew, _ := driftFitPPM(sampled, func(s driftSkewSample) float64 { return s.wall })
	t.Logf("drift observed by the node: %+.2f ppm over %d samples (residual %.4f s);"+
		" delivered by the feeder: %+.2f ppm; wall clock against monotonic: %+.2f ppm;"+
		" feeder − node = %+.2f ppm, want the slew",
		observed, len(sampled), fitted, realised, slew, realised-observed)
	t.Logf("the same node reading taken as two scrapes, which is what #182 was:"+
		" %+.4f s over %.0fs = %+.2f ppm, ratio %.2f against the feeder",
		skew-opening, elapsed, (skew-opening)/elapsed*1e6, (skew-opening)/(media-elapsed))
	// What a correction would have owed, logged because it is how a reader
	// knows the run was long enough to have caught one: none can be taken
	// before the first slope, timing.SlopeWarmUp units in, and one is owed
	// per frame of drift after it. A run that owed none proves nothing about
	// content.
	warmUp := float64(timing.SlopeWarmUp) / driftFrameRate
	owed := int(math.Abs(observed) / 1e6 * max(elapsed-warmUp, 0) * driftFrameRate)
	t.Logf("frames of drift past the %.0fs warm-up, which the removed correction would have cut: %d",
		warmUp, owed)

	if gap := realised - observed; math.Abs(gap-slew) > driftReadingEnvelope {
		t.Errorf("the feeder delivered %+.2f ppm and the node read %+.2f ppm, a gap of %+.2f,"+
			" where this machine's wall clock ran %+.2f ppm against the monotonic clock the"+
			" feeder paces on; the two readings are on those two clocks and nothing else,"+
			" so the gap must be the slew within %.0f ppm (#182)",
			realised, observed, gap, slew, driftReadingEnvelope)
	}

	// The grid never moved. The two zero-tolerance counters are the teardown
	// sweep's (quiet_live_test.go), asserted here as well because this lane's
	// whole claim is that they stay flat while the clock drifts.
	if got := values[`fluxpackr_reanchors_total{channel="drift"}`]; got != 0 {
		t.Errorf("a drifting clock opened %v Intervals; TIME-5 never moves the grid for one", got)
	}
	for _, track := range []string{"v1080", "a-main"} {
		for _, family := range []string{"fluxpackr_segments_refused_total", "fluxpackr_pts_implausible_total"} {
			name := fmt.Sprintf(`%s{channel="drift",track=%q}`, family, track)
			if got, present := values[name]; present && got != 0 {
				t.Errorf("%s = %v on a drifting clock, want flat", name, got)
			}
		}
	}

	// And no position lost content, on the video or the audio. This is the
	// row and not a counter, because nothing else records it: a position cut
	// short inside the packager (GEN-8's truncate and conceal) calls no
	// Reporter and logs no WARN, so fluxpackr_segments_missed_deadline_total
	// below stays at zero through it — which is how these lanes passed for two
	// milestones while every drift correction truncated a position (#560). The
	// segment.concealed row is the one place it lands.
	//
	// Only rows logged while the feed ran: the lane ends by letting the
	// feeder's plan elapse, and the position the input stopped inside is a
	// hole, concealed as one.
	concealed := map[string]int{}
	for _, row := range recordsOfType(timelineRecords(t, h), "segment.concealed") {
		track, _ := row.Payload["track"].(string)
		if row.Channel != "drift" || row.Logged.After(fed) {
			t.Logf("segment.concealed after the feed ended (not asserted): %s %v", track, row.Payload)
			continue
		}
		concealed[track]++
		t.Logf("segment.concealed while the feed ran: %s %v", track, row.Payload)
	}
	for _, track := range []string{"v1080", "a-main"} {
		if got := concealed[track]; got != 0 {
			t.Errorf("%s had %d positions concealed on a %+.0f ppm clock, want none: a clock inside"+
				" the band costs no position any content", track, got, ppm)
		}
	}
	// And no position was left to nobody. The criterion names the
	// api.SegmentsMissing *row*, and this counter is what writes one: the
	// deadline backstop moves it for exactly the positions it then records as a
	// missing span (see fluxpackr_segments_missed_deadline_total's own help
	// text), so a zero here is a timeline with no missing row on it.
	// fluxpackr_segments_filled_total is deliberately not asserted: the lane
	// ends by letting the feeder's plan elapse, so the filler covers the tail
	// and that counter is *meant* to move.
	for _, track := range []string{"v1080", "a-main"} {
		name := fmt.Sprintf(`fluxpackr_segments_missed_deadline_total{channel="drift",track=%q}`, track)
		if got := values[name]; got != 0 {
			t.Errorf("%s: a drifting clock missed %v deadlines, want none", name, got)
		}
	}

	// The PaceToArrival interaction the task names: a fast clock places units
	// ahead of the wall clock and the delay line holds them. Read rather than
	// asserted, because the bound is MaxLead and at these magnitudes the lane
	// never reaches it — what would be new information is the depth having
	// grown at all.
	for _, edge := range []string{"ingest-demux", "demux-trunk"} {
		t.Logf("queue depth on %s: %v", edge,
			values[fmt.Sprintf(`fluxpackr_queue_depth{channel="drift",edge=%q}`, edge)])
	}
	t.Logf("clock skew: %v s, %v ppm",
		skew, values[`fluxpackr_ingest_clock_skew_ppm{channel="drift",track="v1080"}`])
}

// driftSkewSample is one scrape of the node's seconds gauge, taken against both
// of this machine's clocks: `at` is seconds since the lane opened on the
// monotonic clock and `wall` is how far the wall clock has run ahead of it by
// then.
//
// Monotonic for `at` deliberately, because what the fit is compared against is
// the feeder's realised ppm and the feeder paces on monotonic too. A slope of
// media-minus-wall against monotonic is therefore exactly the feeder's rate
// minus the wall clock's slew, which is the decomposition this lane asserts.
//
// And `wall` is carried per sample rather than read once at each end, so the
// slew is fitted through the same least squares as the skew. That matters
// whenever the slew is not uniform, and it is not: a mid-run step of S seconds
// moves a least-squares slope by 1.5·S/T and an endpoint difference by S/T, so
// a lane that fitted one and differenced the other would disagree with itself
// by half of every correction the time daemon made. One 1500 s lane measured a
// −621 ppm hundred-second slice inside an otherwise +9 ppm run, which is 62 ms
// of step and 21 ppm of exactly that disagreement.
type driftSkewSample struct {
	at   float64
	skew float64
	wall float64
}

// driftSkewSamplePeriod is how often the seconds gauge is scraped across a lane.
//
// Five seconds, which over the shortest lane this file runs is 300 samples: the
// fit's precision is the per-sample excursion divided by the square root of the
// count and by the span, and 58 ms over 300 samples across 1500 s is under
// 3 ppm. It is not shorter because the gauge only moves when a unit is placed
// and a scrape costs a /metrics render of the whole node.
const driftSkewSamplePeriod = 5 * time.Second

// driftReadingEnvelope is how far the feeder's reading, the node's and the
// measured slew are allowed to fail to add up (#182).
//
// Every term in it is measured. The feeder's own reading is quantised by one
// datagram of media and by the resolution its closing line prints elapsed at —
// together under 5 ppm on a 1500 s lane and under 2 on an hour. The node's fit
// carries the feed's arrival excursion divided by the root of the sample count,
// under 3 ppm at driftSkewSamplePeriod. The slew is fitted through the same
// least squares over the same samples, so its shape cancels however abruptly
// `timed` corrects — which is the one term that would otherwise dominate, at
// 21 ppm for the −621 ppm step one lane measured.
//
// What is left is that the *feeder's* number is an endpoint average where the
// node's is a fit, so a delivery rate that is not uniform weighs differently in
// the two by the same factor of 1.5. Twenty-five ppm covers that with room, and
// it is far inside what this lane exists to catch: the disagreement #182 was
// filed on is a factor of two or three, which at ±50 ppm is fifty to a hundred.
const driftReadingEnvelope = 25.0

// driftFitPPM is a rate over the run: the least-squares slope of `of` against
// monotonic time, in ppm, and the root-mean-square residual of that fit in
// seconds. It is used for both series a sample carries — the node's skew and
// this machine's wall-against-monotonic slew — so that the two are weighted
// identically and their difference means something.
//
// A fit and not a difference of two scrapes, which is #182's whole finding. The
// gauge is an instantaneous distance off whichever unit was placed last, so one
// scrape of it carries that unit's arrival stamp — 58 ms of excursion on this
// lane's own feed, measured — and two scrapes differenced carry it whole. Over
// a 1500 s lane that is 39 ppm read as a rate, against a signal of 50.
//
// The residual is returned rather than discarded because it is how the lane
// says what its own precision was: it is the excursion the fit averaged over,
// so a run whose residual grew is a run whose feed was doing something else.
func driftFitPPM(samples []driftSkewSample, of func(driftSkewSample) float64) (ppm, residual float64) {
	if len(samples) < 2 {
		return 0, 0
	}
	var meanAt, meanSkew float64
	for _, s := range samples {
		meanAt, meanSkew = meanAt+s.at, meanSkew+of(s)
	}
	meanAt /= float64(len(samples))
	meanSkew /= float64(len(samples))

	var covariance, variance float64
	for _, s := range samples {
		covariance += (s.at - meanAt) * (of(s) - meanSkew)
		variance += (s.at - meanAt) * (s.at - meanAt)
	}
	if variance == 0 {
		return 0, 0
	}
	slope := covariance / variance
	intercept := meanSkew - slope*meanAt

	var squares float64
	for _, s := range samples {
		e := of(s) - (intercept + slope*s.at)
		squares += e * e
	}
	return slope * 1e6, math.Sqrt(squares / float64(len(samples)))
}

// driftFeederDone lifts tsfeed's own closing line: "done: N datagrams sent, D
// dropped, … , Ys".
var driftFeederDone = regexp.MustCompile(`done: (\d+) datagrams sent,.*?, ([0-9.]+)s`)

func driftFeederTotals(t *testing.T, log string) (sent int, elapsed float64) {
	t.Helper()

	match := driftFeederDone.FindStringSubmatch(log)
	if match == nil {
		t.Fatalf("the drift feeder printed no closing totals:\n%s", log)
	}
	sent, err := strconv.Atoi(match[1])
	if err != nil {
		t.Fatalf("the drift feeder's datagram count %q is not a number", match[1])
	}
	elapsed, err = strconv.ParseFloat(match[2], 64)
	if err != nil || elapsed <= 0 {
		t.Fatalf("the drift feeder's elapsed time %q is not a positive number", match[2])
	}
	return sent, elapsed
}

// driftFeedPath is the transport stream the feeder paces: the one
// LIVE_DRIFT_FEED names, or one generated for this run.
//
// Generated at exactly the mux rate tsfeed assumes, because that is what makes
// a datagram worth a known amount of *source* time — the whole realised-ppm
// measurement rests on it. The rate and GOP are the harness's own feed shape so
// that a drift lane and a ladder lane differ in their clock and nothing else.
func driftFeedPath(t *testing.T, seconds int) string {
	t.Helper()

	if path := os.Getenv("LIVE_DRIFT_FEED"); path != "" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("LIVE_DRIFT_FEED=%s: %v", path, err)
		}
		t.Logf("drift feed: %s (%d MB)", path, info.Size()>>20)
		return path
	}

	// A margin over the lane, so the feeder's plan is what ends the run rather
	// than the file running out — which would look like an input that stopped.
	duration := seconds + 120
	path := filepath.Join(t.TempDir(), "drift-feed.ts")
	args := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(duration), "-map", "0:v", "-map", "1:a"}
	args = append(args, videoEncoderArgs(chosenDriftEncoder(t))...)
	args = append(args, "-b:v", "1200k", "-c:a", "aac", "-b:a", "96k",
		"-f", "mpegts", "-muxrate", strconv.Itoa(driftMuxRateBps), "-y", path)

	t.Logf("generating a %ds drift feed at %d bit/s", duration, driftMuxRateBps)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("generating the drift feed: %v\n%s", err, out)
	}
	return path
}

// chosenDriftEncoder resolves the feed generator's -c:v the way the harness
// resolves its own, so the lane fails by name on a machine with neither encoder
// rather than producing a feed nobody asked for.
func chosenDriftEncoder(t *testing.T) string {
	t.Helper()

	chosen, err := chooseVideoEncoder(os.Getenv(videoEncoderVar), func(name string) bool {
		return ffmpegEncoders()[name]
	})
	if err != nil {
		t.Fatalf("choosing the drift feed's video encoder: %v", err)
	}
	return chosen
}

// TestAOnePercentSourceClockReanchorsOncePerSegmentOfOffset is the third lane,
// and it has measured two different answers on two milestones.
//
// The first was a refutation. `anomalous` (internal/timing/stage.go) held a unit
// as evidence only when *both* halves of its rule fired: the track's own
// timeline moved — a DTS step past DriftTolerance — *and* the anchor in force
// could no longer place the unit. A steady clock skew never satisfies the first
// at any magnitude, because what is skewed is when the datagrams arrive and not
// what the timestamps say, so nothing at +1 % ever reached `classify`. This lane
// measured that and asserted it: over eight minutes, +10 000.76 ppm realised,
// 4.765 s of skew, and zero of everything else (#160).
//
// What that left is what #169 closed. A clock past `maxCorrectablePPM` is
// corrected by nothing — one correction buys one frame and the drift outruns the
// frames available — so with no re-anchor either, the drift had no bound at all:
// it grows until `place`'s 60 s plausibility clamp starts refusing units, ninety
// minutes in at this rate, and the channel never recovers on its own. So past
// the correctable band the measured *slope* now stands in for the step and the
// accumulated-drift half of the rule decides alone: the run is held, `classify`
// corroborates it — the steps are a perfect cadence — and one Interval opens.
//
// The cadence is the estimator's, which is what this lane now measures. A slope
// is published only when a window closes, and a re-anchor drops the estimator
// with the anchor it was measured under, so a re-anchor can happen once per
// `timing.SlopeWarmUp` units of placed media and no sooner: 696 s at
// this feed's 25 fps, by which point the drift is ~6.9 s — an eighth of the
// clamp the old behaviour walked into, and bounded instead of growing.
//
// The cadence is now a third answer, and the lane is named for it (#609, #620).
// Every clock, inside the band or past it, re-anchors once its accumulated
// offset passes one segment, measured from the anchor, and that comes first:
// at +1 % a 2 s segment of offset accumulates in 200 s — one re-anchor every
// three and a half minutes, seven in this lane's default twenty-five, where the
// estimator window allowed two.
func TestAOnePercentSourceClockReanchorsOncePerSegmentOfOffset(t *testing.T) {
	const ppm = 10000 // +1 %

	// Its own span, not the ±ppm lanes' hour, and its own knob: what this lane
	// measures is what a one-per-cent clock does *instead* of being corrected,
	// and how long that takes is the question rather than a constant. It still
	// reads the soak knob for the skip, because the machine it needs is the
	// same machine.
	driftLaneSeconds(t)
	seconds := driftPercentLaneSeconds(t)
	feed := driftFeedPath(t, seconds)

	h := newHarnessWith(t, "drift", feedChoice{
		driftPPM: ppm, driftSeconds: seconds, driftFeed: feed,
	})
	h.expectsReanchorDiscards("a fast clock's re-anchor discards what the pacer held ahead of the clock for the anchor " +
		"it abandons, up to a segment of media each time: 409 units over 7 re-anchors at 4e7686a " +
		"(#609, #645)")
	h.expectsTruncationDiscards("a fast clock's bound re-anchor snaps the new anchor down into the position the " +
		"closed Interval was still publishing into, and the packager drops the new Interval's first GOP for it, " +
		"up to a segment each time (#654)")
	h.expectsWarning("the source clock's accumulated offset passed one segment",
		"a +1 % clock passes one segment of offset every 200 s, and each re-anchor says so once (#609)")
	h.expectsWarning("input lost", "the lane ends by letting the feeder's plan elapse")
	h.expectsWarning("channel has been on filler", "the lane ends by letting the feeder's plan elapse")

	h.WaitFor(60*time.Second, "the drifting channel producing segments", func() (bool, string, error) {
		value, ok, body, err := h.metric(`fluxpackr_segments_produced_total{channel="drift",track="v1080"}`)
		return ok && value > 0, body, err
	})

	// The skew *at the start*, because the gauge is not zero there and the
	// distance it holds is not all drift: ADR-0002 snaps an anchor down to the
	// grid boundary containing the anchoring IDR's arrival, so every unit of
	// the Interval inherits up to a whole d of that offset, uniformly and by
	// design. What this lane measures is the change.
	opening, measured, exported, openErr := h.metric(
		`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`)
	if openErr != nil || !measured {
		t.Fatalf("reading the opening clock skew: %v\n%s", openErr, exported)
	}

	h.WaitFor(time.Duration(seconds+driftSettleSeconds)*time.Second,
		"the drift feeder's plan to elapse", func() (bool, string, error) {
			return strings.Contains(processText(h.feed), "done:"), processText(h.feed), nil
		})

	sent, elapsed := driftFeederTotals(t, processText(h.feed))
	media := float64(sent) * float64(driftDatagramBytes) * 8 / driftMuxRateBps
	realised := (media/elapsed - 1) * 1e6
	t.Logf("drift lane: requested +%d ppm, realised %+.2f ppm (%d datagrams = %.3fs of media in %.3fs)",
		ppm, realised, sent, media, elapsed)

	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(body)

	// How many bound cycles this run held, which is how many re-anchors it can
	// have taken: a segment of offset accumulates in segment/rate after each
	// anchor (#609).
	cycle := driftSegmentSeconds / (ppm / 1e6)
	cycles := int(media / cycle)
	reanchors := int(values[`fluxpackr_reanchors_total{channel="drift"}`])
	t.Logf("offset-bound cycles in %.0fs of media: %d of %.0fs each; re-anchors: %d",
		media, cycles, cycle, reanchors)

	// Within one, and the slack is the wait rather than tolerance for a wrong
	// answer: the bound fires on the next GOP-start IDR after the offset passes
	// a segment, so a cycle that ends near the end of the feed can have its
	// re-anchor fall outside it.
	// Against it, the estimator-window cadence this lane asserted before #609
	// is two re-anchors in the default twenty-five minutes, so this discriminates.
	if reanchors < cycles-1 || reanchors > cycles {
		t.Errorf("a +1 %% clock opened %d Intervals over %d offset-bound cycles, want %d or %d:"+
			" a channel re-anchors once its accumulated offset passes one segment (#609)",
			reanchors, cycles, cycles-1, cycles)
	}

	// The skew gauge, which is bounded: a segment of offset, plus the snap offset
	// the new anchor carries against the opening one (under a segment), plus a
	// second for the IDR wait and the gauge's own arrival jitter. Against it, the unbounded reading is the whole run —
	// 15 s over a twenty-five-minute lane.
	skew := values[`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`]
	grew, ahead := skew-opening, media-elapsed
	t.Logf("clock skew: %.3f s, grew %.3f s from %.3f s, %v ppm (the feeder delivered %.3f s"+
		" of media ahead of wall time)", skew, grew, opening,
		values[`fluxpackr_ingest_clock_skew_ppm{channel="drift",track="v1080"}`], ahead)
	switch bound := float64(2*driftSegmentSeconds + 1); {
	case reanchors > 0 && grew > bound:
		t.Errorf("clock skew grew %.3fs after %d re-anchors, want no more than %.3fs:"+
			" a re-anchor resets the offset, so at most one segment of it can stand",
			grew, reanchors, bound)
	case reanchors == 0 && grew < ahead/2:
		t.Errorf("clock skew grew by %.3fs (%.3f to %.3f) against %.3fs of media delivered"+
			" ahead of wall time", grew, opening, skew, ahead)
	}

	// And nothing is refused, which is the other half of the claim: the
	// escalation for a broken clock is a discontinuity the runbook describes
	// (A16), not the plausibility clamp refusing this channel's content.
	if got := values[`fluxpackr_pts_implausible_total{channel="drift",track="v1080"}`]; got != 0 {
		t.Errorf("the 60 s clamp refused %v units at %+.0f ppm; the re-anchor is what keeps"+
			" the drift away from it", got, realised)
	}

	// And the segment each re-anchor cuts in the packager is counted (#654):
	// the snap lands the new Interval's IDR inside the position the closed one
	// was still publishing into, so with re-anchors there is a cut to count.
	if packaged := values[`fluxpackr_dropped_units_total{channel="drift",edge="packager"}`]; reanchors > 0 && packaged == 0 {
		t.Errorf("%d re-anchors on a +1 %% clock and nothing counted on the packager's edge; each one cuts "+
			"the position it lands in short (#654)", reanchors)
	}
}
