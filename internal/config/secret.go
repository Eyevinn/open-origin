package config

import (
	"fmt"
	"os"
	"strings"
)

// The one resolver for a #SecretRef, and the reason it is here.
//
// Two private copies of this existed before the contribution doors — one in
// internal/output (a TLS private key, read at bind) and one in
// internal/monitor (the control-plane bearer token, read at startup) — and the
// note beside them said the duplication was waiting for a third caller before
// it earned a home. m3-contribution is that caller three times over: an SRT
// passphrase, an eRTMP stream key and a CMAF-Ingest credential are all
// #SecretRefs, and each of the three doors needs the value resolved once, at
// bind, by the composition root.
//
// It lives in this package, beside the SecretRef type, because that is the one
// place all three callers can already reach. **internal/ingest must not import
// internal/config** — this package imports internal/ingest for the transport
// registry, so the edge only goes one way (see internal/ingest/limits.go's
// header and registry.go's). That is not a limitation the resolver has to work
// around, it is the shape of the answer: the composition root resolves a
// reference and hands the *bytes* to the transport, so a credential exists in
// internal/ingest as a []byte with no idea where it came from, and a log line
// there cannot name a reference it does not hold.
//
// internal/output's copy has since been folded into this one (#458), so one
// private copy remains: internal/monitor/auth.go's resolveSecret, which differs
// from this by refusing an empty token.

// ResolveSecret reads the value a reference points at, or reports why it could
// not without quoting anything it read.
//
// No error it returns carries the value — only ref.String(), which is
// "env:NAME" or "file:/path" and is the name the credential is known by rather
// than a piece of it (OPS-5, DRM-8). That is the property every caller of this
// leans on when it puts a resolution failure in a startup log.
//
// **A file reference is trimmed of trailing whitespace and an environment
// variable is not**, and the asymmetry is the point rather than an oversight. A
// file holding a secret is almost always a file an operator or a secret mount
// wrote with a trailing newline, and a passphrase that differs from the
// intended one by a "\n" fails in the least diagnosable way there is: the peer
// is refused, both sides believe they agree, and nothing in either log is
// wrong. An environment variable is set by whoever set it, exactly, and
// trimming one would make a credential with deliberate whitespace in it
// unrepresentable.
//
// An empty result is returned rather than refused. What an empty credential
// means is the caller's to decide and the two existing callers disagree
// already: an empty bearer token would authenticate every request that
// presented one, which internal/monitor refuses outright, while an empty SRT
// passphrase is simply an unencrypted door — a thing an operator may
// legitimately ask for elsewhere in the same document. A resolver that picked
// one of those answers would be making a policy decision inside an I/O
// function.
func ResolveSecret(ref SecretRef) ([]byte, error) {
	switch {
	case ref.Env != "":
		value, set := os.LookupEnv(ref.Env)
		if !set {
			return nil, fmt.Errorf(
				"config: the reference %s names a variable this process's environment does not set", ref)
		}
		return []byte(value), nil

	case ref.File != "":
		raw, err := os.ReadFile(ref.File)
		if err != nil {
			// err carries the path, which is the reference; it cannot carry
			// the contents, which is the secret.
			return nil, fmt.Errorf("config: reading %s: %w", ref, err)
		}
		return []byte(strings.TrimRight(string(raw), " \t\r\n")), nil
	}

	// Exactly one field is set or the schema refused the document, so this is
	// a hand-built SecretRef rather than an operator's mistake — and refusing
	// is the only safe answer, because the alternative is a door that was asked
	// for a credential and admits without one.
	return nil, fmt.Errorf("config: the reference is %s; Load should have refused this", ref)
}
