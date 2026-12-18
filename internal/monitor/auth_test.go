package monitor

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/testroutes"
)

// theToken is the credential the guarded fixtures below are built with. It is
// long enough that a prefix of it is a plausible near-miss and short enough to
// read in a failure message.
const theToken = "a-control-plane-bearer-token"

// TestEveryControlRouteButTheProbesIsGuarded is the point of this file.
//
// It walks the router's own route tree rather than naming paths, so a route
// registered outside the guarded group fails here on the commit that adds it
// rather than at the next audit. A hand-written list would say what its author
// knew in September; the tree says what the binary does.
//
// Two routes are exempt, each with its own rule: /healthz answers anyone, and
// /readyz answers its status to anyone and keeps its reason behind the token
// (#798; readyz_auth_test.go holds the rest of that rule).
func TestEveryControlRouteButTheProbesIsGuarded(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking the control router: %v", err)
	}
	// Twenty at this tip: fourteen read routes, the origin's HEAD and MON-9's
	// five mutations. The floor is a sanity check on the walk itself — a
	// router that answered with an empty tree would pass every assertion below
	// it by checking nothing — so it moves up when routes are added and is
	// never lowered to make a change fit. It moved down once, from 22, when
	// #1512 removed four routes: the classic page, its stylesheet and its two
	// form POSTs, and added the two GETs the console's editor reads.
	if len(routes) < 20 {
		t.Fatalf("the control router walked to only %d routes (%v); the walk is not seeing the tree",
			len(routes), routes)
	}

	for _, route := range routes {
		response := request(t, handler, route, "")
		if route.Pattern == "/healthz" {
			if response.Code != http.StatusOK {
				t.Errorf("%s unauthenticated = %d, want %d: liveness must not need a credential",
					route, response.Code, http.StatusOK)
			}
			continue
		}
		if route.Pattern == "/readyz" {
			// This fixture admits no channel, so the node is not ready and has
			// a reason to withhold.
			if response.Code != http.StatusServiceUnavailable || response.Body.String() != "not ready\n" {
				t.Errorf("%s unauthenticated = %d %q, want %d %q: a readiness probe needs no credential "+
					"and is told the status and not the reason",
					route, response.Code, response.Body.String(), http.StatusServiceUnavailable, "not ready\n")
			}
			continue
		}
		if response.Code != http.StatusUnauthorized {
			t.Errorf("%s unauthenticated = %d, want %d — a control route was registered outside the guarded group",
				route, response.Code, http.StatusUnauthorized)
		}
	}
}

// TestEveryControlRouteAnswersWithTheToken is the walk's other half: a guard
// that rejected everything would pass the test above and serve nobody.
func TestEveryControlRouteAnswersWithTheToken(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking the control router: %v", err)
	}
	for _, route := range routes {
		if got := request(t, handler, route, theToken).Code; got == http.StatusUnauthorized {
			t.Errorf("%s with the configured token = %d, want anything but %d",
				route, got, http.StatusUnauthorized)
		}
	}
}

