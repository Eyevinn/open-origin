package monitor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

func TestHealthzIsProcessLiveness(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	response := do(t, handler, http.MethodGet, "/healthz", nil)
	if response.Code != http.StatusOK {
		t.Errorf("/healthz = %d, want %d", response.Code, http.StatusOK)
	}
}

// TestHealthzStaysUpWhileDraining: a liveness probe that fails during shutdown
// gets the process killed part way through its drain, which is the opposite of
// what NFR-13 asks for. Readiness is the signal that flips.
func TestHealthzStaysUpWhileDraining(t *testing.T) {
	handler, deps := control(t, config.Load, nil)
	deps.Readiness.BeginDrain()

	if got := do(t, handler, http.MethodGet, "/healthz", nil).Code; got != http.StatusOK {
		t.Errorf("/healthz while draining = %d, want %d", got, http.StatusOK)
	}
}

// TestReadyzRefusesANodeWithNothingToServe reverses M0's answer, deliberately.
// A node with no channels was trivially ready then, on the reasoning that
// nothing could fail to run; readiness is whether to send this node traffic, and
// there is no traffic it can serve (MON-14). The whole set of readiness
// assertions lives in readiness_test.go — this one stays here because it is the
// answer /readyz gives before any channel exists to have a policy applied to it.
func TestReadyzRefusesANodeWithNothingToServe(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	if got := do(t, handler, http.MethodGet, "/readyz", nil).Code; got != http.StatusServiceUnavailable {
		t.Errorf("/readyz = %d, want %d — a node with nothing to serve is not a node to send traffic to",
			got, http.StatusServiceUnavailable)
	}
}

// TestReadyzFailsImmediatelyOnDrain is NFR-13's ordering: readiness goes first,
// before any listener stops accepting.
func TestReadyzFailsImmediatelyOnDrain(t *testing.T) {
	handler, deps := control(t, config.Load, nil)
	deps.Readiness.BeginDrain()

	if got := do(t, handler, http.MethodGet, "/readyz", nil).Code; got != http.StatusServiceUnavailable {
		t.Errorf("/readyz while draining = %d, want %d", got, http.StatusServiceUnavailable)
	}
}

func TestConfigEndpointBody(t *testing.T) {
	handler, _ := control(t, func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources,
			config.FromBytes("config.cue", []byte("listeners: control: port: 9090\n")))...)
	}, nil)

	response := do(t, handler, http.MethodGet, "/api/config", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("/api/config = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("Content-Type = %q", got)
	}
	testgolden.Assert(t, "config", response.Body.Bytes())
}

