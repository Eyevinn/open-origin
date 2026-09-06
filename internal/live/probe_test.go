package live

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This file is the untagged half of internal/live: playlist parsing, HTTP
// availability probing, Prometheus metric parsing, and the diagnostic health/
// verdict arithmetic, all runnable under ordinary `go test` with no ffmpeg,
// process, or socket. It exists separately from the `//go:build live` files so
// this logic is checked on every `make check` run rather than only when a live
// scenario happens to exercise it.
//
// The two regression cases are historical probe failures, not made-up edge
// cases: TestAGapMarkerAppliesToTheNextURI pins that #EXT-X-GAP applies to the
// *next* URI rather than accumulating, and
// TestACleanPlaylistReportsItsRowsRatherThanThousandsOfDefects pins that a
// position ending "...4.m4s" keeps its digit 4 rather than being mangled by a
// naive `tr -d` cleanup that once turned a clean playlist into thousands of
// false defects. diagnosticHealthEvidence and diagnosticVerdict are the
// evidence gate TestReproducesOpenEveryPositionMarkedFinding depends on in
// smoke_live_test.go: a run is never called healthy on counts alone, and an
// unhealthy run reports inconclusive rather than a false reproduction or a
// false fix.

// The four verdicts TestReproducesOpenEveryPositionMarkedFinding can reach.
//
// The signature they replace was `exact-reproduction-120-of-120-audio-positions
// -marked-gap`, and it could not be met by any correct build. It asked for
// every one of 120 audio positions on a *healthy* feed to be marked
// EXT-X-GAP -- coherent only if audio positions were once routinely absent
// while nothing was wrong, which they are not. The reproducer never
// interrupted anything, so there was nothing to mark, and it measured
// `gap200=0 gap404=0 plain200=120 plain404=0` -- every position serving real
// content -- byte-for-byte identically on two runs two days apart. A stable
// measurement of a healthy channel, reported as a changed signature.
//
// What replaces it is a claim about an interruption rather than about a count:
// **a position the channel could not fill is advertised as EXT-X-GAP, and no
// position it could not fill is advertised without one.** Plain404 -- a
// position offered with no marker that does not serve -- is the defect, and it
// is the exact inverse of what TestNewlyAdvertisedPositionIsImmediatelyAvailable
// asserts on the happy path. Gap404 is the correct handling of a real miss, and
// its absence means the run never produced one, which is a statement about the
// harness and not about the build.
const (
	diagnosticEveryMissMarked = "every-missed-audio-position-marked-gap"
	diagnosticUnmarkedMiss    = "unmarked-missed-audio-position"
	diagnosticNoMissProduced  = "inconclusive-no-missed-position-produced"
	diagnosticInconclusive    = "inconclusive-unhealthy"
)

type Position struct {
	Number int64
	URI    string
	Gap    bool
	// Duration is the EXTINF the URI is listed under — the duration the
	// playlist advertises, which #70's flap lane holds the bytes to.
	Duration time.Duration
	// Init is the EXT-X-MAP in force for the URI, resolved the way the URI is.
	Init string
}

type PositionResult struct {
	Position
	Status int
}

type AvailabilityReport struct {
	Gap200, Gap404, Plain200, Plain404 int
	Unexpected                         map[string]int
	Positions                          []PositionResult
}

func ParseMediaPlaylist(base *url.URL, body []byte) ([]Position, error) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	gap := false
	var duration time.Duration
	init := ""
	sequence := int64(0)
	next := int64(0)
	var positions []Position
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			value := strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
			var err error
			sequence, err = strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("media sequence %q: %w", value, err)
			}
			next = sequence
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			seconds, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return nil, fmt.Errorf("EXTINF %q: %w", value, err)
			}
			duration = time.Duration(math.Round(seconds * float64(time.Second)))
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			_, quoted, found := strings.Cut(line, `URI="`)
			if !found {
				return nil, fmt.Errorf("EXT-X-MAP without a URI: %q", line)
			}
			value, _, _ := strings.Cut(quoted, `"`)
			reference, err := url.Parse(value)
			if err != nil {
				return nil, fmt.Errorf("EXT-X-MAP URI %q: %w", value, err)
			}
			init = base.ResolveReference(reference).String()
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		default:
			reference, err := url.Parse(line)
			if err != nil {
				return nil, fmt.Errorf("playlist URI %q: %w", line, err)
			}
			positions = append(positions, Position{
				Number: next, URI: base.ResolveReference(reference).String(), Gap: gap, Duration: duration, Init: init,
			})
			next++
			gap = false
			duration = 0
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return positions, nil
}

