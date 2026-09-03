package monitor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync/atomic"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/monitor/ui"
	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// maxConfigDocument bounds the dry-run body. A control endpoint that reads an
// unbounded body from the network is a memory-exhaustion route, and no
// legitimate configuration document is close to this size.
const maxConfigDocument = 1 << 20 // 1 MiB

// Readiness is the drain half of the /readyz answer. It is a type rather than a
// bool because it is written by the signal handler and read by the HTTP
// handler, and because the other half — what every admitted channel is actually
// producing — is read from the hub's and the health store's snapshots at request
// time rather than mirrored here.
type Readiness struct {
	draining atomic.Bool
}

// BeginDrain fails readiness. It is the first act of graceful shutdown, before
// any listener stops accepting: a load balancer has to be told to stop sending
// work before the process stops taking it.
func (r *Readiness) BeginDrain() { r.draining.Store(true) }

// Ready reports whether this node should receive traffic.
func (r *Readiness) Ready() bool { return !r.draining.Load() }

// Options are the control handler's dependencies. Every one of them is passed
// in: nothing here constructs a clock, a registry, or a configuration, so a test
// drives the same handler the process does.
type Options struct {
	// Store is read, never written. The control API has no mutating endpoint at
	// M0 — SIGHUP applies, and the file stays the single source of truth.
	Store *config.Store

	// Channels is the running channel set, read and never mutated.
	Channels ChannelStates

	// Health is the packager-health store the media stages report through
	// (MON-11). Readiness reads its snapshot rather than taking a signal of its
	// own: everything /readyz needs is already reported here, and a second tap
	// would be a second answer to the same question (AD-2).
	Health *Health

	// Preview is MON-4's hardened decoder, behind /preview.jpg. Nil answers 501
	// on that route and changes nothing else: a node may run without an
	// in-process decoder, and every other control route is unaffected.
	Preview *preview.Decoder

	// Events is the read half of the node's timeline, behind the per-channel
	// event history MON-3 asks for (page.go). Nil is a node that keeps no
	// timeline: the history section says so rather than rendering an empty
	// table, which would read as "nothing happened".
	Events ChannelEvents

	Readiness *Readiness
	Metrics   *Metrics
	Clock     timing.Clock
	Logger    *slog.Logger

	// Auth guards every route but /healthz (MON-10). It is resolved once at
	// startup — see NewAuth — and is required rather than optional: a nil here
	// would be an unguarded control plane produced by forgetting a field, which
	// is the failure this whole surface exists to make impossible.
	Auth *Auth
}

