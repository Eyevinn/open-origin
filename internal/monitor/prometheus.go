package monitor

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The shape here follows livesim2's chi middleware, which MON-2 names as the
// model: a counter and a histogram per request class, labeled by status code,
// with millisecond buckets. livesim2 classifies by extension into mpd/segment/
// other; the delivery listener classifies by route into manifest, init, media,
// image and programmes, because those are the five the origin actually serves
// and a classifier that guesses from a path is one more thing to keep in step
// with the router.
//
// The two listeners keep two metric families rather than one with a listener
// label. They answer different questions — a control request is an operator or a
// probe, a delivery request is a player — and merging them would put a dashboard
// in the position of having to filter one out of every panel.

// requestDurationBuckets are livesim2's, in milliseconds. They are chosen for a
// packager's latency profile rather than Prometheus's defaults: the interesting
// region is single-digit to low-hundreds of milliseconds, and a manifest request
// that takes a second is already a bug rather than a slow tail.
var requestDurationBuckets = []float64{5, 10, 20, 50, 100, 200, 500, 1000}

// Metrics owns the registry and the collectors the control listener exports.
//
// The registry is explicit rather than prometheus.DefaultRegisterer: a default
// registry is process-global state that makes two tests in one binary collide,
// and it quietly accumulates whatever any dependency decided to register.
type Metrics struct {
	registry *prometheus.Registry

	requests *prometheus.CounterVec
	duration *prometheus.HistogramVec

	delivery         *prometheus.CounterVec
	deliveryDuration *prometheus.HistogramVec
	manifestHolds    *prometheus.CounterVec
}

// requestKind classifies a delivery request by what it asked for (MON-2). It is
// set by the route rather than sniffed from the path, so a new route cannot
// silently land in an existing bucket.
type requestKind string

// The five things the public listener serves.
const (
	// KindManifest is an MPD or a playlist.
	KindManifest requestKind = "manifest"

	// KindInit is a track's init segment.
	KindInit requestKind = "init"

	// KindMedia is a media segment.
	KindMedia requestKind = "media"

	// KindImage is a thumbnail track's JPEG sheet (dev-482). It is neither a
	// media segment nor an init, so it is not counted as either: the media
	// series stay CMAF only.
	KindImage requestKind = "image"

	// KindProgrammes is a channel's programme list (OUT-12), a JSON document
	// that is neither a manifest nor media. A programme's own documents keep
	// their manifest kind.
	KindProgrammes requestKind = "programmes"
)

// NewMetrics builds the registry with the Go runtime and process collectors —
// OPS-3's soak gate watches goroutine and memory growth, and it can only do that
// if the series exist from the first release.
func NewMetrics() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "open_origin",
			Subsystem: "control",
			Name:      "requests_total",
			Help:      "Requests served on the control listener, by status code.",
		}, []string{"code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "open_origin",
			Subsystem: "control",
			Name:      "request_duration_milliseconds",
			Help:      "Time to serve a control-listener request, by status code.",
			Buckets:   requestDurationBuckets,
		}, []string{"code"}),
		delivery: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "open_origin",
			Subsystem: "delivery",
			Name:      "requests_total",
			Help:      "Requests served on the public delivery listener, by what was asked for, protocol, and status code.",
		}, []string{"kind", "protocol", "code"}),
		deliveryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "open_origin",
			Subsystem: "delivery",
			Name:      "request_duration_milliseconds",
			Help:      "Time to serve a public-listener request, by what was asked for, protocol, and status code.",
			Buckets:   requestDurationBuckets,
		}, []string{"kind", "protocol", "code"}),
		manifestHolds: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "open_origin",
			Subsystem: "delivery",
			Name:      "manifest_holds_total",
			Help:      "Manifest requests the origin held because the document had nothing to list yet, by protocol and how the hold ended.",
		}, []string{"protocol", "outcome"}),
	}

	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests,
		m.duration,
		m.delivery,
		m.deliveryDuration,
		m.manifestHolds,
	)
	return m
}

// Registry exposes the registry so that later collectors register
// against the same one the /metrics route serves.
func (m *Metrics) Registry() *prometheus.Registry { return m.registry }

