package output

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// MON-8 (b), asserted against a certificate authority this test makes itself.
// Nothing here reaches the network, reads a fixture, or trusts the machine's
// trust store: the CA is generated into t.TempDir(), the leaf is signed by it,
// and the client is handed that one root and nothing else. A hermetic TLS test
// is the only kind worth having in a unit suite — one that borrows a real
// certificate expires, and one that skips verification asserts that a handshake
// happened rather than that the right one did.

// TestAStaticListenerTerminatesTLSAndStillNegotiatesHTTP2 is the second trap
// dev-139 was written around, and the reason this test looks at ALPN at all.
//
// http.Server.Serve configures HTTP/2 for a nil TLSConfig and, for a non-nil
// one, only when it lists "h2" in NextProtos. bind hands the server the
// configuration it terminates with, so the listener that gained TLS is also the
// one that can lose HTTP/2 — and lose it quietly: it still handshakes, still
// serves, and still satisfies every assertion about the certificate while
// speaking HTTP/1.1 to every client that asked for h2. So the protocol that was
// actually negotiated is the assertion here, and the certificate is only the
// precondition.
func TestAStaticListenerTerminatesTLSAndStillNegotiatesHTTP2(t *testing.T) {
	termination, roots := staticTermination(t)

	cfg := loopback(t)
	cfg.Public.TLS = termination
	listeners := startWith(t, cfg)

	resp, err := httpsClient(roots).Get("https://" + listeners.PublicAddr() + "/readyz")
	if err != nil {
		t.Fatalf("GET over TLS: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /readyz over TLS = %d, want %d", resp.StatusCode, http.StatusOK)
	}
	if resp.TLS == nil {
		t.Fatal("the response carries no TLS state, so the listener served plaintext")
	}
	if resp.TLS.Version < tls.VersionTLS12 {
		t.Errorf("negotiated TLS version 0x%04x, want at least TLS 1.2 (0x%04x)", resp.TLS.Version, tls.VersionTLS12)
	}
	if got := resp.TLS.NegotiatedProtocol; got != "h2" {
		t.Errorf("negotiated ALPN protocol %q, want \"h2\" — the *tls.Config the listener and the "+
			"server share lists no \"h2\" in NextProtos, so Serve never configured HTTP/2", got)
	}
	if got := resp.Proto; got != "HTTP/2.0" {
		t.Errorf("the response is %s, want HTTP/2.0", got)
	}

	// The control listener of the same pair took no tls block, and that is
	// MON-8's whole point: the modes are per listener, so terminating on the
	// origin does not terminate on the control plane.
	if code := status(t, listeners.ControlAddr(), "/readyz"); code != http.StatusOK {
		t.Errorf("the control listener answered %d over plaintext; a tls block on the public "+
			"listener must not move the other one", code)
	}
}

// TestAStaticListenerRefusesAClientThatOffersOnlyTLS11 is MON-8's "minimum TLS
// version defined" half. The floor is stated in terminationConfig rather than
// inherited, because a default is a decision nobody made and a decision nobody
// made is one a toolchain upgrade may unmake.
func TestAStaticListenerRefusesAClientThatOffersOnlyTLS11(t *testing.T) {
	termination, roots := staticTermination(t)

	cfg := loopback(t)
	cfg.Public.TLS = termination
	listeners := startWith(t, cfg)

	// MinVersion is named as well as MaxVersion: crypto/tls refuses a client
	// whose window is empty locally, and a local refusal would pass this test
	// while proving nothing about the server.
	conn, err := tls.Dial("tcp", listeners.PublicAddr(), &tls.Config{
		RootCAs:    roots,
		MinVersion: tls.VersionTLS10,
		MaxVersion: tls.VersionTLS11,
	})
	if err == nil {
		_ = conn.Close()
		t.Fatal("a client offering only TLS 1.1 completed a handshake; the listener has no version floor")
	}
	// "remote error" is the part worth pinning: it says the alert came from the
	// server, so the refusal is the listener's and not the client's own
	// configuration refusing to send the ClientHello.
	if !strings.Contains(err.Error(), "remote error") {
		t.Errorf("the TLS 1.1 handshake failed with %v, which is not a refusal by the server", err)
	}
}

