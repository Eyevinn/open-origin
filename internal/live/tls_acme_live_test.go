//go:build live

package live

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// MON-8 (c) end to end, against letsencrypt/pebble and never against a public
// CA. The whole lane is one scenario because the four things it proves are one
// certificate's life: it is obtained, it is served, its expiry is a series, and
// a restart does not ask for it again.
//
// It is outside `make live` and outside `make check`. The gate is TLS_ACME=1
// rather than the presence of pebble, following SCALE_SOAK and FILLER_SOAK: a
// lane that runs itself whenever a binary happens to be installed is a lane
// whose absence from a run is invisible.

// acmeCertificateValidity is what the pebble configuration below issues for,
// stated here because the assertion on the gauge is stated against it. It is
// pebble's own default (90 days) written down rather than inherited, so a
// pebble that changes its default fails this test instead of widening it.
const acmeCertificateValidity = 7776000 * time.Second

// pebbleOrderLine is what pebble logs once per certificate order, and
// pebbleRequestLine is what it logs once per request of any kind. The first is
// what this lane asserts on, because an order is what a rate limit counts and
// what tls.storage exists to avoid repeating. The second is only reported,
// because a restart is *not* silent towards the CA — ARI and OCSP stapling are
// both left at certmagic's defaults — and a lane that asserted silence would be
// asserting something this node does not do.
var (
	pebbleOrderLine   = regexp.MustCompile(`Added order .* to the db`)
	pebbleRequestLine = regexp.MustCompile(`-> calling handler\(\)`)
)

// acmeDirectoryField lifts tls.directory out of the rendered document, so the
// loopback check reads what the node was given rather than what this file meant
// to give it.
var acmeDirectoryField = regexp.MustCompile(`(?m)^\s*directory:\s*"([^"]+)"`)

func TestAnAcmeListenerObtainsACertificateOnceAndServesTheLadderOverTLS(t *testing.T) {
	if os.Getenv("TLS_ACME") != "1" {
		t.Skip("the ACME lane runs through `make tls-acme-live`; it needs pebble and it talks to a CA")
	}

	dir := t.TempDir()
	ca := newPebbleCA(t, dir)
	pebble := startPebble(t, dir, ca)

	storage := filepath.Join(dir, "acme")
	node := startAcmeNode(t, dir, pebble, storage)

	// Read out of the document the node was actually given, and read before the
	// node has been asked for anything. See requireLoopbackDirectory.
	requireLoopbackDirectory(t, node.config)

	// The certificate is pebble's to sign, so the client trusts pebble's issuing
	// root and nothing else — not the machine's trust store, and not the node's.
	client := &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				RootCAs:    pebble.issuingRoots(t),
				MinVersion: tls.VersionTLS12,
				ServerName: acmeDomain,
			},
		},
	}

	// The gauge first, and deliberately before anything has handshaked with the
	// public listener: /metrics is on the control listener, which is plaintext,
	// so reading it here proves the gauge is there from **bind**. An expiry
	// alarm over a series that appears only once somebody has connected cannot
	// fire on the node nobody has noticed is broken.
	//
	// A gauge that is merely present proves the collector runs; a gauge inside
	// the lifetime pebble was told to issue for proves it is reporting this
	// certificate.
	expiry := acmeExpiryGauge(t, node)
	remaining := time.Until(time.Unix(int64(expiry), 0))
	if remaining <= 0 || remaining > acmeCertificateValidity {
		t.Fatalf("open_origin_tls_certificate_expiry_seconds{listener=\"public\"} is %v from now, "+
			"outside the (0, %v] pebble issued for", remaining, acmeCertificateValidity)
	}

	playlist := fmt.Sprintf("https://127.0.0.1:%d/channels/ladder/hls/index.m3u8", node.public)
	body := getEventually(t, client, playlist, 30*time.Second)
	if !strings.Contains(body, "#EXTM3U") {
		t.Fatalf("the multivariant playlist served over TLS is not a playlist:\n%s", body)
	}

	// Storage first. A restarted node reads the certificate off disk, and the
	// CA hears nothing — which is the rate-limit protection tls.storage exists
	// for, and it is measured at the CA rather than inferred from the node.
	orders, requests := pebble.orders(), pebble.requests()
	if orders != 1 {
		t.Fatalf("pebble recorded %d orders for the first start, want exactly 1", orders)
	}
	node.restart(t)
	getEventually(t, client, playlist, 30*time.Second)
	if after := pebble.orders(); after != orders {
		t.Errorf("a restart cost %d further ACME orders; the certificate in %s was not used",
			after-orders, storage)
	}
	// Reported, not asserted. The claim this lane owns is "no order", and the
	// number below is what keeps anybody from reading that as "no traffic".
	t.Logf("the restart cost 0 ACME orders and %d further requests to the CA",
		pebble.requests()-requests)
	if restarted := acmeExpiryGauge(t, node); restarted != expiry {
		t.Errorf("the restarted node reports expiry %v, want the stored certificate's %v", restarted, expiry)
	}

	// And a renewal moves it. There is no way to ask certmagic to renew from
	// outside the process, so the lane does the one thing an operator can: it
	// takes the certificate out of storage and starts the node again, which is
	// the same code path a renewal takes to the CA. The wait is what makes the
	// assertion strict — pebble dates NotAfter from the moment of issuance, so
	// two certificates issued inside one second would compare equal.
	time.Sleep(2 * time.Second)
	removeStoredCertificates(t, storage)
	node.restart(t)
	getEventually(t, client, playlist, 30*time.Second)

	if renewed := acmeExpiryGauge(t, node); renewed <= expiry {
		t.Errorf("after a re-issue the expiry gauge is %v, want something later than %v", renewed, expiry)
	}
	if after := pebble.orders(); after != orders+1 {
		t.Errorf("pebble recorded %d orders after the re-issue, want %d", after, orders+1)
	}
}

