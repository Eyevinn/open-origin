package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testroutes"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The fixtures in this file are the only ones in the package with a document
// they may write, and that separation is the first of two traps made
// structural. Every other fixture leaves Options.Document nil precisely so that
// auth_test.go's route walk — which issues a *real* request against every
// registered route, with a valid token and {id} filled in as the literal "x" —
// has nothing it could delete (handler_test.go says so at the field).
//
// A writable fixture therefore has to earn its document, and the first test
// below is the one that proves the walk is harmless even against a node that
// does have one.

// operatorDocument is a document an operator wrote: two channels, one of them
// built from a template, and a comment. It declares a channel called "x"
// deliberately — that is the id testroutes.Route.Target puts in the path, so a
// transaction that staged before it checked its precondition would delete a real
// channel here rather than fail to find one.
const operatorDocument = `// The operator's own document. Nothing in here was written by the node.
templates: {
	fast: heartbeatInterval: "1h"
}

channels: {
	news: {
		template: "fast"
		window:   "60s"
	}
	sports: {
		heartbeatInterval: "1h"
		window:            "60s"
	}
	x: {
		heartbeatInterval: "1h"
		window:            "60s"
	}
}
`

// --- fixture ---------------------------------------------------------------

// mutableNode is a control fixture with a real writable document, a real
// config.Store and a real hub behind it. The hub is real because the plan in a
// transaction's response is hub.Reconcile's decision and nothing else: a double
// returning a scripted plan would assert that this package copies a slice, which
// is not the property the response body is interesting for.
type mutableNode struct {
	options  Options
	store    *config.Store
	channels *hub.Hub
	path     string
	log      *bytes.Buffer

	// sources is the precedence chain this node was built from, kept because
	// reload needs it: a reload re-reads the sources, and re-opens the writable
	// document from them (cmd/open-origin/serve.go's supervision.reapply).
	sources []config.Source

	// built is what this fixture has already handed out. A test drives the
	// handler or drives Apply directly, never both: they would be two
	// Transactions over one Document, each believing it knew what was on disk.
	built string

	planeOnce    *ControlPlane
	transactions *Transactions

	mu         sync.Mutex
	reconciled int
}

// newMutableNode writes document to a temporary file and builds a node whose
// configuration comes from it. layers are further precedence layers above the
// file, which is how the flags-layer case is set up.
func newMutableNode(t *testing.T, document string, layers ...config.Source) *mutableNode {
	t.Helper()
	t.Setenv("OPEN_ORIGIN_TEST_CONTROL_TOKEN", theToken)

	path := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(path, []byte(document), 0o644); err != nil {
		t.Fatalf("writing the fixture document: %v", err)
	}

	sources := append([]config.Source{config.FromFile(path)}, layers...)
	cfg, err := config.Load(sources...)
	if err != nil {
		t.Fatalf("loading the fixture document: %v", err)
	}
	writable, err := config.OpenDocument(sources...)
	if err != nil {
		t.Fatalf("opening the fixture document: %v", err)
	}

	logged := &bytes.Buffer{}
	auth, err := NewAuth(bearerListener(config.SecretRef{Env: "OPEN_ORIGIN_TEST_CONTROL_TOKEN"}), logger(logged))
	if err != nil {
		t.Fatalf("NewAuth: %v", err)
	}

	clock := timing.NewScriptedClock(time.Date(2026, 9, 12, 11, 0, 0, 0, time.UTC))
	channels := hub.New(hub.Options{
		Config: cfg,
		Clock:  clock,
		Logger: discardLogger(),
		Stages: idleStages,
	})
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	channels.Start(ctx)

	node := &mutableNode{
		store:    config.NewStore(cfg),
		channels: channels,
		path:     path,
		log:      logged,
		sources:  sources,
	}
	awaitRunning(t, channels, len(cfg.Channels))

	metrics := NewMetrics()
	metrics.RegisterChannels(channels)
	node.options = Options{
		Store:     node.store,
		Document:  writable,
		Sources:   sources,
		Channels:  channels,
		Health:    NewHealth(clock),
		Readiness: &Readiness{},
		Metrics:   metrics,
		Clock:     clock,
		Logger:    logger(logged),
		Auth:      auth,
		Reconcile: func(ctx context.Context, next *config.Config) []hub.ReconcileStep {
			node.mu.Lock()
			node.reconciled++
			node.mu.Unlock()
			return channels.Reconcile(ctx, next)
		},
	}
	return node
}

// plane builds the control plane, once.
func (n *mutableNode) plane(t *testing.T) *ControlPlane {
	t.Helper()
	if n.built == "transactions" {
		t.Fatal("this fixture already handed out a Transactions; two of them over one Document would " +
			"each believe they knew what the file held")
	}
	if n.planeOnce == nil {
		n.built = "handler"
		n.planeOnce = NewControlHandler(n.options)
	}
	return n.planeOnce
}

// handler is the same control plane as an http.Handler, which is all most of
// these tests want of it.
func (n *mutableNode) handler(t *testing.T) http.Handler {
	t.Helper()
	return n.plane(t)
}

// reload is what SIGHUP does, in the order the signal path does it: re-read the
// sources, load, swap, adopt the document the reload just opened, converge
// (cmd/open-origin/serve.go's supervision.reapply). It is spelled out here rather
// than called, because that function belongs to the composition root and this
// package has no dependency on cmd/.
//
// The adopt is the step this file is about. Before dev-143 the signal path had the
// first, second, third and fifth of these and not the fourth, so a node that had
// been edited behind its back stayed refused whatever an operator did to it.
//
// There is no reloadRefused beside it. The rule that a reload adopts only on the
// path config.Load accepted belongs to reapply, and a fixture here that simply
// did not call adopt would be asserting its own behaviour; that property is
// tested where the behaviour is, in cmd/open-origin/reapply_test.go.
//
// It runs through ControlPlane.Reload, under the transaction's lock, as the
// signal path does (dev-451).
func (n *mutableNode) reload(t *testing.T) {
	t.Helper()
	n.plane(t).Reload(func(adopt func(*config.Document, error)) ([]config.FieldError, []string) {
		next, err := config.Load(n.sources...)
		if err != nil {
			t.Fatalf("the reload did not load the document: %v\n%s", err, n.file(t))
		}
		n.store.Swap(next)
		adopt(config.OpenDocument(n.sources...))

		ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
		defer cancel()
		n.channels.Reconcile(ctx, next)
		return nil, nil
	})
}

// direct builds the transaction on its own, for the properties that are about
// the sequence rather than about HTTP — the ones that need a write that fails.
func (n *mutableNode) direct(t *testing.T) *Transactions {
	t.Helper()
	if n.built == "handler" {
		t.Fatal("this fixture already built a handler; a second Transactions over the same Document " +
			"would not know what the first had written")
	}
	if n.transactions == nil {
		n.built = "transactions"
		n.transactions = newTransactions(n.options)
	}
	return n.transactions
}

// send drives one authenticated request against the fixture's handler.
func (n *mutableNode) send(
	t *testing.T, method, target string, body []byte, headers ...string,
) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, n.handler(t), method, target,
		body, append([]string{"Authorization", "Bearer " + theToken}, headers...)...)
}

// etag is what an operator does before every edit: GET the configuration and
// take the tag off it.
func (n *mutableNode) etag(t *testing.T) string {
	t.Helper()
	response := n.send(t, http.MethodGet, "/api/config", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /api/config = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	tag := response.Header().Get("ETag")
	if tag == "" {
		t.Fatal("GET /api/config carries no ETag; If-Match has nothing to be pinned against")
	}
	return tag
}

// file is the writable document as it stands on disk.
func (n *mutableNode) file(t *testing.T) []byte {
	t.Helper()
	document, err := os.ReadFile(n.path)
	if err != nil {
		t.Fatalf("reading the writable document: %v", err)
	}
	return document
}

func (n *mutableNode) reconciles() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.reconciled
}