// cipherPolicy is MON-8's "cipher policy" half, and the policy is Go's default
// suites (docs/runbook.md section 10): no listener sets CipherSuites. What a
// default can quietly unmake is what is pinned, as TLS 1.2 ClientHellos that
// each offer one suite. The accepted row is the control: without it, a refusal
// could be a certificate that serves no TLS 1.2 at all. The certificate is RSA,
// because an ECDSA one refuses an RSA key exchange whatever the policy says.
var cipherPolicy = []struct {
	suite    uint16
	accepted bool
}{
	{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256, true},
	{tls.TLS_RSA_WITH_AES_128_GCM_SHA256, false},     // RSA key exchange, out of the defaults since Go 1.22
	{tls.TLS_ECDHE_RSA_WITH_3DES_EDE_CBC_SHA, false}, // 3DES, out since Go 1.23
}

// TestAStaticListenerRefusesAClientThatOffersOnlyAnRSAKeyExchange is the
// policy against a bound static listener.
func TestAStaticListenerRefusesAClientThatOffersOnlyAnRSAKeyExchange(t *testing.T) {
	termination, roots := staticTerminationFor(t, rsaKey(t))

	cfg := loopback(t)
	cfg.Public.TLS = termination
	listeners := startWith(t, cfg)

	requireCipherPolicy(t, roots, "", func(client *tls.Config) error {
		conn, err := tls.Dial("tcp", listeners.PublicAddr(), client)
		if err == nil {
			_ = conn.Close()
		}
		return err
	})
}

// TestAnACMEListenerHoldsTheSameCipherPolicy: acmeTLSConfig starts from
// certmagic's *tls.Config rather than from one this package writes, so the
// policy holds there only while certmagic sets no CipherSuites either. The
// certificate is seeded into certmagic's cache, as in
// TestEveryHandshakeRecordsTheExpiryOfTheCertificateItServed, so the handshake
// runs certmagic's GetCertificate and no directory is needed.
func TestAnACMEListenerHoldsTheSameCipherPolicy(t *testing.T) {
	termination, roots := staticTerminationFor(t, rsaKey(t))
	pair, err := tls.LoadX509KeyPair(termination.Cert, termination.KeyRef.File)
	if err != nil {
		t.Fatalf("loading the generated pair: %v", err)
	}
	cache := certmagic.NewCache(certmagic.CacheOptions{
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return certmagic.NewDefault(), nil },
	})
	t.Cleanup(cache.Stop)
	magic := certmagic.New(cache, certmagic.Config{Storage: &certmagic.FileStorage{Path: t.TempDir()}})
	if _, err := magic.CacheUnmanagedTLSCertificate(context.Background(), pair, nil); err != nil {
		t.Fatalf("seeding certmagic's cache: %v", err)
	}
	server := acmeTLSConfig("public", magic, monitor.NewMetrics().RegisterTLS())

	requireCipherPolicy(t, roots, "localhost", func(client *tls.Config) error {
		serverSide, clientSide := net.Pipe()
		defer func() { _ = clientSide.Close() }()
		go func() {
			_ = tls.Server(serverSide, server).Handshake()
			_ = serverSide.Close()
		}()
		return tls.Client(clientSide, client).Handshake()
	})
}

