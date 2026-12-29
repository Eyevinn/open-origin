package monitor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor/ui"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
	// Store is where the node's live generation is read, and — since MON-9's
	// transactions — where a committed one is installed. The file stays the
	// single source of truth (ADR-0011): a transaction writes the operator's
	// document first and swaps this second, so this never reports a generation
	// the file does not hold.
	Store *config.Store

	// Document is the one file this node may write (ADR-0011, config.OpenDocument),
	// opened by the composition root because that is the only place that knows
	// the precedence chain. Nil is a node with no writable source — a document
	// that lives only in flags, several files with no marker, a ConfigMap
	// symlink — which is an ordinary shape and not a failure: every mutation is
	// refused with DocumentRefusal, and GET /api/config says so before an
	// operator tries.
	Document *config.Document

	// DocumentRefusal is why Document is nil. It is a field rather than a
	// sentence composed here because the reason is config.OpenDocument's to
	// give: it names the sources it was handed and which rule turned them down.
	DocumentRefusal error

	// Sources is this node's precedence chain as its reload reads it, flag
	// layer included, handed over beside Document or its refusal. The dry run
	// loads a candidate through it with one file replaced, on every node
	// whatever it may write, so a ConfigMap node's CI gate gets the SIGHUP's
	// verdict (dev-778). A chain with no file, a node configured by flags alone,
	// takes the candidate as its file layer, under the flags; nil, a fixture's,
	// judges the candidate on its own.
	Sources []config.Source

	// Reconcile converges the running channel set on a generation that has just
	// been committed, and returns what it decided. It is the function the SIGHUP
	// path runs, wired in by the composition root, so a transaction's plan and a
	// reapply's plan are one mechanism rather than two that agree today.
	//
	// It is required. A nil hook would make every transaction answer 200 with an
	// empty plan while nothing converged — a control plane reporting success for
	// work it did not do — so NewControlHandler panics on it, for the reason it
	// panics on a nil Auth.
	Reconcile func(context.Context, *config.Config) []hub.ReconcileStep

	// Resolve reads what a generation needs from outside the document, and
	// what the composition root derives from it for the doors, before the
	// transaction writes anything. What that is, is the composition root's and
	// is stated beside each part in cmd/open-origin/serve.go; the one #SecretRef
	// this package reads is the control token, once, in NewAuth. It is the
	// function the SIGHUP path runs, for Reconcile's reason, and the dry run
	// calls it too, so a document the transaction would refuse is not reported
	// valid. An error refuses the transaction with 422 and touches neither the
	// file nor the generation — the way it refuses a startup.
	//
	// It installs nothing itself. Its two installs bracket the reconcile:
	// install runs after the swap and before the reconcile, so a channel the
	// reconcile starts finds what it needs, and settle runs after it, when the
	// channels the new generation removed have stopped. What each part does in
	// each of the two is its own. A dry run, and a transaction refused before
	// its swap, call neither, so nothing is installed.
	//
	// warnings are what it accepted but has to say: something the edit left
	// unchanged that the next start will refuse — a #SecretRef that cannot be
	// read any more (dev-648), or two eRTMP inputs on one app whose keys were
	// rotated into one value (dev-733). They do not refuse anything. A
	// transaction and the dry run answer them as warnings, in Errors' shape and
	// never with a value, and a transaction logs them at WARN once it has
	// committed.
	//
	// restart names each restart-only #SecretRef the generation declares as
	// the node started with it, whose value it reads differently now: rotated
	// behind an unchanged reference, which only a restart applies (dev-669). A
	// transaction and a reload name them with config.RestartRequired's fields,
	// under takes_effect_on_restart and in the restart WARN line. It names the
	// reference's path, never a value or a digest.
	//
	// Nil is a node with nothing to resolve.
	Resolve func(*config.Config) (install, settle func(), warnings []config.FieldError, restart []string, err error)

	// Load is how a transaction loads the chain it staged, so a generation it
	// applies is loaded as a SIGHUP's is: the composition root applies the
	// first reads of hls-pull channels there (dev-1248). Nil is config.Load.
	Load func(...config.Source) (*config.Config, error)

	// DryRunLoad is how the dry run loads its candidate: Load's first reads
	// applied, so a candidate is refused here as the transaction applying it
	// would refuse it, and nothing kept for a generation the node never runs:
	// Load's own keeps what a transaction commits (dev-1635). Nil is config.Load.
	DryRunLoad func(...config.Source) (*config.Config, error)

	// FirstReadFailure is the last failure of the first read a channel held out
	// as awaiting_first_read waits for, or "" while none is held: /api/streams'
	// reason carries it after the token (dev-1639). Nil is none held.
	FirstReadFailure func(api.ChannelID) string

	// WindowFit says whether a generation's windows fit the tier this node
	// started with: one finding per window that has to fit in RAM, or one for
	// a spill quota smaller than the windows it has to hold, naming the field
	// and never a value. It refuses nothing. The node holds an applied
	// generation's findings among its warnings, a transaction answers them, and
	// the dry run answers them for its candidate (dev-775). It logs nothing; the
	// reconcile logs an applied generation's. Nil is a node with nothing to say.
	WindowFit func(*config.Config) []config.FieldError

	// Channels is the running channel set, read and never mutated.
	Channels ChannelStates

	// Health is the packager-health store the media stages report through
	// (MON-11). Readiness reads its snapshot rather than taking a signal of its
	// own: everything /readyz needs is already reported here, and a second tap
	// would be a second answer to the same question.
	Health *Health

	// Preview is MON-4's hardened decoder, behind /preview.jpg. Nil answers 404
	// on that route and changes nothing else: a node may run without an
	// in-process decoder, and every other control route is unaffected.
	Preview *preview.Decoder

	// previews stands in for Preview's JPEG in a test. A recovered decoder panic
	// is the one answer no known bitstream produces since hi265 v0.6.2 refuses an
	// out-of-range QP, and /preview.jpg's log-once rule is about that answer.
	previews jpegs

	// Events is the read half of the node's timeline, behind the per-channel
	// event history MON-3 asks for (events.go). Nil is a node that keeps no
	// timeline: the events route says so rather than answering an empty list,
	// which would read as "nothing happened".
	Events ChannelEvents

	// Schedules is the node's table of channel schedules, the one the
	// Programme producer reads (schedule.Schedules), behind each channel's
	// programme block (MON-5, dev-1294). Nil builds a channel's schedule anew on
	// every snapshot, which an hourly default answers the same way.
	Schedules *schedule.Schedules

	// Origin is the public listener's delivery origin, which the console's
	// player reaches through this port at /origin/ (dev-1511). It is a handler
	// and not the origin's type because internal/output imports this package
	// (tls.go).
	Origin http.Handler

	// Prometheus is the client the console's series route queries a
	// Prometheus server with (dev-1510). The server's address is not here: it is
	// prometheus.url, read off Store per request, so a reload repoints it.
	// Nil is http.DefaultClient; a test passes its own.
	Prometheus *http.Client

	// Restart is the console's Restart (dev-2397): a press starts serve
	// --takeover, which takes this node over. Nil is a node with no way to
	// restart, and the route says so.
	Restart Restarter

	// TakingOver is whether a process taking this node over is on its hand-off
	// socket, from when it reaches it until the takeover ends with this node running
	// on, or for good once it has answered (dev-2684). A configuration transaction
	// is refused while it is true: one applied then would be undone at the
	// hand-over, or answered and never applied. Nil is a node nobody takes over.
	TakingOver func() bool

	// PID and StartedAt are the serving process's, which /api/streams
	// carries (dev-2397) so a page or a rig can tell a successor from the node
	// it took over.
	PID       int
	StartedAt time.Time

	Readiness *Readiness
	Metrics   *Metrics
	Clock     timing.Clock
	Logger    *slog.Logger

	// Auth guards every route but /healthz and /readyz's status (MON-10). It
	// is resolved once at startup — see NewAuth — and is required rather than
	// optional: a nil here
	// would be an unguarded control plane produced by forgetting a field, which
	// is the failure this whole surface exists to make impossible.
	Auth *Auth
}

