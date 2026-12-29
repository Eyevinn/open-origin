package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

	// Describe is what a channel's declared inputs say about themselves, asked
	// of the sources the same package builds the stages from. It is optional —
	// a hub without one publishes states with no input descriptions, which is
	// what every test double that wires only Stages gets — because a missing
	// description is a rendering that says less, while a missing topology is a
	// node that looks alive and serves nothing.
	//
	// It is a second function beside Stages rather than a third return from it
	// because the two answer questions at different times: Stages is called
	// every time the chain is built, and this is called once, before the first
	// one, so a channel that never started and a channel that failed both still
	// say which routing key they are on.
	Describe func(config.ChannelConfig) []InputDescription

	// Trace receives every lifecycle transition, source event, and reconcile
	// decision. It is how the null-pipeline trace reaches both a log line and a
	// golden fixture without two mechanisms that can disagree.
	Trace func(TraceEvent)

	// Forget is told each channel a reapply takes down and does not rebuild:
	// one the new generation removed (ReconcileStop) or one it no longer admits
	// (ReconcileReject). It is called once the channel has stopped, so the
	// composition root can drop what other packages hold under its id — the
	// health store's series and the preview cell (dev-572). A channel whose stop
	// the reapply's deadline cut is forgotten when its leftover pipeline ends,
	// and that call runs with the hub's lock held (awaitLeftover, dev-771), so
	// Forget must not call back into the Hub: it would deadlock. Optional.
	Forget func(api.ChannelID)

	// Release is told each channel whose pipeline ended in a failed or stopped
	// lifecycle while it is still the set's channel under its id: a permanent
	// defect, the restart-storm limit, a demotion, a source that closed. The
	// channel stays configured, so what Forget drops — its health series, its
	// preview — stays too; what Release is for is the store, which ages the
	// channel's window, packs and quota share out one window later (dev-785,
	// dev-568). A re-admitted pipeline's write session takes the mark back.
	//
	// It is not told a channel a reapply stops: a stop or a reject is Forget's,
	// and a restart's replacement opens its own write session. Nor is it told
	// while any pipeline under the id is still running, a leftover a reapply's
	// deadline cut included: a mark the store acts on while something still
	// writes there would seal a live writer's open pack (dev-586). Such a channel
	// is released when the last leftover under its id ends. Nor is it told
	// once Stop has closed the hub: the drain seals its own packs
	// (releaseLocked). It runs with the hub's lock held, so it must not call
	// back into the Hub. Optional.
	Release func(api.ChannelID)
}

// Hub owns the running channel set.
type Hub struct {
	clk      timing.Scheduler
	logger   *slog.Logger
	stages   Stages
	describe func(config.ChannelConfig) []InputDescription
	trace    func(TraceEvent)
	forget   func(api.ChannelID)
	release  func(api.ChannelID)

	mu       sync.RWMutex
	cfg      *config.Config
	channels map[api.ChannelID]*Channel
	order    []api.ChannelID

	// leftovers are channels a reapply took out of the set whose stop its
	// deadline cut: the pipeline was cancelled and has not ended, usually a
	// stage blocked in a write to a stalled volume that cannot hear the
	// cancellation. A leftover leaves the map when its pipeline ends. Stop
	// waits for them beside the set, so a drain that says "drained" did not
	// pass a pipeline still holding its goroutines and its open pack (dev-771).
	leftovers map[*Channel]struct{}

	// closed is set by Stop and never cleared. A hub that has stopped its
	// channels installs no other: a Reconcile after it, or one still running
	// beside it, would start a channel the drain has already passed and that
	// nothing will stop (dev-573).
	closed bool

	// lifetime is the context every channel runs under. It is held here, rather
	// than passed to Reconcile, because it is genuinely the hub's — a channel
	// started by a reapply has to outlive the reapply, and a caller holding two
	// contexts to hand back would be able to get that wrong.
	lifetime context.Context

	// betweenPutAndStart runs between put and Channel.Start, and is nil outside
	// the test that puts a Stop there (dev-619).
	betweenPutAndStart func()

	// betweenLeftoverEndAndForget runs after a leftover's pipeline ended and
	// before awaitLeftover decides whether to forget it, and is nil outside the
	// test that re-installs the id there (dev-771).
	betweenLeftoverEndAndForget func()
}

