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
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// maxConfigDocument bounds the dry-run body. A control endpoint that reads an
// unbounded body from the network is a memory-exhaustion route, and no
// legitimate configuration document is close to this size.
const maxConfigDocument = 1 << 20 // 1 MiB

// Readiness is the drain half of the /readyz answer. It is a type rather than a
// bool because it is written by the signal handler and read by the HTTP
// handler, and because the other half — the lifecycle of every admitted channel
// — is read from the hub's snapshot at request time rather than mirrored here.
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

	Readiness *Readiness
	Metrics   *Metrics
	Clock     timing.Clock
	Logger    *slog.Logger
}

// NewControlHandler builds the control listener's router: liveness, readiness,
// metrics, and the read-only configuration surface.
//
// It returns an http.Handler and not a mux a caller can add to. Routes belong
// where their handlers live, and the one thing SEC-1 cannot survive is a control
// route being registered somewhere that also knows about the public listener.
func NewControlHandler(o Options) http.Handler {
	h := &controlHandler{
		store:     o.Store,
		channels:  o.Channels,
		readiness: o.Readiness,
		logger:    o.Logger,
	}

	router := chi.NewRouter()
	router.Use(o.Metrics.middleware(o.Clock))

	router.Get("/healthz", h.healthz)
	router.Get("/readyz", h.readyz)
	router.Handle("/metrics", promhttp.HandlerFor(o.Metrics.Registry(), promhttp.HandlerOpts{
		ErrorLog:      slog.NewLogLogger(o.Logger.Handler(), slog.LevelWarn),
		ErrorHandling: promhttp.HTTPErrorOnError,
	}))
	// The parameter is not called api: this package imports pkg/api, and a route
	// group that shadows a package name is a trap for the next reader.
	router.Route("/api", func(control chi.Router) {
		control.Get("/config", h.getConfig)
		control.Post("/config/validate", h.validateConfig)
		control.Get("/streams", h.getStreams)
	})
	return router
}

type controlHandler struct {
	store     *config.Store
	channels  ChannelStates
	readiness *Readiness
	logger    *slog.Logger
}

// healthz is process liveness and nothing else. It must stay true through a
// drain: a liveness probe that fails during shutdown gets the process killed
// mid-drain, which is the opposite of what NFR-13 asks for.
func (h *controlHandler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeText(w, http.StatusOK, "ok\n")
}

// readyz is whether this node should receive traffic: not draining, and every
// channel running.
//
// The drain is checked first and answers immediately, because NFR-13's ordering
// is that readiness fails before anything else begins — a load balancer has to
// be told to stop sending work before the process stops taking it.
func (h *controlHandler) readyz(w http.ResponseWriter, _ *http.Request) {
	if !h.readiness.Ready() {
		writeText(w, http.StatusServiceUnavailable, "draining\n")
		return
	}
	if holding := notReady(h.channels.Snapshot()); holding != "" {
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
	if err := encoder.Encode(body); err != nil {
		h.logger.Error("encoding a control-API response", "error", err)
		writeText(w, http.StatusInternalServerError, "internal error\n")
		return
	}

	var indented bytes.Buffer
	if err := json.Indent(&indented, bytes.TrimSpace(encoded.Bytes()), "", "  "); err != nil {
		h.logger.Error("indenting a control-API response", "error", err)
		writeText(w, http.StatusInternalServerError, "internal error\n")
		return
	}
	indented.WriteByte('\n')

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// The response is already committed; a write failure is the client hanging
	// up, which is not this handler's problem to report.
	_, _ = w.Write(indented.Bytes())
}

// viewTimeParameter is the query parameter a caller pins view time with. It is
// spelled the way livesim2 spells it, because the operators and test harnesses
// that already know one will reach for the other.
const viewTimeParameter = "nowMS"

// nowMSFromQuery reads a request's view instant. This is the only place in
// fluxpackr where request time is read, and the narrowness is the design: view
// time leaves here as an int64 on api.ManifestInput, so nothing below a handler
// learns that request time exists and no caller can supply the clock a channel's
// grid is anchored to (OUT-6, NFR-5).
//
// Absent, it falls back to the injected clock — the handler's clock, not a
// package-level time.Now, so a test pins view time by scripting the same clock
// it pins production time with.
//
// Present but unparsable is an error rather than a silent fallback. ?nowMS
// exists so a test can reproduce a manifest exactly; a typo that quietly
// rendered live time instead would make precisely those tests flaky, and the
// flake would look like a packager bug.
func nowMSFromQuery(r *http.Request, clk timing.Clock) (int64, error) {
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

// ViewTime is the delivery origin's door onto the reader above. The public
// listener needs a request's view instant as much as this one does, and it gets it
// by calling here rather than by parsing the parameter itself: the parameter's
// name appears in exactly one non-test file in the tree, and a structural test
// fails the build if a second one names it.
//
// What crosses the boundary is an int64, which is the narrowing that matters. A
// caller can say what instant a manifest should describe and has no way to reach
// the clock a channel's grid is anchored to, because there is no clock in the
// return type (OUT-6, NFR-5).
func ViewTime(r *http.Request, clk timing.Clock) (int64, error) {
	return nowMSFromQuery(r, clk)
}

// viewInput stamps view time onto a manifest input assembled for a request. It
// is the whole of the bridge between an *http.Request and api.ManifestInput —
// one field, set once — and it is deliberately the only function in the tree
// that touches both types.
//
// The delivery origin assembles its own input from the store and the timeline and
// calls ViewTime above for the one field a request may set, so this stays the sole
// place the two types meet: the structural test that counts such functions is what
// keeps a second bridge from appearing beside the first.
func viewInput(in api.ManifestInput, r *http.Request, clk timing.Clock) (api.ManifestInput, error) {
	nowMS, err := nowMSFromQuery(r, clk)
	if err != nil {
		return api.ManifestInput{}, err
	}

	in.NowMS = nowMS
	return in, nil
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