// requireCipherPolicy runs every row of cipherPolicy through handshake. A
// refusal has to be a "remote error", for the TLS 1.1 test's reason: a client
// that refused locally would pass while proving nothing about the server.
func requireCipherPolicy(t *testing.T, roots *x509.CertPool, serverName string,
	handshake func(*tls.Config) error) {
	t.Helper()

	for _, row := range cipherPolicy {
		name := tls.CipherSuiteName(row.suite)
		err := handshake(&tls.Config{
			RootCAs:      roots,
			ServerName:   serverName,
			MinVersion:   tls.VersionTLS12,
			MaxVersion:   tls.VersionTLS12,
			CipherSuites: []uint16{row.suite},
		})
		switch {
		case row.accepted && err != nil:
			t.Errorf("a TLS 1.2 client offering only %s was refused (%v); the control row must handshake", name, err)
		case !row.accepted && err == nil:
			t.Errorf("a TLS 1.2 client offering only %s completed a handshake; Go's defaults exclude it, "+
				"so the listener set CipherSuites or a GODEBUG (tlsrsakex, tls3des) put it back", name)
		case !row.accepted && !strings.Contains(err.Error(), "remote error"):
			t.Errorf("the %s handshake failed with %v, which is not a refusal by the server", name, err)
		}
	}
}

// TestAStaticListenerTakesItsKeyFromEitherBranchOfASecretRef is why keyRef is
// the whole #SecretRef and not the {file: ...} branch alone. The schema's reason
// is that narrowing it prints the key an operator pasted (see the
// tls-static-key-literal config case); this is the other half — the env branch
// is not decorative, and a deployment that mounts its key as a variable rather
// than as a file binds.
func TestAStaticListenerTakesItsKeyFromEitherBranchOfASecretRef(t *testing.T) {
	termination, roots := staticTermination(t)

	key, err := os.ReadFile(termination.KeyRef.File)
	if err != nil {
		t.Fatalf("reading the generated key back: %v", err)
	}
	t.Setenv("OPEN_ORIGIN_TEST_TLS_KEY", string(key))
	termination.KeyRef = &config.SecretRef{Env: "OPEN_ORIGIN_TEST_TLS_KEY"}

	cfg := loopback(t)
	cfg.Public.TLS = termination
	listeners := startWith(t, cfg)

	resp, err := httpsClient(roots).Get("https://" + listeners.PublicAddr() + "/readyz")
	if err != nil {
		t.Fatalf("GET over TLS with an env-referenced key: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /readyz = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

// TestAStaticListenerBindsAKeyFileThatEndsInBlankLines pins what the key read
// does to a file's trailing whitespace. The key is read by config.ResolveSecret,
// which trims it (dev-458); a PEM decode never needed it, and a secret mount that
// appends newlines must still bind.
func TestAStaticListenerBindsAKeyFileThatEndsInBlankLines(t *testing.T) {
	termination, roots := staticTermination(t)

	key, err := os.ReadFile(termination.KeyRef.File)
	if err != nil {
		t.Fatalf("reading the generated key back: %v", err)
	}
	if !strings.HasSuffix(string(key), "-----\n") {
		t.Fatalf("the generated key does not end in a newline, so this test would not exercise the trim")
	}
	if err := os.WriteFile(termination.KeyRef.File, append(key, "\n\r\n \t\n"...), 0o600); err != nil {
		t.Fatalf("rewriting the key: %v", err)
	}

	cfg := loopback(t)
	cfg.Public.TLS = termination
	listeners := startWith(t, cfg)

	resp, err := httpsClient(roots).Get("https://" + listeners.PublicAddr() + "/readyz")
	if err != nil {
		t.Fatalf("GET over TLS with a key file ending in blank lines: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /readyz = %d, want %d", resp.StatusCode, http.StatusOK)
	}
}

// TestAnUnreadableCertificateFailsTheBindAndHoldsNoPort is the failure the wrap
// introduced. bind takes the port before it loads the certificate, so a
// certificate this process cannot read has to release it again — a failed start
// holding a port looks like a running node to anything that probes it, which is
// the invariant Bind's unwind exists for.
func TestAnUnreadableCertificateFailsTheBindAndHoldsNoPort(t *testing.T) {
	cfg := loopback(t)
	cfg.Control.Port = freePort(t)
	cfg.Control.TLS = &config.TLSConfig{
		Mode:   config.TLSModeStatic,
		Cert:   filepath.Join(t.TempDir(), "absent.pem"),
		KeyRef: &config.SecretRef{File: filepath.Join(t.TempDir(), "absent.key")},
	}

	if _, err := Bind(BindOptions{Listeners: cfg, Control: http.NewServeMux(), Public: http.NewServeMux()}); err == nil {
		t.Fatal("binding with a certificate that does not exist succeeded")
	} else if !strings.Contains(err.Error(), "control") {
		t.Errorf("the error does not say which listener failed: %v", err)
	}
	requirePortIsFree(t, "control", cfg.Control.Port)
}

// staticTermination generates a CA and a leaf into t.TempDir() and returns the
// tls block a listener binds with, plus the one root a client should trust.
//
// The chain is written leaf first, which is what #TLS's cert field documents and
// what every server expects; the key is PKCS#8, which is what a deployment's
// secret store hands out. Both are what an operator would actually have on
// disk, so the test exercises the file reading as well as the handshake.
func staticTermination(t *testing.T) (*config.TLSConfig, *x509.CertPool) {
	t.Helper()

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating the leaf key: %v", err)
	}
	return staticTerminationFor(t, leafKey)
}

// rsaKey is a leaf key for the tests that need an RSA certificate.
func rsaKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generating an RSA key: %v", err)
	}
	return key
}

