package monitor

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
)

// These are #497: POST /api/config/validate is the pre-flight for a PUT, so it
// loads the candidate through the chain the PUT loads — this node's sources,
// flag layer included, with the writable slot holding the candidate — and not
// the candidate alone.

// dryRun posts candidate to the dry run and decodes its answer.
func (n *mutableNode) dryRun(t *testing.T, candidate []byte) (int, validateResponse) {
	t.Helper()
	response := n.send(t, http.MethodPost, "/api/config/validate", candidate)
	var answer validateResponse
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decoding the dry run's answer: %v\n%s", err, response.Body)
	}
	return response.Code, answer
}

// TestTheDryRunRefusesWhatTheFlagLayerMakesAPUTRefuse: the node was started
// with -public-addr 127.0.0.1:39611 (serve's listenerFields builds exactly this
// layer), and the candidate declares a CMAF-Ingest door on that port. On its own
// the candidate is sound — its delivery listener is on the default port — so the
// dry run called it valid, and the PUT then refused it for two listeners sharing
// a port.
func TestTheDryRunRefusesWhatTheFlagLayerMakesAPUTRefuse(t *testing.T) {
	node := newMutableNode(t, operatorDocument, config.FromFields("flags", map[string]any{
		"listeners": map[string]any{"public": map[string]any{"host": "127.0.0.1", "port": 39611}},
	}))
	candidate := []byte(operatorDocument + `
listeners: cmafIngest: {host: "127.0.0.1", port: 39611}
`)
	if _, err := config.Load(config.FromBytes("config.cue", candidate)); err != nil {
		t.Fatalf("the candidate is invalid on its own, so this test proves nothing: %v", err)
	}

	status, dry := node.dryRun(t, candidate)
	put := result(t, node.send(t, http.MethodPut, "/api/config", candidate, "If-Match", node.etag(t)))
	if put.Status != http.StatusUnprocessableEntity || len(put.Errors) == 0 {
		t.Fatalf("the PUT = %d with errors %+v, want %d: the flag layer no longer refuses this "+
			"candidate, so this test proves nothing", put.Status, put.Errors, http.StatusUnprocessableEntity)
	}
	if status != http.StatusUnprocessableEntity || dry.Valid {
		t.Fatalf("the dry run = %d, valid %v, while the PUT of the same document is refused with %+v: "+
			"the pre-flight checked the candidate and not the chain the PUT loads", status, dry.Valid, put.Errors)
	}
	if !slices.Equal(dry.Errors, put.Errors) {
		t.Errorf("the dry run's errors %+v are not the PUT's %+v", dry.Errors, put.Errors)
	}
}

// TestTheDryRunAcceptsWhatTheFlagLayerMakesAPUTAccept is the other direction,
// and the one serve's own flags reach: the node was started with
// -public-addr 127.0.0.1:8081 (serve's listenerFields builds exactly this
// layer), and the candidate still carries a port the flag overrides. The PUT
// applies it, because the flag wins that leaf; the dry run refused it.
func TestTheDryRunAcceptsWhatTheFlagLayerMakesAPUTAccept(t *testing.T) {
	node := newMutableNode(t, operatorDocument, config.FromFields("flags", map[string]any{
		"listeners": map[string]any{"public": map[string]any{"host": "127.0.0.1", "port": 8081}},
	}))
	candidate := []byte(operatorDocument + `
listeners: public: port: 70000
`)
	if _, err := config.Load(config.FromBytes("config.cue", candidate)); err == nil {
		t.Fatal("the candidate is valid on its own, so this test proves nothing")
	}

	status, dry := node.dryRun(t, candidate)
	if status != http.StatusOK || !dry.Valid {
		t.Errorf("the dry run = %d, valid %v, errors %+v, on a node whose -public-addr overrides the port "+
			"the candidate gets wrong: the pre-flight checked the candidate and not the chain the PUT loads",
			status, dry.Valid, dry.Errors)
	}
	put := result(t, node.send(t, http.MethodPut, "/api/config", candidate, "If-Match", node.etag(t)))
	if put.Status != http.StatusOK {
		t.Errorf("the PUT = %d with %+v %q, want %d", put.Status, put.Errors, put.Refusal, http.StatusOK)
	}
}