func ProbeAvailability(ctx context.Context, client *http.Client, positions []Position) (AvailabilityReport, error) {
	report := AvailabilityReport{Unexpected: map[string]int{}}
	for _, position := range positions {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, position.URI, nil)
		if err != nil {
			return report, err
		}
		response, err := client.Do(req)
		if err != nil {
			return report, fmt.Errorf("fetching %s: %w", position.URI, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		classifyProbe(&report, position, response.StatusCode)
	}
	return report, nil
}

func classifyProbe(report *AvailabilityReport, position Position, status int) {
	report.Positions = append(report.Positions, PositionResult{Position: position, Status: status})
	switch {
	case position.Gap && status == http.StatusOK:
		report.Gap200++
	case position.Gap && status == http.StatusNotFound:
		report.Gap404++
	case !position.Gap && status == http.StatusOK:
		report.Plain200++
	case !position.Gap && status == http.StatusNotFound:
		report.Plain404++
	default:
		report.Unexpected[fmt.Sprintf("gap=%t status=%d", position.Gap, status)]++
	}
}

// probeToleratingHangs is ProbeAvailability for a run that deliberately breaks
// the feed it is probing, where a fetch that never answers is a measurement
// rather than a reason to stop.
//
// It exists because of what the first interrupted run measured. The origin
// streams a segment as it grows and writes no Content-Length, so the response
// headers do not reach the client until the first chunk does (origin.go's
// serveMedia and stream, and OUT-3/OUT-7 behind them). Cut the leg and the
// position at the live edge is open with nothing in it: the fetch holds until
// the writer abandons the segment at its deadline, which is longer than this
// harness's two-second client timeout. ProbeAvailability turns that into an
// error and the run aborts three seconds after the cut, having measured
// nothing.
//
// A no-response is recorded under Unexpected with Status 0 and is deliberately
// *not* folded into the marked/unmarked verdict. An unmarked position that has
// not answered yet is a position the packager still expects to fill -- it has
// not missed its deadline -- so calling it an unmarked miss would invent a
// finding out of the harness's own impatience.
func probeToleratingHangs(ctx context.Context, client *http.Client, positions []Position) AvailabilityReport {
	report := AvailabilityReport{Unexpected: map[string]int{}}
	for _, position := range positions {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, position.URI, nil)
		if err != nil {
			report.Unexpected[fmt.Sprintf("gap=%t status=unrequestable", position.Gap)]++
			continue
		}
		response, err := client.Do(req)
		if err != nil {
			report.Positions = append(report.Positions, PositionResult{Position: position, Status: 0})
			report.Unexpected[fmt.Sprintf("gap=%t status=no-response", position.Gap)]++
			continue
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		classifyProbe(&report, position, response.StatusCode)
	}
	return report
}

func ParseMetrics(body []byte) map[string]float64 {
	values := map[string]float64{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if value, err := strconv.ParseFloat(fields[1], 64); err == nil {
			values[fields[0]] = value
		}
	}
	return values
}

type healthSampleFacts struct {
	Live                   bool    `json:"live"`
	AudioFreshness         float64 `json:"audioFreshnessSeconds"`
	AudioFreshnessPresent  bool    `json:"audioFreshnessPresent"`
	AudioProduced          float64 `json:"audioProducedTotal"`
	AudioProducedPresent   bool    `json:"audioProducedPresent"`
	DeadlineCounter        float64 `json:"deadlineCounter"`
	DeadlineCounterPresent bool    `json:"deadlineCounterPresent"`
	RestartCounter         float64 `json:"restartCounter"`
	RestartCounterPresent  bool    `json:"restartCounterPresent"`
	Degraded               bool    `json:"degraded"`
}

type diagnosticHealth struct {
	Healthy                      bool                `json:"healthy"`
	ConfiguredDeadlineSeconds    float64             `json:"configuredDeadlineSeconds"`
	MaximumAudioFreshnessSeconds float64             `json:"maximumAudioFreshnessSeconds"`
	FreshnessWithinDeadline      bool                `json:"freshnessWithinDeadline"`
	AudioProducedStart           float64             `json:"audioProducedStart"`
	AudioProducedEnd             float64             `json:"audioProducedEnd"`
	AudioProductionAdvanced      bool                `json:"audioProductionAdvanced"`
	DeadlineCounterStart         float64             `json:"deadlineCounterStart"`
	DeadlineCounterEnd           float64             `json:"deadlineCounterEnd"`
	DeadlineSeriesObserved       bool                `json:"deadlineSeriesObserved"`
	RestartCounterStart          float64             `json:"restartCounterStart"`
	RestartCounterEnd            float64             `json:"restartCounterEnd"`
	RestartSeriesObserved        bool                `json:"restartSeriesObserved"`
	Restarted                    bool                `json:"restarted"`
	DegradedSamples              int                 `json:"degradedSamples"`
	RawSamples                   []healthSampleFacts `json:"rawSamples"`
}

func parseHealthSample(sample string) healthSampleFacts {
	const (
		liveKey       = `fluxpackr_channel_state{channel="ladder",state="LIVE"}`
		degradedKey   = `fluxpackr_channel_state{channel="ladder",state="DEGRADED"}`
		freshnessKey  = `fluxpackr_segment_freshness_seconds{channel="ladder",track="a-main"}`
		productionKey = `fluxpackr_segments_produced_total{channel="ladder",track="a-main"}`
		deadlineKey   = `fluxpackr_segments_missed_deadline_total{channel="ladder",track="a-main"}`
		restartKey    = `fluxpackr_channel_restarts_total{channel="ladder"}`
	)
	metrics := ParseMetrics([]byte(sample))
	facts := healthSampleFacts{Live: metrics[liveKey] == 1, Degraded: metrics[degradedKey] == 1}
	facts.AudioFreshness, facts.AudioFreshnessPresent = metrics[freshnessKey]
	facts.AudioProduced, facts.AudioProducedPresent = metrics[productionKey]
	facts.DeadlineCounter, facts.DeadlineCounterPresent = metrics[deadlineKey]
	facts.RestartCounter, facts.RestartCounterPresent = metrics[restartKey]
	return facts
}

func diagnosticHealthEvidence(samples []string, configuredDeadline time.Duration) diagnosticHealth {
	evidence := diagnosticHealth{ConfiguredDeadlineSeconds: configuredDeadline.Seconds()}
	allLive, allFreshness, allProduction, allRestarts := len(samples) > 1, len(samples) > 1, len(samples) > 1, len(samples) > 1
	for i, sample := range samples {
		facts := parseHealthSample(sample)
		evidence.RawSamples = append(evidence.RawSamples, facts)
		allLive = allLive && facts.Live
		allFreshness = allFreshness && facts.AudioFreshnessPresent
		allProduction = allProduction && facts.AudioProducedPresent
		allRestarts = allRestarts && facts.RestartCounterPresent
		if facts.AudioFreshnessPresent && facts.AudioFreshness > evidence.MaximumAudioFreshnessSeconds {
			evidence.MaximumAudioFreshnessSeconds = facts.AudioFreshness
		}
		if facts.Degraded {
			evidence.DegradedSamples++
		}
		if i == 0 {
			evidence.AudioProducedStart = facts.AudioProduced
			evidence.DeadlineCounterStart = facts.DeadlineCounter
			evidence.RestartCounterStart = facts.RestartCounter
		}
		evidence.AudioProducedEnd = facts.AudioProduced
		evidence.DeadlineCounterEnd = facts.DeadlineCounter
		evidence.RestartCounterEnd = facts.RestartCounter
		evidence.DeadlineSeriesObserved = evidence.DeadlineSeriesObserved || facts.DeadlineCounterPresent
		evidence.RestartSeriesObserved = evidence.RestartSeriesObserved || facts.RestartCounterPresent
	}
	evidence.AudioProductionAdvanced = evidence.AudioProducedEnd > evidence.AudioProducedStart
	evidence.FreshnessWithinDeadline = allFreshness && evidence.MaximumAudioFreshnessSeconds <= evidence.ConfiguredDeadlineSeconds
	evidence.Restarted = evidence.RestartCounterEnd != evidence.RestartCounterStart
	evidence.Healthy = allLive && allProduction && evidence.AudioProductionAdvanced && evidence.FreshnessWithinDeadline &&
		allRestarts && !evidence.Restarted && evidence.DegradedSamples == 0
	return evidence
}

// diagnosticVerdict reads the availability counts in the order of what each one
// would mean. Health comes first because an unhealthy run's counts are not
// evidence about marking: a channel that restarted mid-run produced its missed
// positions for a reason the interruption cannot be credited with.
func diagnosticVerdict(report AvailabilityReport, health diagnosticHealth) string {
	if !health.Healthy {
		return diagnosticInconclusive
	}
	if report.Plain404 > 0 {
		return diagnosticUnmarkedMiss
	}
	if report.Gap404 == 0 {
		return diagnosticNoMissProduced
	}
	return diagnosticEveryMissMarked
}

func TestAGapMarkerAppliesToTheNextURI(t *testing.T) {
	base, _ := url.Parse("http://example.test/live/media.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:40\n#EXT-X-GAP\nseg-4.m4s\nseg-5.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || !positions[0].Gap || positions[1].Gap {
		t.Fatalf("gap did not apply to exactly the next URI: %#v", positions)
	}
	if positions[0].URI != "http://example.test/live/seg-4.m4s" {
		t.Fatalf("URI lost data while resolving: %s", positions[0].URI)
	}
	if positions[0].Number != 40 {
		t.Fatalf("segment number = %d, want 40", positions[0].Number)
	}
}

// TestAPositionCarriesItsEXTINFAndItsInit: #70's flap lane holds a segment's
// bytes to the duration its playlist advertises, so a position has to carry the
// EXTINF its URI is listed under and the EXT-X-MAP in force for it — resolved
// the way the URI is, since the playlist writes both relative to itself.
func TestAPositionCarriesItsEXTINFAndItsInit(t *testing.T) {
	base, _ := url.Parse("http://example.test/channels/ladder/hls/v720.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:40\n"+
		"#EXT-X-MAP:URI=\"../7/v720/init-1.mp4\"\n#EXTINF:2.000,\n../7/v720/40.m4s\n#EXTINF:0.240,\n../7/v720/41.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || positions[0].Duration != 2*time.Second || positions[1].Duration != 240*time.Millisecond {
		t.Fatalf("EXTINF did not reach the positions: %#v", positions)
	}
	if want := "http://example.test/channels/ladder/7/v720/init-1.mp4"; positions[0].Init != want || positions[1].Init != want {
		t.Fatalf("EXT-X-MAP did not reach the positions: %#v", positions)
	}
}

func TestACleanPlaylistReportsItsRowsRatherThanThousandsOfDefects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/media.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:4\n4.m4s\n14.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), server.Client(), positions)
	if err != nil {
		t.Fatal(err)
	}
	if report.Plain200 != 2 || report.Plain404 != 0 || len(report.Positions) != 2 {
		t.Fatalf("unexpected report: %#v", report)
	}
}

