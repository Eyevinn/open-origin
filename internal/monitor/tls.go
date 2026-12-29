package monitor

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// TLS is MON-8's two series: when the certificate a listener is terminating
// with stops being valid, and how many times this node failed to get one.
//
// It lives here and not in internal/output, where the handshake is, for the
// reason Health lives here and not in internal/channel: the series surface is
// this package's (MON-2, MON-12), and a collector registered from anywhere else
// is a collector alerts_test.go cannot build. That is not a style point. The
// helper that test resolves every rule expression against constructs a Metrics
// and the collectors this package registers, and it cannot construct an
// output.Listeners — internal/output imports this package, so the import would
// be a cycle. A gauge registered from there would therefore be invisible to
// both directions of the check, and shipping it with no rule and no runbook
// section would cost a *green* gate instead of a red one. That is exactly the
// failure (dev-67, MON-4's three preview families) those tests were written after.
//
// Both families are labelled by listener and by nothing else (MON-12). A SAN
// label is unbounded in the number of names one certificate covers and a
// request label is unbounded in the number of clients, and neither answers a
// question an operator has: the certificate is a property of the socket.
//
// One registration serves every listener. prometheus.Registry.MustRegister
// panics on a duplicate family, so a handle per listener would crash a node the
// first time both of them asked for TLS — and nothing in this repository binds
// two TLS listeners, so the crash would arrive in a deployment rather than in a
// test.
type TLS struct {
	expiry   *prometheus.GaugeVec
	failures *prometheus.CounterVec
}

// RegisterTLS installs the pair and returns the handle that feeds it. It is a
// separate call for the reason RegisterHealth and RegisterPreview are — the
// listeners are bound after the metrics the control handler needs — and a node
// that terminates nothing never calls it, so its /metrics is byte-for-byte what
// it was before this build could terminate anything.
//
// Every method on the returned handle tolerates a nil receiver, so a caller
// that terminates nothing needs no branch of its own.
func (m *Metrics) RegisterTLS() *TLS {
	t := &TLS{
		expiry: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace: "open_origin",
			Subsystem: "tls",
			Name:      "certificate_expiry_seconds",
			Help:      "Unix time at which the certificate this listener is terminating with stops being valid.",
		}, []string{"listener"}),
		failures: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: "open_origin",
			Subsystem: "tls",
			Name:      "renewal_failures_total",
			Help:      "Attempts to obtain or renew this listener's certificate that failed.",
		}, []string{"listener"}),
	}
	m.registry.MustRegister(t.expiry, t.failures)
	return t
}

// Expires records when this listener's certificate stops being valid.
//
// It is called at bind and again on every handshake, and both matter. The first
// is what keeps the gauge from being absent until somebody connects — an expiry
// alarm over an absent series cannot fire on the node nobody has noticed is
// broken. The second is what keeps it honest across a renewal: an ACME listener
// replaces its certificate in the background, and a value written only at
// startup would go on reporting the expiry of one the listener stopped serving
// hours ago.
func (t *TLS) Expires(listener string, at time.Time) {
	if t == nil {
		return
	}
	t.expiry.WithLabelValues(listener).Set(float64(at.Unix()))
}

// RenewalFailed counts a certificate this listener could not get. Obtaining and
// renewing both count, and the name says renewal because from an operator's
// position they are one condition: this listener's certificate is not being
// maintained, and the expiry gauge is where that ends.
func (t *TLS) RenewalFailed(listener string) {
	if t == nil {
		return
	}
	t.failures.WithLabelValues(listener).Inc()
}