// result decodes a transaction's answer.
func result(t *testing.T, response *httptest.ResponseRecorder) TransactionResult {
	t.Helper()
	var decoded TransactionResult
	if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
		t.Fatalf("decoding the transaction's answer: %v\n%s", err, response.Body)
	}
	decoded.Status = response.Code
	decoded.ETag = response.Header().Get("ETag")
	return decoded
}

// actions renders a plan as "channel=action" pairs, sorted, which is how every
// assertion below states what it wanted.
//
// Sorted, because the order of the plan is internal/hub's decision and not this
// package's: a transaction renders the steps it was handed in the order it was
// handed them, and hub decides removals before additions for a reason of its own
// (capacity). Asserting on that order here would make these tests fail for a
// change to a property they are not about.
func actions(plan []PlanStep) []string {
	out := make([]string, 0, len(plan))
	for _, step := range plan {
		out = append(out, step.Channel+"="+step.Action)
	}
	slices.Sort(out)
	return out
}

// idleStages is the channel topology these fixtures run: a source that produces
// nothing and a sink that consumes nothing, both ending on the channel's own
// context. internal/hub's NullStages is the same idea and lives in a test file
// of that package, so it cannot be imported; this is the smallest thing that
// makes a channel reach LifecycleRunning, which is what the reconcile decisions
// under test are about.
func idleStages(o hub.StageOptions) (hub.Source, hub.Sink) {
	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)
		go func() {
			<-ctx.Done()
			close(media)
			close(events)
		}()
		return media, events, nil
	}
	sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
		select {
		case <-ctx.Done():
		case <-o.Graceful:
		}
		return nil
	}
	return source, sink
}

// awaitRunning waits until every channel has actually started. The plan a
// reapply produces depends on it: a channel that is not yet live is a restart
// whatever its hash says, so reconciling before the hub has finished starting
// would make the update-versus-restart assertions below measure a race.
func awaitRunning(t *testing.T, channels *hub.Hub, want int) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		running := 0
		for _, state := range channels.Snapshot() {
			if state.Lifecycle == hub.LifecycleRunning {
				running++
			}
		}
		if running == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d channels reached running: %+v", running, want, channels.Snapshot())
		}
		time.Sleep(time.Millisecond)
	}
}

// --- the route walk's real requests ----------------------------------------

// TestTheRouteWalksOwnRequestsTouchNothing is the first trap, asserted
// against a node that could actually lose something to it.
//
// testroutes.Route.Target fills {id} with the literal "x" and auth_test.go's
// walk issues the walked method against that path with a valid token and an
// empty body. The fixture document above declares a channel called "x" on
// purpose: if the precondition were checked anywhere after the staging, this
// test would find that channel gone, the file rewritten and the node
// reconciled — on every `go test ./internal/monitor`.
//
// 428 is the answer, and it is not 401, so
// TestEveryControlRouteAnswersWithTheToken still passes with no exemption.
func TestTheRouteWalksOwnRequestsTouchNothing(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	handler := node.handler(t)
	before := node.file(t)

	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking the control router: %v", err)
	}

	walked := 0
	for _, route := range routes {
		// HEAD /origin/* reads, as its GET does (auth_test.go's declared map).
		read := route.Method == http.MethodHead && route.Pattern == "/origin/*"
		if route.Method == http.MethodGet || read || route.Pattern == "/api/config/validate" {
			continue
		}
		// The console's Restart is not a transaction and takes no If-Match. The
		// walk's request, with no JSON body, is refused and asks for nothing
		// (restart_test.go).
		if route.Pattern == "/api/node/restart" {
			if got := node.send(t, route.Method, route.Target(), nil).Code; got < http.StatusBadRequest {
				t.Errorf("%s with no JSON body = %d, want a refusal", route, got)
			}
			continue
		}
		walked++
		response := node.send(t, route.Method, route.Target(), nil)
		if response.Code != http.StatusPreconditionRequired {
			t.Errorf("%s with a valid token and no If-Match = %d, want %d — the walk in auth_test.go "+
				"issues exactly this request against every route it finds",
				route, response.Code, http.StatusPreconditionRequired)
		}
		if response.Code == http.StatusUnauthorized {
			t.Errorf("%s answered 401, which breaks the walk's other half", route)
		}
	}
	// MON-9's five API transactions. It was seven from dev-144 until dev-1512 removed
	// MON-3's two page forms; the console saves through these five.
	if walked != 5 {
		t.Errorf("the walk found %d mutating routes, want 5; this test is not seeing them", walked)
	}

	if after := node.file(t); !bytes.Equal(before, after) {
		t.Errorf("the route walk rewrote the operator's document:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("the route walk advanced the generation to %d", generation)
	}
	if n := node.reconciles(); n != 0 {
		t.Errorf("the route walk reconciled %d times", n)
	}

	// The channel the walk's DELETE names is still there, which is the whole
	// point of naming it "x" in the fixture.
	cfg, _ := node.store.Current()
	if _, ok := cfg.Channels["x"]; !ok {
		t.Error(`the channel "x" is gone: the route walk performed a real delete`)
	}
}

// --- the precondition ------------------------------------------------------

// TestIfMatchIsRequiredAndIsNotAWildcard. Absent is 428 because two operators
// editing one node through one API is the ordinary case and an unconditional
// PUT is one of them losing an edit without either finding out; "*" is refused
// rather than honoured because "any current representation" is how a client
// spells "overwrite whatever is there", usually by having a precondition field
// it never filled in.
func TestIfMatchIsRequiredAndIsNotAWildcard(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	body := []byte(`{template: "fast", window: "30m"}`)

	for name, header := range map[string]string{
		"absent":         "",
		"the wildcard":   "*",
		"a stale tag":    `"0000000000000000000000000000000000000000000000000000000000000000"`,
		"a weak tag":     `W/` + node.etag(t),
		"another node's": `"cafe"`,
	} {
		t.Run(name, func(t *testing.T) {
			var headers []string
			if header != "" {
				headers = []string{"If-Match", header}
			}
			response := node.send(t, http.MethodPut, "/api/config/channels/news", body, headers...)

			want := http.StatusPreconditionFailed
			if header == "" {
				want = http.StatusPreconditionRequired
			}
			if response.Code != want {
				t.Fatalf("If-Match %q = %d, want %d: %s", header, response.Code, want, response.Body)
			}

			answer := result(t, response)
			if answer.Refusal == "" {
				t.Error("the refusal carries no reason")
			}
			if !strings.Contains(answer.Refusal, "generation 1") && header != "" {
				t.Errorf("the 412 body does not name the current generation, so an operator cannot "+
					"tell what they are behind: %q", answer.Refusal)
			}
			if answer.ETag != node.etag(t) {
				t.Errorf("the refusal carries ETag %q, want the current %q — an operator has to be "+
					"able to retry from the response that refused them", answer.ETag, node.etag(t))
			}
		})
	}

	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a refused precondition advanced the generation to %d", generation)
	}
	if n := node.reconciles(); n != 0 {
		t.Errorf("a refused precondition reconciled %d times", n)
	}
}