// TestEveryNonGetControlRouteIsOneOfTheDeclaredMutations is what
// TestTheOperatorSurfaceMutatesNothingButTheConfigDryRun became when MON-9
// landed, and it is the same property with one clause changed.
//
// Before M3 the property was "nothing on this listener mutates but the dry
// run", and the comment there said this list "is where its routes have to be
// declared" when ADR-0011's transactional mutation path arrived. It has
// arrived, so the list is declared — below, as data — and the property is now
// "nothing on this listener mutates but these". A sixth mutating route, or an
// eighth non-GET of any kind, still fails here on the commit that adds it.
//
// The walk is over *every* registered route rather than over the ones the
// console added, because the failure being guarded against is a route
// appearing anywhere on the control listener. It is the walk the guard test
// above asserts the guard over, for the same reason (internal/testroutes).
// It moved here from page_test.go when #1512 removed the page and its two
// form POSTs, which were on this list until then.
func TestEveryNonGetControlRouteIsOneOfTheDeclaredMutations(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	// POST /api/config/validate changes nothing — it runs the same config.Load
	// the signal handler runs and reports what would happen — but it is a POST
	// because the document is a body, so it is on this list as a dry run rather
	// than as a mutation.
	//
	// The five below are MON-9's transactions (handler.go, transaction.go), and
	// naming them here is deliberate friction: adding a mutating control route
	// means editing a test that says what the rule is, rather than widening a
	// rule by accident. The console edits through these five and no route of
	// its own (#1512).
	declared := map[testroutes.Route]string{
		{Method: http.MethodPost, Pattern: "/api/config/validate"}:         "the dry run: validates, changes nothing",
		{Method: http.MethodPut, Pattern: "/api/config"}:                   "MON-9: replace the whole document",
		{Method: http.MethodPut, Pattern: "/api/config/channels/{id}"}:     "MON-9: stage one channel",
		{Method: http.MethodDelete, Pattern: "/api/config/channels/{id}"}:  "MON-9: remove one channel",
		{Method: http.MethodPut, Pattern: "/api/config/templates/{id}"}:    "MON-9: stage one template",
		{Method: http.MethodDelete, Pattern: "/api/config/templates/{id}"}: "MON-9: remove one template",

		// The console's Restart (user, 2026-11-04): the node drains as on
		// SIGTERM and exits for its supervisor to start the binary on disk again.
		{Method: http.MethodPost, Pattern: "/api/node/restart"}: "the operator's restart: drain, exit, be started again",

		// The delivery origin through the control port, for the console's
		// player (#1511). HEAD is what the public listener answers on every
		// delivery URL, and it changes nothing.
		{Method: http.MethodHead, Pattern: "/origin/*"}: "the origin's HEAD, for the console's player",
	}

	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking the control router: %v", err)
	}
	// The guard test's floor, for its reason.
	if len(routes) < 20 {
		t.Fatalf("the control router walked to only %d routes (%v); the walk is not seeing the tree",
			len(routes), routes)
	}

	seen := make(map[testroutes.Route]bool, len(declared))
	for _, route := range routes {
		if _, ok := declared[route]; ok {
			seen[route] = true
			continue
		}
		if route.Method != http.MethodGet {
			t.Errorf("%s is registered on the control listener and is neither a GET nor one of the "+
				"declared mutations; every route that changes this node has to be named in this test",
				route)
		}
	}
	for route, why := range declared {
		if !seen[route] {
			t.Errorf("%s is declared here (%s) but is not registered; a rule about a route that does "+
				"not exist protects nothing", route, why)
		}
	}
}

// TestAnUnguardedNodeStillServesEveryRoute pins the loopback case. The
// middleware is mounted whether or not a credential is configured — a router
// with two shapes is a router whose developer-facing shape nobody tests — so
// "no token configured" has to mean "let through", not "reject".
func TestAnUnguardedNodeStillServesEveryRoute(t *testing.T) {
	handler, _ := controlWith(t, config.Load, nil, unguardedAuth(t, io.Discard))

	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking the control router: %v", err)
	}
	for _, route := range routes {
		if got := request(t, handler, route, "").Code; got == http.StatusUnauthorized {
			t.Errorf("%s on an unauthenticated node = %d; nothing configured a credential", route, got)
		}
	}
}

