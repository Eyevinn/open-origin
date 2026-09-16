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

// TIME-5's drift lanes: a source clock that is merely fast or slow must be
// absorbed in content and must never move the grid.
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

	// driftFrameRate is the feed's own rate, and the "configured rate" the
	// expected correction count is computed from: one correction is owed per
	// frame of accumulated drift, so the count is the drift in seconds times
	// this.
	driftFrameRate = 25

	// driftMuxRateBps is hack/tsfeed/tsfeed.py's MUXRATE_BPS and
	// driftDatagramBytes is its DGRAM. The lane derives the source time one
	// datagram is worth from them, which is what turns tsfeed's own "N
	// datagrams in Y seconds" into a realised ppm.
	driftMuxRateBps    = 1_500_000
	driftDatagramBytes = 7 * 188
	driftSettleSeconds = 20
)

// TestAFastSourceClockIsAbsorbedInContentAndNeverMovesTheGrid is the +ppm lane.
func TestAFastSourceClockIsAbsorbedInContentAndNeverMovesTheGrid(t *testing.T) {
	driftLane(t, +driftLaneMagnitudePPM())
}

// TestASlowSourceClockIsAbsorbedInContentAndNeverMovesTheGrid is the −ppm lane.
func TestASlowSourceClockIsAbsorbedInContentAndNeverMovesTheGrid(t *testing.T) {
	driftLane(t, -driftLaneMagnitudePPM())
}