// TestTheETagCoversBothMembersOfTheBody is dev-142's corrected contract seen from
// the surface that consumes it. GET /api/config answers with a generation and an
// effective configuration; a tag over the effective bytes alone would let a
// reload that moved only the generation answer with a second representation
// under one strong tag, which is the one thing a strong tag promises cannot
// happen.
func TestTheETagCoversBothMembersOfTheBody(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	first := node.etag(t)

	// The same document loaded again: a different *Config, the same two members,
	// and therefore the same tag.
	same, err := config.Load(config.FromFile(node.path))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := same.ETag(1); got != first {
		t.Errorf("two loads of one document at one generation produced %q and %q", first, got)
	}

	// The same effective configuration under a new generation. Only the
	// generation moved, and the tag has to move with it.
	node.store.Swap(same)
	if second := node.etag(t); second == first {
		t.Errorf("a reload that moved only the generation answered under the same tag %q", first)
	}
}

// --- the plan --------------------------------------------------------------

// TestAWindowEditIsAnUpdateAndEveryOtherChannelIsUnchanged is the response
// body's whole claim: the plan is what the reapply decided, per channel, and the
// channels that were not edited say so rather than being left out.
//
// window is one of config.LiveFields' members, so an edit to it is an update: the
// running pipeline re-reads it and nothing is torn down. The other two channels
// are unchanged, which is NFR-4's isolation as something an operator reads
// rather than infers.
func TestAWindowEditIsAnUpdateAndEveryOtherChannelIsUnchanged(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	answer := result(t, response)
	if got, want := actions(answer.Plan), []string{"news=update", "sports=unchanged", "x=unchanged"}; !equalStrings(got, want) {
		t.Errorf("plan = %v, want %v", got, want)
	}
	if answer.Generation != 2 {
		t.Errorf("the plan reports generation %d, want 2", answer.Generation)
	}
	for _, step := range answer.Plan {
		if step.Channel == "news" && (step.From == "" || step.To == "" || step.From == step.To) {
			t.Errorf("the updated channel's hashes are %q -> %q; an update moves the hash", step.From, step.To)
		}
	}

	// And the node is running it: the store holds the new window under the new
	// generation, which is what /api/config now reports.
	cfg, generation := node.store.Current()
	if generation != 2 {
		t.Errorf("the store is at generation %d, want 2", generation)
	}
	if got := cfg.Channels["news"].Window.String(); got != "30m0s" {
		t.Errorf("news.window = %s, want 30m0s", got)
	}
}

// TestAGridEditIsARestart is the other half of the split, and the one that makes
// the plan worth reading: segmentDuration is captured when the pipeline is
// built, so an edit to it rebuilds that channel and only that channel.
func TestAGridEditIsARestart(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "60s", segmentDuration: "4s"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	answer := result(t, response)
	if got, want := actions(answer.Plan), []string{"news=restart", "sports=unchanged", "x=unchanged"}; !equalStrings(got, want) {
		t.Errorf("plan = %v, want %v", got, want)
	}
}

// TestTheWrittenDocumentIsTheOperatorsOwnText is dev-142's trap seen from this
// side. What reaches the disk is the operator's file with one channel's body
// replaced — not Config.Effective(), which carries every built-in default and,
// worse, every template's fields already merged into the channels that named
// them. Writing that back would sever news from the template it is built from:
// the channel would carry its own copy of every field, and the next edit to
// templates.fast would change nothing.
func TestTheWrittenDocumentIsTheOperatorsOwnText(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	written := string(node.file(t))
	if !strings.Contains(written, `template: "fast"`) {
		t.Errorf("the channel lost its template, so the next edit to templates.fast reaches nothing:\n%s", written)
	}
	if !strings.Contains(written, `window:   "30m"`) && !strings.Contains(written, `window: "30m"`) {
		t.Errorf("the edit is not in the written document:\n%s", written)
	}
	for _, absent := range []string{"maxChannels", "readHeaderTimeout", "drainTimeout", "listeners"} {
		if strings.Contains(written, absent) {
			t.Errorf("the written document carries %q, which the operator never wrote — "+
				"this is the effective rendering, not the document:\n%s", absent, written)
		}
	}
	// The comment the operator wrote is still theirs.
	if !strings.Contains(written, "The operator's own document") {
		t.Errorf("the save deleted the operator's comments:\n%s", written)
	}
}

// --- ordering --------------------------------------------------------------

// TestAFailedWriteLeavesTheGenerationAndTheChannelsAlone asserts the ordering
// rather than assuming it. Nothing is swapped and nothing is reconciled until
// the bytes are on disk, so a write that fails — a full volume, a read-only
// remount, an EXDEV rename — leaves a node running exactly what it was running,
// and says so.
func TestAFailedWriteLeavesTheGenerationAndTheChannelsAlone(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	transactions := node.direct(t)
	before := node.file(t)

	failure := errors.New("no space left on device")
	transactions.write = func(string, []byte) error { return failure }

	answer := transactions.Apply(t.Context(), TransactionRequest{
		Action:   PutChannel,
		ID:       "news",
		Document: []byte(`{template: "fast", window: "30m"}`),
		IfMatch:  currentTag(t, node.store),
		Actor:    "env:OPEN_ORIGIN_TEST_CONTROL_TOKEN",
		Method:   http.MethodPut,
		Route:    "/api/config/channels/{id}",
	})

	if answer.Status != http.StatusInternalServerError {
		t.Fatalf("a failed write answered %d, want %d", answer.Status, http.StatusInternalServerError)
	}
	if !strings.Contains(answer.Refusal, failure.Error()) {
		t.Errorf("the refusal does not say why the write failed: %q", answer.Refusal)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("the store advanced to generation %d after a failed write", generation)
	}
	if n := node.reconciles(); n != 0 {
		t.Errorf("Reconcile ran %d times after a failed write", n)
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Errorf("the document moved after a failed write:\n--- before\n%s\n--- after\n%s", before, after)
	}

	// And the rejected edit is not still staged: the next transaction, with the
	// write restored, must write what *it* was given and nothing else.
	transactions.write = config.WriteDocument
	next := transactions.Apply(t.Context(), TransactionRequest{
		Action:   PutChannel,
		ID:       "sports",
		Document: []byte(`{heartbeatInterval: "1h", window: "45m"}`),
		IfMatch:  currentTag(t, node.store),
	})
	if next.Status != http.StatusOK {
		t.Fatalf("the transaction after a failed write answered %d: %+v", next.Status, next)
	}
	if written := string(node.file(t)); strings.Contains(written, `"30m"`) {
		t.Errorf("the failed transaction's edit reached the disk on the next transaction:\n%s", written)
	}
}

// TestAnInvalidDocumentLeavesTheFileByteIdenticalAndNamesTheField. Validation
// runs before anything is written, so a document that does not load touches
// neither disk nor memory — the ordering is the guarantee, and there is no
// rollback machinery behind it (OPS-5, ADR-0011).
//
// The body is the shape POST /api/config/validate already answers in, because an
// operator who has learned to read one should not have to learn the other.
func TestAnInvalidDocumentLeavesTheFileByteIdenticalAndNamesTheField(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	before := node.file(t)

	response := node.send(t, http.MethodPut, "/api/config",
		[]byte("listeners: public: port: 70000\n"), "If-Match", node.etag(t))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("an invalid document = %d, want %d: %s", response.Code, http.StatusUnprocessableEntity, response.Body)
	}

	answer := result(t, response)
	if len(answer.Errors) == 0 {
		t.Fatalf("the refusal carries no field errors:\n%s", response.Body)
	}
	named := false
	for _, field := range answer.Errors {
		if field.Path == "listeners.public.port" {
			named = true
		}
		if field.Msg == "" {
			t.Errorf("a field error with no message: %+v", field)
		}
	}
	if !named {
		t.Errorf("no field error names listeners.public.port: %+v", answer.Errors)
	}

	if after := node.file(t); !bytes.Equal(before, after) {
		t.Errorf("an invalid document reached the disk:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("an invalid document advanced the generation to %d", generation)
	}
	if n := node.reconciles(); n != 0 {
		t.Errorf("an invalid document reconciled %d times", n)
	}
}