// staticTerminationFor is staticTermination with the leaf key chosen by the
// caller; the CA stays ECDSA, because what a handshake negotiates depends on
// the leaf alone.
func staticTerminationFor(t *testing.T, leafKey crypto.Signer) (*config.TLSConfig, *x509.CertPool) {
	t.Helper()

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating the CA key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "open-origin test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("signing the CA certificate: %v", err)
	}
	ca, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parsing the CA certificate: %v", err)
	}

	leafDER, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}, ca, leafKey.Public(), caKey)
	if err != nil {
		t.Fatalf("signing the leaf certificate: %v", err)
	}

	leafKeyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	if err != nil {
		t.Fatalf("encoding the leaf key: %v", err)
	}

	dir := t.TempDir()
	certPath := filepath.Join(dir, "origin.pem")
	keyPath := filepath.Join(dir, "origin.key")
	writePEM(t, certPath, []*pem.Block{
		{Type: "CERTIFICATE", Bytes: leafDER},
		{Type: "CERTIFICATE", Bytes: caDER},
	})
	writePEM(t, keyPath, []*pem.Block{{Type: "PRIVATE KEY", Bytes: leafKeyDER}})

	roots := x509.NewCertPool()
	roots.AddCert(ca)

	return &config.TLSConfig{
		Mode:   config.TLSModeStatic,
		Cert:   certPath,
		KeyRef: &config.SecretRef{File: keyPath},
	}, roots
}

func writePEM(t *testing.T, path string, blocks []*pem.Block) {
	t.Helper()

	var out []byte
	for _, block := range blocks {
		out = append(out, pem.EncodeToMemory(block)...)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// httpsClient trusts the generated root and nothing else, and asks for h2 the
// way a real client does. ForceAttemptHTTP2 is what makes a custom
// TLSClientConfig and HTTP/2 coexist: without it net/http declines to upgrade a
// transport whose TLS configuration it did not build.
func httpsClient(roots *x509.CertPool) *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				RootCAs:    roots,
				MinVersion: tls.VersionTLS12,
				NextProtos: []string{"h2", "http/1.1"},
			},
		},
	}
}

// startWith is start() for a configuration the test built itself, which is what
// a tls block requires: loopback() is the plaintext pair every other test in
// this package binds.
func startWith(t *testing.T, cfg config.ListenersConfig) *Listeners {
	t.Helper()

	listeners, err := Bind(BindOptions{Listeners: cfg, Control: controlRoutes(), Public: controlRoutes()})
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
		defer cancel()
		_ = drainBoth(ctx, listeners)
		<-served
	})
	return listeners
}