// TestConfigEndpointCarriesTheGeneration: an operator comparing two nodes has to
// be able to tell "different configuration" from "different generation of the
// same configuration".
func TestConfigEndpointCarriesTheGeneration(t *testing.T) {
	handler, deps := control(t, config.Load, nil)

	next, err := config.Load(config.FromBytes("config.cue", []byte("logging: level: \"debug\"\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	deps.Store.Swap(next)

	body := do(t, handler, http.MethodGet, "/api/config", nil).Body.String()
	if !strings.Contains(body, `"generation": 2`) {
		t.Errorf("the body does not report generation 2:\n%s", body)
	}
	if !strings.Contains(body, `"level": "debug"`) {
		t.Errorf("the body reports the superseded generation's values:\n%s", body)
	}
}

func TestValidateEndpointAcceptsAGoodDocument(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	response := do(t, handler, http.MethodPost, "/api/config/validate",
		[]byte("listeners: control: port: 9090\n"))

	if response.Code != http.StatusOK {
		t.Fatalf("validate = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "valid", response.Body.Bytes())
}

func TestValidateEndpointRejectsABadDocument(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	response := do(t, handler, http.MethodPost, "/api/config/validate",
		[]byte("listeners: public: port: 70000\n"))

	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("validate = %d, want %d: %s", response.Code, http.StatusUnprocessableEntity, response.Body)
	}
	testgolden.Assert(t, "invalid", response.Body.Bytes())
}

// TestTheEndpointAndTheSignalShareOneErrorFixtureSet is why the dry run is worth
// having: both paths run config.Load, so the message an operator gets back on
// the connection is the message the log will carry under SIGHUP. The fixture
// being compared against is internal/config's own — if the two ever diverge,
// one of them is lying to somebody.
func TestTheEndpointAndTheSignalShareOneErrorFixtureSet(t *testing.T) {
	const caseDir = "../config/testdata/cases/invalid-port"

	document, err := os.ReadFile(filepath.Join(caseDir, "config.cue"))
	if err != nil {
		t.Fatalf("reading the shared case: %v", err)
	}
	wantError, err := os.ReadFile(filepath.Join(caseDir, "want-error.txt"))
	if err != nil {
		t.Fatalf("reading the shared expectation: %v", err)
	}

	handler, _ := control(t, config.Load, nil)
	response := do(t, handler, http.MethodPost, "/api/config/validate", document)

	// Every line of the signal path's golden error, minus its heading, must
	// appear in the endpoint's body.
	for _, line := range strings.Split(strings.TrimSpace(string(wantError)), "\n")[1:] {
		path, message, found := strings.Cut(strings.TrimSpace(line), ": ")
		if !found {
			t.Fatalf("the shared fixture line %q is not a path/message pair", line)
		}
		if !strings.Contains(response.Body.String(), `"path": "`+path+`"`) {
			t.Errorf("the endpoint does not report the path %q:\n%s", path, response.Body)
		}
		if !strings.Contains(response.Body.String(), message) {
			t.Errorf("the endpoint does not report the message %q:\n%s", message, response.Body)
		}
	}
}

// TestValidateEndpointAcceptsEveryShippedExample runs the documents the README
// and the manual verification steps tell an operator to use through the dry run
// an operator would use to check them.
//
// It is deliberately the endpoint and not a Load call: internal/config already
// proves the examples load (TestExampleConfigsLoad), and what is worth proving a
// second time is the path an operator actually has. This is also the answer to
// "why is there no `serve -validate-only`?" — the dry run is the specified
// mechanism, it is exercised here against real files, and a second validation
// entry point would be a second thing to keep honest.
func TestValidateEndpointAcceptsEveryShippedExample(t *testing.T) {
	const dir = "../../examples"

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}

	handler, _ := control(t, config.Load, nil)
	found := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".cue" {
			continue
		}
		found++
		t.Run(e.Name(), func(t *testing.T) {
			document, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatalf("reading the example: %v", err)
			}
			response := do(t, handler, http.MethodPost, "/api/config/validate", document)
			if response.Code != http.StatusOK {
				t.Errorf("the dry run rejects %s: %d\n%s", e.Name(), response.Code, response.Body)
			}
		})
	}
	if found == 0 {
		t.Errorf("no example configurations under %s", dir)
	}
}

func TestValidateEndpointChangesNothing(t *testing.T) {
	handler, deps := control(t, config.Load, nil)
	before, generation := deps.Store.Current()

	do(t, handler, http.MethodPost, "/api/config/validate", []byte("logging: level: \"debug\"\n"))

	after, afterGeneration := deps.Store.Current()
	if after != before || afterGeneration != generation {
		t.Error("the dry run applied the document it was asked to check")
	}
}

// pulledNews is one hls-program-date-time channel "news" with an hls-pull input
// and extra inside the channel: its d is the source's unless extra writes it.
func pulledNews(extra string) []byte {
	return []byte(`channels: news: {
	anchorSource: "hls-program-date-time"
	frameRate:    "25"
	inputs: origin: {
		address: {transport: "hls-pull", url: "http://origin.invalid/master.m3u8"}
		tracks: [{name: "v", kind: "video", bandwidth: 4_000_000, resolution: "1920x1080", rendition: "v"}]
	}
	` + extra + `
}
`)
}

// TestTheDryRunAppliesAHeldFirstRead is M1 of #1635: with a first read of 3.2 s
// held, a candidate the transaction's load refuses for it is refused by the dry
// run too, with the same sentences, because the dry run loads through
// Options.DryRunLoad and not through config.Load.
func TestTheDryRunAppliesAHeldFirstRead(t *testing.T) {
	held := func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources, config.FromFields("first read",
			map[string]any{"channels": map[string]any{"news": map[string]any{"segmentDuration": "3.2s"}}}))...)
	}
	handler, _ := control(t, config.Load, nil, func(o *Options) { o.Load, o.DryRunLoad = held, held })
	candidate := pulledNews(`presentationDelay: "2s"
	hlsWindow: "5s"`)

	_, err := held(config.FromBytes("config.cue", candidate))
	var want *config.Error
	if !errors.As(err, &want) || !slices.ContainsFunc(want.Fields, func(f config.FieldError) bool {
		return f.Path == "channels.news.presentationDelay" && strings.Contains(f.Msg, "6.4s, twice segmentDuration")
	}) || !slices.ContainsFunc(want.Fields, func(f config.FieldError) bool {
		return f.Path == "channels.news.hlsWindow"
	}) {
		t.Fatalf("the transaction's load of the candidate = %v, want its refusal of presentationDelay "+
			"and hlsWindow against the read d", err)
	}
	if _, err := config.Load(config.FromBytes("config.cue", candidate)); err != nil {
		t.Fatalf("with no read applied the candidate is refused already, so this proves nothing: %v", err)
	}
	status, dry := validate(t, handler, "/api/config/validate", candidate)
	if status != http.StatusUnprocessableEntity || !slices.Equal(dry.Errors, want.Fields) {
		t.Errorf("the dry run answered %d %+v; want %d and the transaction's refusal %+v",
			status, dry.Errors, http.StatusUnprocessableEntity, want.Fields)
	}
}