// TestTheWholeChainIsValidatedAndNotTheStagedBytes. Document.Sources hands the
// caller's precedence chain back with the writable slot replaced, so a flags
// layer above the file is still above it when a staged edit is checked. An
// implementation that validated the rendered document on its own would accept an
// edit that a SIGHUP would then reject, and the node would refuse to reload the
// file it had just written.
//
// The contradiction below is a template the flags layer names and the edit
// removes. On its own the rendered document is valid — nothing in the file names
// the template any more — and it is the flags layer that still does, which is
// exactly the case a transaction validating the staged bytes alone would commit.
func TestTheWholeChainIsValidatedAndNotTheStagedBytes(t *testing.T) {
	const document = `templates: {
	fast: heartbeatInterval: "1h"
}

channels: {
	news: {
		heartbeatInterval: "1h"
		window:            "60s"
	}
}
`
	node := newMutableNode(t, document, config.FromFields("flags", map[string]any{
		"channels": map[string]any{"news": map[string]any{"template": "fast"}},
	}))
	before := node.file(t)

	response := node.send(t, http.MethodDelete, "/api/config/templates/fast", nil, "If-Match", node.etag(t))
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("deleting a template the flags layer still names = %d, want %d: %s",
			response.Code, http.StatusUnprocessableEntity, response.Body)
	}

	answer := result(t, response)
	named := false
	for _, field := range answer.Errors {
		if field.Path == "channels.news.template" {
			named = true
		}
	}
	if !named {
		t.Errorf("the refusal does not name the field the flags layer contradicts: %+v", answer.Errors)
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Errorf("the rejected edit reached the disk:\n%s", after)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("the rejected edit advanced the generation to %d", generation)
	}
}

// TestAFlagsLayerIsStillAboveTheDocumentInAValidTransaction is the same property
// where it does not fail: a node started with -control-addr has two sources, is
// still writable, and a transaction against it validates and commits with the
// flags layer in place.
func TestAFlagsLayerIsStillAboveTheDocumentInAValidTransaction(t *testing.T) {
	node := newMutableNode(t, operatorDocument, config.FromFields("flags", map[string]any{
		"listeners": map[string]any{"control": map[string]any{"port": 9099}},
	}))

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT on a flag-layered node = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	// The flag is still the flag, and it is not in the operator's file — which
	// is the failure mode writing the effective rendering back would produce.
	cfg, _ := node.store.Current()
	if got := cfg.Listeners.Control.Port; got != 9099 {
		t.Errorf("the flags layer is gone: control port = %d, want 9099", got)
	}
	if written := string(node.file(t)); strings.Contains(written, "9099") {
		t.Errorf("the flag layer was baked into the operator's document:\n%s", written)
	}
}

// --- the out-of-band edit --------------------------------------------------

// TestAnEditMadeBehindTheNodesBackIsRefused is the other correctness hole,
// and the only test that can prove the check exists.
//
// Config.ETag is a fact about the loaded generation: an operator who edits the
// file by hand and does not reapply moves neither the generation nor the
// effective configuration, so the tag an earlier GET handed out is still valid.
// Their edit is nevertheless about to be rendered over. The transaction re-reads
// the file inside its critical section and compares, and refuses with 409.
func TestAnEditMadeBehindTheNodesBackIsRefused(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	tag := node.etag(t)

	handEdited := operatorDocument + "\n// An operator edited this file directly.\n"
	if err := os.WriteFile(node.path, []byte(handEdited), 0o644); err != nil {
		t.Fatalf("editing the document behind the node's back: %v", err)
	}

	// The tag is still correct — nothing reapplied, so nothing moved — which is
	// exactly why If-Match cannot catch this on its own.
	if now := node.etag(t); now != tag {
		t.Fatalf("the out-of-band edit moved the ETag from %q to %q; this test is measuring the wrong thing",
			tag, now)
	}

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", tag)
	if response.Code != http.StatusConflict {
		t.Fatalf("a PUT over a hand-edited file = %d, want %d: %s",
			response.Code, http.StatusConflict, response.Body)
	}

	answer := result(t, response)
	if !strings.Contains(answer.Refusal, node.path) {
		t.Errorf("the refusal does not name the file: %q", answer.Refusal)
	}
	if !strings.Contains(answer.Refusal, "SIGHUP") {
		t.Errorf("the refusal does not say how to recover: %q", answer.Refusal)
	}
	if got := string(node.file(t)); got != handEdited {
		t.Errorf("the operator's hand edit was rendered over:\n%s", got)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a refused transaction advanced the generation to %d", generation)
	}

	// The remedy, performed. Asserting that the sentence contains the word
	// "SIGHUP" is not a test of anything: before dev-143 that sentence was in this
	// refusal, SIGHUP moved neither the document nor the bytes it is compared
	// against, and this node answered 409 to every transaction for the rest of
	// its life — the refusal naming a remedy that did nothing. A refusal is only
	// an instruction if following it works, so this follows it.
	node.reload(t)

	retry := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if retry.Code != http.StatusOK {
		t.Fatalf("the retry the refusal told the operator to make = %d, want %d: %s\n"+
			"the refusal names a remedy that does not work", retry.Code, http.StatusOK, retry.Body)
	}
	cfg, generation := node.store.Current()
	if generation != 3 {
		t.Errorf("the reload and the retry produced generation %d, want 3", generation)
	}
	if got := cfg.Channels["news"].Window.String(); got != "30m0s" {
		t.Errorf("news.window = %s after the retry, want 30m0s", got)
	}
}

// TestTheDocumentAReloadAdoptsIsTheFileTheOperatorEdited is the deeper half of
// the same defect, and the one a fix that only moved the bytes would leave
// behind.
//
// A *config.Document is the syntax tree parsed when the file was opened. A
// reload that adopted the file's new bytes without re-opening it would let the
// next transaction pass the 409 check and then render that stale tree over the
// operator's edit — a silent revert, reported as a 200, of work the node had
// just been told to adopt. So the edit here declares a whole channel: if the
// node stages into the tree it opened at startup, "weather" leaves the file and
// leaves the running node with it.
func TestTheDocumentAReloadAdoptsIsTheFileTheOperatorEdited(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	handEdited := operatorDocument + `
channels: weather: {
	heartbeatInterval: "1h"
	window:            "60s"
}
`
	if err := os.WriteFile(node.path, []byte(handEdited), 0o644); err != nil {
		t.Fatalf("editing the document behind the node's back: %v", err)
	}
	node.reload(t)

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("a transaction after the reload that adopted the edit = %d, want %d: %s",
			response.Code, http.StatusOK, response.Body)
	}

	written := string(node.file(t))
	if !strings.Contains(written, "weather") {
		t.Errorf("the transaction rendered the tree this node opened at startup over the operator's "+
			"edit: the channel they added is gone from their own file\n%s", written)
	}
	if !strings.Contains(written, `"30m"`) {
		t.Errorf("the transaction's own edit is not in the file:\n%s", written)
	}
	cfg, _ := node.store.Current()
	if _, running := cfg.Channels["weather"]; !running {
		t.Errorf("the node is not running the channel the operator added and it reloaded: %v",
			slices.Sorted(maps.Keys(cfg.Channels)))
	}
	if got := cfg.Channels["news"].Window.String(); got != "30m0s" {
		t.Errorf("news.window = %s, want 30m0s", got)
	}
}

