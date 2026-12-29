package monitor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// GET /api/config/{channels,templates}/{id}/evaluated, the editor's "Evaluates
// to — as the node runs it now" rows (dev-1547, dev-1550's visual spec §10): each
// field of a member declared as an expression, the text declared, and the value
// the effective configuration holds at its path.

// expressionDocument declares fields as an interpolation of a top-level hidden
// field, a reference, and a member's own hidden field, beside literals.
const expressionDocument = `_windowSeconds: 1800
_hb:            "2h"
_base:          30

templates: {
	fast: heartbeatInterval: "\(_base*2)m"
}

channels: {
	news: {
		template: "fast"
		_n:       3
		window:   "\(_windowSeconds)s"
		heartbeatInterval: _hb
		inputs: main: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000 + _n}
			tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
		}
	}
	plain: window: "60s"
}
`

func TestTheEditorReadsWhatEachExpressionEvaluatesTo(t *testing.T) {
	node := newMutableNode(t, expressionDocument)
	for target, want := range map[string][]evaluatedField{
		"/api/config/channels/news/evaluated": {
			{Path: "window", Value: `"1800s"`, Expression: `"\(_windowSeconds)s"`},
			{Path: "heartbeatInterval", Value: `"2h"`, Expression: `_hb`},
			{Path: "inputs.main.address.port", Value: `5003`, Expression: `5000 + _n`},
		},
		"/api/config/templates/fast/evaluated": {
			{Path: "heartbeatInterval", Value: `"60m"`, Expression: `"\(_base*2)m"`},
		},
		// Every field a literal: nothing to evaluate, and an empty list.
		"/api/config/channels/plain/evaluated": {},
	} {
		response := node.send(t, http.MethodGet, target, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", target, response.Code, response.Body)
		}
		var body evaluatedResponse
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.Fields == nil {
			t.Fatalf("decoding %s: %v\n%s", target, err, response.Body)
		}
		if fmt.Sprintf("%q", body.Fields) != fmt.Sprintf("%q", want) {
			t.Errorf("GET %s answers %q, want %q", target, body.Fields, want)
		}
		if got, etag := response.Header().Get("ETag"), node.etag(t); got != etag {
			t.Errorf("GET %s answers the ETag %q, want the declared read's %q", target, got, etag)
		}
	}
	// A member the document does not declare is refused as the declared read
	// refuses it.
	for _, target := range []string{"/api/config/channels/nope", "/api/config/channels/nope/evaluated"} {
		if response := node.send(t, http.MethodGet, target, nil); response.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d %q, want a 404", target, response.Code, response.Body)
		}
	}
}

// A reload that lands between the declared read and the generation check
// answers 503 with the text below (dev-1558). The window is not reachable by call
// order: Declared has returned and released the transaction's lock before the
// handler reads the store again. So the transaction is pointed at a second
// store, one generation behind the handler's: the two reads then see different
// generations on the first request, as they would if a swap landed between them.
func TestEvaluatedAnswers503WhenTheConfigurationIsReloadedWhileItIsRead(t *testing.T) {
	node := newMutableNode(t, expressionDocument)
	cfg, _ := node.store.Current()
	node.plane(t).transactions.store = config.NewStore(cfg)
	node.store.Swap(cfg)

	const target = "/api/config/channels/news/evaluated"
	response := node.send(t, http.MethodGet, target, nil)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("GET %s = %d, want a 503: %s", target, response.Code, response.Body)
	}
	const want = "evaluated: the configuration was reloaded while it was read; ask again\n"
	if got := response.Body.String(); got != want {
		t.Errorf("GET %s answers %q, want %q", target, got, want)
	}
	if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Errorf("the 503 is %q, want text/plain", got)
	}
}
