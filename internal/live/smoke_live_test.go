//go:build live

package live

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strings"
	"testing"
	"time"
)

// This file is the harness's first proof and the open-finding diagnostic:
// TestALiveLadderServesConsistentPlaylists is the ladder smoke scenario —
// three legs reach LIVE, every declared track appears, media sequences agree,
// and every unmarked advertised position returns 200 — that proves the
// harness in internal/live/harness_live_test.go can replace manual sleeps and
// ad hoc shell probes. TestWatermarkTracksCompletedPositions owns the
// noninstant-completion-phase fixture claim: it samples the media playlist
// while segments are in progress and requires completion evidence rather than
// the grid's predicted edge, because waitForLive's own readiness signal (LIVE
// plus track_missing 0) is measurably earlier than a track's first published
// position — see waitForPublishedHLSPlaylists below for the harness defect
// that gap caused before it was named. TestReproducesOpenEveryPositionMarked
// Finding runs the five-minute healthy scenario and requires either the named
// 120-of-120 signature or a raw, evidenced changed-signature verdict; it never
// prints a bare "not reproduced" success, and it runs only through
// `make live-diagnose`, never under default `make live`.

// waitForLiveBound is how long waitForLive waits for LIVE. The programme lane
// places its fixture's boundary from it (programme_live_test.go).
const waitForLiveBound = 30 * time.Second

