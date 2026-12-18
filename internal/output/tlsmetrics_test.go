package output

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	dto "github.com/prometheus/client_model/go"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
)

// TestTwoTerminatingListenersRegisterOneCollectorAndNotTwo is the crash this
// package cannot reach any other way.
//
// Metrics.Registry().MustRegister panics on a duplicate family, so a collector
// built inside bind — the obvious place, since that is where the certificate
// is — is registered once per listener. Nothing in this repository binds two
// TLS listeners: every scenario template, every live lane and every other test
// here terminates on at most one. So the panic would first happen on an
// operator's node, on the day they decided the control plane deserved a
// certificate too, and it would happen at startup with both ports already
// released. That is why the assertion is "both listeners, one family, two
// children" rather than "the series exists".
func TestTwoTerminatingListenersRegisterOneCollectorAndNotTwo(t *testing.T) {
	termination, _ := staticTermination(t)

	cfg := loopback(t)
	cfg.Public.TLS = termination
	cfg.Control.TLS = termination

	metrics := monitor.NewMetrics()
	listeners, err := Bind(BindOptions{
		Listeners: cfg,
		Control:   controlRoutes(),
		Public:    controlRoutes(),
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("Bind with both listeners terminating: %v", err)
	}
	t.Cleanup(func() { _ = listeners.close() })

	labels := expiryListeners(t, metrics)
	if len(labels) != 2 || labels["public"] == 0 || labels["control"] == 0 {
		t.Fatalf("open_origin_tls_certificate_expiry_seconds reported %v, want one sample per listener", labels)
	}
}

// TestAStaticListenerReportsTheExpiryOfTheCertificateItLoaded pins the value and
// not merely the name. A gauge that reports the wrong instant is worse than an
// absent one: A24 reads it as "the certificate is fine" for as long as the
// number is wrong in the generous direction.
func TestAStaticListenerReportsTheExpiryOfTheCertificateItLoaded(t *testing.T) {
	termination, _ := staticTermination(t)

	cfg := loopback(t)
	cfg.Public.TLS = termination

	metrics := monitor.NewMetrics()
	listeners, err := Bind(BindOptions{
		Listeners: cfg,
		Control:   controlRoutes(),
		Public:    controlRoutes(),
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	t.Cleanup(func() { _ = listeners.close() })

	pem, err := os.ReadFile(termination.Cert)
	if err != nil {
		t.Fatalf("reading the certificate the listener loaded: %v", err)
	}
	pair, err := tls.X509KeyPair(pem, mustRead(t, termination.KeyRef.File))
	if err != nil {
		t.Fatalf("parsing the pair the listener loaded: %v", err)
	}

	got := expiryListeners(t, metrics)["public"]
	if want := float64(pair.Leaf.NotAfter.Unix()); got != want {
		t.Errorf("open_origin_tls_certificate_expiry_seconds{listener=\"public\"} = %v, want the leaf's NotAfter %v", got, want)
	}
}

// TestAPlaintextNodeExportsNoTLSSeries is the other half of MON-8 (a). The
// common deployment terminates nothing, and its /metrics must be what it was
// before this package could terminate anything — an empty family on every
// scrape is a series a dashboard has to learn to ignore.
func TestAPlaintextNodeExportsNoTLSSeries(t *testing.T) {
	metrics := monitor.NewMetrics()
	listeners, err := Bind(BindOptions{
		Listeners: loopback(t),
		Control:   controlRoutes(),
		Public:    controlRoutes(),
		Metrics:   metrics,
	})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	t.Cleanup(func() { _ = listeners.close() })

	for _, family := range gather(t, metrics) {
		if strings.HasPrefix(family.GetName(), "open_origin_tls_") {
			t.Errorf("a node that terminates nothing exported %s", family.GetName())
		}
	}
}

// TestAnAcmeListenerWithAnUnreadableTrustedRootsFailsTheBindAndHoldsNoPort is
// the one acme path a hermetic test can reach: everything past it needs a
// directory to talk to, which is what make tls-acme-live is for. It is worth
// asserting because the failure is the same class as an unreadable certificate
// — a start that holds a port and serves nothing looks like a running node.
func TestAnAcmeListenerWithAnUnreadableTrustedRootsFailsTheBindAndHoldsNoPort(t *testing.T) {
	cfg := loopback(t)
	cfg.Public.TLS = &config.TLSConfig{
		Mode:         config.TLSModeACME,
		Domains:      []string{"origin.example"},
		Email:        "ops@example.com",
		Challenge:    "http-01",
		Storage:      t.TempDir(),
		Directory:    "https://127.0.0.1:1/directory",
		TrustedRoots: t.TempDir() + "/roots-that-are-not-there.pem",
	}

	_, err := Bind(BindOptions{Listeners: cfg, Control: controlRoutes(), Public: controlRoutes()})
	if err == nil {
		t.Fatal("Bind accepted an acme listener whose trusted roots it cannot read")
	}
	if !strings.Contains(err.Error(), "trustedRoots") {
		t.Errorf("Bind failed with %q, which does not name the field the operator wrote", err)
	}
	requirePortIsFree(t, "control", cfg.Control.Port)
}

func expiryListeners(t *testing.T, metrics *monitor.Metrics) map[string]float64 {
	t.Helper()

	out := map[string]float64{}
	for _, family := range gather(t, metrics) {
		if family.GetName() != "open_origin_tls_certificate_expiry_seconds" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "listener" {
					out[label.GetValue()] = metric.GetGauge().GetValue()
				}
			}
		}
	}
	return out
}

func gather(t *testing.T, metrics *monitor.Metrics) []*dto.MetricFamily {
	t.Helper()

	families, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gathering the registry: %v", err)
	}
	return families
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return raw
}