// acmeDomain is the only name this lane orders a certificate for. It is
// "localhost" because pebble validates HTTP-01 by dialling the identifier
// itself, and localhost is the one name that resolves to the loopback address
// the node is bound to without a DNS server of its own in the lane.
const acmeDomain = "localhost"

// requireLoopbackDirectory reads the ACME directory out of the configuration
// document the node was handed and fails by name unless every address it
// resolves to is loopback.
//
// It is worth being exact about what this defends, because the obvious claim —
// "so nobody can copy this lane onto a public CA" — is not one a check inside
// the lane can make: a copy edits the file, and an edit can delete a check. What
// it does defend is the document, which is the thing an edit to this lane is
// most likely to touch and least likely to think about. Change the template in
// startAcmeNode, point `directory` at a staging endpoint to debug something, and
// the run stops here rather than registering an account with a real CA under
// whatever name the lane orders for.
//
// The real reason this lane cannot reach Let's Encrypt is structural and is not
// this function: the directory it uses is a pebble instance the test itself
// started, on a port the kernel chose.
func requireLoopbackDirectory(t *testing.T, configPath string) {
	t.Helper()

	document := string(readFileOrFail(t, configPath))
	match := acmeDirectoryField.FindStringSubmatch(document)
	if match == nil {
		t.Fatalf("%s names no acme directory; this check is reading the wrong thing", configPath)
	}
	directory := match[1]

	parsed, err := url.Parse(directory)
	if err != nil {
		t.Fatalf("the ACME directory %q is not a URL: %v", directory, err)
	}
	addresses, err := net.LookupHost(parsed.Hostname())
	if err != nil {
		t.Fatalf("resolving the ACME directory host %q: %v", parsed.Hostname(), err)
	}
	for _, address := range addresses {
		if ip := net.ParseIP(address); ip == nil || !ip.IsLoopback() {
			t.Fatalf("the ACME directory %s resolves to %s, which is not loopback. "+
				"This lane orders certificates for %q and must never reach a public CA.",
				directory, address, acmeDomain)
		}
	}
}

type pebbleServer struct {
	process      *Process
	directory    string
	pebbleCA     string
	managePort   int
	challenge    int
	manageClient *http.Client
}

// orders counts the certificate orders pebble has recorded since it started.
func (p *pebbleServer) orders() int {
	return len(pebbleOrderLine.FindAllString(processText(p.process), -1))
}