// ControlPlane is the control listener's handler and the one seam the
// composition root drives it through after construction.
//
// It is a type rather than the bare http.Handler this package used to return
// because a reload has to reach the transaction. The document a mutation edits
// is the syntax tree parsed when it was opened, and the bytes it compares the
// file against are that moment's bytes; an operator who edits the file behind
// the node's back and reloads has to be adopted rather than refused for the life
// of the process (dev-143, Transactions.Reload).
//
// It is still not a mux a caller can add to. The router is a named unexported
// field rather than an embedded one, so Handle, Mount and Use — the half SEC-1
// cannot survive being exported — are unreachable through this type. What is
// forwarded is serving it and walking it.
//
// Walking it is why the route-tree walks in auth_test.go can
// assert "every control route is guarded" over the tree rather than over a list
// somebody remembered to extend (internal/testroutes). The walk needs Routes
// and Middlewares and nothing else, and those two are exactly what is
// forwarded: internal/testroutes asks for that pair by name rather than for
// chi.Routes entire, so this type does not carry Match and Find to satisfy an
// interface whose matching half nothing here ever calls.
type ControlPlane struct {
	router chi.Router

	transactions *Transactions
}

func (c *ControlPlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.router.ServeHTTP(w, r)
}

// What a walk reads, forwarded so that a built control plane can be walked.
// Neither serves a request nor changes the tree.