// TestAnAcmeListenerCountsACertificateItCouldNotGet is the only wiring
// open_origin_tls_renewal_failures_total has, and nothing else reaches it: the
// bind above fails on trustedRoots before certmagic is constructed, and
// alerts_test.go feeds the counter directly to materialise the family. So a
// certmagic release that renamed its cert_failed event would take this counter
// silent, and A24 tells operators that zero means "nothing is even trying" —
// which is precisely the reading a silently-unwired counter makes false.
//
// The directory is a loopback port nothing is listening on, so the first
// attempt fails at once and the event fires immediately. certmagic then retries
// on a backoff measured in minutes, which is why acmeTermination takes the
// deadline rather than owning one: the short context here is what makes this a
// two-second test instead of a two-minute one.
func TestAnAcmeListenerCountsACertificateItCouldNotGet(t *testing.T) {
	metrics := monitor.NewMetrics()
	series := metrics.RegisterTLS()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_, _, err := acmeTermination(ctx, "public", &config.TLSConfig{
		Mode:    config.TLSModeACME,
		Domains: []string{"origin.example"},
		// config.Load requires this, and the reason is certmagic's: an obtain
		// with no contact and no account in storage prompts on stdin.
		Email:     "ops@example.com",
		Challenge: "http-01",
		Storage:   t.TempDir(),
		Directory: "https://" + closedLoopbackAddress(t) + "/directory",
	}, slog.New(slog.DiscardHandler), series)

	if err == nil {
		t.Fatal("acmeTermination succeeded against a directory nothing is serving")
	}
	if got := counterValue(t, metrics, "open_origin_tls_renewal_failures_total", "public"); got < 1 {
		t.Errorf("open_origin_tls_renewal_failures_total{listener=\"public\"} = %v after a failed obtain, want at least 1.\n"+
			"certmagic's event is wired in acmeTermination's OnEvent; if it was renamed, this counter is now silent.", got)
	}
}

// TestEveryHandshakeRecordsTheExpiryOfTheCertificateItServed covers the wrapper
// acmeTLSConfig puts on GetCertificate, which the live lane cannot reach: a lane
// that restarts the node to force a re-issue takes the bind-time reading, so
// deleting this wrapper leaves every assertion over there passing. An ACME node
// renews in process and does not restart, so this is the case that matters and
// this is the only test of it.
//
// It is hermetic rather than end to end because reaching it against a CA would
// mean waiting out a real renewal window. The certificate is seeded into
// certmagic's own cache, so what runs below is certmagic's handshake path and
// this package's wrapper on it, and nothing is stubbed.
func TestEveryHandshakeRecordsTheExpiryOfTheCertificateItServed(t *testing.T) {
	metrics := monitor.NewMetrics()
	series := metrics.RegisterTLS()

	pair := selfSignedPair(t, "origin.example")
	magic := certmagic.New(certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return certmagic.NewDefault(), nil },
	}), certmagic.Config{Storage: &certmagic.FileStorage{Path: t.TempDir()}})
	if _, err := magic.CacheUnmanagedTLSCertificate(context.Background(), pair, nil); err != nil {
		t.Fatalf("seeding certmagic's cache: %v", err)
	}

	termination := acmeTLSConfig("public", magic, series)

	// The composition, asserted here because this is where it is made. h2 has to
	// be present and it has to be behind acme-tls/1, which the ACME challenge
	// needs left intact.
	if want := []string{"acme-tls/1", "h2", "http/1.1"}; !slices.Equal(termination.NextProtos, want) {
		t.Errorf("NextProtos = %v, want %v", termination.NextProtos, want)
	}
	if termination.MinVersion != tls.VersionTLS12 {
		t.Errorf("MinVersion = %#x, want %#x", termination.MinVersion, uint16(tls.VersionTLS12))
	}

	if before := expiryListeners(t, metrics)["public"]; before != 0 {
		t.Fatalf("the gauge already reports %v; this test cannot tell a handshake from a bind", before)
	}

	served, err := termination.GetCertificate(&tls.ClientHelloInfo{
		ServerName:        "origin.example",
		SupportedVersions: []uint16{tls.VersionTLS13},
		CipherSuites:      []uint16{tls.TLS_AES_128_GCM_SHA256},
	})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	if served.Leaf == nil {
		t.Fatal("certmagic served a certificate with no parsed leaf")
	}

	got := expiryListeners(t, metrics)["public"]
	if want := float64(served.Leaf.NotAfter.Unix()); got != want {
		t.Errorf("after one handshake the gauge is %v, want the served leaf's NotAfter %v", got, want)
	}
}

// closedLoopbackAddress is a loopback host:port nothing is listening on: the
// kernel chooses it and it is given straight back, so a connection to it is
// refused rather than hanging.
func closedLoopbackAddress(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("taking a port: %v", err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("releasing %s: %v", address, err)
	}
	return address
}

// selfSignedPair is a leaf nothing has to trust: this test asserts on the
// expiry the handshake reported, not on a verification.
func selfSignedPair(t *testing.T, name string) tls.Certificate {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		// A distinctive lifetime, so an assertion cannot pass against some
		// other certificate that happens to be lying around.
		NotAfter:              time.Now().Add(1234 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{name},
	}, &x509.Certificate{
		SerialNumber: big.NewInt(7),
		Subject:      pkix.Name{CommonName: name},
	}, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("signing a certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encoding the key: %v", err)
	}
	pair, err := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatalf("assembling the pair: %v", err)
	}
	return pair
}

func counterValue(t *testing.T, metrics *monitor.Metrics, family, listener string) float64 {
	t.Helper()

	for _, gathered := range gather(t, metrics) {
		if gathered.GetName() != family {
			continue
		}
		for _, metric := range gathered.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "listener" && label.GetValue() == listener {
					return metric.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}
