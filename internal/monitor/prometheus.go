package monitor

import (
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// The shape here follows livesim2's chi middleware, which MON-2 names as the
// model: a counter and a histogram per request class, labeled by status code,
// with millisecond buckets. livesim2 classifies by extension into mpd/segment/
// other; M0 has one class — control — and delivery classes arrive with the
// routes that would justify them.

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
}

// NewMetrics builds the registry with the Go runtime and process collectors —
// OPS-3's soak gate watches goroutine and memory growth, and it can only do that
// if the series exist from the first release.
func NewMetrics() *Metrics {
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "fluxpackr",
			Subsystem: "control",
			Name:      "requests_total",
			Help:      "Requests served on the control listener, by status code.",
		}, []string{"code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: "fluxpackr",
			Subsystem: "control",
			Name:      "request_duration_milliseconds",
			Help:      "Time to serve a control-listener request, by status code.",
			Buckets:   requestDurationBuckets,
		}, []string{"code"}),
	}

	m.registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests,
		m.duration,
	)
	return m
}

// Registry exposes the registry so a later milestone's collectors register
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

// middleware records a counter and a histogram observation per request. The
// duration comes from the injected clock, so a test can assert on the series
// without the wall clock deciding what it observes.
func (m *Metrics) middleware(clk timing.Clock) func(http.Handler) http.Handler {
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

			code := strconv.Itoa(status)
			m.requests.WithLabelValues(code).Inc()
			m.duration.WithLabelValues(code).
				Observe(float64(clk.Since(started)) / float64(time.Millisecond))
		})
	}
}