func (c *ControlPlane) Routes() []chi.Route          { return c.router.Routes() }
func (c *ControlPlane) Middlewares() chi.Middlewares { return c.router.Middlewares() }

// Reload runs a reload under the lock a transaction holds (dev-451), and hands it
// the adopt that replaces the writable document with the one the reload has just
// opened (dev-143). The two values adopt takes are config.OpenDocument's own,
// passed straight through: which source of the precedence chain is writable is
// the composition root's knowledge and not this package's (ADR-0011). See
// Transactions.Reload, which states the whole rule.
func (c *ControlPlane) Reload(
	reload func(adopt func(*config.Document, error)) (warnings []config.FieldError, restart []string),
) {
	c.transactions.Reload(reload)
}

// Quiesce runs stop under the lock a transaction holds, waiting for it no longer
// than ctx, which is how the drain stops the channels after any transaction in
// flight (dev-573, dev-577). See Transactions.Quiesce.
func (c *ControlPlane) Quiesce(ctx context.Context, stop func()) {
	c.transactions.Quiesce(ctx, stop)
}

// NewControlHandler builds the control listener's router: liveness, readiness,
// metrics, the preview, the configuration surface — the three reads, the dry
// run, and MON-9's five transactions — and the operator page over all of it
// (MON-3).
//
// The shape below is the contract, not an arrangement: the two probes, /healthz
// and /readyz, are registered before the guarded group and every other route
// inside it, so adding a route means adding a line inside the group and a route
// added anywhere else is caught by the route-tree walk in auth_test.go rather
// than at the next audit.
func NewControlHandler(o Options) *ControlPlane {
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
	if o.Reconcile == nil {
		// The same argument as the nil Auth above, one surface over. A nil
		// reapply hook has no safe reading: treating it as a no-op would let a
		// transaction write the file, swap the generation and answer 200 with an
		// empty plan while every running channel kept the old configuration —
		// a node that reports a change it did not make. There is no request that
		// discovers this usefully, so it is discovered here (MON-9, OPS-5).
		panic("monitor: Options.Reconcile is nil; wire it to the reapply the signal path runs — " +
			"a transaction that commits without converging is not a shape this package has")
	}

	// A nil *preview.Decoder stays a nil interface, so the route still answers
	// 404 on a node that runs no decoder.
	previews := o.previews
	if previews == nil && o.Preview != nil {
		previews = o.Preview
	}
	h := &controlHandler{
		store:        o.Store,
		channels:     o.Channels,
		health:       o.Health,
		preview:      previews,
		events:       o.Events,
		schedules:    o.Schedules,
		origin:       o.Origin,
		prometheus:   o.Prometheus,
		readiness:    o.Readiness,
		restartNode:  o.Restart,
		pid:          o.PID,
		startedAt:    o.StartedAt,
		clock:        o.Clock,
		logger:       o.Logger,
		auth:         o.Auth,
		transactions: newTransactions(o),
		dryRunLoad:   o.DryRunLoad,

		firstReadFailure: o.FirstReadFailure,
	}
	if h.dryRunLoad == nil {
		h.dryRunLoad = config.Load
	}

	router := chi.NewRouter()
	router.Use(o.Metrics.middleware(o.Clock))

	// /healthz and /readyz are outside the group, and they are the only routes
	// that are. A liveness probe answers the question "is this process still
	// there", and a liveness probe that needs a credential fails when the
	// credential is wrong, missing, or rotated — at which point the
	// orchestrator kills a process that was working. The exemption is a deliberate trade: the fact
	// that a process is running is not a secret worth that failure mode
	// (MON-6, MON-10).
	//
	// /readyz trades its status for the same failure mode. A readiness probe
	// that needs a credential keeps a node out of rotation for as long as the
	// credential is wrong, missing or rotated, and puts the control token in
	// every load balancer's and Deployment's probe definition. So anyone gets
	// the status, one of three words (ready, not ready, draining), which is
	// what a node has to tell whatever routes to it; the reason, which names this node's
	// channels and tracks, is the inventory and stays behind the token (dev-798).
	router.Get("/healthz", h.healthz)
	router.Get("/readyz", h.readyz)

	router.Group(func(guarded chi.Router) {
		guarded.Use(o.Auth.middleware)

		guarded.Get("/preview.jpg", h.previewJPEG)

		// The operator console and its modules (console.go), MON-3's page. Both
		// are GET and both are inside the group: a page that told an
		// unauthenticated caller which channels this node runs would be the
		// control plane's inventory on the open internet (SEC-1, MON-10). It
		// edits the configuration through the /api routes below and has no
		// route of its own that changes anything (dev-1512).
		guarded.Get("/", h.console)
		guarded.Get(ui.AppPrefix+"*", h.consoleAsset)

		// The delivery origin, for the console's player (origin.go). Get and
		// Head, never Mount, for /metrics' reason below.
		guarded.Get("/origin/*", h.originRoute)
		guarded.Head("/origin/*", h.originRoute)

		// Get and not Handle. chi's Handle registers a pattern for *every*
		// method, so /metrics answered a POST, a PUT and a DELETE identically —
		// harmless, because promhttp reads a registry and writes nothing, and
		// still a mutating verb the control listener accepted. It was found by
		// the route walk in auth_test.go, which asserts that nothing on this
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
			control.Get("/channels/{id}/events", h.eventsRoute)     // events.go
			control.Get("/channels/{id}/schedule", h.scheduleRoute) // schedule.go
			control.Get("/channels/{id}/catchup", h.catchUpRoute)   // catchup.go
			control.Get("/channels/{id}/series", h.seriesRoute)     // series.go
			control.Get("/node/series", h.nodeSeriesRoute)          // series.go

			// One member's own declaration and the tag to save it against, for
			// the console's editor (dev-1512): the read direction of the two PUTs
			// below, so what it reads is what they take back.
			control.Get("/config/channels/{id}", h.getDeclared(PutChannel))
			control.Get("/config/templates/{id}", h.getDeclared(PutTemplate))
			// What each of its fields declared as an expression evaluates to, as
			// the node runs it now (dev-1547).
			control.Get("/config/channels/{id}/evaluated", h.getEvaluated(PutChannel))
			control.Get("/config/templates/{id}/evaluated", h.getEvaluated(PutTemplate))

			// MON-9's mutating half, and every one of its routes is registered
			// here rather than anywhere else — the route-tree walks in
			// auth_test.go both read this group, so a mutating route mounted
			// outside it fails on the commit that adds it.
			//
			// Each handler is a body decode and a call to one transaction
			// (transaction.go). None of them stages, writes or reconciles
			// anything itself.
			//
			// {id} is a path parameter and never a metric label: channel ids are
			// operator free text and MON-12 bounds every series. The control
			// middleware passes `observe` no labels of its own (prometheus.go),
			// so every control series is keyed by status code alone and these
			// routes add no cardinality at all.
			//
			// Each extends its own write deadline past the reconcile it may
			// run, so the answer is written (extendsWriteDeadline, dev-771).
			mutating := control.With(extendsWriteDeadline)
			mutating.Put("/config", h.replaceConfig)
			mutating.Put("/config/channels/{id}", h.putChannel)
			mutating.Delete("/config/channels/{id}", h.deleteChannel)
			mutating.Put("/config/templates/{id}", h.putTemplate)
			mutating.Delete("/config/templates/{id}", h.deleteTemplate)

			// The console's Restart (restart.go): not a transaction, and not
			// one of MON-9's, but a mutation of the node all the same, so it is
			// in this group and on auth_test.go's list.
			control.Post("/node/restart", h.restart)
		})
	})
	return &ControlPlane{router: router, transactions: h.transactions}
}