// TestEvery401IsTheSameBytes is the property the 401 body has to keep, and it is
// not "empty".
//
// It was empty until #68, on the reasoning that an unauthenticated caller has
// earned no detail. The reasoning is right and the conclusion was too strong:
// what an unauthenticated caller must not learn is anything that *varies* with
// what it presented, because a body that differs between a bad header and a bad
// token is an oracle in prose. A constant body leaks exactly as much as an empty
// one — nothing — and MON-3's UI means the other reader of this response is a
// human whose browser has just rendered it as the whole page.
//
// So the assertion is sameness across every shape of rejection, on more than one
// route, rather than emptiness.
func TestEvery401IsTheSameBytes(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	rejections := map[string][]string{
		"no header at all":         nil,
		"no scheme":                {"Authorization", theToken},
		"the wrong scheme":         {"Authorization", "Basic dXNlcjpwYXNz"},
		"bearer with no token":     {"Authorization", "Bearer"},
		"bearer with empty token":  {"Authorization", "Bearer "},
		"a near-miss token":        {"Authorization", "Bearer " + theToken[:len(theToken)-1] + "X"},
		"a token of another shape": {"Authorization", "Bearer " + strings.Repeat("z", 200)},
	}

	var first string
	for _, route := range []string{"/api/config", "/api/streams", "/", "/preview.jpg"} {
		for name, header := range rejections {
			response := do(t, handler, http.MethodGet, route, nil, header...)
			if response.Code != http.StatusUnauthorized {
				t.Errorf("%s with %s = %d, want %d", route, name, response.Code, http.StatusUnauthorized)
				continue
			}
			if got := response.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Errorf("%s with %s: WWW-Authenticate = %q, want %q", route, name, got, "Bearer")
			}

			body := response.Body.String()
			if first == "" {
				first = body
				continue
			}
			if body != first {
				t.Errorf("%s with %s answered a different body than the first rejection did.\n"+
					"A body that varies with what the caller presented is an oracle.\n got: %q\nwant: %q",
					route, name, body, first)
			}
		}
	}

	// Emptiness is what this test used to assert, and the blank browser page it
	// produced is #68. Pin the direction so a future "the body should carry
	// nothing" reading has to argue with this line rather than with a comment.
	if first == "" {
		t.Fatal("every 401 carried an empty body; a human who types this node's address into a " +
			"browser sees a blank page and is told neither what happened nor what to do (#68)")
	}
	if !strings.Contains(first, "bearer token") || !strings.Contains(first, "docs/runbook.md") {
		t.Errorf("the 401 body names neither the credential nor where the access model is written:\n%s", first)
	}
	// The way in without a token is a node bound to loopback with none, as the
	// user guide says: NewAuth refuses any other bind with none, so a node
	// "bound to a management interface with no token" cannot exist, and this
	// node, which has a token, answers 401 on loopback too (#673).
	if !strings.Contains(first, "bind the control listener to loopback with no token\n"+
		"and reach it directly or over a port-forward") {
		t.Errorf("the 401 body does not name loopback as the way in without a token:\n%s", first)
	}
}

// TestOnlyTheExactTokenIsAccepted covers the near-misses a comparison bug lets
// through. The prefix and the extension are the cases that matter: a comparison
// that stopped at the shorter of the two lengths would accept the first, and
// one that only compared a prefix would accept the second.
func TestOnlyTheExactTokenIsAccepted(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	presented := map[string]string{
		"the token itself":         theToken,
		"a prefix of the token":    theToken[:len(theToken)-1],
		"the token plus a suffix":  theToken + "x",
		"the same length, one bit": theToken[:len(theToken)-1] + "X",
		"empty":                    "",
		"whitespace-padded":        theToken + " ",
	}
	for name, token := range presented {
		t.Run(name, func(t *testing.T) {
			got := do(t, handler, http.MethodGet, "/api/config",
				nil, "Authorization", "Bearer "+token).Code

			want := http.StatusUnauthorized
			if token == theToken {
				want = http.StatusOK
			}
			if got != want {
				t.Errorf("/api/config with %s = %d, want %d", name, got, want)
			}
		})
	}
}

// TestOnlyTheBearerSchemeIsAccepted. The scheme is matched case-insensitively
// because RFC 7235 says schemes are; everything else about the header is not
// negotiable.
func TestOnlyTheBearerSchemeIsAccepted(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	headers := map[string]int{
		"Bearer " + theToken: http.StatusOK,
		"bearer " + theToken: http.StatusOK,
		"BEARER " + theToken: http.StatusOK,
		"Basic " + theToken:  http.StatusUnauthorized,
		theToken:             http.StatusUnauthorized,
		"Bearer":             http.StatusUnauthorized,
		"Bearer ":            http.StatusUnauthorized,
		"":                   http.StatusUnauthorized,
	}
	for header, want := range headers {
		got := do(t, handler, http.MethodGet, "/api/config", nil, "Authorization", header).Code
		if got != want {
			t.Errorf("Authorization: %q = %d, want %d", header, got, want)
		}
	}
}

// TestARejectionLogsTheRouteAndPeerAndNeitherCredential is the logging half of
// MON-10: an operator needs to know that something was refused, where, and by
// whom, and must never learn from the log what either side's token was — the
// log is the place a leaked credential lives longest.
func TestARejectionLogsTheRouteAndPeerAndNeitherCredential(t *testing.T) {
	var logged bytes.Buffer
	handler, _ := guardedControl(t, &logged)

	wrongToken := "the-wrong-token-entirely"
	do(t, handler, http.MethodGet, "/api/config", nil, "Authorization", "Bearer "+wrongToken)

	line := logged.String()
	for _, want := range []string{"/api/config", "192.0.2.10"} {
		if !strings.Contains(line, want) {
			t.Errorf("the rejection log does not mention %q:\n%s", want, line)
		}
	}
	for name, secret := range map[string]string{
		"the expected token":             theToken,
		"a prefix of the expected token": theToken[:8],
		"the presented token":            wrongToken,
		"a prefix of the presented one":  wrongToken[:8],
	} {
		if strings.Contains(line, secret) {
			t.Errorf("the rejection log leaks %s:\n%s", name, line)
		}
	}
}