// RegisterChannels installs the per-channel collectors over a channel-state
// view. It is a separate call rather than a constructor argument because the hub
// is built after the metrics — the control handler needs the registry, and the
// hub needs neither — and because a node is free to export request metrics with
// no channels at all.
func (m *Metrics) RegisterChannels(channels ChannelStates) {
	m.registry.MustRegister(newChannelCollector(channels))
}

// RegisterNode installs the node-level capacity gauges over the same channel
// snapshot RegisterChannels reads and the configuration store the control
// handler reads. It is a separate call for the reason RegisterChannels is: the
// hub and the store are built after the metrics, and a node may export request
// metrics with no channels at all.
func (m *Metrics) RegisterNode(channels ChannelStates, configs *config.Store) {
	m.registry.MustRegister(newNodeCollector(channels, configs))
}

// RegisterHealth installs the packager-health collectors over the node's SLI
// store. It is a separate call for the same reason RegisterChannels is: the store
// is built before the channels that write into it, and a node may export request
// metrics with no channels at all.
func (m *Metrics) RegisterHealth(health *Health) {
	m.registry.MustRegister(newHealthCollector(health))
}

// RegisterNodeClock installs the host's wall-against-monotonic slew gauge
// (dev-193). It takes the node's one clock rather than constructing a SystemClock,
// which is the rule this package is under and internal/timing's charter states:
// nothing below cmd/ constructs one.
//
// It is a separate call for a different reason from the ones above. Those wait
// on something built after the metrics — a hub, a health store, a decoder. This
// one waits on nothing: the host's clock is readable from the first scrape, and
// registering it here rather than in NewMetrics is so that a test binary that
// builds a Metrics gets the series only when it asks for it, the way every other
// collector in this package behaves.
func (m *Metrics) RegisterNodeClock(clk timing.Clock) {
	m.registry.MustRegister(newNodeClockCollector(clk))
}

// RegisterPreview installs /preview.jpg's decode counters (MON-4). It is a
// separate call for the same reason RegisterChannels and RegisterHealth are: the
// decoder is built beside the channel cells it reads and after the metrics the
// control handler needs, and a node may export request metrics without one.
func (m *Metrics) RegisterPreview(decoder *preview.Decoder) {
	m.registry.MustRegister(decoder.Collectors()...)
}

// observe is the request middleware both listeners share: a counter increment
// and a histogram observation per request, timed on the injected clock so a
// test can assert on the series without the wall clock deciding what it
// observes. The two call sites differ only in which vectors they feed and the
// fixed label prefix.
func observe(clk timing.Clock, counter *prometheus.CounterVec, hist *prometheus.HistogramVec,
	labels ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := clk.Now()
			recorder := middleware.NewWrapResponseWriter(w, r.ProtoMajor)

			next.ServeHTTP(recorder, r)

			status := recorder.Status()
			if status == 0 {
				// A handler that wrote nothing still sent 200; labeling that "0"
				// would put a status no client ever saw into the series.
				status = http.StatusOK
			}

			values := append(append([]string{}, labels...), strconv.Itoa(status))
			counter.WithLabelValues(values...).Inc()
			hist.WithLabelValues(values...).
				Observe(float64(clk.Since(started)) / float64(time.Millisecond))
		})
	}
}

// Delivery is the public listener's middleware, one instance per route class. The
// kind and protocol are arguments rather than derived from the request, because
// the router already knows both and a second classifier would be a second thing
// that can disagree with it (MON-2).
func (m *Metrics) Delivery(clk timing.Clock, kind requestKind, protocol api.Protocol) func(http.Handler) http.Handler {
	return observe(clk, m.delivery, m.deliveryDuration, string(kind), string(protocol))
}

// ManifestHeld counts one manifest request the delivery origin held because
// its document had nothing to list yet (dev-338), by how the hold ended: "listed"
// answered 200 once a segment completed, "expired" answered 404 at the bound,
// "cancelled" ended when the client went away, and "refused" was answered 404
// at once because the origin was already holding as many as it holds. A hold's
// latency is in the delivery histogram beside it; this says why it was slow.
func (m *Metrics) ManifestHeld(protocol api.Protocol, outcome string) {
	m.manifestHolds.WithLabelValues(string(protocol), outcome).Inc()
}

// middleware is the control listener's instance of the same recorder.
func (m *Metrics) middleware(clk timing.Clock) func(http.Handler) http.Handler {
	return observe(clk, m.requests, m.duration)
}