// jpegs is the one method /preview.jpg asks of the preview decoder.
type jpegs interface {
	JPEG(ctx context.Context, channel api.ChannelID) (preview.Picture, error)
}

type controlHandler struct {
	store     *config.Store
	channels  ChannelStates
	health    *Health
	preview   jpegs
	events    ChannelEvents
	schedules *schedule.Schedules
	origin    http.Handler
	readiness *Readiness
	// restartNode is Options.Restart.
	restartNode Restarter
	// pid and startedAt are Options.PID and Options.StartedAt.
	pid       int
	startedAt time.Time

	// prometheus is Options.Prometheus, the series route's client.
	prometheus *http.Client

	// auth is held for two things the middleware cannot give a handler: the
	// *name* of the credential a request arrived with, which is what the audit
	// line a transaction writes identifies the actor by (MON-10), and whether
	// a /readyz caller may read the reason, which is the one route outside the
	// group that consults it (reveals).
	auth *Auth

	// transactions is MON-9's one transaction, shared by the five mutating
	// routes, and the declared text the console's editor reads (dev-1512).
	transactions *Transactions

	// dryRunLoad is Options.DryRunLoad, config.Load when nil.
	dryRunLoad func(...config.Source) (*config.Config, error)

	// firstReadFailure is Options.FirstReadFailure.
	firstReadFailure func(api.ChannelID) string

	// clock is read once per response — in snapshot(); for a request that
	// names no to, in eventsSpan (events.go) and seriesSpan (series.go); for
	// one that names no from, in scheduleRoute (schedule.go); and through
	// ViewTime for one that names no nowMS, in catchUpRoute (catchup.go) —
	// and handed down from there, so every instant in one response comes from
	// one reading (NFR-5).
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
//
// The route is open (see NewControlHandler): the status code and the bare word
// are anyone's, and the reason after "not ready:" is written only for a caller
// that presents the token, or on a node that has none. A wrong token is treated
// as none: the bare body, never a 401.
func (h *controlHandler) readyz(w http.ResponseWriter, r *http.Request) {
	// Asked first and on every state, so a wrong credential is logged whatever
	// the node would have answered (reveals).
	reveal := h.auth.reveals(r)
	if !h.readiness.Ready() {
		writeText(w, http.StatusServiceUnavailable, "draining\n")
		return
	}
	cfg, _ := h.store.Current()
	if holding := notReady(cfg.Readiness, h.channels.Snapshot(), h.health.Content()); holding != "" {
		body := "not ready\n"
		if reveal {
			body = "not ready: " + holding + "\n"
		}
		writeText(w, http.StatusServiceUnavailable, body)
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

	// Writable is whether this node can be edited through the API at all, and
	// if not, why. It is here rather than discovered at the first 503 because
	// config.OpenDocument resolves it at startup: an operator who can read this
	// body learns before they compose an edit that this node's document lives
	// in a read-only ConfigMap, or in flags, or in two files neither of which is
	// marked (ADR-0011).
	Writable writableSource `json:"writable"`

	// Warnings are what the running generation was applied with but had to
	// say, in the shape a transaction and the dry run answer them: something
	// the edit left unchanged that the next start will refuse — a #SecretRef
	// that cannot be read any more (dev-648), or two eRTMP inputs on one app
	// whose keys were rotated into one value (dev-733) — and its windows that do
	// not fit the tier this node started with (Options.WindowFit, dev-775). They
	// stay until a generation applied without any replaces them, however it
	// arrives (dev-671, Transactions.Held).
	Warnings []config.FieldError `json:"warnings,omitempty"`

	// TakesEffectOnRestart names the fields the running generation sets
	// differently from the one this node started with, which only a restart
	// applies: TransactionResult's list, held the same way (dev-775).
	TakesEffectOnRestart []string `json:"takes_effect_on_restart,omitempty"`
}

// writableSource is configResponse's answer to "may this node write its own
// configuration". Exactly one of the two fields is set.
type writableSource struct {
	// Path is the file a transaction renames onto — the -config path with its
	// directory canonicalised, which is what config.Document.Path resolves.
	Path string `json:"path,omitempty"`

	// Refusal is config.OpenDocument's own sentence, which names the sources it
	// was handed and the rule that turned them down.
	Refusal string `json:"refusal,omitempty"`
}

func (h *controlHandler) getConfig(w http.ResponseWriter, _ *http.Request) {
	cfg, generation := h.store.Current()

	// Set before writeJSON, which calls WriteHeader: a header set after the
	// status line has been written is a header that never leaves the process.
	//
	// The tag covers both members of the body — Config.ETag hashes the
	// generation and the effective JSON — which is what makes it a strong tag
	// this API can honour. A tag over the effective bytes alone would let a
	// reload that moved only the generation answer with a second representation
	// under one tag, and that is the one thing a strong tag promises cannot
	// happen (internal/config/render.go, corrected in dev-142).
	//
	// The writable half is deliberately outside it. Whether this node has a
	// document it may write is a fact about the process's sources and not about
	// the generation, so folding it into the tag would move every operator's
	// If-Match for a reason no reload caused.
	w.Header().Set("ETag", cfg.ETag(generation))
	// One read, because the path and the refusal are one fact: see
	// Transactions.Writable.
	writablePath, writableRefusal := h.transactions.Writable()
	warnings, restart := h.transactions.Held()
	h.writeJSON(w, http.StatusOK, configResponse{
		Generation:           generation,
		Effective:            cfg.EffectiveJSON(),
		Writable:             writableSource{Path: writablePath, Refusal: writableRefusal},
		Warnings:             warnings,
		TakesEffectOnRestart: restart,
	})
}

// getDeclared is GET /api/config/channels/{id} and /templates/{id}: the
// member's own CUE text as the document declares it, as text/plain, with the
// ETag a PUT of it is pinned against (Transactions.Declared). A refusal is
// written the way the mutating routes write one, with the tag on it.
func (h *controlHandler) getDeclared(action TransactionAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		body, result := h.transactions.Declared(action, chi.URLParam(r, "id"))
		if result.Status != http.StatusOK {
			h.writeTransaction(w, result)
			return
		}
		w.Header().Set("ETag", result.ETag)
		writeText(w, http.StatusOK, string(body))
	}
}

// evaluatedResponse is GET /api/config/{channels,templates}/{id}/evaluated: each
// field of the member's declaration whose text is not a literal, in the order
// declared, beside the value the node runs for it.
type evaluatedResponse struct {
	Fields []evaluatedField `json:"fields"`
}

// evaluatedField is one such field: its path in the member (keys joined by a
// dot, a list's element as [i]), the value as JSON text, and the text declared.
type evaluatedField struct {
	Path       string `json:"path"`
	Value      string `json:"value"`
	Expression string `json:"expression"`
}

// getEvaluated answers, for the console's editor, what each field of a member
// that is declared as an expression evaluates to as the node runs it now
// (dev-1547, dev-1550): the member's declared text, as getDeclared reads it, and the
// value at the same path in the effective configuration. A field with no value
// there, an optional one left unset, is not listed. It refuses as getDeclared
// does, and answers the same ETag, so the editor can tell that both reads saw
// one generation. It takes what Declared takes, the action, and reads the
// section from it.
func (h *controlHandler) getEvaluated(action TransactionAction) http.HandlerFunc {
	section := "channels"
	if action == PutTemplate {
		section = "templates"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		body, result := h.transactions.Declared(action, id)
		if result.Status != http.StatusOK {
			h.writeTransaction(w, result)
			return
		}
		expressions, err := config.Expressions(body)
		cfg, generation := h.store.Current()
		var effective map[string]map[string]any
		if err == nil {
			decoder := json.NewDecoder(bytes.NewReader(cfg.EffectiveJSON()))
			decoder.UseNumber()
			err = decoder.Decode(&effective)
		}
		switch {
		case err != nil:
			writeText(w, http.StatusInternalServerError, "evaluated: the declaration could not be read: "+err.Error()+"\n")
			return
		case generation != result.Generation:
			writeText(w, http.StatusServiceUnavailable,
				"evaluated: the configuration was reloaded while it was read; ask again\n")
			return
		}
		answer := evaluatedResponse{Fields: []evaluatedField{}}
		for _, expression := range expressions {
			value, path, found := effective[section][id], "", true
			for _, key := range expression.Path {
				switch held := value.(type) {
				case map[string]any:
					value, found = held[key]
					path += "." + key
				case []any:
					i, err := strconv.Atoi(key)
					found = err == nil && i >= 0 && i < len(held)
					if found {
						value = held[i]
					}
					path += "[" + key + "]"
				default:
					found = false
				}
				if !found {
					break
				}
			}
			if !found {
				continue
			}
			var text bytes.Buffer
			encoder := json.NewEncoder(&text)
			encoder.SetEscapeHTML(false)
			if err := encoder.Encode(value); err != nil {
				writeText(w, http.StatusInternalServerError, "evaluated: "+err.Error()+"\n")
				return
			}
			answer.Fields = append(answer.Fields, evaluatedField{Path: strings.TrimPrefix(path, "."),
				Value: strings.TrimSpace(text.String()), Expression: expression.Text})
		}
		w.Header().Set("ETag", result.ETag)
		h.writeJSON(w, http.StatusOK, answer)
	}
}

// The five mutating routes. Each is a body decode and a call to Apply: the
// staging, the validation, the write, the swap, the converge and the audit line
// all live in transaction.go, and nothing below this line knows how any of them
// works (MON-9, ADR-0011).

func (h *controlHandler) replaceConfig(w http.ResponseWriter, r *http.Request) {
	h.transact(w, r, ReplaceDocument, maxConfigDocument)
}

func (h *controlHandler) putChannel(w http.ResponseWriter, r *http.Request) {
	h.transact(w, r, PutChannel, maxChannelDocument)
}

func (h *controlHandler) deleteChannel(w http.ResponseWriter, r *http.Request) {
	h.transact(w, r, DeleteChannel, 0)
}

func (h *controlHandler) putTemplate(w http.ResponseWriter, r *http.Request) {
	h.transact(w, r, PutTemplate, maxChannelDocument)
}

func (h *controlHandler) deleteTemplate(w http.ResponseWriter, r *http.Request) {
	h.transact(w, r, DeleteTemplate, 0)
}

// extendsWriteDeadline hands a mutating route's transaction the one way to move
// its answer's write deadline, through http.ResponseController. Apply calls it
// under the lock, before the reconcile (Transactions.extendWriteDeadline): the
// listener's writeTimeout runs from when the request was read, and a transaction
// may wait for the lock and then for the reconcile's whole drainTimeout before
// it has an answer to write (dev-771). A writer that cannot move its deadline keeps
// the listener's, which is the behaviour before this.
func extendsWriteDeadline(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		// The wall clock and not the node's: a connection's deadline is one.
		extend := func(by time.Duration) { _ = controller.SetWriteDeadline(time.Now().Add(by)) }
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), writeDeadlineKey{}, extend)))
	})
}

