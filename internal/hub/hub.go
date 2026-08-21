package hub

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Options are the hub's dependencies. Every one of them is passed in: nothing
// here constructs a clock or reads a configuration file, so a test drives the
// same hub the process does.
type Options struct {
	// Config is the validated snapshot the running channel set is built from.
	// Converging on a later generation is Reconcile's job, not this field's.
	Config *config.Config

	// Clock drives heartbeat cadence, state timestamps, and restart backoff. It
	// is a Scheduler because the stages below it sleep.
	Clock timing.Scheduler

	// Logger is the one logger; nothing under internal/ calls slog.Default.
	Logger *slog.Logger

	// Stages builds each channel's pipeline. It is required: there is no
	// topology this package could default to now that a real pipeline exists,
	// and the one it used to default to — a null chain that reports liveness and
	// writes nothing — is the most expensive possible mistake to make silently.
	// A channel wired that way looks alive in every signal the node exports and
	// serves no media at all.
	Stages Stages

	// Store and Timeline are where every channel's write chain lands. They are
	// per node rather than per channel because the tiers and the event log are
	// shared: the fence that keeps two writers apart is the scope each channel
	// opens, not a store of its own. Zero means an M0 hot tier and an in-process
	// log, so a test gets the real write chain without wiring one.
	Store    api.SegmentStore
	Timeline api.Timeline

	// Owns is the placement predicate the admission gate asks (ADR-0013). Zero
	// owns every channel, which is M0's answer; it is an option rather than a
	// config field because nothing in the schema declares placement yet, and a
	// test proving the seam works should not have to invent one.
	Owns ShardPredicate

	// Trace receives every lifecycle transition, source event, and reconcile
	// decision. It is how the null-pipeline trace reaches both a log line and a
	// golden fixture without two mechanisms that can disagree.
	Trace func(TraceEvent)
}

// Hub owns the running channel set.
type Hub struct {
	clk      timing.Scheduler
	logger   *slog.Logger
	stages   Stages
	store    api.SegmentStore
	timeline api.Timeline
	owns     ShardPredicate
	trace    func(TraceEvent)

	mu       sync.RWMutex
	cfg      *config.Config
	channels map[api.ChannelID]*Channel
	order    []api.ChannelID

	// lifetime is the context every channel runs under. It is held here, rather
	// than passed to Reconcile, because it is genuinely the hub's — a channel
	// started by a reapply has to outlive the reapply, and a caller holding two
	// contexts to hand back would be able to get that wrong.
	lifetime context.Context
}

// New builds a hub over a configuration snapshot. No channel exists until Start:
// construction is not admission, and admission is not a goroutine.
//
// A nil Stages panics. New has no error return and the alternatives are all
// worse: defaulting to a null topology is what this change removed, and failing
// every channel at runtime would report a composition-root wiring bug through
// the same lifecycle an operator reads a broken input from. Stages is not
// operator input — no configuration can produce a nil one — so the only way here
// is a programming error at the one call site that wires the node, discovered at
// process start rather than at the first frame. Registering a renderer takes the
// same posture (api.RegisterRenderer).
func New(o Options) *Hub {
	if o.Stages == nil {
		panic("hub: Options.Stages is required; a hub with no topology would supervise nothing")
	}
	owns := o.Owns
	if owns == nil {
		owns = OwnsEverything
	}
	segments := o.Store
	if segments == nil {
		segments = store.NewMemory(store.Options{})
	}
	events := o.Timeline
	if events == nil {
		events = timeline.New()
	}
	return &Hub{
		clk:      o.Clock,
		logger:   o.Logger,
		stages:   o.Stages,
		store:    segments,
		timeline: events,
		owns:     owns,
		trace:    o.Trace,
		cfg:      o.Config,
		channels: make(map[api.ChannelID]*Channel),
		lifetime: context.Background(),
	}
}

// Start admits and starts one channel per configured ChannelConfig, in a stable
// order so that a trace and a log read the same way on every run.
//
// ctx is the channels' lifetime, not Start's: cancelling it stops every channel,
// which is the path a failed startup takes.
func (h *Hub) Start(ctx context.Context) {
	h.mu.Lock()
	h.lifetime = ctx
	cfg := h.cfg
	h.mu.Unlock()

	for _, id := range cfg.ChannelIDs() {
		h.startChannel(ctx, id, cfg.Channels[id])
	}
}

