package monitor

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// GET /api/config/channels/{id} and /templates/{id}, the read the console's
// editor makes (dev-1512): one member's own declaration and the tag to save it
// against, so that what the editor holds is the body PUT takes back.

// TestTheEditorReadsTheDocumentAndNotTheEffectiveRendering: the effective
// rendering has every template and default merged in, and saving it back
// would sever a channel from its template. The read answers the operator's own
// text with the tag GET /api/config answers, PUT takes it back unchanged, and a
// template saved through PUT reaches the channels built from it.
func TestTheEditorReadsTheDocumentAndNotTheEffectiveRendering(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	read := node.send(t, http.MethodGet, "/api/config/channels/news", nil)
	if read.Code != http.StatusOK || !strings.HasPrefix(read.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("GET the channel = %d %q, want 200 text/plain: %s",
			read.Code, read.Header().Get("Content-Type"), read.Body)
	}
	if got, want := read.Header().Get("ETag"), node.etag(t); got != want {
		t.Errorf("the channel's ETag = %q, want GET /api/config's %q", got, want)
	}
	text := read.Body.String()
	if !strings.Contains(text, `template: "fast"`) {
		t.Errorf("the channel lost the template it names:\n%s", text)
	}
	if strings.Contains(text, "heartbeatInterval") || strings.Contains(text, "segmentDuration") {
		t.Errorf("the channel carries what its template or a default supplied, which saving would sever:\n%s", text)
	}

	unchanged := node.send(t, http.MethodPut, "/api/config/channels/news", []byte(text),
		"If-Match", read.Header().Get("ETag"))
	if unchanged.Code != http.StatusOK {
		t.Fatalf("PUT the text back = %d, want %d: %s", unchanged.Code, http.StatusOK, unchanged.Body)
	}
	if again := node.send(t, http.MethodGet, "/api/config/channels/news", nil).Body.String(); again != text {
		t.Errorf("PUT of the text it read changed the declaration:\n%s\nwant\n%s", again, text)
	}

	template := node.send(t, http.MethodGet, "/api/config/templates/fast", nil)
	if template.Code != http.StatusOK || !strings.Contains(template.Body.String(), `heartbeatInterval: "1h"`) {
		t.Fatalf("GET the template = %d, want its own declaration: %s", template.Code, template.Body)
	}
	saved := node.send(t, http.MethodPut, "/api/config/templates/fast", []byte(`{heartbeatInterval: "2h"}`),
		"If-Match", template.Header().Get("ETag"))
	if saved.Code != http.StatusOK {
		t.Fatalf("PUT the template = %d, want %d: %s", saved.Code, http.StatusOK, saved.Body)
	}
	cfg, _ := node.store.Current()
	if got := cfg.Channels["news"].HeartbeatInterval.String(); got != "2h0m0s" {
		t.Errorf("the channel built from the template reads %s, want the edited 2h", got)
	}
	if got := node.send(t, http.MethodGet, "/api/config/channels/news", nil).Header().Get("ETag"); got == read.Header().Get("ETag") {
		t.Errorf("the channel's ETag did not move with the generation: %q", got)
	}
}

// TestTheEditorsReadSaysWhyThereIsNothingToEdit: a member the document does
// not declare, and a node with no document it may write, are refusals in the
// mutating routes' shape, with a sentence and the tag, rather than an empty
// editor whose save could only be refused.
func TestTheEditorsReadSaysWhyThereIsNothingToEdit(t *testing.T) {
	node := newMutableNode(t, operatorDocument, config.FromFields("flags", map[string]any{
		"channels": map[string]any{"flagged": map[string]any{"window": "60s"}},
	}))
	unwritable, _ := control(t, config.Load, nil)
	read := func(target string) *httptest.ResponseRecorder { return node.send(t, http.MethodGet, target, nil) }

	for _, c := range []struct {
		read   func(string) *httptest.ResponseRecorder
		target string
		status int
		says   string
	}{
		{read, "/api/config/channels/flagged", http.StatusNotFound, "does not declare channels.flagged"},
		{read, "/api/config/templates/slow", http.StatusNotFound, "does not declare templates.slow"},
		{func(target string) *httptest.ResponseRecorder { return do(t, unwritable, http.MethodGet, target, nil) },
			"/api/config/channels/ch-a", http.StatusServiceUnavailable, "no configuration document it may write"},
	} {
		response := c.read(c.target)
		var body struct {
			Refusal string `json:"refusal"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != c.status ||
			!strings.Contains(body.Refusal, c.says) || response.Header().Get("ETag") == "" {
			t.Errorf("GET %s = %d %s (ETag %q), want %d with a refusal saying %q and the tag",
				c.target, response.Code, response.Body, response.Header().Get("ETag"), c.status, c.says)
		}
	}
}

// TestAMemberOfASplitSectionIsEditedWhereItIsDeclared is dev-1544 at the routes: a
// document that declares channels one per line loads and runs, so a member of any
// of its fields reads and saves in place; only a member declared in two of them is
// refused, 422, with the sentence that names the split.
func TestAMemberOfASplitSectionIsEditedWhereItIsDeclared(t *testing.T) {
	node := newMutableNode(t, "channels: ladder: {heartbeatInterval: \"1h\", window: \"60s\"}\n"+
		"channels: cut: {heartbeatInterval: \"1h\", window: \"60s\"}\n"+
		"channels: both: {heartbeatInterval: \"1h\"}\n"+
		"channels: both: {window: \"60s\"}\n")

	read := node.send(t, http.MethodGet, "/api/config/channels/cut", nil)
	if read.Code != http.StatusOK {
		t.Fatalf("GET a member of the second field = %d, want 200: %s", read.Code, read.Body)
	}
	saved := node.send(t, http.MethodPut, "/api/config/channels/cut", []byte(`{heartbeatInterval: "1h", window: "30s"}`),
		"If-Match", read.Header().Get("ETag"))
	if saved.Code != http.StatusOK {
		t.Fatalf("PUT a member of the second field = %d, want 200: %s", saved.Code, saved.Body)
	}
	if cfg, _ := node.store.Current(); cfg.Channels["cut"].Window.String() != "30s" {
		t.Errorf("cut.window = %s after its PUT, want 30s (a second declaration of it was appended and lost)",
			cfg.Channels["cut"].Window)
	}

	etag := node.etag(t)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodDelete} {
		response := node.send(t, method, "/api/config/channels/both", []byte(`{window: "30s"}`), "If-Match", etag)
		if response.Code != http.StatusUnprocessableEntity ||
			!strings.Contains(response.Body.String(), "declares channels.both in 2 top-level channels fields") ||
			strings.Contains(response.Body.String(), "another layer") {
			t.Errorf("%s a member of two fields = %d %s, want 422 naming the split", method, response.Code, response.Body)
		}
	}
	if got := node.etag(t); got != etag {
		t.Errorf("a refused edit moved the node's tag: %q, want %q", got, etag)
	}
}