// TestTheDryRunWarnsOfTheRulesOnlyTheFirstReadChecks is M2 of #1635 (the user's
// CC-Q3 (a) and the 2026-11-09 decision): with no read held, a channel whose d
// is the source's is valid, with one warning at its segmentDuration naming the
// fields whose rules skip an unresolved d, and a channel whose d is written
// gets none.
func TestTheDryRunWarnsOfTheRulesOnlyTheFirstReadChecks(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	status, dry := validate(t, handler, "/api/config/validate", pulledNews(`presentationDelay: "2s"`))
	if status != http.StatusOK || !dry.Valid || len(dry.Warnings) != 1 {
		t.Fatalf("the dry run answered %d, valid %t, warnings %+v, errors %+v; want 200, valid, one warning",
			status, dry.Valid, dry.Warnings, dry.Errors)
	}
	warning := dry.Warnings[0]
	if warning.Path != "channels.news.segmentDuration" {
		t.Errorf("the warning is at %q, want channels.news.segmentDuration", warning.Path)
	}
	// The rules the user's decision names, among the ones the loader skips, and
	// the node's readiness bound, which reads every channel's d (review of #1731).
	for _, field := range []string{"presentationDelay", "hlsWindow", "window", "chunkDuration",
		"readiness.freshnessBound"} {
		if !strings.Contains(warning.Msg, field) {
			t.Errorf("the warning does not name %s: %s", field, warning.Msg)
		}
	}

	status, dry = validate(t, handler, "/api/config/validate", pulledNews(`segmentDuration: "4s"`))
	if status != http.StatusOK || len(dry.Warnings) != 0 {
		t.Errorf("with d written the dry run answered %d, warnings %+v; want 200 and none", status, dry.Warnings)
	}
}

func TestMetricsAreServedAndCountRequests(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	do(t, handler, http.MethodGet, "/healthz", nil)
	do(t, handler, http.MethodGet, "/nope", nil)

	body := do(t, handler, http.MethodGet, "/metrics", nil).Body.String()
	for _, series := range []string{
		`open_origin_control_requests_total{code="200"} 1`,
		`open_origin_control_requests_total{code="404"} 1`,
		"open_origin_control_request_duration_milliseconds_bucket",
		"go_goroutines",
	} {
		if !strings.Contains(body, series) {
			t.Errorf("/metrics does not carry %q", series)
		}
	}
}