// startChannel runs the admission gate and, if it passes, starts the channel.
// A refusal produces a visible rejected channel rather than an absence.
func (h *Hub) startChannel(ctx context.Context, id api.ChannelID, chCfg config.ChannelConfig) {
	h.mu.RLock()
	admission := AdmissionFrom(h.cfg.Node, h.owns)
	policy := RestartPolicyFrom(h.cfg.Node.Restart)
	running := h.admittedLocked()
	h.mu.RUnlock()

	options := ChannelOptions{
		ID:       id,
		Config:   chCfg,
		Clock:    h.clk,
		Stages:   h.stages,
		Store:    h.store,
		Timeline: h.timeline,
		Restart:  policy,
		Trace:    h.trace,
	}

	if err := admission.Admit(id, chCfg, running); err != nil {
		var rejection *Rejection
		if !errors.As(err, &rejection) {
			// Admit returns nothing else. Refusing to guess keeps a future
			// third error kind from silently becoming "at capacity".
			rejection = &Rejection{Reason: "rejected", Detail: err.Error()}
		}
		h.put(id, NewRejectedChannel(options, rejection))
		h.logger.Warn("channel not admitted",
			"channel", id, "reason", rejection.Reason, "detail", rejection.Detail)
		return
	}

	channel := NewChannel(options)
	h.put(id, channel)
	channel.Start(ctx)
	h.logger.Info("channel started",
		"channel", id, "config_hash", channel.State().ConfigHash)
}

// put installs a channel. The order is kept sorted by id rather than by arrival,
// so a channel added by a reapply lands where a reader expects it instead of at
// the end — /api/streams, the metrics, and the trace all read from this order.
func (h *Hub) put(id api.ChannelID, channel *Channel) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if _, known := h.channels[id]; !known {
		h.order = append(h.order, id)
		slices.Sort(h.order)
	}
	h.channels[id] = channel
}

// remove drops a channel from the set. Only reconcile calls it: a channel the
// configuration no longer mentions should disappear from /api/streams, unlike a
// rejected one, which stays visible precisely because it is still configured.
func (h *Hub) remove(id api.ChannelID) {
	h.mu.Lock()
	defer h.mu.Unlock()

	delete(h.channels, id)
	h.order = slices.DeleteFunc(h.order, func(known api.ChannelID) bool { return known == id })
}

// admittedLocked counts the channels occupying capacity: everything the gate let
// through, whatever it has done since. A failed channel still holds its slot,
// because the operator's fix is to repair it, not to have the node quietly hand
// its capacity to another channel.
func (h *Hub) admittedLocked() int {
	admitted := 0
	for _, channel := range h.channels {
		if channel.State().Lifecycle != LifecycleRejected {
			admitted++
		}
	}
	return admitted
}

// Stop drains every channel, bounded by ctx, and returns the channels that did
// not finish in time. They are stopped in parallel because a drain deadline is
// for the node, not per channel: fifty channels draining one after another would
// need fifty times the deadline to mean the same thing.
func (h *Hub) Stop(ctx context.Context) error {
	h.mu.RLock()
	channels := make([]*Channel, 0, len(h.order))
	for _, id := range h.order {
		channels = append(channels, h.channels[id])
	}
	h.mu.RUnlock()

	failures := make([]error, len(channels))
	var wg sync.WaitGroup
	for i, channel := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failures[i] = channel.Stop(ctx)
		}()
	}
	wg.Wait()

	return errors.Join(failures...)
}

// Snapshot is the read-only view internal/monitor renders. It is a slice of
// values in a stable order, so /api/streams, /readyz and the per-channel gauges
// all read one consistent picture and all agree about which channel comes first.
func (h *Hub) Snapshot() []State {
	h.mu.RLock()
	defer h.mu.RUnlock()

	states := make([]State, 0, len(h.order))
	for _, id := range h.order {
		states = append(states, h.channels[id].State())
	}
	return states
}
