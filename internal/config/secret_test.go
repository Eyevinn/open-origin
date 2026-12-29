package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestResolveSecretReadsBothBranches covers the two shapes a #SecretRef has,
// and the trimming asymmetry between them, which is the one behavioural
// decision in the resolver.
func TestResolveSecretReadsBothBranches(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "passphrase")
	// The shape a secret mount actually produces: the value and a newline.
	if err := os.WriteFile(path, []byte("a-passphrase\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("a file reference loses its trailing newline", func(t *testing.T) {
		got, err := ResolveSecret(SecretRef{File: path})
		if err != nil {
			t.Fatalf("ResolveSecret = %v", err)
		}
		// Not trimmed, this passphrase differs from the peer's by one byte and
		// both sides are refused with nothing wrong in either log.
		if string(got) != "a-passphrase" {
			t.Errorf("ResolveSecret(file) = %q, want the value without the mount's newline", got)
		}
	})

	t.Run("an environment reference keeps every byte", func(t *testing.T) {
		t.Setenv("OPEN_ORIGIN_TEST_SECRET", " spaced \n")
		got, err := ResolveSecret(SecretRef{Env: "OPEN_ORIGIN_TEST_SECRET"})
		if err != nil {
			t.Fatalf("ResolveSecret = %v", err)
		}
		if string(got) != " spaced \n" {
			t.Errorf("ResolveSecret(env) = %q, want it exactly as set: trimming would make a "+
				"credential with deliberate whitespace unrepresentable", got)
		}
	})

	t.Run("an empty value resolves rather than being refused", func(t *testing.T) {
		t.Setenv("OPEN_ORIGIN_TEST_SECRET", "")
		got, err := ResolveSecret(SecretRef{Env: "OPEN_ORIGIN_TEST_SECRET"})
		if err != nil || len(got) != 0 {
			t.Errorf("ResolveSecret(empty env) = %q, %v; what an empty credential means is the "+
				"caller's decision, not this function's", got, err)
		}
	})
}

// TestNoResolutionFailureQuotesTheValue is OPS-5 on this path, and it is the
// assertion that makes the resolver safe to call from a startup log line: no
// refusal quotes the value. A file's refusal names its path; an unset
// variable's names nothing, because its name may be the secret (dev-799).
func TestNoResolutionFailureQuotesTheValue(t *testing.T) {
	dir := t.TempDir()
	secret := "the-value-that-must-not-be-logged"
	path := filepath.Join(dir, "unreadable")
	if err := os.WriteFile(path, []byte(secret), 0o000); err != nil {
		t.Fatal(err)
	}
	unsetPaste(t)

	for name, ref := range map[string]SecretRef{
		"a variable nothing set":  {Env: pastedSecret},
		"a file nothing can read": {File: path},
		"neither field set":       {},
	} {
		t.Run(name, func(t *testing.T) {
			// Root reads a 0o000 file, so the refusal this row asserts cannot happen.
			if ref.File != "" && os.Geteuid() == 0 {
				t.Skip("root can read a file with mode 0")
			}
			got, err := ResolveSecret(ref)
			if err == nil {
				t.Fatalf("ResolveSecret(%v) = %q with no error", ref, got)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the refusal quotes the secret: %v", err)
			}
			if ref.Env != "" {
				requireNoPartOf(t, err.Error(), ref.Env)
			} else if !strings.Contains(err.Error(), ref.String()) {
				t.Errorf("the refusal %q does not name the reference %s", err, ref)
			}
		})
	}
}

// pastedSecret is a credential pasted where a #SecretRef wants a variable name:
// upper-case base32, so it passes the name pattern and the schema takes it as a
// reference to a variable nothing sets (dev-799).
const pastedSecret = "K7QJ2XWZPM4RT6HBN3QF"

// unsetPaste makes sure no variable is named pastedSecret for the rest of the
// test.
func unsetPaste(t *testing.T) {
	t.Helper()
	t.Setenv(pastedSecret, "")
	if err := os.Unsetenv(pastedSecret); err != nil {
		t.Fatal(err)
	}
}

// requireNoPartOf wants said to quote no four bytes of value in a row.
func requireNoPartOf(t *testing.T, said, value string) {
	t.Helper()
	for i := 0; i+4 <= len(value); i++ {
		if strings.Contains(said, value[i:i+4]) {
			t.Errorf("%q quotes %q, part of the pasted secret (dev-799)", said, value[i:i+4])
			return
		}
	}
}

// TestAStartOnAPastedSecretQuotesNoPartOfIt is dev-799 at the two messages a
// reference reaches before anything resolves it: the unset variable's, which a
// start's every #SecretRef position resolves through, and the eRTMP pair rule's
// in Load, which compares two inputs' references (dev-733).
func TestAStartOnAPastedSecretQuotesNoPartOfIt(t *testing.T) {
	unsetPaste(t)
	load := func(t *testing.T, document string) (*Config, error) {
		t.Helper()
		return Load(FromBytes("config.cue", []byte(fmt.Sprintf(document, pastedSecret)+"\n")))
	}

	t.Run("resolving it", func(t *testing.T) {
		cfg, err := load(t, `listeners: srt: {port: 6000, passphraseRef: env: %q}`)
		if err != nil {
			t.Fatalf("the schema refused the paste, so this is not the case under test: %v", err)
		}
		_, err = ResolveSecret(*cfg.Listeners.SRT.PassphraseRef)
		if err == nil {
			t.Fatal("a reference to a variable nothing sets resolved")
		}
		requireNoPartOf(t, err.Error(), pastedSecret)
	})

	for name, c := range map[string]struct{ document, from string }{
		"two inputs declaring it": {`
listeners: rtmp: port: 1935
channels: alpha: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: %[1]q}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: beta: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: %[1]q}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}`, "channels.alpha.inputs.main.address.streamKeyRef and channels.beta.inputs.main.address.streamKeyRef"},
		"an input declaring the door's": {`
listeners: rtmp: {port: 1935, streamKeyRef: env: %[1]q}
channels: alpha: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: beta: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: %[1]q}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}`, "listeners.rtmp.streamKeyRef and channels.beta.inputs.main.address.streamKeyRef"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, c.document)
			if err == nil {
				t.Fatal("two inputs on one app and one key loaded (dev-733)")
			}
			if !strings.Contains(err.Error(), "the one reference "+c.from+" declare") {
				t.Errorf("the refusal does not name the fields that declare the key, %s:\n%v", c.from, err)
			}
			requireNoPartOf(t, err.Error(), pastedSecret)
		})
	}
}
