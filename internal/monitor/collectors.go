package monitor

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Eyevinn/fluxpackr/internal/hub"
)

// The per-channel series are generated on scrape from the hub's snapshot rather
// than pushed by the hub as state changes. Two things follow, both of which
// matter more than the small cost of a snapshot per scrape:
//
//   - A series cannot go stale. A channel that stops being reported stops
//     existing in the export, instead of freezing at its last pushed value.
//   - internal/hub never learns that Prometheus exists. It publishes state; this
//     package decides what to say about it, which is the same split /api/streams
//     is on.
type channelCollector struct {
	channels ChannelStates

	lifecycle    *prometheus.Desc
	restarts     *prometheus.Desc
	heartbeatAge *prometheus.Desc
}

func newChannelCollector(channels ChannelStates) *channelCollector {
	return &channelCollector{
		channels: channels,
		lifecycle: prometheus.NewDesc(
			"fluxpackr_channel_lifecycle",
			"1 for the channel's current supervision lifecycle, 0 for the others.",
			[]string{"channel", "lifecycle"}, nil,
		),
		restarts: prometheus.NewDesc(
			"fluxpackr_channel_restarts_total",
			"Supervised restarts of the channel since it was admitted. It stops moving when the channel reaches the restart-storm limit, which is what makes a flapping channel and a given-up one distinguishable.",
			[]string{"channel"}, nil,
		),
		heartbeatAge: prometheus.NewDesc(
			"fluxpackr_channel_heartbeat_age_seconds",
			"Time since the channel's source last reported that it is alive. Absent until the first heartbeat.",
			[]string{"channel"}, nil,
		),
	}
}

func (c *channelCollector) Describe(out chan<- *prometheus.Desc) {
	out <- c.lifecycle
	out <- c.restarts
	out <- c.heartbeatAge
}

func (c *channelCollector) Collect(out chan<- prometheus.Metric) {
	for _, state := range c.channels.Snapshot() {
		channel := string(state.ID)

		// Every lifecycle value gets a series, not only the current one. A
		// dashboard or an alert can then ask "is anything failed" without the
		// query depending on whether that state has ever been reached — a
		// missing series and a zero are very different things to alert on.
		for _, lifecycle := range hub.Lifecycles() {
			value := 0.0
			if lifecycle == state.Lifecycle {
				value = 1.0
			}
			out <- prometheus.MustNewConstMetric(
				c.lifecycle, prometheus.GaugeValue, value, channel, string(lifecycle))
		}

		// A counter rather than a gauge, even though it is read from a snapshot:
		// what an alert asks is rate(restarts_total[15m]), and a gauge would make
		// that expression wrong for a reader who never looks at this file.
		out <- prometheus.MustNewConstMetric(
			c.restarts, prometheus.CounterValue, float64(state.Restarts), channel)

		if state.Beating() {
			out <- prometheus.MustNewConstMetric(
				c.heartbeatAge, prometheus.GaugeValue, state.HeartbeatAge.Seconds(), channel)
		}
	}
}