// TestASecondEditBehindTheNodesBackAfterAReloadIsStillRefused. Adopting a file
// is not disabling the check: the node adopts what it was told to adopt, and the
// *next* edit it was not told about is refused exactly as the first one was.
func TestASecondEditBehindTheNodesBackAfterAReloadIsStillRefused(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	first := operatorDocument + "\nchannels: weather: window: \"60s\"\n"
	if err := os.WriteFile(node.path, []byte(first), 0o644); err != nil {
		t.Fatalf("the first edit behind the node's back: %v", err)
	}
	node.reload(t)

	second := first + "\nchannels: traffic: window: \"60s\"\n"
	if err := os.WriteFile(node.path, []byte(second), 0o644); err != nil {
		t.Fatalf("the second edit behind the node's back: %v", err)
	}

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusConflict {
		t.Fatalf("a PUT over a second hand edit = %d, want %d: %s\n"+
			"one adoption must not stand in for every later edit this node was never told about",
			response.Code, http.StatusConflict, response.Body)
	}
	if got := string(node.file(t)); got != second {
		t.Errorf("the second hand edit was rendered over:\n%s", got)
	}
}

// TestAReloadThatCannotReopenTheDocumentRefusesMutationsAndSaysWhy.
//
// The file can stop being writable while the node runs: replaced by a symlink
// into a ConfigMap mount, or left in a directory that has become read-only.
// config.OpenDocument refuses it for the reasons it states, and there are only
// two answers available — keep the stale tree, which would render it over the
// file at the next transaction, or carry the refusal. It carries the refusal,
// and the node keeps running and keeps serving: an operator loses the ability to
// edit this node through the API, not the channels it is packaging.
func TestAReloadThatCannotReopenTheDocumentRefusesMutationsAndSaysWhy(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	mount := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(mount, []byte(operatorDocument), 0o644); err != nil {
		t.Fatalf("writing the file the symlink points at: %v", err)
	}
	if err := os.Remove(node.path); err != nil {
		t.Fatalf("removing the writable file: %v", err)
	}
	if err := os.Symlink(mount, node.path); err != nil {
		t.Fatalf("replacing the writable file with a symlink: %v", err)
	}

	// The reload still loads — a symlink reads perfectly well — so the node
	// keeps packaging. It is only the *writing* of that file that is refused.
	node.reload(t)

	body := node.send(t, http.MethodGet, "/api/config", nil).Body.String()
	if !strings.Contains(body, "symbolic link") {
		t.Errorf("GET /api/config does not say this node can no longer be edited:\n%s", body)
	}

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("a mutation on a node whose document can no longer be opened = %d, want %d: %s",
			response.Code, http.StatusServiceUnavailable, response.Body)
	}
	if refusal := result(t, response).Refusal; !strings.Contains(refusal, "symbolic link") {
		t.Errorf("the refusal does not carry config.OpenDocument's reason: %q", refusal)
	}
	if _, generation := node.store.Current(); generation != 2 {
		t.Errorf("the generation is %d, want 2: the reload applied, only the writing was refused",
			generation)
	}
	if code := node.send(t, http.MethodGet, "/api/streams", nil).Code; code != http.StatusOK {
		t.Errorf("/api/streams = %d after a document that can no longer be opened; a node that cannot "+
			"be edited is still a node that reports on what it is packaging", code)
	}
}

// TestASecondTransactionIsNotAnOutOfBandEdit is the other side of the same
// check, and the reason it is not written against Document.Original().
//
// Original() is the file as OpenDocument read it and it never moves again. A
// comparison against it would be correct for exactly one transaction: the second
// would find the file holding what the first wrote, decide somebody had edited
// it behind the node's back, and answer 409 for the rest of the run.
func TestASecondTransactionIsNotAnOutOfBandEdit(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	for i, window := range []string{"30m", "45m", "90m"} {
		response := node.send(t, http.MethodPut, "/api/config/channels/news",
			[]byte(fmt.Sprintf(`{template: "fast", window: %q}`, window)), "If-Match", node.etag(t))
		if response.Code != http.StatusOK {
			t.Fatalf("transaction %d answered %d, want %d: %s", i+1, response.Code, http.StatusOK, response.Body)
		}
	}

	cfg, generation := node.store.Current()
	if generation != 4 {
		t.Errorf("three transactions produced generation %d, want 4", generation)
	}
	if got := cfg.Channels["news"].Window.String(); got != "1h30m0s" {
		t.Errorf("news.window = %s, want 1h30m0s", got)
	}
}

// --- concurrency -----------------------------------------------------------

// TestTwoConcurrentPutsWithOneValidIfMatchCommitOnce is the second trap.
//
// config.Store's mutex guards the pointer swap and nothing else, and Swap
// neither validates nor fails. With the precondition evaluated outside the
// transaction's own lock, two PUTs carrying the same valid If-Match both pass
// it, both render, both write, and the second rename wins while both answer 200
// with a plan — one of the operators is told their edit was applied when it was
// overwritten a millisecond later.
//
// One lock spanning stage -> validate -> write -> swap -> reconcile is the fix,
// and this is what it looks like from outside: one 200, one 412, one generation
// advanced, one reconcile, and the file holding exactly the winner's edit.
func TestTwoConcurrentPutsWithOneValidIfMatchCommitOnce(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	tag := node.etag(t)

	type outcome struct {
		code   int
		window string
	}
	outcomes := make(chan outcome, 2)
	var start sync.WaitGroup
	start.Add(1)
	for _, window := range []string{"30m", "45m"} {
		go func() {
			start.Wait()
			response := node.send(t, http.MethodPut, "/api/config/channels/news",
				[]byte(fmt.Sprintf(`{template: "fast", window: %q}`, window)), "If-Match", tag)
			outcomes <- outcome{code: response.Code, window: window}
		}()
	}
	start.Done()

	var committed, refused int
	var winner string
	for range 2 {
		got := <-outcomes
		switch got.code {
		case http.StatusOK:
			committed++
			winner = got.window
		case http.StatusPreconditionFailed:
			refused++
		default:
			t.Errorf("a concurrent PUT answered %d, want 200 or 412", got.code)
		}
	}

	if committed != 1 || refused != 1 {
		t.Fatalf("%d of two concurrent PUTs committed and %d were refused; both passing one "+
			"precondition is the hole this lock exists to close", committed, refused)
	}
	cfg, generation := node.store.Current()
	if generation != 2 {
		t.Errorf("two concurrent PUTs produced generation %d, want 2", generation)
	}
	if n := node.reconciles(); n != 1 {
		t.Errorf("two concurrent PUTs reconciled %d times, want 1", n)
	}
	want := map[string]string{"30m": "30m0s", "45m": "45m0s"}[winner]
	if got := cfg.Channels["news"].Window.String(); got != want {
		t.Errorf("the node is running window %s; the transaction that answered 200 wrote %s", got, want)
	}
	if written := string(node.file(t)); !strings.Contains(written, `"`+winner+`"`) {
		t.Errorf("the file does not hold the committed edit %q:\n%s", winner, written)
	}
}