// TestNewAuthRefusesANonLoopbackBindWithNoToken is MON-10's startup refusal.
// An open control plane found by an operator reading a WARN line they were not
// looking for is an open control plane; found by the node refusing to start, it
// is a five-minute fix.
//
// Every host below is one an operator wrote down, and since #44 moved the
// built-in bind to loopback that is the whole of the rule: the refusal is aimed
// at the deliberate act of binding wide, not at a document that said nothing.
// The empty host is in the list for the same reason as the other four and no
// longer because it is the default — TestTheBuiltInDefaultsStartUnguarded is
// what pins that half now. A change to a default is exactly the kind that
// widens a guard quietly, so the two are read together or neither means
// anything.
func TestNewAuthRefusesANonLoopbackBindWithNoToken(t *testing.T) {
	for _, host := range []string{"", "0.0.0.0", "10.1.2.3", "::", "example.internal"} {
		if _, err := NewAuth(config.ListenerConfig{Host: host, Port: 8080}, discardLogger()); err == nil {
			t.Errorf("NewAuth on host %q with no token succeeded; it must refuse to start", host)
			continue
		} else if !strings.Contains(err.Error(), "tokenRef") {
			t.Errorf("NewAuth on host %q says %q, which does not name the missing token", host, err)
		}
	}
}

// TestNewAuthRefusesANonLoopbackBindWithTLSAndNoToken is m3-node-at-scale's
// "TLS never makes the token optional". TLS says who the server is and keeps
// the bytes private; it says nothing about who the caller is, so a
// TLS-terminated control plane with no token is an open control plane with a
// certificate on it. NewAuth never reads the tls block, and that is the rule —
// the loader leaves this refusal to NewAuth (checkListeners in
// internal/config/load.go), so nothing else would catch a guard that learned
// to trust TLS.
func TestNewAuthRefusesANonLoopbackBindWithTLSAndNoToken(t *testing.T) {
	for _, termination := range []*config.TLSConfig{
		{Mode: config.TLSModeStatic, Cert: "/etc/open-origin/control.pem",
			KeyRef: &config.SecretRef{File: "/etc/open-origin/control.key"}},
		{Mode: config.TLSModeACME, Domains: []string{"control.example"}, Storage: "/var/lib/open-origin/acme"},
	} {
		for _, auth := range []*config.AuthConfig{nil, {Mode: "none"}} {
			cfg := config.ListenerConfig{Host: "0.0.0.0", Port: 8443, Auth: auth, TLS: termination}
			if _, err := NewAuth(cfg, discardLogger()); err == nil {
				t.Errorf("NewAuth on 0.0.0.0 with tls mode %q and auth %+v succeeded; TLS must not stand in for the token",
					termination.Mode, auth)
			} else if !strings.Contains(err.Error(), "tokenRef") {
				t.Errorf("NewAuth with tls mode %q says %q, which does not name the missing token", termination.Mode, err)
			}
		}
	}
}

// TestNewAuthAllowsLoopbackWithNoTokenAndSaysSo: the audience of 127.0.0.1 is
// already the host, so making a developer configure a token to run the binary
// buys nothing — but it is still a fact worth a line in the log.
func TestNewAuthAllowsLoopbackWithNoTokenAndSaysSo(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "::1", "localhost"} {
		var logged bytes.Buffer
		auth, err := NewAuth(config.ListenerConfig{Host: host, Port: 8080}, logger(&logged))
		if err != nil {
			t.Errorf("NewAuth on loopback host %q: %v", host, err)
			continue
		}
		if auth.required {
			t.Errorf("NewAuth on loopback host %q produced a guard; nothing configured one", host)
		}
		if !strings.Contains(logged.String(), "unauthenticated") {
			t.Errorf("NewAuth on loopback host %q logged nothing about being unauthenticated:\n%s",
				host, logged.String())
		}
		if !strings.Contains(logged.String(), "WARN") {
			t.Errorf("NewAuth on loopback host %q did not log at WARN:\n%s", host, logged.String())
		}
	}
}

