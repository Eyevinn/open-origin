package monitor

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAClientThatGoesAwayDoesNotCutTheDrainShort is dev-491.
//
// The handler hands Apply the request's context, and Go cancels that context
// when the client goes away: curl closed, a tab shut, a proxy timing out. By
// then the generation is swapped in and the reconcile is draining the channels
// it removes, and a drain bounded by the request stopped waiting the moment the
// client left — so the channel was forgotten and settle (the SRT keyring trim,
// the burst Set) ran while its old pipeline was still finishing: the
// install-before-reconcile class (dev-450, dev-455), triggered by closing a client.
//
// The reconcile hook here is the composition root's, spelled out because this
// package cannot import cmd/open-origin: the drain deadline wrapped around the
// hub's Reconcile, as reconcileGeneration does. The channel's pipeline is one
// that has something to finish, and the test holds it mid-drain while the
// client disconnects.
func TestAClientThatGoesAwayDoesNotCutTheDrainShort(t *testing.T) {
	t.Setenv("OPEN_ORIGIN_TEST_CONTROL_TOKEN", theToken)

	path := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(path, []byte(`channels: slow: heartbeatInterval: "1h"`+"\n"), 0o644); err != nil {
		t.Fatalf("writing the fixture document: %v", err)
	}
	cfg, err := config.Load(config.FromFile(path))
	if err != nil {
		t.Fatalf("loading the fixture document: %v", err)
	}
	writable, err := config.OpenDocument(config.FromFile(path))
	if err != nil {
		t.Fatalf("opening the fixture document: %v", err)
	}

	var drained atomic.Bool
	stopping := make(chan struct{})
	finish := make(chan struct{})
	release := sync.OnceFunc(func() { close(finish) })
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, _ := idleStages(o)
		sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			select {
			case <-ctx.Done():
				// A pipeline with something to finish, which it does only when
				// the test lets it.
				close(stopping)
				<-finish
				drained.Store(true)
			case <-o.Graceful:
			}
			return nil
		}
		return source, sink
	}

	clock := timing.NewScriptedClock(time.Date(2026, 9, 30, 11, 0, 0, 0, time.UTC))
	channels := hub.New(hub.Options{Config: cfg, Clock: clock, Logger: discardLogger(), Stages: stages})
	lifetime, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	t.Cleanup(release) // before stop: a sink held mid-drain would outlive the test
	channels.Start(lifetime)
	awaitRunning(t, channels, 1)

	auth, err := NewAuth(bearerListener(config.SecretRef{Env: "OPEN_ORIGIN_TEST_CONTROL_TOKEN"}), discardLogger())
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}
	settled := make(chan bool, 1)
	control := NewControlHandler(Options{
		Store:     config.NewStore(cfg),
		Document:  writable,
		Channels:  channels,
		Health:    NewHealth(clock),
		Readiness: &Readiness{},
		Metrics:   NewMetrics(),
		Clock:     clock,
		Logger:    logger(&bytes.Buffer{}),
		Auth:      auth,
		Reconcile: func(ctx context.Context, next *config.Config) []hub.ReconcileStep {
			ctx, cancel := context.WithTimeout(ctx, next.Listeners.DrainTimeout.Duration())
			defer cancel()
			return channels.Reconcile(ctx, next)
		},
		Resolve: func(*config.Config) (install, settle func(), warnings []config.FieldError, restart []string,
			err error) {
			return func() {}, func() { settled <- drained.Load() }, nil, nil, nil
		},
	})

	read := do(t, control, http.MethodGet, "/api/config", nil, "Authorization", "Bearer "+theToken)
	if read.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d: %s", read.Code, read.Body)
	}

	client, disconnect := context.WithCancel(t.Context())
	defer disconnect()
	request := httptest.NewRequestWithContext(client, http.MethodDelete, "/api/config/channels/slow", nil)
	request.RemoteAddr = "192.0.2.10:54321"
	request.Header.Set("Authorization", "Bearer "+theToken)
	request.Header.Set("If-Match", read.Header().Get("ETag"))
	answered := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		written := httptest.NewRecorder()
		control.ServeHTTP(written, request)
		answered <- written
	}()

	select {
	case <-stopping:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the transaction never began stopping the channel it removes")
	}
	disconnect()
	// Long enough for a reconcile that followed the client out to reach settle,
	// which it does at once; a reconcile that is still draining does not get
	// there however long this is.
	select {
	case <-settled:
		t.Error("settle ran while the removed channel's pipeline was still draining: the client's " +
			"disconnect cut the drain short")
		release()
		<-answered
		return
	case <-time.After(200 * time.Millisecond):
	}
	release()

	var written *httptest.ResponseRecorder
	select {
	case written = <-answered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the transaction did not answer once the channel had drained")
	}
	if written.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, want %d: %s", written.Code, http.StatusOK, written.Body)
	}
	if sawDrained := <-settled; !sawDrained {
		t.Error("settle ran before the removed channel had drained")
	}
}
