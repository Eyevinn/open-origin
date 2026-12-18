package monitor

import (
	"net/http"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// The console's Restart (user, 2026-11-04): POST /api/node/restart asks the
// node to drain and exit, for whatever supervises it to start the binary on
// disk again. It asks once per request and only for a JSON body, which no
// cross-site form or no-cors fetch can send to a control port on localhost; a
// node started with no way to restart says so.
func TestARestartIsAskedOnceAndOnlyWithAJSONBody(t *testing.T) {
	asked := 0
	handler, _ := control(t, config.Load, nil, func(o *Options) { o.Restart = func() { asked++ } })

	refused := do(t, handler, http.MethodPost, "/api/node/restart", []byte("{}"), "Content-Type", "text/plain")
	if refused.Code != http.StatusUnsupportedMediaType || asked != 0 {
		t.Errorf("a text/plain POST = %d and asked %d times, want %d and never",
			refused.Code, asked, http.StatusUnsupportedMediaType)
	}
	accepted := do(t, handler, http.MethodPost, "/api/node/restart", []byte("{}"), "Content-Type", "application/json")
	if accepted.Code != http.StatusAccepted || asked != 1 {
		t.Errorf("a JSON POST = %d and asked %d times, want %d and once: %s",
			accepted.Code, asked, http.StatusAccepted, accepted.Body)
	}

	without, _ := control(t, config.Load, nil)
	if got := do(t, without, http.MethodPost, "/api/node/restart", []byte("{}"), "Content-Type", "application/json").Code; got != http.StatusNotImplemented {
		t.Errorf("a node with no restart answers %d, want %d", got, http.StatusNotImplemented)
	}
}
