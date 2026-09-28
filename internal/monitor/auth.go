package monitor

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"

	"github.com/Eyevinn/fluxpackr/internal/config"
)

// Auth is the control plane's resolved credential (MON-10).
//
// SEC-1 moved /metrics, the effective configuration and /api/streams off the
// public origin, but separation is not authentication: anything that can reach
// the control listener can still read the most sensitive document the node
// holds. Auth is what turns "a different port" into "a different audience".
//
// It holds a digest, not the token. The token is read once — see NewAuth — and
// what survives into the running process is a SHA-256 of it, because the
// comparison a request performs is a digest comparison anyway (see Verify) and
// a process that never keeps the plaintext cannot leak it through a core dump,
// a struct printed in a panic, or a %+v in a log line nobody reviewed.
type Auth struct {
	// required is false when the configuration asked for no credential. That is
	// only reachable on a loopback bind — NewAuth refuses to produce it for any
	// other address — so an unguarded Auth is one whose audience is already the
	// host itself.
	required bool

	// expected is the SHA-256 of the configured token. The zero value is never
	// compared against anything: required gates the comparison.
	expected [sha256.Size]byte

	// name is the *reference* the token was resolved from — "env:NAME" or
	// "file:/path" — and is the one thing about this credential the process may
	// say out loud. MON-9's audit line names the actor of every configuration
	// transaction, and the actor an operator can act on is the reference they
	// rotate; the token itself never reaches a field here at all, which is the
	// property the paragraph above describes.
	name string

	logger *slog.Logger
}

// unattributed is the actor a transaction is recorded under on a node with no
// configured token. It is a sentence rather than an empty field, because an
// empty actor in an audit line reads as a line that forgot to record one; this
// records that there was nothing to record, and why (MON-10's loopback case).
const unattributed = "none: this control listener has no configured token"

// TokenName is what an audit line calls the credential a request arrived with:
// the reference it was resolved from, never the token and never a prefix of one.
//
// It is a method on Auth rather than something the middleware attaches to each
// request, because the token is resolved once at startup and there is exactly
// one of it. A per-request attribution would imply this listener can tell two
// callers apart, which a single bearer token cannot — an operator who needs that
// puts an authenticating proxy in front (MON-3, docs/runbook.md section 10).
func (a *Auth) TokenName() string {
	if !a.required {
		return unattributed
	}
	return a.name
}

// NewAuth resolves the control listener's credential once, at startup, and
// applies MON-10's rule about where an unguarded control plane is defensible.
//
// Resolution happens here and not per request on purpose. The token reference
// is an environment variable or a file (OPS-5), and a middleware that re-read
// either one on every request would put an unauthenticated caller in charge of
// how often this process opens a file, and would let a credential rotation take
// effect halfway through a scrape without anything recording that it had.
//
// The refusal is the load-bearing half. A control listener on a non-loopback
// address with no token is an open control plane, and the two ways to find that
// out are an operator reading a WARN line they were not looking for, or the
// node refusing to start. Only one of those is reliable. Loopback with no token
// is allowed and says so at WARN: the audience there is already the host, and
// making a developer set a token to run the binary on their laptop buys nothing
// and teaches the habit of putting the token somewhere convenient.
//
// A reference that cannot be resolved is a startup failure naming the
// reference — env:NAME or file:/path — and never its value. So is a reference
// that resolves to nothing: an empty expected token would accept every request
// that presented an empty one.
func NewAuth(cfg config.ListenerConfig, logger *slog.Logger) (*Auth, error) {
	auth := cfg.Auth
	if auth == nil || auth.Mode != config.AuthModeBearer {
		if !cfg.Loopback() {
			return nil, fmt.Errorf(
				"monitor: the control listener binds %s, which is not loopback, and no token is configured: "+
					"set listeners.control.auth.mode to %q with a tokenRef, or bind control on 127.0.0.1 (MON-10)",
				cfg.Address(), config.AuthModeBearer)
		}
		logger.Warn("the control plane is unauthenticated",
			"address", cfg.Address(),
			"detail", "reachable only from this host; any other bind address requires a token (MON-10)")
		return &Auth{logger: logger}, nil
	}

	// checkListeners has already refused mode "bearer" with no reference, so
	// this is a programming error rather than an operator's, and it must not be
	// a nil dereference.
	if auth.TokenRef == nil {
		return nil, fmt.Errorf("monitor: mode is %q with no token reference; config.Load should have refused this",
			config.AuthModeBearer)
	}

	token, err := resolveSecret(*auth.TokenRef)
	if err != nil {
		return nil, err
	}
	// SecretRef.String is the reference and never the value — it is what every
	// refusal above is already worded with — so keeping it is keeping the name
	// this credential is known by, not a piece of the secret.
	return &Auth{
		required: true,
		expected: sha256.Sum256([]byte(token)),
		name:     auth.TokenRef.String(),
		logger:   logger,
	}, nil
}