func TestMetricsKeepLabelsAsPartOfTheEvidenceKey(t *testing.T) {
	got := ParseMetrics([]byte("# HELP x x\nfluxpackr_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\n"))
	if got[`fluxpackr_channel_state{channel="ladder",state="LIVE"}`] != 1 {
		t.Fatalf("metrics = %#v", got)
	}
}

func TestDiagnosticHealthRequiresContinuousLiveEvidenceAndProductionProgress(t *testing.T) {
	samples := []string{
		"fluxpackr_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nfluxpackr_channel_state{channel=\"ladder\",state=\"DEGRADED\"} 0\nfluxpackr_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 0.2\nfluxpackr_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 10\nfluxpackr_channel_restarts_total{channel=\"ladder\"} 0\n",
		"fluxpackr_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nfluxpackr_channel_state{channel=\"ladder\",state=\"DEGRADED\"} 0\nfluxpackr_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 0.4\nfluxpackr_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 11\nfluxpackr_channel_restarts_total{channel=\"ladder\"} 0\n",
	}
	health := diagnosticHealthEvidence(samples, 4*time.Second)
	if !health.Healthy || health.AudioProducedEnd-health.AudioProducedStart != 1 || health.MaximumAudioFreshnessSeconds != 0.4 {
		t.Fatalf("health evidence = %#v", health)
	}
	if health.DeadlineSeriesObserved || health.DeadlineCounterStart != 0 || health.DeadlineCounterEnd != 0 {
		t.Fatalf("absent deadline series did not produce explicit zero endpoints: %#v", health)
	}

	samples[1] = strings.Replace(samples[1], `state="LIVE"} 1`, `state="LIVE"} 0`, 1)
	if diagnosticHealthEvidence(samples, 4*time.Second).Healthy {
		t.Fatal("health accepted a non-LIVE sample")
	}
}

