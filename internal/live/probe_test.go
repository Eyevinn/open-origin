package live

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	diagnosticReproduced   = "exact-reproduction-120-of-120-audio-positions-marked-gap"
	diagnosticChanged      = "changed-measured-signature"
	diagnosticInconclusive = "inconclusive-unhealthy"
)

type Position struct {
	Number int64
	URI    string
	Gap    bool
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
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		default:
			reference, err := url.Parse(line)
			if err != nil {
				return nil, fmt.Errorf("playlist URI %q: %w", line, err)
			}
			positions = append(positions, Position{Number: next, URI: base.ResolveReference(reference).String(), Gap: gap})
			next++
			gap = false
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
		result := PositionResult{Position: position, Status: response.StatusCode}
		report.Positions = append(report.Positions, result)
		switch {
		case position.Gap && response.StatusCode == http.StatusOK:
			report.Gap200++
		case position.Gap && response.StatusCode == http.StatusNotFound:
			report.Gap404++
		case !position.Gap && response.StatusCode == http.StatusOK:
			report.Plain200++
		case !position.Gap && response.StatusCode == http.StatusNotFound:
			report.Plain404++
		default:
			report.Unexpected[fmt.Sprintf("gap=%t status=%d", position.Gap, response.StatusCode)]++
		}
	}
	return report, nil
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

func diagnosticVerdict(report AvailabilityReport, wanted int, health diagnosticHealth) string {
	if !health.Healthy {
		return diagnosticInconclusive
	}
	if len(report.Positions) == wanted && report.Gap200+report.Gap404 == wanted {
		return diagnosticReproduced
	}
	return diagnosticChanged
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

func TestDiagnosticVerdictSeparatesChangedEvidenceFromAnUnhealthyRun(t *testing.T) {
	health := diagnosticHealth{Healthy: true}
	reproduced := AvailabilityReport{Gap200: 1, Positions: []PositionResult{{Position: Position{Gap: true}, Status: http.StatusOK}}}
	if got := diagnosticVerdict(reproduced, 1, health); got != diagnosticReproduced {
		t.Fatalf("reproduced verdict = %q", got)
	}
	if got := diagnosticVerdict(AvailabilityReport{}, 1, health); got != diagnosticChanged {
		t.Fatalf("changed verdict = %q", got)
	}
	health.Healthy = false
	if got := diagnosticVerdict(reproduced, 1, health); got != diagnosticInconclusive {
		t.Fatalf("unhealthy verdict = %q", got)
	}
}