// TestReloadsAndTransactionsDoNotRaceOverTheDocument is the swap's half of the
// mutex's job, and is written for -race.
//
// A reload replaces the document, the bytes it is compared against and the
// refusal in one value, under the same lock a transaction holds from its
// precondition to its converge. So a transaction either finishes before a reload
// or begins after one, and never stages into one document while checking
// another's bytes. The reporting methods read that value without the lock, which
// is the other thing -race is here to judge.
//
// The outcomes are asserted as a set and not as a sequence: an operator who
// reloads a node while editing it through the API is racing themselves, and
// either answer is correct. What must not happen is a fifth answer, a panic, or
// a file that no longer loads.
func TestReloadsAndTransactionsDoNotRaceOverTheDocument(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	plane := node.plane(t)
	// The document's own path, which is node.path with its directory
	// canonicalised (config.Document.Path). Taking it from here rather than
	// composing it means the assertion below is about the reload, not about how
	// this platform spells its temporary directory.
	writable, _ := plane.transactions.Writable()

	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, window := range []string{"30m", "45m"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg, generation := node.store.Current()
			codes <- node.send(t, http.MethodPut, "/api/config/channels/news",
				[]byte(fmt.Sprintf(`{template: "fast", window: %q}`, window)),
				"If-Match", cfg.ETag(generation)).Code
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			plane.Reload(func(adopt func(*config.Document, error)) ([]config.FieldError, []string) {
				next, err := config.Load(node.sources...)
				if err != nil {
					t.Errorf("a concurrent reload did not load the document: %v", err)
					return nil, nil
				}
				node.store.Swap(next)
				adopt(config.OpenDocument(node.sources...))
				return nil, nil
			})
		}()
	}
	wg.Wait()
	close(codes)

	for code := range codes {
		switch code {
		case http.StatusOK, http.StatusConflict, http.StatusPreconditionFailed:
		default:
			t.Errorf("a PUT racing a reload answered %d, want 200, 409 or 412", code)
		}
	}
	if _, err := config.Load(node.sources...); err != nil {
		t.Errorf("the document does not load after the race: %v\n%s", err, node.file(t))
	}
	if path, _ := plane.transactions.Writable(); path != writable {
		t.Errorf("the node writes %q after the race, want %q", path, writable)
	}
}

// --- deletes, absences and refusals ----------------------------------------

// TestADeleteRemovesTheChannelAndStopsIt.
func TestADeleteRemovesTheChannelAndStopsIt(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodDelete, "/api/config/channels/sports", nil, "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("DELETE = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	answer := result(t, response)
	if got, want := actions(answer.Plan), []string{"news=unchanged", "sports=stop", "x=unchanged"}; !equalStrings(got, want) {
		t.Errorf("plan = %v, want %v", got, want)
	}
	if written := string(node.file(t)); strings.Contains(written, "sports") {
		t.Errorf("the deleted channel is still declared:\n%s", written)
	}
}

// TestADeleteOfSomethingTheDocumentNeverDeclaredIs404, which is the difference
// between an edit to retry and an edit to stop making.
func TestADeleteOfSomethingTheDocumentNeverDeclaredIs404(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	for _, target := range []string{"/api/config/channels/absent", "/api/config/templates/absent"} {
		response := node.send(t, http.MethodDelete, target, nil, "If-Match", node.etag(t))
		if response.Code != http.StatusNotFound {
			t.Errorf("DELETE %s = %d, want %d: %s", target, response.Code, http.StatusNotFound, response.Body)
		}
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a 404 advanced the generation to %d", generation)
	}
}