func waitForLive(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	h.WaitFor(waitForLiveBound, "LIVE channel and declared track metrics", func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		if err != nil {
			return false, text, err
		}
		if !strings.Contains(text, `open_origin_channel_state{channel="ladder",state="LIVE"} 1`) {
			return false, text, nil
		}
		for _, track := range tracks {
			if !strings.Contains(text, `open_origin_track_missing{channel="ladder",track="`+track+`"} 0`) {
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
// /tmp/open-origin-live/TestAResolutionChangeKeepsBothProtocolsContinuous-20260825T172717.075949000Z/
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

// waitForCompletedSegments polls until every named track has completed a
// segment, and it is the precondition any scenario owes the freshness gauges
// before it starts reading them.
//
// It is the third of these siblings and the narrowest, because the gap it
// closes is one neither of the other two spans. waitForLive reads metrics —
// LIVE plus track_missing 0 — and neither implies a completed segment.
// waitForPublishedHLSPlaylists is stronger and still not this: a first
// *advertised* position is not a first *completed* one, which is the same fact
// TestKillingTheAudioStreamAloneFillsAudioAndLeavesThePictureLive already had
// to write down for segments_produced_total. segment_freshness_seconds is
// documented absent until the track's first segment
// (internal/monitor/collectors.go), and observeAcrossSpan fatals on the first
// poll that cannot read it — so a scenario that cuts its input inside that
// window proceeds from a state satisfying its gates and not its first
// assertion.
//
// It was measured. Twelve parallel runs of TestAMinuteOfFillerIsContinuous on
// an eleven-core machine produced two failures with one signature: the channel
// reached LIVE, both playlists advertised, the legs were cut inside the same
// second, and the span's first poll found no freshness series for the audio
// track. The metrics dump names v720 twice — segments_produced_total 2,
// segments_filled_total 2 — and a-main not at all, so audio had never completed
// a segment. The node log of 2026-09-04T17:55:00Z is one of the two: LIVE at
// 01.676 and the media stopping at 02.000, with the grid's first boundary after
// the Configuration opened falling between them.
//
// The series is per track and sticky: once a track has completed a segment it
// has a freshness reading for the life of the process. That is why this is a
// scenario's own gate rather than a clause added to waitForLive — on every
// caller but the first this would wait for something already true, and on
// waitForLive's forty-odd callers it would erase the very gap
// TestWatermarkTracksCompletedPositions exists to state.
func waitForCompletedSegments(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	h.WaitFor(30*time.Second, "a first completed segment on every named track", func() (bool, string, error) {
		body, err := h.metrics()
		if err != nil {
			return false, string(body), err
		}
		values := ParseMetrics(body)
		ready := true
		observed := make([]string, 0, len(tracks))
		for _, track := range tracks {
			freshness, present := values[`open_origin_segment_freshness_seconds{channel="ladder",track="`+track+`"}`]
			ready = ready && present
			observed = append(observed, fmt.Sprintf("%s present=%t freshness=%.3f", track, present, freshness))
		}
		return ready, strings.Join(observed, " "), nil
	})
}

// waitForMeasuredAverageBandwidth waits until every variant in the multivariant
// playlist declares AVERAGE-BANDWIDTH, which is the packager saying every
// rendition in that variant now has a measured average
// (`internal/timeline/bitrate.go`).
//
// It is waitForPublishedHLSPlaylists' sibling and it is here for the same
// reason: a stronger fact to wait on rather than a weaker assertion. The race it
// removes was measured rather than guessed, and it had been read as a product
// finding for two months.
//
// `mediastreamvalidator` reads the multivariant playlist **once, at the start**,
// and the composed macOS lane started it 0.6 s after `configuration.opened` —
// validator start 14:54:30 against 14:54:29.845 in the 20260827T145427 report.
// At that instant no rendition has a measured average, so no variant carries the
// attribute, `ladder.json` records `playlistMeanBitrate: null` on all four
// variants, and `hlsreport` raises "You MUST include the AVERAGE-BANDWIDTH
// attribute" for the whole run. **A longer run does not help**, because nothing
// re-reads that playlist: the 7200 s soak of 2026-08-26 held one first-second
// capture for two hours and was recorded as evidence that the absence was *not*
// a short-window artifact. It was the same capture.
//
// Measured against a hand-started ladder: absent at t+1 s and t+2 s, present on
// every variant from t+3 s. All-or-nothing, not one rendition lagging.
//
// A build that genuinely never emitted the attribute would time out here and
// fail the step by name, which is the outcome the old arrangement could not
// distinguish from this one.
func waitForMeasuredAverageBandwidth(t *testing.T, h *Harness) {
	t.Helper()
	masterURI := h.publicBase + "/channels/ladder/hls/index.m3u8"
	h.WaitFor(30*time.Second, "AVERAGE-BANDWIDTH on every variant of the multivariant playlist", func() (bool, string, error) {
		master, status, err := h.get(h.public, masterURI)
		if err != nil {
			return false, string(master), err
		}
		if status != 200 {
			return false, fmt.Sprintf("master status=%d\n%s", status, master), nil
		}
		variants, withAverage := 0, 0
		for _, line := range strings.Split(string(master), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), "#EXT-X-STREAM-INF") {
				continue
			}
			variants++
			if strings.Contains(line, "AVERAGE-BANDWIDTH=") {
				withAverage++
			}
		}
		return variants > 0 && withAverage == variants,
			fmt.Sprintf("variants=%d withAverage=%d\n%s", variants, withAverage, master), nil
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
	t.Parallel()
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
	assertThePreviewIsTheSmallestRendition(t, h)
	h.Close()
}

// assertThePreviewIsTheSmallestRendition is ADR-0010's O8 seen from outside
// (dev-487): /preview.jpg shows the declared video track with the smallest picture,
// which on this ladder is v540, declared last. The size it must have is read off
// the multivariant playlist's RESOLUTION, which is the Configuration's own
// reading of the same parameter sets, so the assertion holds whatever sizes the
// feed is started with — and it refuses to pass when v540 is no smaller than
// v1080, the one ladder on which "the smallest" and "the first declared" cannot
// be told apart.
func assertThePreviewIsTheSmallestRendition(t *testing.T, h *Harness) {
	t.Helper()
	master, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
	if err != nil || status != 200 {
		t.Fatalf("reading the multivariant playlist: status=%d err=%v", status, err)
	}
	sizes := map[string]string{}
	lines := strings.Split(string(master), "\n")
	for i, line := range lines[:len(lines)-1] {
		if found := resolutionAttribute.FindStringSubmatch(line); found != nil && strings.HasPrefix(line, "#EXT-X-STREAM-INF") {
			sizes[strings.TrimSuffix(path.Base(strings.TrimSpace(lines[i+1])), ".m3u8")] = found[1]
		}
	}
	want := sizes["v540"]
	if want == "" || want == sizes["v1080"] {
		t.Fatalf("v540 advertises %q and v1080 %q; this lane needs v540 the smaller to tell the smallest rendition from the first declared:\n%s",
			want, sizes["v1080"], master)
	}
	var got string
	h.WaitFor(20*time.Second, "a /preview.jpg picture of the ladder", func() (bool, string, error) {
		body, status, err := h.get(h.control, h.controlBase+"/preview.jpg?channel=ladder")
		if err != nil {
			return false, string(body), err
		}
		if status != 200 {
			return false, fmt.Sprintf("status=%d %s", status, body), nil
		}
		picture, err := jpeg.DecodeConfig(bytes.NewReader(body))
		if err != nil {
			return false, "", err
		}
		got = fmt.Sprintf("%dx%d", picture.Width, picture.Height)
		return true, got, nil
	})
	if got != want {
		t.Errorf("/preview.jpg is %s; the smallest rendition, v540, is %s (renditions: %v)", got, want, sizes)
	}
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
	t.Parallel()
	h := newHarness(t, "watermark")
	waitForLive(t, h, "v1080", "a-main")
	var before []Position
	h.WaitFor(10*time.Second, "the first completed watermark position", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, "v1080")
		before = positions
		return err == nil && len(positions) > 0, body, err
	})
	metricKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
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

// TestReproducesOpenEveryPositionMarkedFinding measures whether an audio
// position the channel could not fill is advertised as EXT-X-GAP, and whether
// any position it could not fill is advertised without one.
//
// **It used to measure neither.** It built the single-input `watermark`
// template, never interrupted anything -- no stopRelay, no stopFeed, no signal
// anywhere in it -- sampled `a-main` for five minutes on a healthy feed, and
// expected 120-of-120 unique audio positions marked EXT-X-GAP. It measured
// `gap200=0 gap404=0 plain200=120 plain404=0`, every position serving real
// content, byte-for-byte identically on two runs two days apart. There was
// nothing to mark, so no correct build could meet that signature; the expected
// one is only coherent if audio positions were once routinely absent on a
// healthy channel, and that sparsity is gone. The stability of the measurement
// was the tell: a defect that reproduces to the byte is usually not the
// product's.
//
// Underneath it was a harness bound rather than a test oversight. `a-main`
// rides the `hi` leg on both templates, and until cutLeg the only interruptible
// leg was `lo` -- so the audio path could not be interrupted at all, whichever
// template was chosen. The `watermark` template made it worse by having no
// second leg: its one input carries everything, so interrupting it stops the
// channel rather than one of its tracks.
//
// So this now builds `ladder` and cuts `hi`. `mid` and `lo` keep producing
// v720 and v540 throughout, which is what makes the outage observable as
// missed *audio* positions on a channel that is otherwise alive, rather than
// as a channel that stopped. v1080 rides `hi` too and goes missing with the
// audio; that is a side effect of where the tracks sit and not part of the
// claim.
//
// Counter-evidence worth keeping attached, because the fix here must not read
// as a product fix: the same finding was cross-checked by hand against
// genuinely-missed positions on 2026-08-27, cutting the `lo` leg of
// examples/abr-ladder.cue for 72s against a 60s window, and produced 30 of 30
// EXT-X-GAP markers on v540 with zero unmarked and no spurious
// EXT-X-DISCONTINUITY. **This was a test defect. The packager was marking gaps
// correctly the whole time.**
func TestReproducesOpenEveryPositionMarkedFinding(t *testing.T) {
	t.Parallel()
	if os.Getenv("LIVE_DIAGNOSE") != "1" {
		t.Skip("known-finding diagnostic runs only through make live-diagnose")
	}
	// The leg `a-main` rides on test/live/ladder.cue.tmpl, beside v1080.
	const audioLeg = "hi"
	// test/live/ladder.cue.tmpl's own window. The recovery phase has to outlast
	// it or the outage's positions never age out where anything can see them.
	const channelWindow = 20 * time.Second
	const configuredFreshnessDeadline = 4 * time.Second

	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	total := 3 * time.Minute
	if value := os.Getenv("LIVE_DIAG_DURATION"); value != "" {
		parsed, err := time.ParseDuration(value)
		if err != nil {
			t.Fatalf("LIVE_DIAG_DURATION: %v", err)
		}
		total = parsed
	}
	if total <= 0 {
		t.Fatal("LIVE_DIAG_DURATION must be positive")
	}
	// Four phases out of one budget. `settle` exists because freshness for a
	// track that has just come back is legitimately stale for a few seconds,
	// and grading those samples against the 4s deadline would report the
	// harness's own outage as an unhealthy channel.
	warmup := min(30*time.Second, total/4)
	outage := min(12*time.Second, total/4)
	settle := min(10*time.Second, total/6)
	recovery := total - warmup - outage - settle
	if recovery < channelWindow {
		t.Fatalf("LIVE_DIAG_DURATION=%s leaves %s after the outage and its settle, and the channel's window is %s: "+
			"the outage's positions would never be seen ageing out. Give it at least %s.",
			total, recovery, channelWindow, warmup+outage+settle+channelWindow)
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

	// Phase boundaries as absolute instants, so one loop can own the sampling
	// and the phase transitions cannot drift apart from it.
	start := time.Now()
	cutAt := start.Add(warmup)
	restoreAt := cutAt.Add(outage)
	gradeAgainAt := restoreAt.Add(settle)
	deadline := gradeAgainAt.Add(recovery)

	seen := make(map[int64]bool)
	report := AvailabilityReport{Unexpected: map[string]int{}}
	type sample struct {
		At        time.Time        `json:"at"`
		Phase     string           `json:"phase"`
		Playlist  string           `json:"playlist"`
		Positions []PositionResult `json:"positions"`
		Metrics   string           `json:"metrics"`
	}
	var samples []sample
	cut, restored := false, false
	for {
		now := time.Now()
		if !cut && !now.Before(cutAt) {
			h.cutLeg(audioLeg)
			cut = true
			t.Logf("cut the %q leg at %s, %s into the run", audioLeg, now.UTC().Format(time.RFC3339Nano), now.Sub(start).Round(time.Second))
		}
		if cut && !restored && !now.Before(restoreAt) {
			h.restoreLeg(audioLeg)
			restored = true
			t.Logf("restored the %q leg at %s, after %s down", audioLeg, now.UTC().Format(time.RFC3339Nano), now.Sub(cutAt).Round(time.Second))
		}
		phase := "warmup"
		switch {
		case !cut:
			phase = "warmup"
		case !restored:
			phase = "outage"
		case now.Before(gradeAgainAt):
			phase = "settle"
		default:
			phase = "recovery"
		}

		positions, body, err := mediaPositions(h, "a-main")
		if err != nil {
			t.Fatalf("audio playlist while collecting diagnostic: %v\n%s", err, body)
		}
		var fresh []Position
		for _, position := range positions {
			if !seen[position.Number] {
				seen[position.Number] = true
				fresh = append(fresh, position)
			}
		}
		measured := probeToleratingHangs(t.Context(), h.public, positions)
		if len(fresh) > 0 {
			freshReport := probeToleratingHangs(t.Context(), h.public, fresh)
			confirmUnmarkedMisses(t, h, &freshReport)
			mergeAvailability(&report, freshReport)
		}
		metrics, metricsErr := h.metrics()
		if metricsErr != nil {
			t.Fatalf("metrics while collecting diagnostic: %v", metricsErr)
		}
		samples = append(samples, sample{At: time.Now().UTC(), Phase: phase, Playlist: body, Positions: measured.Positions, Metrics: string(metrics)})
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(min(time.Second, time.Until(deadline)))
	}

	// The health gate reads the phases the channel was supposed to be healthy
	// in. Grading the outage would fail every run by construction -- a track
	// whose leg is cut is exactly a stale, degraded track, and that is the
	// harness doing what it was asked. The restart series still spans the whole
	// run, because a channel that restarted during the outage produced its
	// missed positions for a reason the cut cannot be credited with.
	var gradedMetrics []string
	for i := range samples {
		if samples[i].Phase == "warmup" || samples[i].Phase == "recovery" {
			gradedMetrics = append(gradedMetrics, samples[i].Metrics)
		}
	}
	healthEvidence := diagnosticHealthEvidence(gradedMetrics, configuredFreshnessDeadline)
	classification := diagnosticVerdict(report, healthEvidence)
	numbers := make([]int64, 0, len(seen))
	for number := range seen {
		numbers = append(numbers, number)
	}
	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	evidence := map[string]any{
		"verdict":            classification,
		"configuredDuration": total.String(),
		"phases":             map[string]string{"warmup": warmup.String(), "outage": outage.String(), "settle": settle.String(), "recovery": recovery.String()},
		"interruptedLeg":     audioLeg,
		"expectedSignature":  "every audio position missed during the outage advertised EXT-X-GAP, and no missed position advertised without one (plain404=0, gap404>0)",
		"signature":          fmt.Sprintf("gap200=%d gap404=%d plain200=%d plain404=%d unexpected=%v", report.Gap200, report.Gap404, report.Plain200, report.Plain404, report.Unexpected),
		"baseline":           baseline,
		"availability":       report,
		"rawUniqueRows":      report.Positions,
		"uniquePositions":    numbers,
		"samples":            samples,
		"healthEvidence":     healthEvidence,
		"gradedSamples":      len(gradedMetrics),
		"deadline":           deadline.UTC(),
	}
	dir := h.persistReport("known-finding-characterization", evidence)
	if len(report.Positions) == 0 {
		t.Fatalf("diagnostic was inconclusive: collected no audio positions; evidence in %s", dir)
	}
	switch classification {
	case diagnosticInconclusive:
		t.Fatalf("diagnostic was inconclusive: the warmup and recovery phases did not prove continuous LIVE, freshness within %s, production progress and no restart; evidence in %s",
			configuredFreshnessDeadline, dir)
	case diagnosticNoMissProduced:
		t.Fatalf("diagnostic was inconclusive: cutting the %q leg for %s cost the audio track no advertised position, so nothing was there to mark and this run says nothing about marking; evidence in %s",
			audioLeg, outage, dir)
	case diagnosticUnmarkedMiss:
		t.Fatalf("**%d audio position(s) were advertised without EXT-X-GAP and did not serve.** That is a promise the playlist made and the origin did not keep, and it is the inverse of what TestNewlyAdvertisedPositionIsImmediatelyAvailable asserts. signature=%s; evidence in %s",
			report.Plain404, evidence["signature"], dir)
	}
	t.Logf("verdict=%s duration=%s samples=%d unique=%d signature=%s; diagnostic evidence persisted under %s",
		classification, total, len(samples), len(report.Positions), evidence["signature"], dir)
	h.Close()
}

// confirmUnmarkedMisses re-checks every plain404 before it is allowed to count
// as a defect, because there is one way to produce a false one: a position read
// from the playlist can age out of the window between that read and the probe,
// and an aged-out position is legitimately gone.
//
// The disambiguation is the playlist, not a retry. A position that has aged out
// is no longer advertised, and a position still advertised without a marker is
// still a promise. Retrying alone would resolve neither -- both cases 404 twice.
func confirmUnmarkedMisses(t *testing.T, h *Harness, report *AvailabilityReport) {
	t.Helper()
	if report.Plain404 == 0 {
		return
	}
	advertised, _, err := mediaPositions(h, "a-main")
	if err != nil {
		return // Leave the count as measured rather than clearing it on a read failure.
	}
	stillAdvertised := make(map[int64]bool, len(advertised))
	for _, position := range advertised {
		if !position.Gap {
			stillAdvertised[position.Number] = true
		}
	}
	kept := report.Positions[:0]
	for _, result := range report.Positions {
		if !result.Gap && result.Status == http.StatusNotFound && !stillAdvertised[result.Number] {
			report.Plain404--
			t.Logf("audio position %d 404ed and is no longer advertised: aged out of the window between the playlist read and the probe, not an unmarked miss", result.Number)
			continue
		}
		kept = append(kept, result)
	}
	report.Positions = kept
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