// transact is the whole of what a mutating route does: read a bounded body,
// name the edit, and render whatever Apply answers.
//
// Reading the body before Apply is not a violation of "the precondition is
// checked before anything is staged" — reading bytes off a connection stages
// nothing, and Apply refuses a request with no If-Match before it touches the
// document. limit is 0 for the deletes, which carry no body at all, so a delete
// never reads one.
func (h *controlHandler) transact(w http.ResponseWriter, r *http.Request, action TransactionAction, limit int64) {
	request := TransactionRequest{
		Action:  action,
		ID:      chi.URLParam(r, "id"),
		IfMatch: r.Header.Get("If-Match"),
		Actor:   h.auth.TokenName(),
		Method:  r.Method,
		Route:   chi.RouteContext(r.Context()).RoutePattern(),
	}
	if limit > 0 {
		document, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
		if err != nil {
			// MaxBytesReader writes no response of its own — it returns an
			// error and marks the request oversized so the connection is not
			// reused — so the status here is ours to choose, and 413 is the one
			// an operator can act on by sending less.
			//
			// It goes through Refuse rather than being answered here, so this
			// mutating attempt leaves the same audit line every other one does.
			h.writeTransaction(w, h.transactions.Refuse(r.Context(), request,
				http.StatusRequestEntityTooLarge,
				"the submitted document could not be read: "+err.Error()))
			return
		}
		request.Document = document
	}
	h.writeTransaction(w, h.transactions.Apply(r.Context(), request))
}