// requests counts everything pebble has been asked for, orders included. It is
// reported and never asserted on: see pebbleRequestLine.
func (p *pebbleServer) requests() int {
	return len(pebbleRequestLine.FindAllString(processText(p.process), -1))
}

// issuingRoots is the root pebble signs with, fetched from its management
// interface. It is generated per run, so it cannot be committed and nothing in
// this repository trusts it: only the client built in this test does.
func (p *pebbleServer) issuingRoots(t *testing.T) *x509.CertPool {
	t.Helper()

	target := fmt.Sprintf("https://127.0.0.1:%d/roots/0", p.managePort)
	resp, err := p.manageClient.Get(target)
	if err != nil {
		t.Fatalf("fetching pebble's issuing root from %s: %v", target, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading pebble's issuing root: %v", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		t.Fatalf("pebble's issuing root is not PEM:\n%s", raw)
	}
	return pool
}

// newPebbleCA writes the certificate pebble serves its own directory endpoint
// with. It is not the root pebble issues from — that one pebble generates
// itself — and the node trusts this one alone, through tls.trustedRoots.
func newPebbleCA(t *testing.T, dir string) string {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating pebble's key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "open-origin live pebble"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("signing pebble's certificate: %v", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("encoding pebble's key: %v", err)
	}

	certPath := filepath.Join(dir, "pebble.pem")
	writeFileOrFail(t, certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	writeFileOrFail(t, filepath.Join(dir, "pebble.key"),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	return certPath
}

func startPebble(t *testing.T, dir, caCert string) *pebbleServer {
	t.Helper()

	binary, err := exec.LookPath("pebble")
	if err != nil {
		t.Fatalf("make tls-acme-live needs pebble on PATH: %v\n"+
			"install it with: go install github.com/letsencrypt/pebble/v2/cmd/pebble@latest "+
			"(and put $(go env GOPATH)/bin on PATH)", err)
	}

	acme, manage, challenge := freePort(t), freePort(t), freePort(t)
	configPath := filepath.Join(dir, "pebble.json")
	writeFileOrFail(t, configPath, fmt.Appendf(nil, `{
  "pebble": {
    "listenAddress": "127.0.0.1:%d",
    "managementListenAddress": "127.0.0.1:%d",
    "httpPort": %d,
    "tlsPort": 0,
    "certificate": %q,
    "privateKey": %q,
    "profiles": {"default": {"description": "the open-origin live lane", "validityPeriod": %d}}
  }
}`, acme, manage, challenge, caCert, strings.TrimSuffix(caCert, ".pem")+".key",
		int(acmeCertificateValidity/time.Second)))

	process := startProcess(t, "pebble", binary, "-config", configPath)
	t.Cleanup(func() { stopProcess(process) })

	server := &pebbleServer{
		process:    process,
		directory:  fmt.Sprintf("https://127.0.0.1:%d/dir", acme),
		pebbleCA:   caCert,
		managePort: manage,
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(readFileOrFail(t, caCert))
	server.manageClient = &http.Client{
		Timeout:   10 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}},
	}

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(processText(process), "ACME directory available at") {
			// The challenge port is the node's to listen on, not pebble's:
			// pebble dials it, which is why it is in the node's configuration
			// too. Recorded here so a reader does not go looking for a pebble
			// listener on it.
			t.Logf("pebble: directory %s, management %d, dials the challenge on %d",
				server.directory, manage, challenge)
			server.challenge = challenge
			return server
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("pebble did not start:\n%s", processText(process))
	return nil
}

type acmeNode struct {
	process         *Process
	binary, config  string
	control, public int
}

func startAcmeNode(t *testing.T, dir string, pebble *pebbleServer, storage string) *acmeNode {
	t.Helper()

	node := &acmeNode{
		binary:  os.Getenv("OPEN_ORIGIN_BIN"),
		config:  filepath.Join(dir, "scenario.cue"),
		control: freePort(t),
		public:  freePort(t),
	}
	doc := fmt.Appendf(nil, `// MON-8 (c): the public origin obtains its own certificate from the pebble
// instance this lane started, and the control listener stays plaintext on
// loopback — which is the per-listener choice #TLS exists to express.
listeners: {
	control: {host: "127.0.0.1", port: %d}
	public: {
		host: "127.0.0.1"
		port: %d
		tls: {
			mode:          "acme"
			domains:       [%q]
			email:         "ops@example.com"
			challenge:     "http-01"
			storage:       %q
			directory:     %q
			challengePort: %d
			trustedRoots:  %q
		}
	}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true

// Declared rather than discovered, and with no feed at all: this lane is about
// a handshake, and a channel that goes on air on slate the moment it is
// declared (GEN-5, the cold-start shape) is a playlist to fetch over TLS
// without an ffmpeg in the picture. A frameRate and a resolution are what make
// that possible — a grid whose rate is discovered has nothing to synthesise
// slate against.
channels: ladder: {
	frameRate: "25"
	inputs: hi: {
		address: {transport: "udp", host: "127.0.0.1", port: %d}
		tracks: [{name: "v720", kind: "video", codec: "avc", resolution: "1280x720", bandwidth: 1800000}]
	}
	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "20s"
}
`, node.control, node.public, acmeDomain, storage, pebble.directory,
		pebble.challenge, pebble.pebbleCA, freePort(t))
	requireTimingInvariants(t, "tls-acme", doc)
	writeFileOrFail(t, node.config, doc)

	node.start(t)
	return node
}

func (n *acmeNode) start(t *testing.T) {
	t.Helper()

	n.process = startProcess(t, "open-origin", n.binary, "serve", "-config", n.config)
	t.Cleanup(func() { stopProcess(n.process) })

	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(processText(n.process), "open-origin serving") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the node did not start:\n%s", processText(n.process))
}

func (n *acmeNode) restart(t *testing.T) {
	t.Helper()

	stopProcess(n.process)
	n.start(t)
}

// acmeExpiryGauge reads the one sample MON-8 exports for the public listener.
func acmeExpiryGauge(t *testing.T, node *acmeNode) float64 {
	t.Helper()

	target := fmt.Sprintf("http://127.0.0.1:%d/metrics", node.control)
	resp, err := http.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s: %v", target, err)
	}
	const series = `open_origin_tls_certificate_expiry_seconds{listener="public"} `
	for line := range strings.SplitSeq(string(raw), "\n") {
		value, found := strings.CutPrefix(line, series)
		if !found {
			continue
		}
		seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			t.Fatalf("%s is %q, which is not a number", series, value)
		}
		return seconds
	}
	t.Fatalf("no %s on /metrics; a terminating listener exports one", series)
	return 0
}

