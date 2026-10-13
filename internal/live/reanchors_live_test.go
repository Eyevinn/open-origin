//go:build live

package live

import (
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// fluxpackr_reanchors_total carries a cause label (#759), so a lane that reads
// the channel's re-anchors sums the causes: every reader in this package goes
// through these, and none names a series by its labels.

// channelReanchors is a channel's re-anchors in one scrape, summed over
// cause, and whether the channel exported the counter at all.
func channelReanchors(values map[string]float64, channel string) (sum float64, present bool) {
	for series, value := range values {
		if strings.HasPrefix(series, "fluxpackr_reanchors_total{") &&
			strings.Contains(series, `channel="`+channel+`"`) {
			sum, present = sum+value, true
		}
	}
	return sum, present
}

// reanchorsFor is a channel's re-anchors under one cause in one scrape.
func reanchorsFor(values map[string]float64, channel string, cause timing.ReanchorCause) float64 {
	sum := 0.0
	for series, value := range values {
		if strings.HasPrefix(series, "fluxpackr_reanchors_total{") &&
			strings.Contains(series, `channel="`+channel+`"`) && strings.Contains(series, `cause="`+string(cause)+`"`) {
			sum += value
		}
	}
	return sum
}

// reanchorsOf is channelReanchors for a lane that only needs the number.
func reanchorsOf(values map[string]float64, channel string) float64 {
	sum, _ := channelReanchors(values, channel)
	return sum
}

// reanchors is channelReanchors on a fresh scrape, with the body it read.
func (h *Harness) reanchors(channel string) (float64, bool, string, error) {
	body, err := h.metrics()
	if err != nil {
		return 0, false, string(body), err
	}
	sum, present := channelReanchors(ParseMetrics(body), channel)
	return sum, present, string(body), nil
}

// readReanchors is reanchors for a lane that only needs the number.
func readReanchors(t *testing.T, h *Harness, channel string) float64 {
	t.Helper()
	value, _, _, err := h.reanchors(channel)
	if err != nil {
		t.Fatalf("reading fluxpackr_reanchors_total for %s: %v", channel, err)
	}
	return value
}