// TestTheBuiltInDefaultsStartUnguarded is #44's decision, asserted against the
// same constructor that would refuse it.
//
// `open-origin serve` with no configuration file is the smallest smoke test the
// binary has, and for a while it exited non-zero: the built-in control bind was
// every interface, the built-in auth mode was "none", and NewAuth turned the
// combination away (#43, #44). The fix was the bind, not the rule — so this
// requires both halves at once. The default has to be loopback, which is the
// value; NewAuth has to accept it and say out loud that nothing is guarding it,
// which is the behaviour. Loading the real defaults rather than writing
// "127.0.0.1" here is the point: a schema edit that reopened the bind would
// fail here and not only in a golden file.
func TestTheBuiltInDefaultsStartUnguarded(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load() with no sources: %v", err)
	}
	if got, want := cfg.Listeners.Control.Address(), "127.0.0.1:8080"; got != want {
		t.Errorf("the built-in control bind is %q, want %q", got, want)
	}

	var logged bytes.Buffer
	auth, err := NewAuth(cfg.Listeners.Control, logger(&logged))
	if err != nil {
		t.Fatalf("a node keeping every built-in default refuses to start: %v", err)
	}
	if auth.required {
		t.Error("the built-in defaults produced a guard; nothing configured one")
	}
	if !strings.Contains(logged.String(), "unauthenticated") {
		t.Errorf("a node on the built-in defaults does not say it is unauthenticated:\n%s", logged.String())
	}
}

// TestNewAuthResolvesTheReferenceOnce covers both reference forms and the
// trailing newline every `echo secret > file` and secret mount leaves behind —
// a token that differs from the intended one by a "\n" fails in the least
// diagnosable way there is.
func TestNewAuthResolvesTheReferenceOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(theToken+"\n"), 0o600); err != nil {
		t.Fatalf("writing the token file: %v", err)
	}
	t.Setenv("OPEN_ORIGIN_TEST_CONTROL_TOKEN", theToken)

	refs := map[string]config.SecretRef{
		"env":  {Env: "OPEN_ORIGIN_TEST_CONTROL_TOKEN"},
		"file": {File: path},
	}
	for name, ref := range refs {
		t.Run(name, func(t *testing.T) {
			auth, err := NewAuth(bearerListener(ref), discardLogger())
			if err != nil {
				t.Fatalf("NewAuth: %v", err)
			}
			request := httptest.NewRequest(http.MethodGet, "/api/config", nil)
			request.Header.Set("Authorization", "Bearer "+theToken)
			if ok, reason := auth.Verify(request); !ok {
				t.Errorf("the resolved token does not accept itself: %s", reason)
			}
		})
	}
}

// TestNewAuthRefusesAReferenceItCannotResolve. No message carries a value: the
// value is the one thing that must not reach a log. Every message names the
// reference, which is what an operator has to fix, except an unset variable's,
// whose name may be the value (#799).
func TestNewAuthRefusesAReferenceItCannotResolve(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatalf("writing the empty token file: %v", err)
	}
	t.Setenv("OPEN_ORIGIN_TEST_EMPTY_TOKEN", "")

	refs := map[string]config.SecretRef{
		"an unset variable": {Env: "OPEN_ORIGIN_TEST_UNSET_TOKEN"},
		"an empty variable": {Env: "OPEN_ORIGIN_TEST_EMPTY_TOKEN"},
		"a missing file":    {File: filepath.Join(t.TempDir(), "absent")},
		"a whitespace file": {File: empty},
	}
	for name, ref := range refs {
		t.Run(name, func(t *testing.T) {
			_, err := NewAuth(bearerListener(ref), discardLogger())
			if err == nil {
				t.Fatalf("NewAuth with %s succeeded; an unresolvable reference must refuse", name)
			}
			// An unset variable's name may be a token pasted where the field
			// wants a name, so that one failure names no reference (#799).
			if unset := name == "an unset variable"; strings.Contains(err.Error(), ref.String()) == unset {
				t.Errorf("the failure names the reference %s: %t, want %t: %v", ref, unset, !unset, err)
			}
		})
	}
}

