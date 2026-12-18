package output

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/caddyserver/certmagic"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
)

// acmeObtainTimeout caps how long bind will wait for certmagic, on top of
// whatever deadline the caller passed.
//
// It is a bound and not a budget. A node whose certificate is already in
// tls.storage orders nothing, so the only run that can spend this is a first
// start or a start whose stored certificate has expired. Two minutes is long
// enough for an HTTP-01 round trip against a CA under load and short enough
// that a supervisor learns the node is not coming up, rather than watching a
// process that has bound no port sit there.
//
// What a stored certificate does *not* buy is silence towards the CA, and the
// distinction is worth keeping straight because it is easy to overclaim. Both
// ARI and OCSP stapling are left at certmagic's defaults, so loading a stored
// certificate still fetches an OCSP staple when the stored one is absent or
// stale, and still issues an ACME renewalInfo GET against the directory when
// the stored ARI needs refreshing. Neither is an order, and orders are what a
// rate limit counts.
const acmeObtainTimeout = 2 * time.Minute

// acmeTermination is MON-8 (c): the *tls.Config for a listener that obtains and
// renews its own certificate, and the function that stops the maintenance
// goroutine behind it.
//
// certmagic's types stop here (NFR-10). What leaves this function is a
// *tls.Config and a func(), which is exactly what the static branch produces —
// one code path, three configurations (AD-2): bind wraps the same net.Listen in
// the same tls.NewListener whichever branch built the value.
//
// The exchange is synchronous and a failure fails the bind, releasing the port.
// Asynchronous would mean a node that was asked for ACME, reported itself
// started, and serves a handshake failure to every client until somebody reads
// a log — which is the outcome the loader refuses a plaintext downgrade to
// prevent, arriving by a different road. A node whose certificate is already in
// tls.storage places no order, which is the point of requiring storage and is
// the thing a rate limit counts; see acmeObtainTimeout for what it still asks
// the CA.
//
// On logging: certmagic v0.25.4 takes a *zap.Logger on Config.Logger and this
// node's posture is stdlib slog (MON-1). Logger is deliberately left nil, so
// certmagic logs its own diagnosis in its own format to stderr, and the node
// logs the outcome it cares about through its own logger below. A zap-to-slog
// bridge was the alternative and it is worse twice over: it puts zap into this
// package's imports to re-encode fields nobody reads programmatically, and the
// thing an alarm reads is open_origin_tls_renewal_failures_total either way. See
// docs/internal/archive/m3-node-at-scale-verification.md.
// ctx is the caller's deadline for the whole exchange, capped by
// acmeObtainTimeout. It is a parameter rather than a constant because certmagic
// retries a failed obtain on a backoff measured in minutes and then hours, so
// this deadline — and nothing else — is what decides when a node that cannot
// get a certificate gives up and says so.
func acmeTermination(ctx context.Context, name string, cfg *config.TLSConfig, logger *slog.Logger,
	series *monitor.TLS) (*tls.Config, func(), error) {

	// config.Load requires both, so reaching either of these means a
	// hand-built ListenerConfig — the same case the static branch's nil KeyRef
	// covers. They are guards and not validation: an empty Domains would index
	// out of range below, and an empty Storage would put the account key under
	// whatever directory the process started in.
	if len(cfg.Domains) == 0 {
		return nil, nil, fmt.Errorf("output: the %s listener asks for acme tls with no domains", name)
	}
	if cfg.Storage == "" {
		return nil, nil, fmt.Errorf("output: the %s listener asks for acme tls with no storage directory", name)
	}
	if cfg.Email == "" {
		// The one guard here that is not merely defensive. certmagic's
		// synchronous obtain is an interactive one, and with no contact and no
		// account in storage it prompts for an address on stdin. Under a
		// supervisor stdin is closed, the prompt reads end-of-file, and the node
		// registers an account with no contact at all, so the CA has nowhere to
		// send the expiry warning.
		return nil, nil, fmt.Errorf("output: the %s listener asks for acme tls with no account email", name)
	}

	roots, err := acmeTrustedRoots(cfg.TrustedRoots)
	if err != nil {
		return nil, nil, fmt.Errorf("output: the %s listener's acme trustedRoots %s: %w", name, cfg.TrustedRoots, err)
	}

	var magic *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{
		// The cache renews what it holds, so it has to be able to find the
		// configuration that manages each certificate. There is one here.
		GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return magic, nil },
	})
	magic = certmagic.New(cache, certmagic.Config{
		Storage: &certmagic.FileStorage{Path: cfg.Storage},
		OnEvent: func(_ context.Context, event string, data map[string]any) error {
			if event != "cert_failed" {
				return nil
			}
			series.RenewalFailed(name)
			logger.Error("this listener could not obtain or renew its certificate (MON-8)",
				"listener", name,
				"identifier", data["identifier"],
				"renewal", data["renewal"],
				"error", fmt.Sprint(data["error"]))
			return nil
		},
	})
	magic.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(magic, certmagic.ACMEIssuer{
		CA:     cfg.Directory,
		Email:  cfg.Email,
		Agreed: true,
		// challenge is http-01 and only http-01 (#TLS), so the other two
		// solvers are off rather than merely unconfigured: a TLS-ALPN solver
		// left on would answer on this listener for a challenge the document
		// did not ask for.
		DisableTLSALPNChallenge: true,
		AltHTTPPort:             cfg.ChallengePort,
		TrustedRoots:            roots,
	})}

	ctx, cancel := context.WithTimeout(ctx, acmeObtainTimeout)
	defer cancel()

	stop := sync.OnceFunc(cache.Stop)
	if err := magic.ManageSync(ctx, cfg.Domains); err != nil {
		stop()
		return nil, nil, fmt.Errorf("output: the %s listener could not obtain a certificate for %v: %w",
			name, cfg.Domains, err)
	}
	// The gauge exists from bind rather than from the first handshake. An
	// expiry alarm over a series that is absent until somebody connects is an
	// alarm that cannot fire on the node nobody has noticed is broken.
	if cert, err := magic.CacheManagedCertificate(ctx, cfg.Domains[0]); err == nil && cert.Leaf != nil {
		series.Expires(name, cert.Leaf.NotAfter)
	}
	logger.Info("this listener terminates TLS with a certificate it manages itself (MON-8)",
		"listener", name, "domains", cfg.Domains, "storage", cfg.Storage, "directory", cfg.Directory)

	return acmeTLSConfig(name, magic, series), stop, nil
}