// TestAServerErrorMovesItsOwnStatusSeriesOnBothListeners pins what A20 and the
// control-plane alerts read: a 5xx the handler wrote is counted under its own code
// on the control counter and on the delivery counter, not folded into another.
func TestAServerErrorMovesItsOwnStatusSeriesOnBothListeners(t *testing.T) {
	clock := timing.NewScriptedClock(time.Date(2026, 8, 14, 11, 0, 0, 0, time.UTC))
	metrics := NewMetrics()

	answer := func(code int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) })
	}
	for _, code := range []int{http.StatusInternalServerError, http.StatusNotImplemented} {
		for _, wrap := range []func(http.Handler) http.Handler{
			metrics.middleware(clock),
			metrics.Delivery(clock, KindMedia, api.ProtocolHLS),
		} {
			wrap(answer(code)).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
		}
	}

	export := httptest.NewRecorder()
	promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{}).
		ServeHTTP(export, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, series := range []string{
		`open_origin_control_requests_total{code="500"} 1`,
		`open_origin_control_requests_total{code="501"} 1`,
		`open_origin_delivery_requests_total{code="500",kind="media",protocol="hls"} 1`,
		`open_origin_delivery_requests_total{code="501",kind="media",protocol="hls"} 1`,
	} {
		if !strings.Contains(export.Body.String(), series) {
			t.Errorf("%q is missing from:\n%s", series, export.Body)
		}
	}
}

// TestTheRequestHistogramReadsTheInjectedClock keeps NFR-5's seam honest one
// level below the pipeline: even the middleware measures scripted time.
func TestTheRequestHistogramReadsTheInjectedClock(t *testing.T) {
	clock := timing.NewScriptedClock(time.Date(2026, 8, 14, 11, 0, 0, 0, time.UTC))
	metrics := NewMetrics()

	slow := metrics.middleware(clock)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clock.Advance(250 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))

	recorder := httptest.NewRecorder()
	slow.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/healthz", nil))

	export := httptest.NewRecorder()
	promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{}).
		ServeHTTP(export, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	// 250ms lands above the 200ms bucket and at or below the 500ms one.
	for _, series := range []string{
		`open_origin_control_request_duration_milliseconds_bucket{code="200",le="200"} 0`,
		`open_origin_control_request_duration_milliseconds_bucket{code="200",le="500"} 1`,
	} {
		if !strings.Contains(export.Body.String(), series) {
			t.Errorf("the histogram did not observe scripted time; %q is missing from:\n%s",
				series, export.Body)
		}
	}
}

// --- fixtures -------------------------------------------------------------

type dependencies struct {
	Store     *config.Store
	Readiness *Readiness
	Metrics   *Metrics
	Clock     *timing.ScriptedClock

	// Health is the real SLI store, not a fake, driven through the same
	// Reporter the media stages write through — so a test that scripts a
	// channel onto slate exercises the path a channel on slate takes.
	Health *Health
}

// control builds the real control handler over a scripted clock, a
// configuration produced by load, and a fixed set of channel states, so every
// body below is a deterministic function of its inputs.
func control(
	t *testing.T, load func(...config.Source) (*config.Config, error), channels scripted,
	tune ...func(*Options),
) (http.Handler, dependencies) {
	t.Helper()
	// The bodies below are about what the control surface says, not about who
	// may hear it, so they run the shape a loopback node runs: the guard is
	// mounted and lets everything through. The credential is varied in
	// auth_test.go, which is where MON-10's questions are asked.
	return controlWith(t, load, channels, unguardedAuth(t, io.Discard), tune...)
}