// TestAControlHandlerWithNoGuardIsNotAShape. A nil Auth is a composition-root
// mistake with two possible discovery points: this one, and the first guarded
// request in production after the node reported itself healthy. The test exists
// because the tempting third option — treating nil as "no credential" — would
// turn a forgotten field into a silently open control plane.
func TestAControlHandlerWithNoGuardIsNotAShape(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewControlHandler accepted a nil Auth; a handler with no guard must not be constructible")
		}
	}()
	NewControlHandler(Options{})
}

// guardedControl builds the control handler behind a real bearer credential,
// logging to w.
func guardedControl(t *testing.T, w io.Writer) (http.Handler, dependencies) {
	t.Helper()
	return controlWith(t, config.Load, nil, guardedAuth(t, w))
}

// guardedAuth is what a node with theToken configured runs with, logging to w.
func guardedAuth(t *testing.T, w io.Writer) *Auth {
	t.Helper()
	t.Setenv("OPEN_ORIGIN_TEST_CONTROL_TOKEN", theToken)

	auth, err := NewAuth(bearerListener(config.SecretRef{Env: "OPEN_ORIGIN_TEST_CONTROL_TOKEN"}), logger(w))
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	return auth
}

// unguardedAuth is what a loopback node with no configured token runs with.
func unguardedAuth(t *testing.T, w io.Writer) *Auth {
	t.Helper()

	auth, err := NewAuth(config.ListenerConfig{Host: "127.0.0.1", Port: 8080}, logger(w))
	if err != nil {
		t.Fatalf("NewAuth on loopback with no token: %v", err)
	}
	return auth
}

// bearerListener is a control listener guarded by ref. The host is loopback so
// that the startup refusal is not what the test ends up measuring.
func bearerListener(ref config.SecretRef) config.ListenerConfig {
	return config.ListenerConfig{
		Host: "127.0.0.1",
		Port: 8080,
		Auth: &config.AuthConfig{Mode: config.AuthModeBearer, TokenRef: &ref},
	}
}

func logger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func discardLogger() *slog.Logger { return logger(io.Discard) }

// request drives one walked route, filling in its parameters and presenting
// token when one is given.
func request(t *testing.T, handler http.Handler, route testroutes.Route, token string) *httptest.ResponseRecorder {
	t.Helper()

	// chi enumerates a Handle() registration as one route per method, so
	// route.Method is always a real method and /metrics is walked fourteen
	// times. That is not waste: a guard mounted on one verb and not another is
	// a bug this loop is the only thing looking for.
	var headers []string
	if token != "" {
		headers = []string{"Authorization", "Bearer " + token}
	}
	return do(t, handler, route.Method, route.Target(), nil, headers...)
}

// TestEveryShippedExampleStarts is the gate the examples were missing.
//
// Two tests already run every file under examples/ — TestExampleConfigsLoad
// through config.Load, and TestValidateEndpointAcceptsEveryShippedExample
// through the dry run an operator would use. Both pass on a document that makes
// the process refuse to start, because MON-10's rule is deliberately not in the
// loader: putting it there would reject every example and make /api/config/validate
// refuse configurations that are perfectly good for a loopback node.
//
// The consequence was a getting-started path that exited non-zero while
// `make check` stayed green. What was missing is not another validation — it is
// the startup path, which is the one thing an operator actually runs and the one
// thing no test did with these files. This closes that, and it closes it for the
// next startup-time rule as well as for this one.
func TestEveryShippedExampleStarts(t *testing.T) {
	// ha-profile.cue is the example that demonstrates the credential rather than
	// avoiding it, so resolving it is part of what this test proves.
	t.Setenv("OPEN_ORIGIN_CONTROL_TOKEN", theToken)

	const dir = "../../examples"
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	found := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".cue" {
			continue
		}
		found++
		t.Run(e.Name(), func(t *testing.T) {
			cfg, err := config.Load(config.FromFile(filepath.Join(dir, e.Name())))
			if err != nil {
				t.Fatalf("%s does not load:\n%v", e.Name(), err)
			}
			if _, err := NewAuth(cfg.Listeners.Control, logger); err != nil {
				t.Errorf("%s loads but the node refuses to start:\n%v", e.Name(), err)
			}
		})
	}
	if found == 0 {
		t.Errorf("no example configurations under %s", dir)
	}
}