// resolveSecret reads the value a reference points at. It returns the value, so
// every caller of it is in this file and the value's lifetime is one
// constructor: NewAuth hashes it and drops it.
//
// The two branches trim differently, and the difference is not an oversight. A
// file reference is almost always a file an operator or a secret mount wrote
// with a trailing newline, and a token that differs from the intended one by a
// "\n" fails in the least diagnosable way there is. An environment variable is
// set by whoever set it, exactly, and trimming one would make a token
// containing deliberate whitespace unrepresentable.
func resolveSecret(ref config.SecretRef) (string, error) {
	switch {
	case ref.Env != "":
		value, ok := os.LookupEnv(ref.Env)
		if !ok {
			return "", fmt.Errorf("monitor: the control token reference %s names a variable "+
				"this process's environment does not set", ref)
		}
		if value == "" {
			return "", fmt.Errorf("monitor: the control token reference %s resolves to an empty token, "+
				"which would authenticate every request that presented one", ref)
		}
		return value, nil

	case ref.File != "":
		raw, err := os.ReadFile(ref.File)
		if err != nil {
			// err carries the path, which is the reference; it cannot carry the
			// contents, which is the secret.
			return "", fmt.Errorf("monitor: reading the control token from %s: %w", ref, err)
		}
		token := strings.TrimRight(string(raw), " \t\r\n")
		if token == "" {
			return "", fmt.Errorf("monitor: the control token reference %s resolves to an empty token, "+
				"which would authenticate every request that presented one", ref)
		}
		return token, nil
	}
	return "", fmt.Errorf("monitor: the control token reference is %s; "+
		"config.Load should have refused this", ref)
}

// Verify reports whether a request carries the expected credential, and why not
// when it does not. The reason is for the log and never reaches the client:
// telling a caller whether it got the header wrong or the token wrong is one
// more bit than an unauthenticated caller has earned.
//
// The comparison is over SHA-256 digests rather than over the tokens
// themselves, which is what keeps length from being an oracle.
// subtle.ConstantTimeCompare is only constant-time across inputs of one length
// — it returns 0 immediately when the lengths differ — so comparing the raw
// tokens would leak the expected token's length to anyone able to time a few
// thousand requests. Two digests are always 32 bytes.
//
// That the comparison is constant-time is held by `make conventions`, not by a
// test: swapping subtle.ConstantTimeCompare for bytes.Equal over the same two
// digests leaves every test in this repository green, because constant time is
// a timing property Go's testing cannot observe (#65, and the mutation register
// in docs/internal/archive/m2-operability-verification.md). The rule refuses, in this
// file, a variable-time comparison helper, a == or != over a credential or its
// digest, and a Verify that does not call subtle.ConstantTimeCompare at all. If
// you are here to change this line, change the rule in the same commit or the
// gate will tell you so.
func (a *Auth) Verify(r *http.Request) (bool, string) {
	if !a.required {
		return true, ""
	}
	presented, ok := bearerToken(r.Header.Get("Authorization"))
	if !ok {
		return false, "no bearer credential presented"
	}
	digest := sha256.Sum256([]byte(presented))
	if subtle.ConstantTimeCompare(digest[:], a.expected[:]) != 1 {
		return false, "the presented credential does not match"
	}
	return true, ""
}

