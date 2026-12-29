package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This file is dev-641's static-TLS half. A start loads a static listener's pair
// (output.StaticKeyPair, through terminationConfig): it reads the certificate,
// resolves the key and checks the two match, and refuses to start over any of
// the three. A running node checked none of them before dev-641 and then only
// that the key was readable, so a garbage key, a missing certificate or a
// mismatched pair was accepted live and stopped the next start. It is now
// loaded live by the same function, by dev-608's precedent: a start's check on a
// value, run live. Since dev-648 that refuses only a pair the edit adds or
// changes; a pair the edit leaves as it was that breaks on disk is applied with
// a warning, which is what lets a rotation go one file at a time.

func TestAStaticTLSPairAStartWouldRefuseIsRefusedLive(t *testing.T) {
	for _, c := range []struct {
		name string
		// field is what the refusal or the warning says besides the block's
		// path, listeners.public.tls.
		field string
		// breakPair turns a good pair into one a start refuses.
		breakPair func(t *testing.T, cert, key string)
	}{
		{"a garbage key", "are not a pair", func(t *testing.T, _, key string) {
			writeFile(t, key, "garbage-that-is-no-key")
		}},
		{"a missing certificate", "listeners.public.tls.cert", func(t *testing.T, cert, _ string) {
			if err := os.Remove(cert); err != nil {
				t.Fatal(err)
			}
		}},
		{"a mismatched pair", "are not a pair", func(t *testing.T, _, key string) {
			_, otherKey := selfSignedPair(t)
			writeFile(t, key, otherKey)
		}},
	} {
		for _, arrival := range strictSecretArrivals {
			for _, changed := range []bool{true, false} {
				arm := map[bool]string{true: "changed", false: "unchanged"}[changed]
				t.Run(c.name+"/"+arrival+"/"+arm, func(t *testing.T) {
					certPEM, keyPEM := selfSignedPair(t)
					cert, key := pairFiles(t, certPEM, keyPEM)
					document := staticTLSDocument(cert, key)
					// burst wires resolveGeneration, as serve does; the rig
					// binds no public listener, and the check needs none.
					node := newReapplyNode(t, reapplyRig{document: document, burst: true})

					var said string
					if changed {
						// The edit points the block at a pair a start refuses (dev-608).
						newCert, newKey := pairFiles(t, certPEM, keyPEM)
						c.breakPair(t, newCert, newKey)
						said = node.refuseEdit(t, arrival, staticTLSDocument(newCert, newKey))
					} else {
						// The pair the block names breaks behind the node (dev-648).
						c.breakPair(t, cert, key)
						said = node.warnGeneration(t, arrival)
					}
					if !strings.Contains(said, c.field) || !strings.Contains(said, "listeners.public.tls") {
						t.Errorf("the answer does not name %q:\n%s", c.field, said)
					}
					for _, material := range []string{strings.Split(keyPEM, "\n")[1], "garbage-that-is-no-key"} {
						if strings.Contains(said, material) {
							t.Errorf("the answer quotes key material (OPS-5):\n%s", said)
						}
					}
				})
			}
		}
	}
}

// TestACertificateRotatedOneFileAtATimeRefusesNoEdit is dev-648's rotation case. An
// operator replaces a static pair one file at a time — the certificate, then
// the key, or the key first — while unrelated edits keep arriving. Between the
// two writes the pair on disk does not match, and under dev-641's rule every one of
// those edits was refused until the second file landed. Now none is: each is
// applied, the one that lands mid-rotation with a warning, and the one after it
// with none.
func TestACertificateRotatedOneFileAtATimeRefusesNoEdit(t *testing.T) {
	for _, certFirst := range []bool{true, false} {
		t.Run(map[bool]string{true: "certificate first", false: "key first"}[certFirst], func(t *testing.T) {
			oldCert, oldKey := selfSignedPair(t)
			cert, key := pairFiles(t, oldCert, oldKey)
			node := newReapplyNode(t, reapplyRig{document: staticTLSDocument(cert, key), burst: true})
			newCert, newKey := selfSignedPair(t)

			first, second := func() { writeFile(t, cert, newCert) }, func() { writeFile(t, key, newKey) }
			if !certFirst {
				first, second = second, first
			}
			for i, step := range []func(){first, second} {
				step()
				response := node.put(t, fmt.Sprintf(`{heartbeatInterval: "%dh"}`, i+2))
				if response.Code != http.StatusOK {
					t.Fatalf("an unrelated edit after rotation step %d = %d, want %d: %s",
						i+1, response.Code, http.StatusOK, response.Body)
				}
				warned := strings.Contains(response.Body.String(), `"warnings"`)
				if mid := i == 0; warned != mid {
					t.Errorf("after rotation step %d the edit's answer carries a warning: %t, want %t:\n%s",
						i+1, warned, mid, response.Body)
				}
			}
			if generation := node.configs.Generation(); generation != 3 {
				t.Errorf("two unrelated edits during a rotation left generation %d, want 3", generation)
			}
		})
	}
}

// staticTLSDocument is a node whose public listener terminates static TLS with
// the pair at cert and key.
func staticTLSDocument(cert, key string) string {
	return reapplyDocument + fmt.Sprintf(
		"\nlisteners: public: tls: {mode: \"static\", cert: %q, keyRef: file: %q}\n", cert, key)
}

// pairFiles writes a certificate and its key to files of the test's own.
func pairFiles(t *testing.T, certPEM, keyPEM string) (cert, key string) {
	t.Helper()
	dir := t.TempDir()
	cert, key = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	writeFile(t, cert, certPEM)
	writeFile(t, key, keyPEM)
	return cert, key
}

// selfSignedPair is a fresh certificate and its private key, PEM-encoded.
func selfSignedPair(t *testing.T) (certPEM, keyPEM string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "origin.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})),
		string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
}

// writeFile writes content to path, or fails the test.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
