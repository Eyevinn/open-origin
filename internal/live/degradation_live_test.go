//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// This file's one scenario proves a rendition can fail and come back without
// the channel itself restarting — Phase 4's degradation scenario over
// cutLeg, which cuts one leg's tap while the shared
// encoder's timeline keeps running underneath it.

// TestKillingOneRenditionDegradesAndRecoversWithoutRestart asserts the full
// LIVE -> DEGRADED -> LIVE cycle as product facts rather than a process exit
// code: DEGRADED names only the cut leg, the healthy legs keep advancing
// production with bounded freshness while the cut leg is down, the restart and
// Configuration-opened counters do not move across the whole cycle, and the
// restored leg's first new unmarked position is fully available rather than
// merely present in a metric. The counters are asserted by baseline-then-recheck
// rather than by absence, because "the metric never appeared" and "the metric
// held steady" are different claims and only the second one is the one this
// test makes.
func TestKillingOneRenditionDegradesAndRecoversWithoutRestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	h.expectsTruncationDiscards(anyAmount, "the killed rendition's last frames can leave a hole inside its open position: 2 units in "+
		"the run that first counted it")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
	before, ok, metrics, err := h.metric(restartKey)
	if err != nil || !ok {
		t.Fatalf("restart baseline: present=%t err=%v\n%s", ok, err, metrics)
	}
	freshnessKey := `open_origin_segment_freshness_seconds{channel="ladder",track="v1080"}`
	var producedBefore, freshnessBefore float64
	h.WaitFor(15*time.Second, "non-vacuous healthy-leg production and freshness baseline", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		var producedPresent, freshnessPresent bool
		producedBefore, producedPresent = values[producedKey]
		freshnessBefore, freshnessPresent = values[freshnessKey]
		return producedPresent && freshnessPresent && producedBefore > 0 && freshnessBefore >= 0 && freshnessBefore < 4,
			fmt.Sprintf("produced=%.0f present=%t freshness=%v present=%t\n%s", producedBefore, producedPresent, freshnessBefore, freshnessPresent, body), err
	})
	beforePositions, _, _ := mediaPositions(h, "v540")
	lastBefore := int64(-1)
	if len(beforePositions) > 0 {
		lastBefore = beforePositions[len(beforePositions)-1].Number
	}
	configurationsBefore := 0
	h.WaitFor(10*time.Second, "non-vacuous Configuration-opened baseline", func() (bool, string, error) {
		log := processText(h.node)
		configurationsBefore = strings.Count(log, `kind=configuration type=configuration.opened`)
		return configurationsBefore > 0, fmt.Sprintf("configuration.opened count=%d\n%s", configurationsBefore, log), nil
	})
	h.cutLeg("lo")
	h.WaitFor(15*time.Second, "only v540 missing in DEGRADED", func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		ok := strings.Contains(text, `open_origin_channel_state{channel="ladder",state="DEGRADED"} 1`) &&
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="v540"} 1`) &&
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="v1080"} 0`) &&
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="v720"} 0`) &&
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="a-main"} 0`)
		return ok, text, err
	})
	var producedDuring, freshnessDuring float64
	h.WaitFor(10*time.Second, "healthy rendition advances with bounded freshness while relay remains stopped", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		var producedOK, freshnessOK bool
		producedDuring, producedOK = values[producedKey]
		freshnessDuring, freshnessOK = values[freshnessKey]
		return producedOK && freshnessOK && producedDuring > producedBefore && freshnessDuring >= 0 && freshnessDuring < 4,
			fmt.Sprintf("produced %.0f -> %.0f freshness %.3f -> %.3f\n%s", producedBefore, producedDuring, freshnessBefore, freshnessDuring, body), err
	})
	h.restoreLeg("lo")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	h.WaitFor(10*time.Second, "healthy rendition freshness and production advance through recovery", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		produced := values[producedKey]
		freshness, present := values[freshnessKey]
		return produced > producedBefore && present && freshness < 4, fmt.Sprintf("produced %.0f -> %.0f freshness=%v present=%t\n%s", producedBefore, produced, freshness, present, body), err
	})
	after, ok, metrics, err := h.metric(restartKey)
	configurationsAfter := strings.Count(processText(h.node), `kind=configuration type=configuration.opened`)
	if err != nil || !ok || after != before || configurationsAfter != configurationsBefore {
		dir := h.persistReport("degradation-recovery-mismatch", map[string]any{"restartBefore": before, "restartAfter": after, "configurationsBefore": configurationsBefore, "configurationsAfter": configurationsAfter, "producedBefore": producedBefore, "producedWhileStopped": producedDuring, "freshnessBefore": freshnessBefore, "freshnessWhileStopped": freshnessDuring, "metrics": metrics})
		t.Fatalf("channel restarts changed %.0f -> %.0f (present=%t err=%v); evidence in %s", before, after, ok, err, dir)
	}
	// The restored leg's first new unmarked position is waited for rather than
	// read once. Every wait above this point asserts v1080 facts and can pass
	// the instant the channel is LIVE again, but v540's first post-restart
	// segment does not complete until up to a segment duration after the leg
	// comes back — so one fetch here was this test's own 1-in-4 flake, and it
	// was exactly the "single fetch standing in for readiness" the harness
	// header forbids.
	var restored []Position
	h.WaitFor(15*time.Second, fmt.Sprintf("a new unmarked v540 position above %d", lastBefore), func() (bool, string, error) {
		positions, playlist, err := mediaPositions(h, "v540")
		if err != nil {
			return false, playlist, err
		}
		restored = restored[:0]
		for _, position := range positions {
			if position.Number > lastBefore && !position.Gap {
				restored = append(restored, position)
				break
			}
		}
		return len(restored) == 1, fmt.Sprintf("positions=%v", positionNumbers(positions)), nil
	})
	report, err := ProbeAvailability(t.Context(), h.public, restored)
	requireCompleteAvailability(t, "restored v540", restored, report, err)
	h.Close()
}