// writeTransaction renders a transaction's answer. The ETag goes on every one
// of them, refusals included: an operator whose If-Match was stale gets the tag
// to retry with on the response that told them so, rather than having to GET
// the configuration again to find out what it is.
func (h *controlHandler) writeTransaction(w http.ResponseWriter, result TransactionResult) {
	if result.ETag != "" {
		w.Header().Set("ETag", result.ETag)
	}
	h.writeJSON(w, result.Status, result)
}

// validateResponse is POST /api/config/validate. The endpoint changes nothing:
// it exists so an operator gets field-level errors back on the connection that
// submitted the document, and so a config repository can gate its own CI before
// anything reaches a live node.
type validateResponse struct {
	Valid bool `json:"valid"`

	// Replaced is the file of this node's chain the candidate was loaded in
	// place of: the one ?source= named, or the one a transaction writes, on a
	// node that may write it or not (dev-778). Empty is a node that loads no file.
	Replaced string `json:"replaced,omitempty"`

	// GenerationWouldBe is what the generation counter would read had this
	// document been applied — the dry run's answer to "am I about to change
	// anything, and from what".
	GenerationWouldBe uint64 `json:"generation_would_be,omitempty"`

	Errors []config.FieldError `json:"errors,omitempty"`

	// Warnings are what a valid document would be applied with but has to
	// say, in Errors' shape and never with a value: something the document
	// leaves as the running generation declares it that the next start will
	// refuse — a #SecretRef that cannot be read any more (dev-648), or two eRTMP
	// inputs on one app whose keys were rotated into one value (dev-733). They are
	// TransactionResult's warnings, from the same resolve, except that an input
	// whose session a rotated key would end is KeyRotatedWouldClose: a dry run
	// closes nothing (dev-781). The candidate's windows that would not fit the
	// tier this node started with are among them (Options.WindowFit, dev-775), and
	// so is one for each channel whose d is the source's and not read yet,
	// naming the fields only that read checks (dev-1635).
	Warnings []config.FieldError `json:"warnings,omitempty"`

	// TakesEffectOnRestart is what applying the candidate would leave for a
	// restart, by TransactionResult's rule (dev-775). The dry run answers no plan.
	TakesEffectOnRestart []string `json:"takes_effect_on_restart,omitempty"`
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

	// The load a SIGHUP runs, its first reads applied and nothing of them kept
	// (Options.DryRunLoad), over the same precedence chain — this node's
	// sources, flag layer included, with one file holding the candidate
	// (candidateSources, dev-497, dev-778) — and the same Resolve, resolved and never
	// installed, so a document the reload or a transaction would refuse is not
	// reported valid here (dev-450). One chain and one code path mean one set of
	// error messages: what an operator sees here is what the reload would log.
	// Which file is a question only a chain of several files leaves open, and
	// ?source= answers it; a missing or wrong answer is the request's error.
	sources, replaced, err := h.transactions.candidateSources(document, r.URL.Query().Get("source"))
	if err != nil {
		h.writeJSON(w, http.StatusBadRequest, validateResponse{
			Valid: false,
			Errors: []config.FieldError{{Msg: err.Error() +
				"; name the file this candidate replaces with ?source=<path>"}},
		})
		return
	}
	candidate, err := h.dryRunLoad(sources...)
	var warnings []config.FieldError
	var rotated []string
	if err == nil && h.transactions.resolve != nil {
		if _, _, warnings, rotated, err = h.transactions.resolve(candidate); err != nil {
			errs := []config.FieldError{{Msg: err.Error()}}
			if invalid := (*config.Error)(nil); errors.As(err, &invalid) {
				errs = invalid.Fields // fields, as a transaction answers them (dev-615)
			}
			h.writeJSON(w, http.StatusUnprocessableEntity, validateResponse{Valid: false, Replaced: replaced, Errors: errs})
			return
		}
	}
	if err != nil {
		var invalid *config.Error
		if !errors.As(err, &invalid) {
			h.writeJSON(w, http.StatusInternalServerError, validateResponse{
				Valid:    false,
				Replaced: replaced,
				Errors:   []config.FieldError{{Msg: err.Error()}},
			})
			return
		}
		h.writeJSON(w, http.StatusUnprocessableEntity, validateResponse{
			Valid:    false,
			Replaced: replaced,
			Errors:   invalid.Fields,
		})
		return
	}

	for i := range warnings {
		if warnings[i].Msg == KeyRotated {
			warnings[i].Msg = KeyRotatedWouldClose
		}
	}
	h.writeJSON(w, http.StatusOK, validateResponse{
		Valid:                true,
		Replaced:             replaced,
		GenerationWouldBe:    h.store.Generation() + 1,
		Warnings:             slices.Concat(warnings, h.transactions.fit(candidate), firstReadChecks(candidate)),
		TakesEffectOnRestart: h.transactions.restartFields(candidate, rotated),
	})
}