// bearerToken pulls the credential out of an Authorization header. The scheme
// is matched case-insensitively because RFC 7235 says schemes are, and nothing
// else about the header is tolerated: a caller that sends something other than
// "Bearer <token>" is not a caller this control plane has a second format for.
func bearerToken(header string) (string, bool) {
	const scheme = "bearer "
	if len(header) <= len(scheme) || !strings.EqualFold(header[:len(scheme)], scheme) {
		return "", false
	}
	return header[len(scheme):], true
}

// middleware is the guard every control route but /healthz sits behind. It is
// registered once, on the group in NewControlHandler, rather than per route:
// remembering to guard each new route is the failure mode this exists to
// remove, and auth_test.go walks the router's own route tree to prove no route
// escaped.
//
// It is mounted even when no credential is configured. A group whose middleware
// list changes with the configuration is a router with two shapes, and the one
// that runs in a developer's loopback process would then be the one nobody
// tests.
func (a *Auth) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, reason := a.Verify(r)
		if ok {
			next.ServeHTTP(w, r)
			return
		}
		a.logger.Warn("control request rejected",
			"route", requestedRoute(r), "peer", r.RemoteAddr, "reason", reason)

		// WWW-Authenticate is what makes this a 401 rather than a 403: it names
		// the scheme a caller should retry with.
		w.Header().Set("WWW-Authenticate", "Bearer")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, unauthorized)
	})
}

// unauthorized is what a rejected request is told, and the whole of its design
// is that it is a constant.
//
// **Constant**, because Verify's reason must not reach the client: whether a
// caller got the header shape wrong or the token wrong is one more bit than an
// unauthenticated caller has earned, so every rejection this middleware writes
// is byte-identical (#29, SEC-1).
//
// **Not empty**, because of what an empty one does to the other caller. MON-3
// puts an operator UI on this listener, and a human who types the node's address
// into a browser arrives here: `Bearer` is not a scheme any browser prompts for,
// so the response *is* the page. With no body that page is blank, which is the
// one outcome that tells a person neither what happened nor what to do (#68).
//
// Saying so discriminates nothing. That this is a control listener is in the
// port; that it wants a bearer token is already in the header above; the access
// model is in the documentation. The text is the difference between a dead end
// and an instruction, and it is the same dead end for everyone.
const unauthorized = "401 Unauthorized\n" +
	"\n" +
	"This is a fluxpackr control listener. It authenticates with a bearer token, which is a\n" +
	"machine credential: no browser prompts for one and this node has no login page.\n" +
	"\n" +
	"To open the operator UI in a browser, either put a proxy in front that authenticates you\n" +
	"and sets the Authorization header, or reach a node whose control listener is bound to a\n" +
	"management interface with no token configured. See docs/runbook.md section 10.\n"

// maxLoggedRoute bounds what a rejected request can write to the log. The path
// is whatever the caller sent, and an unauthenticated stranger does not get to
// choose how many bytes this node commits to disk per request.
const maxLoggedRoute = 128

// requestedRoute names what a rejected request was aimed at.
//
// It is the request path and not chi's route pattern, which is not the obvious
// choice and was measured rather than assumed: a middleware mounted on a group
// runs before the group's sub-router has finished matching, so the pattern
// available here is the mount prefix — "/api/*" for every one of the three
// /api routes. That is precisely the distinction an operator reading the log
// needs. The path is truncated instead, and slog quotes it, so neither its
// length nor its contents are the caller's to dictate.
func requestedRoute(r *http.Request) string {
	path := r.URL.Path
	if len(path) > maxLoggedRoute {
		return path[:maxLoggedRoute] + "..."
	}
	return path
}
