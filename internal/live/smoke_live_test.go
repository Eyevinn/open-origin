//go:build live

package live

import (
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

func waitForLive(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	h.WaitFor(30*time.Second, "LIVE channel and declared track metrics", func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		if err != nil {
			return false, text, err
		}
		if !strings.Contains(text, `fluxpackr_channel_state{channel="ladder",state="LIVE"} 1`) {
			return false, text, nil
		}
		for _, track := range tracks {
			if !strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="`+track+`"} 0`) {
				return false, text, nil
			}
		}
		return true, text, nil
	})
}

// waitForPublishedHLSPlaylists polls until every media playlist the multivariant
// playlist declares — the EXT-X-STREAM-INF variants and the EXT-X-MEDIA
// renditions alike — has been observed carrying at least one advertised
// position, and it is the precondition any scenario owes a playlist before it
// starts asserting that a playlist is never empty.
//
// waitForLive is not that precondition and was never meant to be. It reads
// metrics only: channel_state LIVE plus track_missing 0 per declared track. Both
// are true the moment a track's ingest is healthy, which is strictly earlier
// than the moment that track has completed and published its first position —
// completion is a media event with its own phase, which is the same fact
// TestWatermarkTracksCompletedPositions exists to state. So the window between
// "LIVE" and "every playlist has something in it" is real, and on this tree it
// is roughly a third of a second wide for audio.
//
// It was measured. Twelve runs of
// `make live RUN=TestAResolutionChangeKeepsBothProtocolsContinuous` produced two
// failures, both identical and both before any reconfiguration existed: the
// continuity monitor's very first sample, ~0.3 s after waitForLive returned,
// found v1080/v720/v540 already advertising one position each and a-main.m3u8
// answering HTTP 200 with none, and recorded "successful playlist is empty" at
// cycle 1 with only configID 1 open in node.log. The evidence is
// /tmp/fluxpackr-live/TestAResolutionChangeKeepsBothProtocolsContinuous-20260825T172717.075949000Z/
// and …-20260825T172826.926946000Z/. It reproduces on unmodified product code,
// which is what makes it a harness defect: a media playlist that has not yet
// published its first segment, moments after the channel first went LIVE, is not
// the thing that scenario is testing. Its claim is that a playlist never becomes
// empty *across a reconfiguration boundary*, and that claim is only meaningful
// about a playlist that had something to lose.
//
// So the fix is a stronger fact to wait on rather than a weaker assertion: once
// this returns, every declared playlist has published at least once, and any
// later emptiness — at a boundary or anywhere else — is a regression and still
// fails. The observation is sticky per playlist deliberately. A track that
// publishes and then rolls its window is still "has published"; what we must not
// do is require all of them non-empty in one atomic sample, because that is a
// different and unrelated claim about their windows lining up (the one
// TestALiveLadderServesConsistentPlaylists makes) and it would make this
// precondition flakier than the race it removes.
func waitForPublishedHLSPlaylists(t *testing.T, h *Harness) {
	t.Helper()
	masterURI := h.publicBase + "/channels/ladder/hls/index.m3u8"
	published := map[string]bool{}
	h.WaitFor(30*time.Second, "a first advertised position in every declared HLS media playlist", func() (bool, string, error) {
		master, status, err := h.get(h.public, masterURI)
		if err != nil {
			return false, string(master), err
		}
		if status != 200 {
			return false, fmt.Sprintf("master status=%d\n%s", status, master), nil
		}
		playlists, parseErr := declaredHLSMediaPlaylists(mustURL(masterURI), master)
		if parseErr != nil {
			return false, fmt.Sprintf("master parse: %v\n%s", parseErr, master), nil
		}
		ready := true
		observed := make([]string, 0, len(playlists))
		for _, uri := range playlists {
			body, mediaStatus, mediaErr := h.get(h.public, uri)
			if mediaErr != nil {
				return false, string(body), mediaErr
			}
			positions := 0
			if mediaStatus == 200 {
				parsed, err := ParseMediaPlaylist(mustURL(uri), body)
				if err == nil {
					positions = len(parsed)
				}
			}
			if positions > 0 {
				published[uri] = true
			}
			ready = ready && published[uri]
			observed = append(observed, fmt.Sprintf("%s status=%d positions=%d published=%t", uri, mediaStatus, positions, published[uri]))
		}
		return ready, strings.Join(observed, " "), nil
	})
}

func mediaPositions(h *Harness, track string) ([]Position, string, error) {
	target := h.publicBase + "/channels/ladder/hls/" + track + ".m3u8"
	body, status, err := h.get(h.public, target)
	if err != nil {
		return nil, "", err
	}
	if status != 200 {
		return nil, string(body), fmt.Errorf("playlist status %d", status)
	}
	base, _ := url.Parse(target)
	positions, err := ParseMediaPlaylist(base, body)
	return positions, string(body), err
}

func TestALiveLadderServesConsistentPlaylists(t *testing.T) {
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	tracks := []string{"v1080", "v720", "v540", "a-main"}
	positionsByTrack := make(map[string][]Position, len(tracks))
	h.WaitFor(20*time.Second, "one shared position range across every declared track", func() (bool, string, error) {
		var observed []string
		for _, track := range tracks {
			positions, body, err := mediaPositions(h, track)
			if err != nil {
				return false, body, err
			}
			if len(positions) < 2 {
				return false, body, nil
			}
			positionsByTrack[track] = positions
			observed = append(observed, fmt.Sprintf("%s=%d..%d", track, positions[0].Number, positions[len(positions)-1].Number))
		}
		want := positionNumbers(positionsByTrack[tracks[0]])
		for _, track := range tracks[1:] {
			if fmt.Sprint(positionNumbers(positionsByTrack[track])) != fmt.Sprint(want) {
				return false, strings.Join(observed, " "), nil
			}
		}
		return true, strings.Join(observed, " "), nil
	})
	for _, track := range tracks {
		report, err := ProbeAvailability(t.Context(), h.public, positionsByTrack[track])
		if err != nil {
			t.Fatal(err)
		}
		if report.Plain404 != 0 {
			t.Fatalf("%s advertised unmarked 404s: %#v", track, report)
		}
	}
	h.Close()
}

func positionNumbers(positions []Position) []int64 {
	numbers := make([]int64, len(positions))
	for i, position := range positions {
		numbers[i] = position.Number
	}
	return numbers
}

func requireCompleteAvailability(t *testing.T, label string, positions []Position, report AvailabilityReport, err error) {
	t.Helper()
	if err != nil || len(positions) == 0 || len(report.Positions) != len(positions) || report.Plain404 != 0 || len(report.Unexpected) != 0 {
		t.Fatalf("%s availability incomplete: positions=%d rows=%d plain404=%d unexpected=%v err=%v", label, len(positions), len(report.Positions), report.Plain404, report.Unexpected, err)
	}
}

// Fixture claim: noninstant-completion-phase.
// A live feed is required to observe publication moving from one completed
// position to the next; an offline capture cannot express completion phase.
func TestWatermarkTracksCompletedPositions(t *testing.T) {
	h := newHarness(t, "watermark")
	waitForLive(t, h, "v1080", "a-main")
	var before []Position
	h.WaitFor(10*time.Second, "the first completed watermark position", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, "v1080")
		before = positions
		return err == nil && len(positions) > 0, body, err
	})
	metricKey := `fluxpackr_segments_produced_total{channel="ladder",track="v1080"}`
	var baselineProduced float64
	h.WaitFor(10*time.Second, "the first segments_produced_total sample", func() (bool, string, error) {
		metricBody, err := h.metrics()
		if err != nil {
			return false, string(metricBody), err
		}
		var ok bool
		baselineProduced, ok = ParseMetrics(metricBody)[metricKey]
		return ok, string(metricBody), nil
	})
	before, _, err := mediaPositions(h, "v1080")
	if err != nil || len(before) == 0 {
		t.Fatalf("playlist at metric baseline: %v", err)
	}
	lastPublished := before[len(before)-1].Number
	var published Position
	var produced float64
	h.WaitFor(15*time.Second, "segments_produced_total increase and corresponding advertised position", func() (bool, string, error) {
		metrics, err := h.metrics()
		if err != nil {
			return false, string(metrics), err
		}
		produced = ParseMetrics(metrics)[metricKey]
		if produced <= baselineProduced {
			return false, fmt.Sprintf("produced=%v baseline=%v", produced, baselineProduced), nil
		}
		positions, body, err := mediaPositions(h, "v1080")
		if err != nil {
			return false, body, err
		}
		for _, position := range positions {
			if position.Number > lastPublished {
				published = position
				return true, fmt.Sprintf("produced=%v position=%d", produced, position.Number), nil
			}
		}
		return false, fmt.Sprintf("produced=%v but no position above %d\n%s", produced, lastPublished, body), nil
	})
	report, err := ProbeAvailability(t.Context(), h.public, []Position{published})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Positions) != 1 || report.Positions[0].Status != 200 {
		t.Fatalf("newly published position %d was not immediately available: %#v", published.Number, report)
	}
	t.Logf("segments_produced_total increased from %.0f to %.0f; newly advertised position %d was HTTP 200", baselineProduced, produced, published.Number)
	h.Close()
}

func TestReproducesOpenEveryPositionMarkedFinding(t *testing.T) {
	if os.Getenv("LIVE_DIAGNOSE") != "1" {
		t.Skip("known-finding diagnostic runs only through make live-diagnose")
	}
	h := newHarness(t, "watermark")
	waitForLive(t, h, "v1080", "a-main")
	const (
		wanted                      = 120
		configuredFreshnessDeadline = 4 * time.Second
	)
	duration := 5 * time.Minute
	if value := os.Getenv("LIVE_DIAG_DURATION"); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			t.Fatalf("LIVE_DIAG_DURATION: %v", err)
		}
		duration = parsed
	}
	if duration <= 0 {
		t.Fatal("LIVE_DIAG_DURATION must be positive")
	}
	type baselineEvidence struct {
		At        time.Time         `json:"at"`
		Playlist  string            `json:"playlist"`
		Positions []Position        `json:"positions"`
		Metrics   string            `json:"metrics"`
		Health    healthSampleFacts `json:"health"`
	}
	var baseline baselineEvidence
	h.WaitFor(20*time.Second, "published audio baseline with LIVE, freshness, production, and restart metrics", func() (bool, string, error) {
		positions, playlist, err := mediaPositions(h, "a-main")
		if err != nil {
			return false, playlist, err
		}
		metrics, err := h.metrics()
		if err != nil {
			return false, string(metrics), err
		}
		facts := parseHealthSample(string(metrics))
		baseline = baselineEvidence{At: time.Now().UTC(), Playlist: playlist, Positions: positions, Metrics: string(metrics), Health: facts}
		ready := len(positions) > 0 && facts.Live && facts.AudioFreshnessPresent && facts.AudioProducedPresent && facts.RestartCounterPresent
		return ready, fmt.Sprintf("positions=%d health=%+v\nplaylist:\n%s\nmetrics:\n%s", len(positions), facts, playlist, metrics), nil
	})
	deadline := time.Now().Add(duration)
	seen := make(map[int64]bool, wanted)
	report := AvailabilityReport{Unexpected: map[string]int{}}
	type sample struct {
		At        time.Time        `json:"at"`
		Playlist  string           `json:"playlist"`
		Positions []PositionResult `json:"positions"`
		Metrics   string           `json:"metrics"`
	}
	var samples []sample
	for {
		positions, body, err := mediaPositions(h, "a-main")
		if err != nil {
			t.Fatalf("audio playlist while collecting diagnostic: %v\n%s", err, body)
		}
		var fresh []Position
		for _, position := range positions {
			if !seen[position.Number] && len(report.Positions)+len(fresh) < wanted {
				seen[position.Number] = true
				fresh = append(fresh, position)
			}
		}
		measured, probeErr := ProbeAvailability(t.Context(), h.public, positions)
		if probeErr != nil {
			t.Fatal(probeErr)
		}
		if len(fresh) > 0 {
			freshReport, err := ProbeAvailability(t.Context(), h.public, fresh)
			if err != nil {
				t.Fatal(err)
			}
			mergeAvailability(&report, freshReport)
		}
		metrics, metricsErr := h.metrics()
		if metricsErr != nil {
			t.Fatalf("metrics while collecting diagnostic: %v", metricsErr)
		}
		samples = append(samples, sample{At: time.Now().UTC(), Playlist: body, Positions: measured.Positions, Metrics: string(metrics)})
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(min(time.Second, time.Until(deadline)))
	}
	metricSamples := make([]string, len(samples))
	for i := range samples {
		metricSamples[i] = samples[i].Metrics
	}
	healthEvidence := diagnosticHealthEvidence(metricSamples, configuredFreshnessDeadline)
	classification := diagnosticVerdict(report, wanted, healthEvidence)
	numbers := make([]int64, 0, len(seen))
	for number := range seen {
		numbers = append(numbers, number)
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	evidence := map[string]any{"verdict": classification, "configuredDuration": duration.String(), "expectedSignature": "120-of-120 unique audio positions marked EXT-X-GAP", "signature": fmt.Sprintf("gap200=%d gap404=%d plain200=%d plain404=%d", report.Gap200, report.Gap404, report.Plain200, report.Plain404), "baseline": baseline, "availability": report, "rawUniqueRows": report.Positions, "uniquePositions": numbers, "samples": samples, "healthEvidence": healthEvidence, "deadline": deadline.UTC()}
	dir := h.persistReport("known-finding-characterization", evidence)
	if len(report.Positions) == 0 {
		t.Fatalf("diagnostic was inconclusive: collected no audio positions; evidence in %s", dir)
	}
	if classification == diagnosticInconclusive {
		t.Fatalf("diagnostic was inconclusive: health evidence did not prove continuous LIVE, freshness sampling, and production progress; evidence in %s", dir)
	}
	t.Logf("verdict=%s duration=%s samples=%d unique=%d; diagnostic evidence persisted under %s", classification, duration, len(samples), len(report.Positions), dir)
	h.Close()
}

func mergeAvailability(target *AvailabilityReport, measured AvailabilityReport) {
	target.Gap200 += measured.Gap200
	target.Gap404 += measured.Gap404
	target.Plain200 += measured.Plain200
	target.Plain404 += measured.Plain404
	target.Positions = append(target.Positions, measured.Positions...)
	for key, value := range measured.Unexpected {
		target.Unexpected[key] += value
	}
}