// firstReadChecks is one warning per channel of candidate whose d is still the
// source's, at its segmentDuration: the fields whose rules only the load of its
// first playlist read checks (config.Config.FirstReadChecks), which a dry run
// cannot (dev-1635).
func firstReadChecks(candidate *config.Config) []config.FieldError {
	checks := candidate.FirstReadChecks()
	var out []config.FieldError
	for _, id := range candidate.ChannelIDs() {
		paths := checks[id]
		if len(paths) == 0 {
			continue
		}
		prefix := "channels." + string(id) + "."
		names := make([]string, len(paths))
		for i, path := range paths {
			names[i] = strings.TrimPrefix(path, prefix) // the channel's own by field, the node's by path
		}
		out = append(out, config.FieldError{
			Path: prefix + "segmentDuration",
			Msg: "left to the source, so the rules that read it are checked at the channel's first " +
				"playlist read and not by this dry run: " + strings.Join(names, ", ") + "; a read they " +
				"refuse holds the channel out as awaiting_first_read and is made again",
		})
	}
	return out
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
// open-origin where request time is read, and the narrowness is the design: view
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

// ViewTimePinned reports whether the request pins its view time rather than
// reading the clock. A pinned instant asks about a fixed moment, so an answer
// about it cannot change by waiting: the delivery origin holds only a request
// that reads the clock (dev-338).
func ViewTimePinned(r *http.Request) bool {
	return r.URL.Query().Get(viewTimeParameter) != ""
}

func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
