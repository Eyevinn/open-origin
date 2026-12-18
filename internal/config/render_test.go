package config

import (
	"strings"
	"testing"

	"cuelang.org/go/cue/cuecontext"
)

// OPS-5 lives entirely in the schema: a secret may only enter by reference, so
// the effective rendering never holds a value to hide. The secret-literal case
// directory covers the rejection; this file covers what the renderings show.

// TestSecretReferencesStayVisible is the point of #SecretRef: an operator has to
// be able to see *where* a secret comes from, or the effective configuration
// cannot be used to diagnose a wrong one.
func TestSecretReferencesStayVisible(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
node: {
	role: "packager"
	postgres: dsn: env: "OPEN_ORIGIN_POSTGRES_DSN"
}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(string(cfg.Effective()), "OPEN_ORIGIN_POSTGRES_DSN") {
		t.Errorf("the effective rendering hides the secret's reference:\n%s", cfg.Effective())
	}
}

// TestAnInlinedSecretIsNotEchoedBack closes the loop OPS-5 would otherwise leave
// open: rejecting a literal credential is no good if the rejection message —
// which is logged and returned over HTTP — quotes it back.
func TestAnInlinedSecretIsNotEchoedBack(t *testing.T) {
	const credential = "postgres://open-origin:hunter2@db/open-origin"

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
