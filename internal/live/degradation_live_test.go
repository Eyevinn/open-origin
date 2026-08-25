//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestKillingOneRenditionDegradesAndRecoversWithoutRestart(t *testing.T) {
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	restartKey := `fluxpackr_channel_restarts_total{channel="ladder"}`
	producedKey := `fluxpackr_segments_produced_total{channel="ladder",track="v1080"}`
	before, ok, metrics, err := h.metric(restartKey)
	if err != nil || !ok {
		t.Fatalf("restart baseline: present=%t err=%v\n%s", ok, err, metrics)
	}
	freshnessKey := `fluxpackr_segment_freshness_seconds{channel="ladder",track="v1080"}`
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
	h.stopRelay()
	h.WaitFor(15*time.Second, "only v540 missing in DEGRADED", func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		ok := strings.Contains(text, `fluxpackr_channel_state{channel="ladder",state="DEGRADED"} 1`) &&
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="v540"} 1`) &&
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="v1080"} 0`) &&
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="v720"} 0`) &&
			strings.Contains(text, `fluxpackr_track_missing{channel="ladder",track="a-main"} 0`)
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
			fmt.Sprintf("relayStopped=%t produced %.0f -> %.0f freshness %.3f -> %.3f\n%s", h.relay == nil, producedBefore, producedDuring, freshnessBefore, freshnessDuring, body), err
	})
	h.restartRelay()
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
	positions, playlist, err := mediaPositions(h, "v540")
	if err != nil || len(positions) == 0 {
		t.Fatalf("restored rendition has no positions: %v\n%s", err, playlist)
	}
	var restored []Position
	for _, position := range positions {
		if position.Number > lastBefore && !position.Gap {
			restored = append(restored, position)
			break
		}
	}
	if len(restored) != 1 {
		t.Fatalf("restored rendition advertised no new unmarked position above %d: %v", lastBefore, positionNumbers(positions))
	}
	report, err := ProbeAvailability(t.Context(), h.public, restored)
	requireCompleteAvailability(t, "restored v540", restored, report, err)
	h.Close()
}
