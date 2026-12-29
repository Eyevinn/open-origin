package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// TestServeRefusesAnOpenControlPlane is MON-10's startup refusal seen from the
// outside: the exit code and the message an operator actually gets.
//
// It is asserted here and not only at monitor.NewAuth because the refusal's
// whole value is that it is terminal. A rule that returns an error nobody
// propagates is a WARN line with extra steps, and the failure would look
// identical to a healthy start right up until someone read the log.
//
// The refusal happens before anything binds, so this test takes no port.
func TestServeRefusesAnOpenControlPlane(t *testing.T) {
	path := writeConfig(t, `
listeners: control: {
	host: "0.0.0.0"
	port: 39411
}
`)

	stdout, stderr, code := refuse(t, path)

	if code == exitOK {
		t.Fatalf("serve exited %d with an unauthenticated control plane on 0.0.0.0; it must refuse", code)
	}
	if stdout != "" {
		t.Errorf("a refused start wrote to stdout: %q", stdout)
	}
	for _, want := range []string{"tokenRef", "0.0.0.0:39411", "MON-10"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("the refusal does not mention %q:\n%s", want, stderr)
		}
	}
}

// TestServeRefusesATokenReferenceItCannotResolve: the token is named, the
// variable is not — an unset variable's name may be the token itself, pasted
// where the field wants a name (OPS-5, dev-799).
func TestServeRefusesATokenReferenceItCannotResolve(t *testing.T) {
	path := writeConfig(t, `
listeners: control: {
	host: "0.0.0.0"
	port: 39412
	auth: {
		mode: "bearer"
		tokenRef: env: "OPEN_ORIGIN_TEST_UNSET_CONTROL_TOKEN"
	}
}
`)

	_, stderr, code := refuse(t, path)

	if code == exitOK {
		t.Fatalf("serve exited %d with an unresolvable token reference; it must refuse", code)
	}
	if !strings.Contains(stderr, "the control token") || strings.Contains(stderr, "OPEN_ORIGIN_TEST_UNSET_CONTROL_TOKEN") {
		t.Errorf("the refusal does not name the control token, or names the unset variable:\n%s", stderr)
	}
}

// refuse runs `serve` against a document it is supposed to refuse, and requires
// it to come back.
//
// The deadline is the point. A refusal that has stopped refusing does not fail
// by returning the wrong exit code — it fails by never returning at all,
// because the node it should have turned away starts and serves until the test
// binary's own timeout ten minutes later. That is a hung suite rather than a
// red test, and a red test is what a mutation has to produce to be worth
// anything.
func refuse(t *testing.T, path string) (stdout, stderr string, code int) {
	t.Helper()

	type outcome struct {
		stdout, stderr string
		code           int
	}
	done := make(chan outcome, 1)
	go func() {
		out, errOut, exit := invoke(t, "serve", "-config", path)
		done <- outcome{out, errOut, exit}
	}()

	select {
	case got := <-done:
		return got.stdout, got.stderr, got.code
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("serve did not return before the test's deadline: it started the node it was supposed to refuse")
		return "", "", 0
	}
}

func writeConfig(t *testing.T, document string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(path, []byte(document), 0o600); err != nil {
		t.Fatalf("writing the configuration: %v", err)
	}
	return path
}
