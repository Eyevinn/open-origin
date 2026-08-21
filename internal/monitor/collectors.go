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

// healthCollector turns the packager-health snapshot into series. It is a second
// collector rather than fields on the one above because the two read different
// sources: that one walks the hub's supervision snapshot, this one walks what the
// media stages reported (MON-11).
type healthCollector struct {
	health *Health

	freshness *prometheus.Desc
	state     *prometheus.Desc
	segments  *prometheus.Desc
	refused   *prometheus.Desc
	missing   *prometheus.Desc
	anchor    *prometheus.Desc
	dropped   *prometheus.Desc
	depth     *prometheus.Desc
}

func newHealthCollector(health *Health) *healthCollector {
	return &healthCollector{
		health: health,
		freshness: prometheus.NewDesc(
			"fluxpackr_segment_freshness_seconds",
			"Time since the track last completed a segment. This is the primary liveness SLI: it moves within one segment duration of an input going away, which a request histogram does not. Absent until the track's first segment.",
			[]string{"channel", "track"}, nil,
		),
		state: prometheus.NewDesc(
			"fluxpackr_channel_state",
			"1 for the channel's current content state, 0 for the others. Distinct from the supervision lifecycle: a channel can be running and producing nothing.",
			[]string{"channel", "state"}, nil,
		),
		segments: prometheus.NewDesc(
			"fluxpackr_segments_produced_total",
			"Segments the packager completed for the track, which a production-rate alert compares against the grid arithmetic.",
			[]string{"channel", "track"}, nil,
		),
		refused: prometheus.NewDesc(
			"fluxpackr_segments_refused_total",
			"Spans the archive would not take for the track, because the unit that opened them contradicted what the key already held. Non-zero means the input is producing timestamps the grid cannot honour — corruption upstream, not a fault here. The channel drops the span and keeps running (ING-12), so this counter is the only evidence it happened.",
			[]string{"channel", "track"}, nil,
		),
		missing: prometheus.NewDesc(
			"fluxpackr_track_missing",
			"1 while the track is declared and producing nothing, 0 while it is producing. The channel state says a ladder is degraded; this says which rendition, which is the next thing an operator needs and the one a channel-level gauge cannot carry.",
			[]string{"channel", "track"}, nil,
		),
		anchor: prometheus.NewDesc(
			"fluxpackr_channel_anchor_nondeterministic",
			"1 while the channel's grid is pinned by an anchor source that is not reproducible on another node, 0 otherwise (ADR-0002). Arrival-time anchoring is the non-deterministic one: two NTP-synced nodes agree unless their arrival of the same IDR straddles a grid boundary, and then they differ by exactly one segment for the life of the anchor. This is therefore the set of channels that cannot participate in byte-identical or dual-writer scenarios.",
			[]string{"channel", "source"}, nil,
		),
		dropped: prometheus.NewDesc(
			"fluxpackr_dropped_units_total",
			"Units lost on the edge. NFR-3 gives the two edges opposite policies: on ingest-demux a bounded window drops with gap accounting and a non-zero count is normal, and on demux-trunk dropping is forbidden and a non-zero count is a bug.",
			[]string{"channel", "edge"}, nil,
		),
		depth: prometheus.NewDesc(
			"fluxpackr_queue_depth",
			"What the edge is currently holding, in the unit that edge queues: datagrams in the reorder window plus bytes held by a frame in progress on ingest-demux.",
			[]string{"channel", "edge"}, nil,
		),
	}
}

func (c *healthCollector) Describe(out chan<- *prometheus.Desc) {
	out <- c.freshness
	out <- c.state
	out <- c.segments
	out <- c.refused
	out <- c.missing
	out <- c.anchor
	out <- c.dropped
	out <- c.depth
}

func (c *healthCollector) Collect(out chan<- prometheus.Metric) {
	now := c.health.clk.Now()

	c.health.mu.RLock()
	defer c.health.mu.RUnlock()

	for id, channel := range c.health.channels {
		name := string(id)

		// Every state gets a series, so "is anything degraded" is a query that
		// does not depend on whether the state has ever been reached.
		for _, state := range AllChannelStates() {
			value := 0.0
			if state == channel.state {
				value = 1.0
			}
			out <- prometheus.MustNewConstMetric(
				c.state, prometheus.GaugeValue, value, name, string(state))
		}

		for track, at := range channel.produced {
			// Computed here rather than stored, and against the injected clock:
			// the age of the last segment is a question about now, and a stored
			// answer would be stale by exactly the scrape interval.
			out <- prometheus.MustNewConstMetric(
				c.freshness, prometheus.GaugeValue, now.Sub(at).Seconds(), name, string(track))
		}
		for track, count := range channel.segments {
			out <- prometheus.MustNewConstMetric(
				c.segments, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, count := range channel.refused {
			out <- prometheus.MustNewConstMetric(
				c.refused, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, absent := range channel.missing {
			value := 0.0
			if absent {
				value = 1.0
			}
			out <- prometheus.MustNewConstMetric(
				c.missing, prometheus.GaugeValue, value, name, string(track))
		}

		// Only once a generation has opened: before that the channel has no
		// anchor, and a series claiming its anchor is deterministic would be a
		// claim about arithmetic that has not happened yet.
		if channel.anchor != "" {
			value := 1.0
			if channel.deterministic {
				value = 0.0
			}
			out <- prometheus.MustNewConstMetric(
				c.anchor, prometheus.GaugeValue, value, name, channel.anchor)
		}

		// Every declared edge, always. "Nothing has been dropped below the merge"
		// is the claim NFR-3 makes, and a series that appeared only once something
		// had been dropped could not be alerted on.
		for _, edge := range AllEdges() {
			out <- prometheus.MustNewConstMetric(
				c.dropped, prometheus.CounterValue, float64(channel.dropped[edge]), name, edge)
			out <- prometheus.MustNewConstMetric(
				c.depth, prometheus.GaugeValue, float64(channel.depth[edge]), name, edge)
		}
	}
}