// NewControlHandler builds the control listener's router: liveness, readiness,
// metrics, the preview, the read-only configuration surface, and the operator
// page over all of it (MON-3).
//
// It returns an http.Handler and not a mux a caller can add to. Routes belong
// where their handlers live, and the one thing SEC-1 cannot survive is a control
// route being registered somewhere that also knows about the public listener.
//
// The shape below is the contract, not an arrangement: /healthz is registered
// before the guarded group and every other route inside it, so adding a route
// means adding a line inside the group and a route added anywhere else is
// caught by the route-tree walk in auth_test.go rather than at the next audit.
func NewControlHandler(o Options) http.Handler {
	if o.Auth == nil {
		// Deliberately here and not inside the middleware. A nil Auth is a
		// composition-root mistake, and the two places it could surface are
		// this one — at startup, deterministically, before a port is bound —
		// and the first guarded request, which is in production, on the
		// control plane, after the node has already reported itself healthy.
		// Nothing is gained by letting it reach the second. Guarding by
		// treating nil as "no credential" was the other option and is worse
		// than either: a forgotten field would silently open the control plane
		// (MON-10).
		panic("monitor: Options.Auth is nil; build it with NewAuth — a control handler without a guard is not a shape this package has")
	}

	h := &controlHandler{
		store:     o.Store,
		channels:  o.Channels,
		health:    o.Health,
		preview:   o.Preview,
		events:    o.Events,
		readiness: o.Readiness,
		clock:     o.Clock,
		logger:    o.Logger,
	}

	router := chi.NewRouter()
	router.Use(o.Metrics.middleware(o.Clock))

	// /healthz is outside the group, and it is the only route that is. A
	// liveness probe answers the question "is this process still there", and a
	// liveness probe that needs a credential fails when the credential is
	// wrong, missing, or rotated — at which point the orchestrator kills a
	// process that was working. The exemption is a deliberate trade: the fact
	// that a process is running is not a secret worth that failure mode
	// (MON-6, MON-10).
	//
	// /readyz is inside the group by the same argument read the other way. A
	// readiness probe with the wrong credential takes the node out of rotation,
	// which is recoverable and visible; it does not kill anything.
	router.Get("/healthz", h.healthz)

	router.Group(func(guarded chi.Router) {
		guarded.Use(o.Auth.middleware)

		guarded.Get("/readyz", h.readyz)
		guarded.Get("/preview.jpg", h.previewJPEG)

		// MON-3's read-only page and its one stylesheet. Both are GET and both
		// are inside the group: a page that told an unauthenticated caller
		// which channels this node runs would be the control plane's inventory
		// on the open internet (SEC-1, MON-10).
		guarded.Get("/", h.page)
		guarded.Get(ui.StylesheetPath, h.stylesheet)
		// Get and not Handle. chi's Handle registers a pattern for *every*
		// method, so /metrics answered a POST, a PUT and a DELETE identically —
		// harmless, because promhttp reads a registry and writes nothing, and
		// still a mutating verb the control listener accepted. It was found by
		// the route walk in page_test.go, which asserts that nothing on this
		// listener but the configuration dry run is anything but a GET; a
		// scrape is a GET.
		guarded.Get("/metrics", promhttp.HandlerFor(o.Metrics.Registry(), promhttp.HandlerOpts{
			ErrorLog:      slog.NewLogLogger(o.Logger.Handler(), slog.LevelWarn),
			ErrorHandling: promhttp.HTTPErrorOnError,
		}).ServeHTTP)
		// The parameter is not called api: this package imports pkg/api, and a
		// route group that shadows a package name is a trap for the next reader.
		guarded.Route("/api", func(control chi.Router) {
			control.Get("/config", h.getConfig)
			control.Post("/config/validate", h.validateConfig)
			control.Get("/streams", h.getStreams)
		})
	})
	return router
}

type controlHandler struct {
	store     *config.Store
	channels  ChannelStates
	health    *Health
	preview   *preview.Decoder
	events    ChannelEvents
	readiness *Readiness

	// clock is read in exactly one place — snapshot() — and handed down from
	// there, so every instant in one response comes from one reading (NFR-5).
	clock  timing.Clock
	logger *slog.Logger
}

// healthz is process liveness and nothing else. It must stay true through a
// drain: a liveness probe that fails during shutdown gets the process killed
// mid-drain, which is the opposite of what NFR-13 asks for.
func (h *controlHandler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusOK, "ok\n")
}

// readyz is whether this node should receive traffic: not draining, and enough
// of its admitted channels actually on the grid to satisfy the configured
// policy (MON-14, see notReady).
//
// The drain is checked first and answers immediately, because NFR-13's ordering
// is that readiness fails before anything else begins — a load balancer has to
// be told to stop sending work before the process stops taking it. No channel is
// consulted on a draining node: a node on its way out is not ready however
// healthy its content is, and asking would only make the answer slower and able
// to disagree.
//
// The policy is read per request from the current configuration rather than
// captured when the handler was built, so a SIGHUP that changes it changes the
// next probe's answer.
func (h *controlHandler) readyz(w http.ResponseWriter, _ *http.Request) {
	if !h.readiness.Ready() {
		writeText(w, http.StatusServiceUnavailable, "draining\n")
		return
	}
	cfg, _ := h.store.Current()
	if holding := notReady(cfg.Readiness, h.channels.Snapshot(), h.health.Content()); holding != "" {
		writeText(w, http.StatusServiceUnavailable, "not ready: "+holding+"\n")
		return
	}
	writeText(w, http.StatusOK, "ready\n")
}

// configResponse is GET /api/config: the effective configuration under the
// generation that produced it. The two travel together so an operator comparing
// two nodes can tell "different config" from "different generation of the same
// config".
type configResponse struct {
	Generation uint64          `json:"generation"`
	Effective  json.RawMessage `json:"effective"`
}

func (h *controlHandler) getConfig(w http.ResponseWriter, _ *http.Request) {
	cfg, generation := h.store.Current()
	h.writeJSON(w, http.StatusOK, configResponse{
		Generation: generation,
		Effective:  cfg.EffectiveJSON(),
	})
}

