//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestEachTransportStreamInputExportsItsMuxDelay is MON-17 on a running node
// (dev-1662): ffmpeg's ladder, three UDP legs, each exports its own mux delay
// histogram under its input's name. The bound is the decision's bucket range,
// 0.1 s to 2 s: ffmpeg muxes at its default -muxdelay of 0.7 s, so a mean
// outside it is a units mistake (90 kHz against 27 MHz, or a sample measured
// across a break), not a sender's choice.
func TestEachTransportStreamInputExportsItsMuxDelay(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "a-main")

	inputs := []string{"hi", "mid", "lo"}
	h.WaitFor(20*time.Second, "a mux delay per input, inside the decision's 0.1 s to 2 s", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		var seen []string
		ready := true
		for _, input := range inputs {
			labels := fmt.Sprintf(`{channel="ladder",input=%q}`, input)
			count := values["open_origin_ingest_mux_delay_seconds_count"+labels]
			sum := values["open_origin_ingest_mux_delay_seconds_sum"+labels]
			mean := 0.0
			if count > 0 {
				mean = sum / count
			}
			seen = append(seen, fmt.Sprintf("%s: count=%.0f mean=%.4fs", input, count, mean))
			ready = ready && count > 0 && mean > 0.1 && mean <= 2
		}
		return ready, strings.Join(seen, "; ") + "\nmetrics:\n" + string(body), err
	})
	h.Close()
}