// removeStoredCertificates empties certmagic's certificate directory and leaves
// the account key alone, which is what makes the next start a re-issue on the
// same ACME account rather than a new registration.
func removeStoredCertificates(t *testing.T, storage string) {
	t.Helper()

	certs := filepath.Join(storage, "certificates")
	if err := os.RemoveAll(certs); err != nil {
		t.Fatalf("removing %s: %v", certs, err)
	}
}

func getEventually(t *testing.T, client *http.Client, target string, timeout time.Duration) string {
	t.Helper()

	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		resp, err := client.Get(target)
		if err != nil {
			last = err.Error()
			time.Sleep(200 * time.Millisecond)
			continue
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil && resp.StatusCode == http.StatusOK {
			return string(body)
		}
		last = fmt.Sprintf("%d %s", resp.StatusCode, body)
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("GET %s never answered 200 within %v; last was %s", target, timeout, last)
	return ""
}

// freePort takes a loopback port the kernel chose and gives it straight back.
// This lane runs alone — it is its own make target, gated by TLS_ACME — so it
// does not need the reservation the parallel scenarios hand between themselves.
func freePort(t *testing.T) int {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("taking a port: %v", err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if err := listener.Close(); err != nil {
		t.Fatalf("releasing port %d: %v", port, err)
	}
	return port
}

func writeFileOrFail(t *testing.T, path string, body []byte) {
	t.Helper()

	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

func readFileOrFail(t *testing.T, path string) []byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return raw
}