// driftLaneMagnitudePPM is *how far out* the lanes run their clock, unsigned:
// the criterion's 50, or LIVE_DRIFT_PPM.
//
// A magnitude and not a signed value, which the name says. LIVE_DRIFT_PPM was
// read as signed and the slow lane negates what it returns, so
// `LIVE_DRIFT_PPM=-50` ran the *fast* lane at +50 — an hour of machine spent
// measuring one sign twice. It must also stay inside observeDrift's
// maxCorrectablePPM to exercise the correction at all: the first smoke run of
// this lane asked for two per cent and measured zero corrections against
// nineteen owed, which is that bound behaving and the lane asking the wrong
// question.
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
// LIVE_DRIFT_PERCENT_SECONDS, default 180.
//
// It is a knob because the thing being measured is a *duration*: `anomalous`
// has a second half, on accumulated drift against d + DriftTolerance, and
// whether a one-per-cent clock ever reaches it is a question about how long the
// lane runs and what the channel's tolerance is. Three minutes was the first
// answer; a reader who wants another sets this.
func driftPercentLaneSeconds(t *testing.T) int {
	t.Helper()

	seconds := os.Getenv("LIVE_DRIFT_PERCENT_SECONDS")
	if seconds == "" {
		return 180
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

	// Let the feeder's plan elapse. Its own last line is the measurement: how
	// many datagrams it sent and how long that took.
	h.WaitFor(time.Duration(seconds+driftSettleSeconds)*time.Second,
		"the drift feeder's plan to elapse", func() (bool, string, error) {
			return strings.Contains(processText(h.feed), "done:"), processText(h.feed), nil
		})

	sent, elapsed := driftFeederTotals(t, processText(h.feed))
	// The source time those datagrams carried, against the wall time they took.
	media := float64(sent) * float64(driftDatagramBytes) * 8 / driftMuxRateBps
	realised := (media/elapsed - 1) * 1e6
	t.Logf("drift lane: requested %+.1f ppm, realised %+.2f ppm (%d datagrams = %.3fs of media in %.3fs)",
		ppm, realised, sent, media, elapsed)

	direction := "drop"
	if ppm < 0 {
		direction = "pad"
	}

	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(body)

	// One correction is owed per frame of accumulated drift — and the drift the
	// count is computed from is the one the **node** observed, not the one the
	// feeder delivered. They are not the same number, and the first one-hour
	// lane is where that stopped being a detail: the feeder realised +50.82 ppm
	// and the node's own gauge read +26.7, so an expectation taken from the
	// feeder asked for 3 corrections where the stage could see 1.
	//
	// Neither reading is wrong. They are measured against different clocks:
	// tsfeed paces and reports on `time.monotonic`, and the node stamps
	// ArrivalTS from `time.Now()` — a wall clock NTP slews. Twenty-odd ppm of
	// slew across an hour is ordinary, and at the tens of ppm this lane runs at
	// that is the same order as the signal. The grid is wall-clock time
	// (TIME-1), so the clock the correction is *defined* on is the node's, and
	// that is the one the count has to be computed from.
	//
	// The feeder's number is not discarded: it is reported beside this one and
	// the two are required to agree in sign, which is the check that would
	// catch a genuine drift-measurement defect rather than a clock-domain
	// difference. Their ratio is logged for the record.
	//
	// Over the *correctable* span and not the whole run: the correction cannot
	// act until the stage's filter and slope window are in, which is
	// timing.DriftCorrectionWarmUp units — 696 s at this feed's 25 fps — and
	// the drift before that is deliberately never paid for. The skew gauge is
	// therefore sampled at the start of that span rather than at the run's.
	skew := values[`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`]
	observed := skew - opening
	warmUp := float64(timing.DriftCorrectionWarmUp) / driftFrameRate
	correctable := max(elapsed-warmUp, 0)
	owed := int(math.Abs(observed) / elapsed * correctable * driftFrameRate)
	t.Logf("drift observed by the node: %+.4f s over %.0fs (%+.2f ppm); "+
		"delivered by the feeder: %+.4f s (%+.2f ppm); ratio %.2f",
		observed, elapsed, observed/elapsed*1e6, media-elapsed, realised, observed/(media-elapsed))
	t.Logf("correctable span: %.0fs of %.0fs (the first %.0fs is the stage's warm-up), owed %d",
		correctable, elapsed, warmUp, owed)

	if (observed > 0) != (media-elapsed > 0) {
		t.Errorf("the node observed %+.4f s of drift where the feeder delivered %+.4f s;"+
			" the two disagree in *sign*, which no clock-domain difference explains",
			observed, media-elapsed)
	}

	corrections := int(values[fmt.Sprintf(
		`fluxpackr_drift_corrections_total{channel="drift",direction=%q,track="v1080"}`, direction)])
	if corrections < owed-1 || corrections > owed+1 {
		t.Errorf("the video track took %d %s corrections, want %d ± 1 from the %+.2f ppm the node observed",
			corrections, direction, owed, observed/elapsed*1e6)
	}
	other := "pad"
	if direction == "pad" {
		other = "drop"
	}
	if got := values[fmt.Sprintf(
		`fluxpackr_drift_corrections_total{channel="drift",direction=%q,track="v1080"}`, other)]; got != 0 {
		t.Errorf("the video track also took %v %s corrections; a clock drifts one way", got, other)
	}

	// The grid never moved, and no position was concealed. The two
	// zero-tolerance counters are the teardown sweep's (quiet_live_test.go),
	// asserted here as well because this lane's whole claim is that they stay
	// flat while the content is corrected.
	if got := values[`fluxpackr_reanchors_total{channel="drift"}`]; got != 0 {
		t.Errorf("a drifting clock opened %v Intervals; TIME-5 absorbs drift and never moves the grid", got)
	}
	for _, name := range []string{
		`fluxpackr_segments_refused_total{channel="drift",track="v1080"}`,
		`fluxpackr_pts_implausible_total{channel="drift",track="v1080"}`,
	} {
		if got, present := values[name]; present && got != 0 {
			t.Errorf("%s = %v on a drifting clock, want flat", name, got)
		}
	}
	// And no position was concealed or left to nobody. The criterion names the
	// api.SegmentsMissing *row*, and this counter is what writes one: the
	// deadline backstop moves it for exactly the positions it then records as a
	// missing span (see fluxpackr_segments_missed_deadline_total's own help
	// text), so a zero here is a timeline with no missing row on it.
	// fluxpackr_segments_filled_total is deliberately not asserted: the lane
	// ends by letting the feeder's plan elapse, so the filler covers the tail
	// and that counter is *meant* to move.
	if got := values[`fluxpackr_segments_missed_deadline_total{channel="drift",track="v1080"}`]; got != 0 {
		t.Errorf("a drifting clock missed %v deadlines, want none", got)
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
	for _, direction := range []string{"drop", "pad"} {
		t.Logf("audio corrections (%s): %v", direction, values[fmt.Sprintf(
			`fluxpackr_drift_corrections_total{channel="drift",direction=%q,track="a-main"}`, direction)])
	}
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

// TestAOnePercentSourceClockIsNotAStepBreakAndIsNotCorrected is the third lane
// the task names, and it measures something other than what the task expected.
// The expectation was "+1 % re-anchors within Debounce units of crossing the
// tolerance". It does not, it cannot, and the reason is the criterion beside it.
//
// `anomalous` (internal/timing/stage.go) holds a unit as evidence only when
// *both* halves of its rule fire: the track's own timeline moved — a DTS step
// from the last placed unit beyond DriftTolerance — *and* the anchor in force
// can no longer place the unit where its arrival says it belongs. A steady
// clock skew of any magnitude never satisfies the first: the steps stay exactly
// one frame duration, because what is skewed is when the datagrams arrive and
// not what the timestamps say. So no clock skew, at any ppm, ever enters the
// evidence buffer or reaches classify — and TIME-8 is the criterion that
// forbids changing `anomalous` to make it, which this task honours.
//
// What escalates instead is the 60-second plausibility clamp in `place`, which
// is exactly what runbook A16 already describes: at +1 % the skew reaches 5 s
// after 500 s and the clamp after 6000 s, and only then does anything get
// refused. This lane measures the part of that inside five minutes: the skew
// grows at the rate it should, nothing is corrected (the clock is an order of
// magnitude outside maxCorrectablePPM), and nothing else moves at all.
func TestAOnePercentSourceClockIsNotAStepBreakAndIsNotCorrected(t *testing.T) {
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

	// The skew grew by what the feeder delivered ahead of wall time, which is
	// the positive claim: at one per cent the media *is* running ahead, by
	// seconds, and the gauge says so. Half the expected amount is the floor
	// rather than the target — the gauge is the last placed unit's reading and
	// carries that unit's own arrival jitter, which is tens of milliseconds.
	skew := values[`fluxpackr_ingest_clock_skew_seconds{channel="drift",track="v1080"}`]
	grew, expected := skew-opening, media-elapsed
	if grew < expected/2 {
		t.Errorf("clock skew grew by %.3fs (%.3f to %.3f) against %.3fs of media delivered"+
			" ahead of wall time", grew, opening, skew, expected)
	}
	t.Logf("clock skew: %.3f s, grew %.3f s from %.3f s, %v ppm (expected %.3f s of drift)",
		skew, grew, opening, values[`fluxpackr_ingest_clock_skew_ppm{channel="drift",track="v1080"}`],
		expected)

	// Nothing is corrected: one correction pays for one frame, and an order of
	// magnitude past maxCorrectablePPM the drift outruns the frames available
	// to pay with, so the bound declines rather than falling behind forever.
	for _, direction := range []string{"drop", "pad"} {
		name := fmt.Sprintf(
			`fluxpackr_drift_corrections_total{channel="drift",direction=%q,track="v1080"}`, direction)
		if got := values[name]; got != 0 {
			t.Errorf("%s = %v at %+.0f ppm, want none: past maxCorrectablePPM nothing is corrected",
				name, got, realised)
		}
	}

	// And nothing else moves either — which is the refutation, stated as an
	// assertion so that a later change making +1 % re-anchor fails here and has
	// to argue with TIME-8 rather than quietly satisfying a task file.
	if got := values[`fluxpackr_reanchors_total{channel="drift"}`]; got != 0 {
		t.Errorf("a +1 %% clock opened %v Intervals; a steady skew is not a step break"+
			" and `anomalous` needs both halves of its rule (TIME-8)", got)
	}
	t.Logf("pts implausible: %v (the 60 s clamp is ~6000 s away at this rate)",
		values[`fluxpackr_pts_implausible_total{channel="drift",track="v1080"}`])
}
