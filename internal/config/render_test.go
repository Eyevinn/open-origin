package config

import (
	"encoding/json"
	"strings"
	"testing"

	"cuelang.org/go/cue/cuecontext"
)

// OPS-5 has two halves and both are tested here. The schema half — a secret may
// only enter by reference — is a validation error, covered by the secret-literal
// case directory. This file covers the other half: the redacting marshaler at
// the config boundary, which is what a later milestone's inline credential falls
// through to.

func TestRedactionReplacesSecretMarkedValuesAtEveryDepth(t *testing.T) {
	ctx := cuecontext.New()
	v := ctx.CompileString(`
		endpoint: "https://archive.example/bucket"
		credential: "hunter2" @secret()
		drm: license: token: "swordfish" @secret()
	`)
	if err := v.Err(); err != nil {
		t.Fatalf("fixture: %v", err)
	}

	redacted, err := redact(ctx, v)
	if err != nil {
		t.Fatalf("redact: %v", err)
	}
	text, err := format(redacted)
	if err != nil {
		t.Fatalf("format: %v", err)
	}

	for _, secret := range []string{"hunter2", "swordfish"} {
		if strings.Contains(string(text), secret) {
			t.Errorf("the effective rendering contains the secret %q:\n%s", secret, text)
		}
	}
	if got := strings.Count(string(text), redactedPlaceholder); got != 2 {
		t.Errorf("placeholder appears %d times, want 2:\n%s", got, text)
	}
	if !strings.Contains(string(text), "https://archive.example/bucket") {
		t.Errorf("redaction removed a value that is not a secret:\n%s", text)
	}
}

func TestRedactionAppliesToTheJSONRenderingToo(t *testing.T) {
	ctx := cuecontext.New()
	v := ctx.CompileString(`credential: "hunter2" @secret()`)
	if err := v.Err(); err != nil {
		t.Fatalf("fixture: %v", err)
	}

	redacted, err := redact(ctx, v)
	if err != nil {
		t.Fatalf("redact: %v", err)
	}
	body, err := marshalJSON(redacted)
	if err != nil {
		t.Fatalf("marshalJSON: %v", err)
	}

	var got map[string]string
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("unmarshaling %s: %v", body, err)
	}
	if got["credential"] != redactedPlaceholder {
		t.Errorf("credential = %q, want %q", got["credential"], redactedPlaceholder)
	}
}

// TestSecretReferencesStayVisible is the point of #SecretRef: an operator has to
// be able to see *where* a secret comes from, or the effective configuration
// cannot be used to diagnose a wrong one.
func TestSecretReferencesStayVisible(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
node: {
	role: "packager"
	postgres: dsn: env: "FLUXPACKR_POSTGRES_DSN"
}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(string(cfg.Effective()), "FLUXPACKR_POSTGRES_DSN") {
		t.Errorf("the effective rendering hides the secret's reference:\n%s", cfg.Effective())
	}
}

// TestAnInlinedSecretIsNotEchoedBack closes the loop OPS-5 would otherwise leave
// open: rejecting a literal credential is no good if the rejection message —
// which is logged and returned over HTTP — quotes it back.
func TestAnInlinedSecretIsNotEchoedBack(t *testing.T) {
	const credential = "postgres://fluxpackr:hunter2@db/fluxpackr"

	_, err := Load(FromBytes("config.cue", []byte(
		"node: {role: \"packager\", postgres: dsn: \""+credential+"\"}\n")))
	if err == nil {
		t.Fatal("a literal secret was accepted")
	}
	if strings.Contains(err.Error(), "hunter2") {
		t.Errorf("the rejection message quotes the secret back:\n%v", err)
	}
	if !strings.Contains(err.Error(), "node.postgres.dsn") {
		t.Errorf("the rejection message does not name the field:\n%v", err)
	}
}

// TestTheTwoRenderingsAgree guards the one thing that would make /api/config
// misleading: the CUE text an operator reads and the JSON the control API serves
// come from one redacted value, so they cannot describe different nodes.
func TestTheTwoRenderingsAgree(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte("listeners: control: port: 9099\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	ctx := cuecontext.New()
	fromText := ctx.CompileBytes(cfg.Effective())
	if err := fromText.Err(); err != nil {
		t.Fatalf("the effective rendering is not valid CUE: %v", err)
	}
	fromJSON := ctx.CompileBytes(cfg.EffectiveJSON())
	if err := fromJSON.Err(); err != nil {
		t.Fatalf("the JSON rendering is not valid CUE: %v", err)
	}
	if !fromText.Equals(fromJSON) {
		t.Errorf("the two renderings differ:\n--- cue\n%s\n--- json\n%s", cfg.Effective(), cfg.EffectiveJSON())
	}
}
