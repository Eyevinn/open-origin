package config

import (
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
		t.Setenv("FLUXPACKR_TEST_SECRET", " spaced \n")
		got, err := ResolveSecret(SecretRef{Env: "FLUXPACKR_TEST_SECRET"})
		if err != nil {
			t.Fatalf("ResolveSecret = %v", err)
		}
		if string(got) != " spaced \n" {
			t.Errorf("ResolveSecret(env) = %q, want it exactly as set: trimming would make a "+
				"credential with deliberate whitespace unrepresentable", got)
		}
	})

	t.Run("an empty value resolves rather than being refused", func(t *testing.T) {
		t.Setenv("FLUXPACKR_TEST_SECRET", "")
		got, err := ResolveSecret(SecretRef{Env: "FLUXPACKR_TEST_SECRET"})
		if err != nil || len(got) != 0 {
			t.Errorf("ResolveSecret(empty env) = %q, %v; what an empty credential means is the "+
				"caller's decision, not this function's", got, err)
		}
	})
}

// TestNoResolutionFailureQuotesTheValue is OPS-5 on this path, and it is the
// assertion that makes the resolver safe to call from a startup log line: every
// refusal names the reference and nothing else.
func TestNoResolutionFailureQuotesTheValue(t *testing.T) {
	dir := t.TempDir()
	secret := "the-value-that-must-not-be-logged"
	path := filepath.Join(dir, "unreadable")
	if err := os.WriteFile(path, []byte(secret), 0o000); err != nil {
		t.Fatal(err)
	}

	for name, ref := range map[string]SecretRef{
		"a variable nothing set":  {Env: "FLUXPACKR_TEST_SECRET_UNSET"},
		"a file nothing can read": {File: path},
		"neither field set":       {},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := ResolveSecret(ref)
			if err == nil {
				t.Fatalf("ResolveSecret(%v) = %q with no error", ref, got)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the refusal quotes the secret: %v", err)
			}
			if !strings.Contains(err.Error(), ref.String()) {
				t.Errorf("the refusal %q does not name the reference %s", err, ref)
			}
		})
	}
}
