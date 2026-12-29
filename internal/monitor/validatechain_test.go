package monitor

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// These are dev-497: POST /api/config/validate is the pre-flight for a PUT, so it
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
	if dry.Replaced != node.path {
		t.Errorf("the dry run says it replaced %q, want the writable file %q (dev-778)", dry.Replaced, node.path)
	}
	put := result(t, node.send(t, http.MethodPut, "/api/config", candidate, "If-Match", node.etag(t)))
	if put.Status != http.StatusOK {
		t.Errorf("the PUT = %d with %+v %q, want %d", put.Status, put.Errors, put.Refusal, http.StatusOK)
	}
}

// These are dev-778: a node that may write none of its files — a ConfigMap
// symlink, or a configuration split across files with none marked — takes its
// changes by SIGHUP, and its dry run is the gate a config repository's CI puts
// in front of that SIGHUP. So it loads the chain the reload loads, flag layer
// included, with one file holding the candidate, and not the candidate alone.

// splitBase and splitChannels are a node split across two files, neither marked
// writable: base.cue holds the SRT door and a template, channels.cue the
// channels that use them.
const (
	splitBase = `listeners: srt: {host: "127.0.0.1", port: 5010}
templates: broadcast: heartbeatInterval: "2s"
`
	splitChannels = `channels: news: template: "broadcast"
`
)

// chainNode is a control plane built as serve builds it for sources: the
// document config.OpenDocument opens from them, or its refusal, and the chain
// itself.
func chainNode(t *testing.T, sources ...config.Source) (http.Handler, error) {
	t.Helper()
	document, refusal := config.OpenDocument(sources...)
	handler, _ := control(t, func(...config.Source) (*config.Config, error) { return config.Load(sources...) }, nil,
		func(o *Options) { o.Document, o.DocumentRefusal, o.Sources = document, refusal, sources })
	return handler, refusal
}

// splitNode writes splitBase and splitChannels and builds the node over them.
func splitNode(t *testing.T) (handler http.Handler, sources []config.Source, base, channels string) {
	t.Helper()
	dir := t.TempDir()
	base, channels = filepath.Join(dir, "base.cue"), filepath.Join(dir, "channels.cue")
	writeFile(t, base, splitBase)
	writeFile(t, channels, splitChannels)
	sources = []config.Source{config.FromFile(base), config.FromFile(channels)}
	handler, refusal := chainNode(t, sources...)
	if refusal == nil {
		t.Fatal("the split node has a writable document, so this test proves nothing")
	}
	return handler, sources, base, channels
}

