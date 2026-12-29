package output

import (
	"crypto/tls"
	"fmt"
	"os"

	"github.com/Eyevinn/open-origin/internal/config"
)

// StaticKeyPair loads a static-TLS listener's certificate and private key into
// the pair it terminates with: the certificate file read, the key's #SecretRef
// resolved, and the two checked against each other. It is everything a bind
// does with a static tls block before it builds the *tls.Config, and nothing
// more, so terminationConfig calls it at bind and the composition root calls it
// for every generation a reload, a transaction or a dry run brings (dev-641): a
// generation whose pair a start would refuse is refused while the node runs, by
// the same check.
//
// at is the block's document path ("listeners.public.tls"), so every error
// names the field an operator fixes: at.cert for a certificate that cannot be
// read, at.keyRef for a key that cannot be, and at for a pair that does not
// match. None quotes key material: the key is named by its reference, and
// x509KeyPair's errors describe the input's shape and never its bytes (OPS-5,
// DRM-8). The key is read once per call, never per connection.
func StaticKeyPair(at string, cfg *config.TLSConfig) (tls.Certificate, error) {
	if cfg.KeyRef == nil {
		return tls.Certificate{}, fmt.Errorf("%s: static tls with no key reference; config.Load should have refused this", at)
	}
	certPEM, err := os.ReadFile(cfg.Cert)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s.cert: reading the certificate: %w", at, err)
	}
	// ResolveSecret trims a file's trailing whitespace, which a PEM decode
	// ignores anyway.
	keyPEM, err := config.ResolveSecret(*cfg.KeyRef)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s.keyRef: %w", at, err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("%s: the certificate %s and key %s are not a pair: %w",
			at, cfg.Cert, cfg.KeyRef, err)
	}
	return pair, nil
}
