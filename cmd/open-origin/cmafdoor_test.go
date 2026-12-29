package main

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
)

func cmafIngestListeners(auth config.IngestAuthConfig) config.ListenersConfig {
	return config.ListenersConfig{
		Control: config.ListenerConfig{Host: "127.0.0.1", Port: 0},
		Public:  config.ListenerConfig{Host: "127.0.0.1", Port: 0},
		CMAFIngest: &config.CMAFIngestListenerConfig{
			IngestDoorConfig: config.IngestDoorConfig{
				ListenerConfig: config.ListenerConfig{
					Host:              "127.0.0.1",
					Port:              0,
					ReadHeaderTimeout: config.Duration(5 * time.Second),
					IdleTimeout:       config.Duration(10 * time.Second),
				},
				Limits: config.DoorLimits{Connections: 4, AttemptsPerMinute: 30, BytesPerSecond: 1 << 20},
			},
			Auth: auth,
		},
	}
}

// A node that declares no CMAF-Ingest door builds no handler, which is what
// keeps every document written before the door existed byte-identical in
// behaviour.
func TestANodeThatDeclaresNoCMAFIngestDoorBuildsNoHandler(t *testing.T) {
	clock := timing.NewScriptedClock(time.Now())
	door, err := cmafIngestHandler(config.ListenersConfig{}, nil, clock,
		monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("a document with no door: %v", err)
	}
	if door != nil {
		t.Error("a document that declares no cmafIngest door was given a handler")
	}
}

// A declared door gets a handler, and the handler answers: a POST to a path no
// input holds is refused rather than ignored, which is the observable that says
// the engine is really there.
func TestADeclaredCMAFIngestDoorIsGivenAHandlerThatAnswers(t *testing.T) {
	clock := timing.NewScriptedClock(time.Now())
	door, err := cmafIngestHandler(cmafIngestListeners(config.IngestAuthConfig{Mode: "none"}),
		nil, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	if door == nil {
		t.Fatal("a declared cmafIngest door was given no handler")
	}
	t.Cleanup(func() { _ = door.Close() })

	doors := ingestDoors(cmafIngestListeners(config.IngestAuthConfig{Mode: "none"}), nil, door,
		slog.New(slog.DiscardHandler))
	if len(doors) != 1 || doors[0].Handler == nil {
		t.Fatalf("ingestDoors() = %+v, want one door carrying the handler", doors)
	}

	request := httptest.NewRequest(http.MethodPost, "/nothing/here", nil)
	request.RemoteAddr = "10.1.2.3:44444"
	recorder := httptest.NewRecorder()
	doors[0].Handler.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusNotFound {
		t.Errorf("a POST to an unheld path was answered %d, want 404", recorder.Code)
	}
}

// The credential is resolved here, once, at bind — and a credential that cannot
// be read fails the start.
//
// The alternative is a door that binds and answers 401 to every POST for the
// life of the node, which looks to an operator exactly like an encoder with the
// wrong key. The error names the operator's field and never the value (OPS-5).
func TestACredentialThatCannotBeReadFailsTheStart(t *testing.T) {
	clock := timing.NewScriptedClock(time.Now())
	missing := config.SecretRef{Env: "OPEN_ORIGIN_TEST_NO_SUCH_VARIABLE"}
	_, err := cmafIngestHandler(
		cmafIngestListeners(config.IngestAuthConfig{Mode: "bearer", CredentialRef: &missing}),
		nil, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler))
	if err == nil {
		t.Fatal("a door whose credential cannot be read was built")
	}
	if !strings.Contains(err.Error(), "listeners.cmafIngest.auth.credentialRef") {
		t.Errorf("the error does not name the operator's field: %v", err)
	}
}

// A resolved credential is what the door compares, so a POST presenting it is
// answered and one presenting the wrong value is not — and neither the log nor
// the response carries either value.
func TestAResolvedCredentialIsWhatTheDoorCompares(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_CMAF_TOKEN", "the-expected-token")
	ref := config.SecretRef{Env: "OPEN_ORIGIN_TEST_CMAF_TOKEN"}

	var lines bytes.Buffer
	clock := timing.NewScriptedClock(time.Now())
	door, err := cmafIngestHandler(
		cmafIngestListeners(config.IngestAuthConfig{Mode: "bearer", CredentialRef: &ref}),
		nil, clock, monitor.NewHealth(clock), slog.New(slog.NewTextHandler(&lines, nil)))
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })

	for credential, want := range map[string]int{
		"Bearer the-expected-token": http.StatusNotFound, // past the credential, refused on the path
		"Bearer the-wrong-token":    http.StatusUnauthorized,
		"":                          http.StatusUnauthorized,
	} {
		request := httptest.NewRequest(http.MethodPost, "/nothing/here", nil)
		request.RemoteAddr = "10.1.2.3:44444"
		if credential != "" {
			request.Header.Set("Authorization", credential)
		}
		recorder := httptest.NewRecorder()
		door.ServeHTTP(recorder, request)
		if recorder.Code != want {
			t.Errorf("%q was answered %d, want %d", credential, recorder.Code, want)
		}
	}

	for _, secret := range []string{"the-expected-token", "the-wrong-token"} {
		if strings.Contains(lines.String(), secret) {
			t.Errorf("the log carries %q:\n%s", secret, lines.String())
		}
	}
}

// A mode the schema cannot produce fails the start rather than being read as
// "none", which would be a door an operator believes is guarded and is not.
func TestAnAuthenticationModeTheSchemaCannotProduceFailsTheStart(t *testing.T) {
	clock := timing.NewScriptedClock(time.Now())
	if _, err := cmafIngestHandler(
		cmafIngestListeners(config.IngestAuthConfig{Mode: "digest"}),
		nil, clock, monitor.NewHealth(clock), slog.New(slog.DiscardHandler)); err == nil {
		t.Error("a door in an unknown authentication mode was built")
	}
}