func writeFile(t *testing.T, path, document string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(document), 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// reload is the node's SIGHUP: path now holds candidate, and the node loads its
// own sources. It returns the load's field errors, nil when the reload applies.
func reload(t *testing.T, sources []config.Source, path string, candidate []byte) []config.FieldError {
	t.Helper()
	writeFile(t, path, string(candidate))
	_, err := config.Load(sources...)
	if err == nil {
		return nil
	}
	var invalid *config.Error
	if !errors.As(err, &invalid) {
		t.Fatalf("the reload failed with no field error: %v", err)
	}
	return invalid.Fields
}

// validate posts candidate to the dry run at target and decodes its answer.
func validate(t *testing.T, handler http.Handler, target string, candidate []byte) (int, validateResponse) {
	t.Helper()
	response := do(t, handler, http.MethodPost, target, candidate)
	var answer validateResponse
	if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil {
		t.Fatalf("decoding the dry run's answer: %v\n%s", err, response.Body)
	}
	return response.Code, answer
}

func withSource(path string) string { return "/api/config/validate?source=" + url.QueryEscape(path) }

// TestTheDryRunOfASplitNodeSeesTheTemplateInTheOtherFile: the candidate
// channels.cue adds a channel on base.cue's template. The reload applies it; the
// dry run loaded the candidate alone and refused it for a template it could not
// see.
func TestTheDryRunOfASplitNodeSeesTheTemplateInTheOtherFile(t *testing.T) {
	handler, sources, _, channels := splitNode(t)
	candidate := []byte(splitChannels + `channels: sports: template: "broadcast"
`)
	if _, err := config.Load(config.FromBytes("channels.cue", candidate)); err == nil {
		t.Fatal("the candidate is valid on its own, so this test proves nothing")
	}

	status, dry := validate(t, handler, withSource(channels), candidate)
	if fields := reload(t, sources, channels, candidate); fields != nil {
		t.Fatalf("the reload refuses the candidate with %+v, so this test proves nothing", fields)
	}
	if status != http.StatusOK || !dry.Valid {
		t.Errorf("the dry run = %d, valid %v, errors %+v, for a candidate the reload applies: "+
			"the pre-flight did not load the node's other file", status, dry.Valid, dry.Errors)
	}
	if dry.Replaced != channels {
		t.Errorf("the dry run says it replaced %q, want %q", dry.Replaced, channels)
	}
}

// TestTheDryRunOfASplitNodeRefusesAnInputOnTheSRTDoorsPort: the candidate
// channels.cue puts a udp input on base.cue's SRT door port. The reload refuses
// it (dev-524); the dry run, which never saw the door, reported it valid.
func TestTheDryRunOfASplitNodeRefusesAnInputOnTheSRTDoorsPort(t *testing.T) {
	handler, sources, _, channels := splitNode(t)
	candidate := []byte(`channels: news: inputs: main: {
	address: {transport: "udp", host: "127.0.0.1", port: 5010}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
`)
	if _, err := config.Load(config.FromBytes("channels.cue", candidate)); err != nil {
		t.Fatalf("the candidate is invalid on its own, so this test proves nothing: %v", err)
	}

	status, dry := validate(t, handler, withSource(channels), candidate)
	refused := reload(t, sources, channels, candidate)
	if refused == nil {
		t.Fatal("the reload applies the candidate, so this test proves nothing")
	}
	if status != http.StatusUnprocessableEntity || dry.Valid {
		t.Fatalf("the dry run = %d, valid %v, for a candidate the reload refuses with %+v: "+
			"the pre-flight did not load the node's other file", status, dry.Valid, refused)
	}
	if !slices.Equal(dry.Errors, refused) {
		t.Errorf("the dry run's errors %+v are not the reload's %+v", dry.Errors, refused)
	}
	if dry.Replaced != channels {
		t.Errorf("the dry run's refusal says it replaced %q, want %q", dry.Replaced, channels)
	}
}

// TestTheDryRunOfAFlagOnlyNodeKeepsTheFlagAboveTheCandidate: a node with no
// file, configured by -public-addr alone, takes the candidate as the file layer
// it lacks, and so under the flag: the port the candidate gets wrong is the
// flag's to decide, as it would be had the candidate been this node's -config.
func TestTheDryRunOfAFlagOnlyNodeKeepsTheFlagAboveTheCandidate(t *testing.T) {
	handler, refusal := chainNode(t, config.FromFields("flags", map[string]any{
		"listeners": map[string]any{"public": map[string]any{"host": "127.0.0.1", "port": 8081}},
	}))
	if refusal == nil {
		t.Fatal("the flag-only node has a writable document, so this test proves nothing")
	}
	candidate := []byte("listeners: public: port: 70000\n")
	if _, err := config.Load(config.FromBytes("config.cue", candidate)); err == nil {
		t.Fatal("the candidate is valid on its own, so this test proves nothing")
	}

	status, dry := validate(t, handler, "/api/config/validate", candidate)
	if status != http.StatusOK || !dry.Valid {
		t.Errorf("the dry run = %d, valid %v, errors %+v: the candidate was loaded above the node's "+
			"-public-addr, which no chain this node loads would do", status, dry.Valid, dry.Errors)
	}
	if dry.Replaced != "" {
		t.Errorf("the dry run says it replaced %q on a node that loads no file", dry.Replaced)
	}
}

// TestTheDryRunOfAConfigMapNodeIsJudgedUnderItsFlags: -config is a symlink, as a
// ConfigMap mount makes it, so the node may write nothing, and -public-addr
// overrides the port the candidate gets wrong. The reload applies it under the
// flag; the dry run judged the candidate alone and refused it.
func TestTheDryRunOfAConfigMapNodeIsJudgedUnderItsFlags(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "..data"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "config.cue")
	writeFile(t, filepath.Join(dir, "..data", "config.cue"), "listeners: control: port: 9090\n")
	if err := os.Symlink(filepath.Join("..data", "config.cue"), link); err != nil {
		t.Fatal(err)
	}
	sources := []config.Source{config.FromFile(link), config.FromFields("flags", map[string]any{
		"listeners": map[string]any{"public": map[string]any{"host": "127.0.0.1", "port": 8081}},
	})}
	handler, refusal := chainNode(t, sources...)
	if refusal == nil {
		t.Fatal("the symlinked node has a writable document, so this test proves nothing")
	}
	candidate := []byte("listeners: public: port: 70000\n")
	if _, err := config.Load(config.FromBytes("config.cue", candidate)); err == nil {
		t.Fatal("the candidate is valid on its own, so this test proves nothing")
	}

	status, dry := validate(t, handler, "/api/config/validate", candidate)
	if fields := reload(t, sources, link, candidate); fields != nil {
		t.Fatalf("the reload refuses the candidate with %+v, so this test proves nothing", fields)
	}
	if status != http.StatusOK || !dry.Valid {
		t.Errorf("the dry run = %d, valid %v, errors %+v, for a candidate the reload applies under "+
			"-public-addr: the pre-flight did not load the node's flag layer", status, dry.Valid, dry.Errors)
	}
	if dry.Replaced != link {
		t.Errorf("the dry run says it replaced %q, want %q", dry.Replaced, link)
	}
}

