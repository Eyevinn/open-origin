package monitor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// pressed is a Restarter that answers each press with err and reports last.
type pressed struct {
	asked int
	err   error
	last  *RestartOutcome
}

func (p *pressed) Restart() error        { p.asked++; return p.err }
func (p *pressed) Last() *RestartOutcome { return p.last }

// The console's Restart (#2397): POST /api/node/restart presses once per
// request and only for a JSON body, which no cross-site form or no-cors fetch
// can send to a control port on localhost. A started successor answers 202, a
// node that cannot be taken over 409 with its reason, a successor that could
// not be started 500 with the error; a node started with no way to restart
// says so.
func TestARestartIsPressedOnceAndOnlyWithAJSONBody(t *testing.T) {
	press := &pressed{}
	handler, _ := control(t, config.Load, nil, func(o *Options) { o.Restart = press })

	refused := do(t, handler, http.MethodPost, "/api/node/restart", []byte("{}"), "Content-Type", "text/plain")
	if refused.Code != http.StatusUnsupportedMediaType || press.asked != 0 {
		t.Errorf("a text/plain POST = %d and pressed %d times, want %d and never",
			refused.Code, press.asked, http.StatusUnsupportedMediaType)
	}
	for _, c := range []struct {
		err    error
		status int
		body   string
	}{
		{nil, http.StatusAccepted, "taking over: serve --takeover is started and takes this node over\n"},
		{fmt.Errorf("%w: this node is PID 1", ErrRestartRefused), http.StatusConflict,
			"the restart is refused: this node is PID 1\n"},
		{errors.New("serve --takeover could not be started: no such file"), http.StatusInternalServerError,
			"serve --takeover could not be started: no such file\n"},
	} {
		press.err, press.asked = c.err, 0
		got := do(t, handler, http.MethodPost, "/api/node/restart", []byte("{}"), "Content-Type", "application/json")
		if got.Code != c.status || got.Body.String() != c.body || press.asked != 1 {
			t.Errorf("a JSON POST pressed with %v = %d %q, pressed %d times; want %d %q, once",
				c.err, got.Code, got.Body, press.asked, c.status, c.body)
		}
	}

	without, _ := control(t, config.Load, nil)
	if got := do(t, without, http.MethodPost, "/api/node/restart", []byte("{}"), "Content-Type", "application/json").Code; got != http.StatusNotImplemented {
		t.Errorf("a node with no restart answers %d, want %d", got, http.StatusNotImplemented)
	}
}

// /api/streams carries the serving process's pid and start time, and the last
// press's outcome with a refusal's reason, absent before the first press
// (#2397, criterion 4).
func TestStreamsCarriesThePidStartAndLastRestart(t *testing.T) {
	press := &pressed{}
	handler, _ := control(t, config.Load, nil, func(o *Options) { o.Restart = press })
	node := func() map[string]any {
		t.Helper()
		var body struct {
			Node map[string]any `json:"node"`
		}
		got := do(t, handler, http.MethodGet, "/api/streams", nil)
		if err := json.Unmarshal(got.Body.Bytes(), &body); err != nil {
			t.Fatalf("decoding /api/streams: %v\n%s", err, got.Body)
		}
		return body.Node
	}
	before := node()
	if before["pid"] != 4242.0 || before["started_at"] != "2026-08-14T10:00:00Z" {
		t.Errorf("node = %v, want pid 4242 started_at 2026-08-14T10:00:00Z", before)
	}
	if _, ok := before["restart"]; ok {
		t.Errorf("node.restart before any press = %v, want absent", before["restart"])
	}

	press.last = &RestartOutcome{State: RestartRefused, At: time.Date(2026, 8, 14, 10, 30, 0, 0, time.UTC),
		Reason: "this node is PID 1"}
	want := map[string]any{"state": "refused", "at": "2026-08-14T10:30:00Z", "reason": "this node is PID 1"}
	if got, _ := node()["restart"].(map[string]any); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("node.restart = %v, want %v", got, want)
	}
}