func TestHealthSampleParserRecordsDeadlineRestartAndDegradationFacts(t *testing.T) {
	facts := parseHealthSample("fluxpackr_channel_state{channel=\"ladder\",state=\"LIVE\"} 0\nfluxpackr_channel_state{channel=\"ladder\",state=\"DEGRADED\"} 1\nfluxpackr_segments_missed_deadline_total{channel=\"ladder\",track=\"a-main\"} 3\nfluxpackr_channel_restarts_total{channel=\"ladder\"} 2\n")
	if facts.Live || !facts.Degraded || !facts.DeadlineCounterPresent || facts.DeadlineCounter != 3 || !facts.RestartCounterPresent || facts.RestartCounter != 2 {
		t.Fatalf("parsed health facts = %#v", facts)
	}
}

func TestDiagnosticHealthRejectsFreshnessPastConfiguredDeadlineAndRestarts(t *testing.T) {
	samples := []string{
		"fluxpackr_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nfluxpackr_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 1\nfluxpackr_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 10\nfluxpackr_channel_restarts_total{channel=\"ladder\"} 0\n",
		"fluxpackr_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nfluxpackr_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 5\nfluxpackr_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 11\nfluxpackr_channel_restarts_total{channel=\"ladder\"} 1\n",
	}
	health := diagnosticHealthEvidence(samples, 4*time.Second)
	if health.Healthy || health.FreshnessWithinDeadline || !health.Restarted {
		t.Fatalf("health evidence = %#v", health)
	}
}