// TestATemplateEditReachesTheChannelsBuiltFromIt is the case the effective
// rendering cannot serve at all: by the time Load has run, every template has
// been merged into the channels that named it, so editing one is only possible
// against the operator's document.
func TestATemplateEditReachesTheChannelsBuiltFromIt(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodPut, "/api/config/templates/fast",
		[]byte(`{heartbeatInterval: "2h"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT template = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	answer := result(t, response)
	if got, want := actions(answer.Plan), []string{"news=restart", "sports=unchanged", "x=unchanged"}; !equalStrings(got, want) {
		t.Errorf("plan = %v, want %v — only the channel built from the template moved", got, want)
	}
	cfg, _ := node.store.Current()
	if got := cfg.Channels["news"].HeartbeatInterval.String(); got != "2h0m0s" {
		t.Errorf("news.heartbeatInterval = %s, want 2h0m0s: the template edit did not reach it", got)
	}
}

// TestANodeWithNoWritableDocumentRefusesEveryMutationAndSaysWhyOnce. The refusal
// is resolved at startup by config.OpenDocument, so it is an answer GET
// /api/config can give before an operator composes an edit — rather than
// something they discover halfway through one.
func TestANodeWithNoWritableDocumentRefusesEveryMutationAndSaysWhy(t *testing.T) {
	handler, deps := control(t, config.Load, nil)

	body := do(t, handler, http.MethodGet, "/api/config", nil).Body.String()
	if !strings.Contains(body, "no configuration file in the precedence chain") {
		t.Errorf("GET /api/config does not say why this node cannot be edited:\n%s", body)
	}

	tag := do(t, handler, http.MethodGet, "/api/config", nil).Header().Get("ETag")
	for _, route := range []struct{ method, target string }{
		{http.MethodPut, "/api/config"},
		{http.MethodPut, "/api/config/channels/news"},
		{http.MethodDelete, "/api/config/channels/news"},
		{http.MethodPut, "/api/config/templates/fast"},
		{http.MethodDelete, "/api/config/templates/fast"},
	} {
		response := do(t, handler, route.method, route.target, []byte("{}"), "If-Match", tag)
		if response.Code != http.StatusServiceUnavailable {
			t.Errorf("%s %s = %d, want %d", route.method, route.target,
				response.Code, http.StatusServiceUnavailable)
		}
		if !strings.Contains(response.Body.String(), "no configuration file") {
			t.Errorf("%s %s does not say why it was refused:\n%s", route.method, route.target, response.Body)
		}
	}
	if _, generation := deps.Store.Current(); generation != 1 {
		t.Errorf("a node with nothing to write advanced its generation to %d", generation)
	}
}

// --- secrets ---------------------------------------------------------------

// TestALiteralSecretIsRefusedAndNeverEchoedBack is OPS-5 over the HTTP body.
// internal/config already proves Load refuses a literal where the schema wants a
// #SecretRef and does not quote it back (TestAnInlinedSecretIsNotEchoedBack);
// what is worth proving a second time is that the refusal survives the trip
// through this handler, because the body is the one an operator has just pasted
// a credential into and the one a proxy will log.
func TestALiteralSecretIsRefusedAndNeverEchoedBack(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	const credential = "postgres://open-origin:hunter2@db/open-origin"

	response := node.send(t, http.MethodPut, "/api/config",
		[]byte("node: {role: \"packager\", postgres: dsn: \""+credential+"\"}\n"),
		"If-Match", node.etag(t))

	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a literal secret = %d, want %d: %s", response.Code, http.StatusUnprocessableEntity, response.Body)
	}
	if strings.Contains(response.Body.String(), "hunter2") {
		t.Errorf("the refusal quotes the credential back:\n%s", response.Body)
	}
	if !strings.Contains(response.Body.String(), "node.postgres.dsn") {
		t.Errorf("the refusal does not name the field:\n%s", response.Body)
	}
	if strings.Contains(node.log.String(), "hunter2") {
		t.Errorf("the audit line carries the credential:\n%s", node.log)
	}
}

// TestASecretReferenceStaysAReferenceInBothDirections. A #SecretRef goes into
// the document as a reference and comes back out of it as one: the transaction
// writes the operator's own text, and the effective rendering has no value to
// redact because none ever entered (internal/config/render.go).
func TestASecretReferenceStaysAReferenceInBothDirections(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodPut, "/api/config",
		[]byte(operatorDocument+"\nnode: {role: \"packager\", postgres: dsn: {env: \"OPEN_ORIGIN_DSN\"}}\n"),
		"If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("a document carrying a secret reference = %d, want %d: %s",
			response.Code, http.StatusOK, response.Body)
	}

	written := string(node.file(t))
	if !strings.Contains(written, `env: "OPEN_ORIGIN_DSN"`) {
		t.Errorf("the reference is not in the written document as a reference:\n%s", written)
	}
	read := node.send(t, http.MethodGet, "/api/config", nil).Body.String()
	if !strings.Contains(read, "OPEN_ORIGIN_DSN") {
		t.Errorf("the effective configuration does not report where the secret comes from:\n%s", read)
	}
}

// --- the audit line --------------------------------------------------------

// TestOneAuditLinePerTransactionNamesTheTokenByNameAndNeverItsValue is MON-9's
// record and MON-10's rule in one assertion. Applied and refused write the same
// line with a different outcome, because an operator reading a log for "who
// changed this node" must not have to know two formats — and a refusal is
// exactly as interesting as a commit.
func TestOneAuditLinePerTransactionNamesTheTokenByNameAndNeverItsValue(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	applied := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if applied.Code != http.StatusOK {
		t.Fatalf("PUT = %d: %s", applied.Code, applied.Body)
	}
	// A stale tag now: the generation moved under it.
	refused := node.send(t, http.MethodDelete, "/api/config/channels/sports", nil,
		"If-Match", `"0000000000000000000000000000000000000000000000000000000000000000"`)
	if refused.Code != http.StatusPreconditionFailed {
		t.Fatalf("DELETE with a stale tag = %d: %s", refused.Code, refused.Body)
	}

	lines := transactionLines(node.log.String())
	if len(lines) != 2 {
		t.Fatalf("two transactions wrote %d audit lines:\n%s", len(lines), node.log)
	}

	for _, want := range []string{
		`actor=env:OPEN_ORIGIN_TEST_CONTROL_TOKEN`,
		`method=PUT`,
		`route=/api/config/channels/{id}`,
		`target=channels.news`,
		`outcome=applied`,
		// The plan travels as one field, in the order hub decided it; the
		// assertion is that every channel is in it, not what order hub chose.
		`plan=`,
		`news=update`,
		`sports=unchanged`,
		`x=unchanged`,
	} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("the applied transaction's line does not carry %s:\n%s", want, lines[0])
		}
	}
	for _, want := range []string{
		`actor=env:OPEN_ORIGIN_TEST_CONTROL_TOKEN`,
		`method=DELETE`,
		`target=channels.sports`,
		`outcome=refused`,
	} {
		if !strings.Contains(lines[1], want) {
			t.Errorf("the refused transaction's line does not carry %s:\n%s", want, lines[1])
		}
	}

	// The token, and every prefix of it long enough to be a credential, appears
	// in neither line. The log is where a leaked credential lives longest.
	for name, secret := range map[string]string{
		"the token":             theToken,
		"a prefix of the token": theToken[:12],
	} {
		if strings.Contains(node.log.String(), secret) {
			t.Errorf("the audit log leaks %s:\n%s", name, node.log)
		}
	}
}

// TestADocumentLargerThanTheRouteAcceptsIsRefusedAndStillAudited. The bodies a
// route bounds are read before Apply is called, so an oversized document never
// becomes a transaction — and a mutating attempt that left no audit line would
// be the one hole in the record. A channel is bounded far below a document,
// because a channel is not a document.
func TestADocumentLargerThanTheRouteAcceptsIsRefusedAndStillAudited(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	oversized := []byte("{window: \"60s\" // " + strings.Repeat("x", maxChannelDocument) + "\n}")

	response := node.send(t, http.MethodPut, "/api/config/channels/news", oversized,
		"If-Match", node.etag(t))
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("an oversized channel body = %d, want %d: %s",
			response.Code, http.StatusRequestEntityTooLarge, response.Body)
	}
	if before, after := len(operatorDocument), len(node.file(t)); before != after {
		t.Errorf("the oversized request changed the document (%d bytes to %d)", before, after)
	}
	if lines := transactionLines(node.log.String()); len(lines) != 1 {
		t.Fatalf("the refused-at-the-door request wrote %d audit lines, want 1:\n%s",
			len(lines), node.log)
	} else if !strings.Contains(lines[0], "outcome=refused") ||
		!strings.Contains(lines[0], "target=channels.news") {
		t.Errorf("the audit line does not record what was refused:\n%s", lines[0])
	}

	// And the whole-document route still takes a body a channel route will not:
	// the two bounds are different numbers for different things.
	if maxChannelDocument >= maxConfigDocument {
		t.Errorf("maxChannelDocument (%d) is not below maxConfigDocument (%d)",
			maxChannelDocument, maxConfigDocument)
	}
}

// TestADrainingNodeRefusesEveryTransactionAndStillAnswersTheDryRun is dev-573's
// first guard. A transaction that reconciled during the drain started again
// every channel the drain had just stopped, so a draining node takes no
// configuration change: 503, with the reason, and the audit line every other
// refusal writes. The dry run changes nothing, so it still answers — an
// operator's CI checking a document against this node is not work the drain has
// to stop.
func TestADrainingNodeRefusesEveryTransactionAndStillAnswersTheDryRun(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	tag := node.etag(t)
	node.options.Readiness.BeginDrain()

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "60s", segmentDuration: "4s"}`), "If-Match", tag)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("a PUT while draining = %d, want %d: %s", response.Code, http.StatusServiceUnavailable, response.Body)
	}
	if refusal := result(t, response).Refusal; !strings.Contains(refusal, "draining") {
		t.Errorf("the refusal does not say the node is draining: %q", refusal)
	}
	if got := node.reconciles(); got != 0 {
		t.Errorf("a refused transaction reconciled %d times", got)
	}
	if string(node.file(t)) != operatorDocument {
		t.Errorf("a refused transaction changed the document:\n%s", node.file(t))
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a refused transaction moved the generation to %d", generation)
	}
	if lines := transactionLines(node.log.String()); len(lines) != 1 {
		t.Fatalf("a refused transaction wrote %d audit lines, want 1:\n%s", len(lines), node.log)
	} else if !strings.Contains(lines[0], "outcome=refused") || !strings.Contains(lines[0], "status=503") {
		t.Errorf("the audit line does not record the refusal:\n%s", lines[0])
	}

	for _, c := range []struct {
		document string
		want     int
	}{
		{operatorDocument, http.StatusOK},
		{`channels: news: window: 7`, http.StatusUnprocessableEntity},
	} {
		if dry := node.send(t, http.MethodPost, "/api/config/validate", []byte(c.document)); dry.Code != c.want {
			t.Errorf("the dry run while draining = %d, want %d: %s", dry.Code, c.want, dry.Body)
		}
	}
}

// TestADrainingNodeRefusesAReload is dev-606, the reload's half of the guard above.
// A reload that takes the transaction lock once the drain has begun — one queued
// behind a transaction when SIGTERM landed — is refused as a transaction is:
// its body never runs, so nothing is loaded, swapped or reconciled, and the
// refusal is a WARN, the signal path having no caller to answer.
func TestADrainingNodeRefusesAReload(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	plane := node.plane(t)
	var ran int
	reload := func(func(*config.Document, error)) ([]config.FieldError, []string) { ran++; return nil, nil }

	plane.Reload(reload)
	if ran != 1 {
		t.Fatalf("a reload on a node that is not draining ran %d times, want once", ran)
	}
	node.options.Readiness.BeginDrain()
	plane.Reload(reload)
	if ran != 1 {
		t.Errorf("a reload on a draining node ran: the drain stops the channels it would rebuild (dev-606)")
	}
	if !strings.Contains(node.log.String(), "reload refused: "+drainingRefusal) {
		t.Errorf("the refused reload logged no refusal:\n%s", node.log)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a refused reload moved the generation to %d", generation)
	}
}