// acmeTLSConfig is certmagic's own *tls.Config with the two things this node
// adds to it. It is a function of its own so that both are reachable from a
// test without an ACME exchange, which is the only way either of them is
// reachable at all: everything above this line needs a directory to talk to.
//
// NextProtos. certmagic's TLSConfig carries acme-tls/1 alone, and its own
// documentation says to leave that value intact. h2 is appended for the reason
// the static branch states it: http.Server configures HTTP/2 for a non-nil
// TLSConfig only if it lists h2, so a listener built without this line
// handshakes, serves, and silently drops the HTTP/2 it would have had. Server
// order decides ALPN, so a browser offering h2 and http/1.1 never matches the
// acme-tls/1 in front of them.
//
// GetCertificate. The wrapper is what keeps the expiry gauge honest across an
// in-process renewal, and that is a case no restart can stand in for: certmagic
// replaces the cached certificate in the background and this process does not
// restart, so a gauge written only at bind would go on reporting the expiry of a
// certificate this listener stopped serving hours ago.
func acmeTLSConfig(name string, magic *certmagic.Config, series *monitor.TLS) *tls.Config {
	termination := magic.TLSConfig()
	termination.MinVersion = tls.VersionTLS12
	termination.NextProtos = append(termination.NextProtos, "h2", "http/1.1")

	managed := termination.GetCertificate
	termination.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := managed(hello)
		if cert != nil && cert.Leaf != nil {
			series.Expires(name, cert.Leaf.NotAfter)
		}
		return cert, err
	}
	return termination
}

// acmeTrustedRoots reads the PEM bundle a deployment trusts for its ACME
// directory, and only for that: nil — the platform's own trust store — is what
// a public CA wants and what an unset field means.
func acmeTrustedRoots(path string) (*x509.CertPool, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("reading it: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(raw) {
		// The file is named and its contents are not. A root is not a secret,
		// but quoting a file this process failed to parse is how a log line
		// learns to quote the file beside it (OPS-5).
		return nil, errors.New("holds no PEM certificate this build can parse")
	}
	return pool, nil
}