// The hang this pins is the origin's documented live-edge behaviour, not a
// contrivance: serveMedia writes no Content-Length and the headers do not reach
// the client until the first chunk does, so a position that is open with
// nothing in it holds the connection. The first interrupted run of
// TestReproducesOpenEveryPositionMarkedFinding aborted three seconds after the
// cut for exactly this reason, having measured nothing.
func TestProbeToleratingHangsRecordsANonAnsweringPositionInsteadOfAbandoningTheRun(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/hangs.m4s") {
			<-release
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	// Order matters and is easy to get wrong: httptest.Server.Close waits for
	// its outstanding handlers, so the handler has to be let go before the
	// server is closed, which means this defer has to be registered after it.
	defer server.Close()
	defer close(release)
	base, _ := url.Parse(server.URL + "/media.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:4\nhangs.m4s\nanswers.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 250 * time.Millisecond}
	report := probeToleratingHangs(t.Context(), client, positions)
	if report.Plain200 != 1 {
		t.Fatalf("the answering position was not counted: %#v", report)
	}
	if report.Plain404 != 0 {
		t.Fatalf("a position that never answered was counted as an unmarked miss, which is a finding it does not support: %#v", report)
	}
	if report.Unexpected["gap=false status=no-response"] != 1 {
		t.Fatalf("the hang was not recorded: %#v", report.Unexpected)
	}
	if len(report.Positions) != 2 || report.Positions[0].Status != 0 {
		t.Fatalf("the hung position must still appear in the rows, with no status: %#v", report.Positions)
	}
}

func TestDiagnosticVerdictSeparatesAnUnmarkedMissFromAnUninterruptedRun(t *testing.T) {
	health := diagnosticHealth{Healthy: true}
	// An interruption happened and every position it cost was marked. This is
	// the outcome a correct build produces, and the old signature had no way to
	// say it.
	clean := AvailabilityReport{Gap404: 6, Plain200: 40}
	if got := diagnosticVerdict(clean, health); got != diagnosticEveryMissMarked {
		t.Fatalf("clean verdict = %q", got)
	}
	// One position offered with no marker that does not serve. One is enough:
	// this is a player fetching a segment the playlist promised.
	if got := diagnosticVerdict(AvailabilityReport{Gap404: 6, Plain200: 40, Plain404: 1}, health); got != diagnosticUnmarkedMiss {
		t.Fatalf("unmarked-miss verdict = %q", got)
	}
	// The shape the old reproducer measured for two runs running: a healthy
	// feed, nothing missed, nothing to mark. It is not a finding about marking
	// and must not be reported as one.
	if got := diagnosticVerdict(AvailabilityReport{Plain200: 120}, health); got != diagnosticNoMissProduced {
		t.Fatalf("uninterrupted verdict = %q", got)
	}
	health.Healthy = false
	if got := diagnosticVerdict(clean, health); got != diagnosticInconclusive {
		t.Fatalf("unhealthy verdict = %q", got)
	}
}