// New builds a hub over a configuration snapshot. No channel exists until Start:
// construction is not admission, and admission is not a goroutine.
//
// A nil Stages panics. New has no error return and the alternatives are all
// worse: defaulting it is a composition-root wiring bug reported through the
// same lifecycle an operator reads a broken input from — a hub wired onto a
// defaulted topology looks alive in every signal and serves nothing durable.
// Stages is not operator input, so the only way here is a programming error at
// the one call site that wires the node, discovered at process start rather
// than at the first frame. Registering a renderer takes the same posture
// (api.RegisterRenderer).
func New(o Options) *Hub {
	if o.Stages == nil {
		panic("hub: Options.Stages is required; a hub with no topology would supervise nothing")
	}
	return &Hub{
		clk:       o.Clock,
		logger:    o.Logger,
		stages:    o.Stages,
		describe:  o.Describe,
		trace:     o.Trace,
		forget:    o.Forget,
		release:   o.Release,
		cfg:       o.Config,
		channels:  make(map[api.ChannelID]*Channel),
		leftovers: make(map[*Channel]struct{}),
		lifetime:  context.Background(),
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

// startChannel is the cold start's admission: it runs the gate against the
// node's live occupancy and installs whatever the gate decided.
//
// Start is its only caller, and it walks cfg.ChannelIDs() from an empty node, so
// the occupancy each channel is weighed against is what the channels before it
// in channel order took — the same forward-from-zero sum plan computes for a
// reapply. That is why a SIGHUP and a restart of the process on one document
// admit the same channels.
//
// Reconcile does not come through here. It has already decided, in plan, and
// calls installChannel with that decision; running the gate a second time
// against the node's live occupancy is what used to make the trace and the
// outcome disagree.
func (h *Hub) startChannel(ctx context.Context, id api.ChannelID, chCfg config.ChannelConfig) {
	h.mu.RLock()
	admission := AdmissionFrom(h.cfg.Node)
	running, used := h.occupancyLocked()
	h.mu.RUnlock()

	rejection := awaitingFirstRead(chCfg)
	if rejection != nil {
		h.installChannel(ctx, id, chCfg, rejection, nil)
		return
	}
	if err := admission.Admit(running, used, Weigh(chCfg)); err != nil {
		if !errors.As(err, &rejection) {
			// Admit returns nothing else. Refusing to guess keeps a future
			// third error kind from silently becoming "at capacity".
			rejection = &Rejection{Reason: "rejected", Detail: err.Error()}
		}
	}
	h.installChannel(ctx, id, chCfg, rejection, nil)
}

// installChannel carries out a decision already made about one channel: a nil
// rejection admits and starts it, and a non-nil one installs the visible
// rejected record carrying that rejection's reason and its numbers, rather than
// an absence.
//
// It runs no gate of its own. That is what lets the two callers differ in
// exactly one thing — where the decision came from — while the channel that ends
// up in h.channels is built the same way either way.
//
// A non-nil wait defers the admitted channel's Start to a goroutine that runs
// wait first; the channel is in the set meanwhile, so a Stop or a later
// reapply finds it there and stops it before it starts (dev-619, dev-971).
func (h *Hub) installChannel(
	ctx context.Context, id api.ChannelID, chCfg config.ChannelConfig, rejection *Rejection, wait func(),
) {
	h.mu.RLock()
	policy := restartPolicyFrom(h.cfg.Node.Restart)
	h.mu.RUnlock()

	options := ChannelOptions{
		ID:      id,
		Config:  chCfg,
		Clock:   h.clk,
		Stages:  h.stages,
		Inputs:  h.describeInputs(chCfg),
		Restart: policy,
		Trace:   h.trace,
		onEnd:   h.channelEnded,
	}

	if rejection != nil {
		if !h.put(id, NewRejectedChannel(options, rejection)) {
			return
		}
		// The planned hold-out of a channel waiting for its first read is the
		// ordinary start of every hls-pull channel, not a fault: INFO, and every
		// other rejection WARN (dev-1248).
		level := slog.LevelWarn
		if rejection.Reason == ReasonAwaitingFirstRead {
			level = slog.LevelInfo
		}
		h.logger.Log(ctx, level, "channel not admitted",
			"channel", id, "reason", rejection.Reason, "detail", rejection.Detail)
		return
	}

	channel := admittedChannel(options)
	if !h.put(id, channel) {
		h.logger.Warn("channel not started: the node has stopped its channels for the drain", "channel", id)
		return
	}
	if h.betweenPutAndStart != nil {
		h.betweenPutAndStart()
	}
	if wait != nil {
		go func() {
			wait()
			h.startInstalled(ctx, id, channel)
		}()
		return
	}
	h.startInstalled(ctx, id, channel)
}

// startInstalled starts a channel installChannel has put in the set.
func (h *Hub) startInstalled(ctx context.Context, id api.ChannelID, channel *Channel) {
	if !channel.Start(ctx) {
		h.logger.Warn("channel not started: it was stopped for the drain before it started", "channel", id)
		return
	}
	h.logger.Info("channel started",
		"channel", id, "config_hash", channel.State().ConfigHash)
}

// describeInputs asks the node's describer what one channel's inputs are, and
// answers nil for a hub wired without one rather than failing: a description is
// a rendering, and a node whose composition root left it out still supervises.
func (h *Hub) describeInputs(chCfg config.ChannelConfig) []InputDescription {
	if h.describe == nil {
		return nil
	}
	return h.describe(chCfg)
}

// put installs a channel. The order is kept sorted by id rather than by arrival,
// so a channel added by a reapply lands where a reader expects it instead of at
// the end — /api/streams, the metrics, and the trace all read from this order.
//
// It installs nothing on a hub Stop has closed, and says so by returning false,
// under the same lock Stop closes it under: so a channel is either in the set
// Stop drains or never started (dev-573). A Stop that lands after put and before
// installChannel's Start finds the channel admitted and never started, marks it
// stopped with nothing to drain, and Start then starts nothing (Channel.Start,
// dev-619).
func (h *Hub) put(id api.ChannelID, channel *Channel) bool {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		return false
	}
	if _, known := h.channels[id]; !known {
		h.order = append(h.order, id)
		slices.Sort(h.order)
	}
	h.channels[id] = channel
	return true
}

// remove drops a channel from the set. Only reconcile calls it: a channel the
// configuration no longer mentions should disappear from /api/streams, unlike a
// rejected one, which stays visible precisely because it is still configured,
// except while a leftover still runs under its id (Snapshot, dev-2663).
func (h *Hub) remove(id api.ChannelID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.removeLocked(id)
}

func (h *Hub) removeLocked(id api.ChannelID) {
	delete(h.channels, id)
	h.order = slices.DeleteFunc(h.order, func(known api.ChannelID) bool { return known == id })
}

// occupancyLocked measures what the running set is using against both gates:
// the channels occupying a slot, and the units they weigh. Everything the gate
// let through counts, whatever it has done since — a failed channel still holds
// its slot and its units, because the operator's fix is to repair it, not to
// have the node quietly hand its capacity to another channel.
//
// Both numbers come from one walk, and the arithmetic itself is Occupancy's, so
// the two gates and internal/monitor's node gauges agree about how full this
// node is, but for one window: while Snapshot shows a running leftover's record
// in place of a record that never started, the gauge counts the leftover's
// weight and this counts the record's, which differ when a restart changed the
// weight (dev-2663).
func (h *Hub) occupancyLocked() (running, used int) {
	states := make([]State, 0, len(h.channels))
	for _, channel := range h.channels {
		states = append(states, channel.State())
	}
	return Occupancy(states)
}

// Stop drains every channel, bounded by ctx, and returns the channels that did
// not finish in time. They are stopped in parallel because a drain deadline is
// for the node, not per channel: fifty channels draining one after another would
// need fifty times the deadline to mean the same thing.
//
// It closes the hub: nothing is installed after it, whoever asks (dev-573).
//
// It waits under the same ctx for the leftovers, the pipelines a reapply's
// deadline cut, and names each one that does not end in time: those were
// cancelled already, so there is nothing to ask them, only the wait (dev-771).
func (h *Hub) Stop(ctx context.Context) error { return h.stop(ctx, true, nil) }

// StopAtOnce is Stop with every channel cancelled rather than asked to finish
// the position it is writing (Channel.StopAtOnce). It is the stop of a node
// taken over: from the answer on the taker writes, and this node's writes are
// dropped, so no position is finished for anyone. A graceful stop there waited
// on a channel whose input closed at the answer until its fill reached a
// boundary, and the taker's doors with it (dev-2264).
//
// Each channel is cancelled with ErrTakenOver, so its sink abandons the
// position it holds rather than completing it concealed (dev-2770).
func (h *Hub) StopAtOnce(ctx context.Context) error { return h.stop(ctx, false, ErrTakenOver) }

// ErrTakenOver is the cause Hub.StopAtOnce cancels each channel with. A stage
// that reads it off its context (context.Cause) knows the position it holds is
// finished for no one: the sink abandons it as a drain the deadline cut does
// (dev-2318), so a reader parked on it is released with an error and retries
// against the taker, never served a copy concealed here (dev-2770). A reapply's
// stop at once (Channel.StopAtOnce) does not carry it, and completes.
var ErrTakenOver = errors.New("hub: the node was taken over")

func (h *Hub) stop(ctx context.Context, atBoundary bool, cause error) error {
	h.mu.Lock()
	h.closed = true
	channels := make([]*Channel, 0, len(h.order))
	for _, id := range h.order {
		channels = append(channels, h.channels[id])
	}
	leftovers := make([]*Channel, 0, len(h.leftovers))
	for channel := range h.leftovers {
		leftovers = append(leftovers, channel)
	}
	h.mu.Unlock()
	slices.SortFunc(leftovers, func(a, b *Channel) int { return cmp.Compare(a.id, b.id) })

	stops := append(channels, leftovers...)
	failures := make([]error, len(stops))
	var wg sync.WaitGroup
	for i, channel := range stops {
		if i < len(channels) {
			wg.Go(func() { failures[i] = channel.stop(ctx, atBoundary, cause) })
			continue
		}
		wg.Go(func() {
			select {
			case <-channel.ended():
			case <-ctx.Done():
				failures[i] = fmt.Errorf("hub: channel %s did not finish stopping: a reapply's stop of it "+
					"was cut and its old pipeline is still running: %w", channel.id, ctx.Err())
			}
		})
	}
	wg.Wait()

	return errors.Join(failures...)
}

// Snapshot is the read-only view internal/monitor renders. It is a slice of
// values in a stable order, so /api/streams, /readyz and the per-channel gauges
// all read one consistent picture and all agree about which channel comes first.
//
// While a leftover under an id is still running, and the set's channel under
// the id has never started a pipeline, the content keyed by the id is still
// the leftover's, and a rejected, admitted or stopped word beside it breaks
// SM1.I1 (dev-2663). So a rejected record has no row, and an admitted and waiting
// or a stopped-before-start one reads the leftover's stopping record, all of
// it (dev-2663). That lasts until the leftover's pipeline ends, which nothing
// bounds (awaitLeftover). A channel that started keeps its own record,
// restarting and failed included.
func (h *Hub) Snapshot() []State {
	h.mu.RLock()
	defer h.mu.RUnlock()

	states := make([]State, 0, len(h.order))
	for _, id := range h.order {
		channel := h.channels[id]
		// ended before State: a Start between the two then shows its running
		// record as the leftover's stopping, not its admitted one beside the
		// leftover's content.
		unstarted := channel.ended() == nil
		state := channel.State()
		if unstarted {
			if leftover := h.runningLeftoverLocked(id); leftover != nil {
				if state.Lifecycle == LifecycleRejected {
					continue
				}
				state = leftover.State()
			}
		}
		states = append(states, state)
	}
	return states
}

// runningLeftoverLocked is a leftover under id whose pipeline has not ended,
// or nil.
func (h *Hub) runningLeftoverLocked(id api.ChannelID) *Channel {
	for leftover := range h.leftovers {
		if leftover.id != id {
			continue
		}
		select {
		case <-leftover.ended():
		default:
			return leftover
		}
	}
	return nil
}