// validateResponse is POST /api/config/validate. The endpoint changes nothing:
// it exists so an operator gets field-level errors back on the connection that
// submitted the document, and so a config repository can gate its own CI before
// anything reaches a live node.
type validateResponse struct {
	Valid bool `json:"valid"`

	// GenerationWouldBe is what the generation counter would read had this
	// document been applied — the dry run's answer to "am I about to change
	// anything, and from what".
	GenerationWouldBe uint64 `json:"generation_would_be,omitempty"`

	Errors []config.FieldError `json:"errors,omitempty"`
}

func (h *controlHandler) validateConfig(w http.ResponseWriter, r *http.Request) {
	document, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxConfigDocument))
	if err != nil {
		h.writeJSON(w, http.StatusRequestEntityTooLarge, validateResponse{
			Valid:  false,
			Errors: []config.FieldError{{Msg: "the configuration document could not be read: " + err.Error()}},
		})
		return
	}

	// The same Load the signal handler runs. One code path means one set of
	// error messages, so what an operator sees here is what the log will say.
	if _, err := config.Load(config.FromBytes("candidate.cue", document)); err != nil {
		var invalid *config.Error
		if !errors.As(err, &invalid) {
			h.writeJSON(w, http.StatusInternalServerError, validateResponse{
				Valid:  false,
				Errors: []config.FieldError{{Msg: err.Error()}},
			})
			return
		}
		h.writeJSON(w, http.StatusUnprocessableEntity, validateResponse{
			Valid:  false,
			Errors: invalid.Fields,
		})
		return
	}

	h.writeJSON(w, http.StatusOK, validateResponse{
		Valid:             true,
		GenerationWouldBe: h.store.Generation() + 1,
	})
}

// writeJSON renders indented JSON with a trailing newline: these bodies are read
// by people at a terminal at least as often as by programs, and indenting the
// whole response is what keeps the embedded effective configuration readable
// instead of a single escaped line.
func (h *controlHandler) writeJSON(w http.ResponseWriter, status int, body any) {
	var encoded bytes.Buffer
	encoder := json.NewEncoder(&encoded)
	// These bodies carry validation messages containing "<=" and "&"; escaping
	// them as < would make an operator's error unreadable to defend against
	// an HTML context this API does not have.
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(body); err != nil {
		h.logger.Error("encoding a control-API response", "error", err)
		writeText(w, http.StatusInternalServerError, "internal error\n")
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// The response is already committed; a write failure is the client hanging
	// up, which is not this handler's problem to report.
	_, _ = w.Write(encoded.Bytes())
}

// viewTimeParameter is the query parameter a caller pins view time with. It is
// spelled the way livesim2 spells it, because the operators and test harnesses
// that already know one will reach for the other.
const viewTimeParameter = "nowMS"

// ViewTime reads a request's view instant. This is the only place in
// fluxpackr where request time is read, and the narrowness is the design: view
// time leaves here as an int64 on api.ManifestInput, so nothing below a handler
// learns that request time exists and no caller can supply the clock a channel's
// grid is anchored to (OUT-6, NFR-5) — there is no clock in the return type. The
// delivery origin calls here rather than parsing the parameter itself: the
// parameter's name appears in exactly one non-test file in the tree, and a
// structural test fails the build if a second one names it.
//
// Absent, it falls back to the injected clock — the handler's clock, not a
// package-level time.Now, so a test pins view time by scripting the same clock
// it pins production time with.
//
// Present but unparsable is an error rather than a silent fallback. ?nowMS
// exists so a test can reproduce a manifest exactly; a typo that quietly
// rendered live time instead would make precisely those tests flaky, and the
// flake would look like a packager bug.
func ViewTime(r *http.Request, clk timing.Clock) (int64, error) {
	raw := r.URL.Query().Get(viewTimeParameter)
	if raw == "" {
		return clk.Now().UnixMilli(), nil
	}

	nowMS, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer number of milliseconds since the Unix epoch, got %q",
			viewTimeParameter, raw)
	}
	if nowMS < 0 {
		return 0, fmt.Errorf("%s is %d: no grid covers an instant before the Unix epoch",
			viewTimeParameter, nowMS)
	}
	return nowMS, nil
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