// TestATakeoverRefusesEveryTransactionUntilItEnds is dev-2684. The taker runs the
// configuration it loaded at its start, so a transaction this node applied
// during a takeover was undone at the hand-over, or answered 200 and never
// applied. While Options.TakingOver says one is under way a transaction is
// refused with the drain's 503 and a reason of its own, and changes nothing; once
// the takeover ends with this node running on, the same request applies. A
// reload is not refused here: the SIGHUP's refusal is the composition root's,
// because a first read's re-apply, which changes nothing the file holds, runs
// through Reload too.
func TestATakeoverRefusesEveryTransactionUntilItEnds(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	var takingOver atomic.Bool
	node.options.TakingOver = takingOver.Load
	tag := node.etag(t)
	change := []byte(`{template: "fast", window: "60s", segmentDuration: "4s"}`)

	takingOver.Store(true)
	response := node.send(t, http.MethodPut, "/api/config/channels/news", change, "If-Match", tag)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("a PUT during a takeover = %d, want %d: %s", response.Code, http.StatusServiceUnavailable, response.Body)
	}
	if refusal := result(t, response).Refusal; !strings.HasPrefix(refusal, TakeoverRefusal) {
		t.Errorf("the refusal does not say a takeover is under way: %q", refusal)
	}
	if got := node.reconciles(); got != 0 {
		t.Errorf("a refused transaction reconciled %d times", got)
	}
	if string(node.file(t)) != operatorDocument {
		t.Errorf("a refused transaction changed the document:\n%s", node.file(t))
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a refused transaction moved the generation to %d", generation)
	}
	if lines := transactionLines(node.log.String()); len(lines) != 1 ||
		!strings.Contains(lines[0], "outcome=refused") || !strings.Contains(lines[0], "status=503") {
		t.Errorf("the refusal's audit line is not one refused 503:\n%s", node.log)
	}
	var ran int
	node.plane(t).Reload(func(func(*config.Document, error)) ([]config.FieldError, []string) { ran++; return nil, nil })
	if ran != 1 {
		t.Errorf("a reload during a takeover ran %d times, want once: the plane does not refuse it", ran)
	}

	takingOver.Store(false)
	if response := node.send(t, http.MethodPut, "/api/config/channels/news", change, "If-Match", tag); response.Code != http.StatusOK {
		t.Fatalf("a PUT once the takeover was taken back = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
}

// TestQuiesceWaitsForTheLockNoLongerThanTheDrainDeadline is the bound on dev-573's
// second guard (dev-577). The drain stops the channels under the transaction lock,
// and a holder can be stuck short of the reconcile the deadline cuts — a reload
// still reading its sources. Past the deadline the stop runs anyway, and the
// lock is still handed on when the holder lets it go.
func TestQuiesceWaitsForTheLockNoLongerThanTheDrainDeadline(t *testing.T) {
	transactions := newMutableNode(t, operatorDocument).direct(t)
	transactions.mu.Lock()

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	stopped := make(chan struct{})
	go transactions.Quiesce(ctx, func() { close(stopped) })
	select {
	case <-stopped:
	case <-time.After(testsupport.WaitCap(t)):
		transactions.mu.Unlock()
		t.Fatal("Quiesce was still waiting for the transaction lock long past a 50ms drain deadline: " +
			"a holder stuck outside its reconcile would hold the drain open forever (dev-577)")
	}

	transactions.mu.Unlock()
	acquired := make(chan struct{})
	go func() {
		transactions.mu.Lock()
		close(acquired)
		transactions.mu.Unlock()
	}()
	select {
	case <-acquired:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("after a Quiesce that gave up waiting, the transaction lock was never released")
	}
}

// transactionLines pulls the audit lines out of a captured log.
func transactionLines(log string) []string {
	var out []string
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, `msg="control transaction"`) {
			out = append(out, line)
		}
	}
	return out
}

// --- the metrics stay bounded ----------------------------------------------

// TestTheControlRequestMetricsGainNoPathLabel is MON-12 over the new routes.
// Channel ids are operator free text, so a path label would be an unbounded
// series set; observe (prometheus.go) takes a status code and no path, and this
// is the assertion that keeps it that way when a route with a parameter exists
// to tempt it.
func TestTheControlRequestMetricsGainNoPathLabel(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	node.send(t, http.MethodDelete, "/api/config/channels/a-channel-nobody-has", nil,
		"If-Match", node.etag(t))

	scrape := node.send(t, http.MethodGet, "/metrics", nil).Body.String()
	for _, line := range strings.Split(scrape, "\n") {
		if !strings.HasPrefix(line, "open_origin_control_request") {
			continue
		}
		for _, leaked := range []string{"news", "a-channel-nobody-has", "path=", "route="} {
			if strings.Contains(line, leaked) {
				t.Errorf("a control-request series carries %q, which is operator free text (MON-12):\n%s",
					leaked, line)
			}
		}
	}
	if !strings.Contains(scrape, `open_origin_control_requests_total{code="200"}`) {
		t.Errorf("the control requests are not counted by status code at all:\n%s", scrape)
	}
}

// --- SIGHUP still reads what the API wrote ---------------------------------

// TestSIGHUPReadsWhatTheAPIWroteAndChangesNothing is the negative this whole
// design rests on: the API and the signal path are two ways to move one
// document, not two sources of truth. A reapply after a transaction re-reads the
// sources, loads the file the transaction wrote, advances the generation, and
// converges on a plan in which nothing moves — because the transaction already
// converged on exactly this snapshot.
//
// It is the in-process half of the property; the live lane runs the same thing
// against a real node with a real SIGHUP.
func TestSIGHUPReadsWhatTheAPIWroteAndChangesNothing(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m", segmentDuration: "4s"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}

	// What the signal path does: re-read the sources, Load, Swap, reconcile.
	reloaded, err := config.Load(config.FromFile(node.path))
	if err != nil {
		t.Fatalf("the document the API wrote does not load: %v\n%s", err, node.file(t))
	}
	generation := node.store.Swap(reloaded)
	if generation != 3 {
		t.Errorf("the reapply produced generation %d, want 3", generation)
	}

	ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer cancel()
	plan := renderPlan(node.channels.Reconcile(ctx, reloaded))
	for _, step := range plan {
		if step.Action != string(hub.ReconcileUnchanged) {
			t.Errorf("a SIGHUP after a transaction moved %s: %v — the two paths disagree about "+
				"what the document says", step.Channel, actions(plan))
		}
	}
	if got := reloaded.Channels["news"].Window.String(); got != "30m0s" {
		t.Errorf("the reloaded document has news.window = %s, want 30m0s", got)
	}
}

// --- construction ----------------------------------------------------------

// TestAControlHandlerThatCannotConvergeIsNotAShape. A nil reapply hook has no
// safe reading: a transaction would write the file, swap the generation and
// answer 200 with an empty plan while every running channel kept the old
// configuration. The same argument as the nil Auth beside it, and the same
// answer — fail at startup, deterministically, before a port is bound.
func TestAControlHandlerThatCannotConvergeIsNotAShape(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("NewControlHandler accepted a nil Reconcile; a handler that commits without " +
				"converging must not be constructible")
		}
	}()
	NewControlHandler(Options{Auth: unguardedAuth(t, io.Discard)})
}

// --- small helpers ---------------------------------------------------------

func currentTag(t *testing.T, store *config.Store) string {
	t.Helper()
	cfg, generation := store.Current()
	return cfg.ETag(generation)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