// controlWith builds the handler with a given guard, and with any number of
// further adjustments to the Options — which is how a test that needs a preview
// decoder or a timeline gets one without every other test growing a parameter
// for it.
func controlWith(
	t *testing.T, load func(...config.Source) (*config.Config, error), channels scripted, auth *Auth,
	tune ...func(*Options),
) (http.Handler, dependencies) {
	t.Helper()

	cfg, err := load()
	if err != nil {
		t.Fatalf("loading the fixture configuration: %v", err)
	}
	deps := dependencies{
		Store:     config.NewStore(cfg),
		Readiness: &Readiness{},
		Metrics:   NewMetrics(),
		Clock:     timing.NewScriptedClock(time.Date(2026, 8, 14, 11, 0, 0, 0, time.UTC)),
	}
	deps.Health = NewHealth(deps.Clock)
	deps.Metrics.RegisterChannels(channels)

	options := Options{
		Store:     deps.Store,
		Channels:  channels,
		Health:    deps.Health,
		Readiness: deps.Readiness,
		Metrics:   deps.Metrics,
		Clock:     deps.Clock,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Auth:      auth,
		PID:       4242,
		StartedAt: time.Date(2026, 8, 14, 10, 0, 0, 0, time.UTC),

		// Document is left nil, and that is this fixture's contribution to a
		// property rather than an omission. auth_test.go's route walk issues a
		// *real* request against every registered route with a valid token, so
		// the handler almost every test in this package is built from has to be
		// one whose mutating routes have nothing they could write: a fixture
		// that acquired a writable file would turn the walk into a delete of a
		// channel called "x". The fixtures that do want a document build one
		// explicitly (transaction_test.go).
		//
		// The refusal is config.OpenDocument's own, resolved from the same empty
		// source list this fixture's configuration comes from, so what the
		// surface reports here is what a node started with no -config reports
		// rather than a sentence written for a test.
		DocumentRefusal: noWritableDocument(t),
		//
		// Reconcile is required by NewControlHandler, so every fixture carries
		// one. This one converges nothing and plans nothing, which is the whole
		// truth about a handler with no document to commit; the tests that are
		// about a plan drive a real hub.
		Reconcile: noReconcile,
	}
	for _, adjust := range tune {
		adjust(&options)
	}
	if options.Schedules == nil {
		options.Schedules = schedule.NewSchedules(nil)
	}
	pollSchedules(t, cfg, channels, options.Schedules, deps.Clock)
	return NewControlHandler(options), deps
}

// pollSchedules runs the XMLTV schedule's poll loop of each channel that has
// run, on clock until the test ends, as its stage would, and waits for the
// first read of each file that exists: the handler reads only what a poll loop
// read (#1402). A rejected channel, and an admitted one whose stages never
// started, has no poll loop, as on a node.
func pollSchedules(
	t *testing.T, cfg *config.Config, channels scripted, schedules *schedule.Schedules, clock *timing.ScriptedClock,
) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, state := range channels {
		id := state.ID
		declared, known := cfg.Channels[id]
		if !known || declared.Schedule == nil ||
			state.Lifecycle == hub.LifecycleRejected || state.Lifecycle == hub.LifecycleAdmitted {
			continue
		}
		plan := schedules.For(id, declared.Schedule)
		go plan.Run(ctx, clock)
		if _, err := os.Stat(declared.Schedule.XMLTV.File); err != nil {
			continue
		}
		testsupport.AwaitFirstRead(t, clock, fmt.Sprintf("channel %s's schedule file %s", id, declared.Schedule.XMLTV.File),
			func() *schedule.Schedule { return plan })
	}
}

// noWritableDocument is why the fixtures have no document to write: the same
// answer config.OpenDocument gives a node started with no -config, which is the
// shape these fixtures are built in.
func noWritableDocument(t *testing.T) error {
	t.Helper()
	document, refusal := config.OpenDocument()
	if refusal == nil {
		t.Fatalf("config.OpenDocument() with no sources resolved %s; a node with no file has nothing to write",
			document.Path())
	}
	return refusal
}

// noReconcile is the reapply hook every fixture with no writable document is
// built with. NewControlHandler requires one from every caller — a transaction
// that committed without converging would be a node reporting a change it did
// not make — and a handler with no document can never reach it, so the honest
// hook is one that converges nothing and returns no plan.
func noReconcile(context.Context, *config.Config) []hub.ReconcileStep { return nil }

// do drives one request. headers are name/value pairs; the peer address is
// fixed at a documentation-range address (RFC 5737) so a test can assert that a
// rejection names the peer without asserting on httptest's own default.
func do(
	t *testing.T, handler http.Handler, method, target string, body []byte, headers ...string,
) *httptest.ResponseRecorder {
	t.Helper()
	if len(headers)%2 != 0 {
		t.Fatalf("do: %d header arguments; they are name/value pairs", len(headers))
	}
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	request := httptest.NewRequest(method, target, reader)
	request.RemoteAddr = "192.0.2.10:54321"
	for i := 0; i < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}