// TestTheDryRunOfASplitNodeAsksWhichFileTheCandidateReplaces: with several
// files and none marked, the chain cannot say which file a candidate stands
// for, so the dry run answers 400 naming them rather than guessing, or judging
// the candidate alone.
func TestTheDryRunOfASplitNodeAsksWhichFileTheCandidateReplaces(t *testing.T) {
	handler, _, base, channels := splitNode(t)

	status, dry := validate(t, handler, "/api/config/validate", []byte(splitChannels))
	if status != http.StatusBadRequest || dry.Valid || len(dry.Errors) != 1 {
		t.Fatalf("the dry run = %d, valid %v, errors %+v, with no ?source= on a node of two files, want %d",
			status, dry.Valid, dry.Errors, http.StatusBadRequest)
	}
	for _, want := range []string{base, channels, "?source="} {
		if !strings.Contains(dry.Errors[0].Msg, want) {
			t.Errorf("the dry run's refusal %q does not name %q", dry.Errors[0].Msg, want)
		}
	}
}

// TestTheDryRunRefusesASourceTheNodeDoesNotLoad: ?source= names a file outside
// the chain, which no reload of this node would ever read.
func TestTheDryRunRefusesASourceTheNodeDoesNotLoad(t *testing.T) {
	handler, _, base, channels := splitNode(t)
	elsewhere := filepath.Join(t.TempDir(), "channels.cue")

	status, dry := validate(t, handler, withSource(elsewhere), []byte(splitChannels))
	if status != http.StatusBadRequest || dry.Valid || len(dry.Errors) != 1 {
		t.Fatalf("the dry run = %d, valid %v, errors %+v, for ?source=%s, want %d",
			status, dry.Valid, dry.Errors, elsewhere, http.StatusBadRequest)
	}
	for _, want := range []string{elsewhere, base, channels} {
		if !strings.Contains(dry.Errors[0].Msg, want) {
			t.Errorf("the dry run's refusal %q does not name %q", dry.Errors[0].Msg, want)
		}
	}
}
