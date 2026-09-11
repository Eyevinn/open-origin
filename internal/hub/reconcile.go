package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Reconcile is where ADR-0011's isolation promise stops being a claim.
//
// The per-channel config hash is the entire restart decision: a valid edit to
// channel B never enters channel A's code path, because A's hash did not change
// and nothing looks at A again. That is NFR-4's isolation expressed as a diff
// rather than as care, and the plan below is a trace an operator can read, so
// the property is observable instead of merely true.
//
// Apply-then-rollback was rejected: it needs real rollback machinery to defend a
// case that ordering already makes impossible (nothing is applied until the
// whole document validates), and it admits half-applied channel states.
// Restarting every channel on any change was rejected too — an operator adding
// channel 51 would interrupt the other fifty.

// ReconcileAction is what the diff decided for one channel.
type ReconcileAction string

// The six decisions a reapply can make about a channel.
const (
	// ReconcileUnchanged is the important one: same hash, still live, so the
	// channel is not touched and not notified.
	ReconcileUnchanged ReconcileAction = "unchanged"

	// ReconcileStart is a channel the new generation added.
	ReconcileStart ReconcileAction = "start"

	// ReconcileRestart is a channel whose ChannelConfig changed in a way the
	// running pipeline captured, or one in a terminal lifecycle that a reapply
	// is entitled to try again — which is how an operator recovers a failed
	// channel.
	ReconcileRestart ReconcileAction = "restart"

	// ReconcileUpdate is a channel whose ChannelConfig changed only in fields it
	// re-reads from the live snapshot (config.LiveFields — window, today). The
	// goroutine is not touched: the edit is already in effect, because the
	// origin resolves window per request and the store's janitor per sweep, and
	// the only thing left to do is record the new hash so /api/streams stops
	// reporting the old one.
	//
	// It is a distinct action from Unchanged rather than folded into it, because
	// the two are different facts an operator reads differently: unchanged means
	// nothing moved, update means the depth a viewer can seek just changed
	// without the channel going off air. Which of those happened is exactly what
	// somebody watching a reapply is trying to find out.
	ReconcileUpdate ReconcileAction = "update"

	// ReconcileStop is a channel the new generation dropped.
	ReconcileStop ReconcileAction = "stop"

	// ReconcileReject is a channel admission refused under the new generation.
	ReconcileReject ReconcileAction = "reject"
)

// ReconcileStep is one channel's line of the plan.
type ReconcileStep struct {
	Channel api.ChannelID
	Action  ReconcileAction

	// From and To are the channel's config hash before and after. A start has
	// no From and a stop has no To.
	From, To string

	// Reason is the rejection reason, and is empty for every other action.
	Reason string
}

// Detail renders the step as the one line that reaches the trace, the log, and
// the golden fixture.
func (s ReconcileStep) Detail() string {
	switch s.Action {
	case ReconcileUnchanged:
		return fmt.Sprintf("unchanged (hash %s)", s.To)
	case ReconcileStart:
		return fmt.Sprintf("start (hash %s)", s.To)
	case ReconcileRestart:
		return fmt.Sprintf("restart (hash %s -> %s)", s.From, s.To)
	case ReconcileUpdate:
		return fmt.Sprintf("update (hash %s -> %s)", s.From, s.To)
	case ReconcileStop:
		return fmt.Sprintf("stop (hash %s)", s.From)
	case ReconcileReject:
		return fmt.Sprintf("reject (%s)", s.Reason)
	}
	return string(s.Action)
}

// Reconcile converges the running channel set on a validated snapshot and
// returns what it decided, in channel order.
//
// It takes only the new snapshot: the old one is whatever the hub is running, so
// there is no way for a caller to describe a current state that is not the
// current state. ctx bounds the drains — stopping and restarting both wait for a
// channel to finish — while the channels themselves keep running under the
// lifetime context Start was given.
func (h *Hub) Reconcile(ctx context.Context, next *config.Config) []ReconcileStep {
	h.mu.Lock()
	h.cfg = next
	lifetime := h.lifetime
	h.mu.Unlock()

	plan := h.plan(next)

	// The whole plan is traced before any of it runs. A reader then sees one
	// generation's decision as one block, in channel order, rather than
	// interleaved with the restarts it caused.
	for _, step := range plan {
		h.emit(step)
	}

	// Stops go first so that a generation which removes one channel and adds
	// another does not have to be at capacity twice.
	for _, step := range plan {
		if step.Action == ReconcileStop {
			h.stopChannel(ctx, step.Channel)
		}
	}
	// Updates run before the rebuilds, so a generation that updates one channel
	// and restarts another does not leave the update waiting behind a drain it
	// has nothing to do with.
	for _, step := range plan {
		if step.Action == ReconcileUpdate {
			h.updateChannel(step.Channel, next.Channels[step.Channel])
		}
	}
	for _, step := range plan {
		switch step.Action {
		case ReconcileStart, ReconcileRestart, ReconcileReject:
			// Whatever was there is drained and forgotten first — a rejected
			// record, a failed one, or a channel whose ChannelConfig changed —
			// and then the new generation's channel is admitted from scratch.
			// Stopping first is not optional for a reject: a channel the node no
			// longer admits must not keep running behind its own rejection.
			h.stopChannel(ctx, step.Channel)
			h.startChannel(lifetime, step.Channel, next.Channels[step.Channel])
		case ReconcileUnchanged, ReconcileStop, ReconcileUpdate:
			// Nothing to do here: unchanged is the point, and stops and updates
			// already ran.
		}
	}
	return plan
}

// plan diffs what is running against what the new generation asks for. It
// decides; it does not act — which is what makes the decision testable on its
// own and the trace a faithful record of it.
//
// Removals are decided before additions, in both this function and the execution
// that follows it, because capacity is the one thing the two could disagree
// about: a generation that drops one channel and adds another on a full node
// must not be told the new one does not fit.
func (h *Hub) plan(next *config.Config) []ReconcileStep {
	h.mu.RLock()
	admission := AdmissionFrom(next.Node)
	states := make(map[api.ChannelID]State, len(h.channels))
	for id, channel := range h.channels {
		states[id] = channel.State()
	}
	running := h.admittedLocked()
	h.mu.RUnlock()

	steps := make([]ReconcileStep, 0, len(states)+len(next.Channels))

	for _, id := range sortedIDs(states) {
		if _, wanted := next.Channels[id]; wanted {
			continue
		}
		steps = append(steps, ReconcileStep{
			Channel: id, Action: ReconcileStop, From: states[id].ConfigHash,
		})
		if states[id].Lifecycle != LifecycleRejected {
			running--
		}
	}

	for _, id := range next.ChannelIDs() {
		chCfg := next.Channels[id]
		state, known := states[id]
		hash := chCfg.Hash()

		// A channel occupies capacity unless it was refused. Its own slot is
		// released before the gate is asked, so a channel being restarted is
		// never refused for the capacity it is about to give back.
		occupies := known && state.Lifecycle != LifecycleRejected
		occupied := running
		if occupies {
			occupied--
		}

		// Admission runs even for a channel whose ChannelConfig did not change,
		// because the node's own facts may have: a role change to view, or a
		// lowered maxChannels, has to converge the running set rather than leave
		// channels running behind a configuration that no longer admits them.
		if err := admission.Admit(occupied); err != nil {
			var rejection *Rejection
			if !errors.As(err, &rejection) {
				rejection = &Rejection{Reason: "rejected", Detail: err.Error()}
			}
			steps = append(steps, ReconcileStep{
				Channel: id, Action: ReconcileReject, From: state.ConfigHash,
				To: hash, Reason: rejection.Reason,
			})
			if occupies {
				running--
			}
			continue
		}

		switch {
		case known && state.ConfigHash == hash && !isTerminal(state.Lifecycle):
			// The isolation claim, as one branch: same hash, still live,
			// untouched and unnotified.
			steps = append(steps, ReconcileStep{Channel: id, Action: ReconcileUnchanged, To: hash})
		case !occupies:
			// New, or refused last time and admitted now.
			steps = append(steps, ReconcileStep{Channel: id, Action: ReconcileStart, To: hash})
			running++
		case state.RestartHash == chCfg.RestartHash() && !isTerminal(state.Lifecycle):
			// The hash moved but only in fields the channel re-reads live
			// (config.LiveFields), and the channel is healthy — so the edit is
			// already in effect and tearing the pipeline down would cost a
			// visible restart to deliver a change that has already happened.
			//
			// The terminal check is not redundant with the branch above it: a
			// failed channel whose only edit was a window change still has to
			// be rebuilt, because a reapply is how an operator recovers one and
			// an update would leave it failed with a fresh hash.
			steps = append(steps, ReconcileStep{
				Channel: id, Action: ReconcileUpdate, From: state.ConfigHash, To: hash,
			})
		default:
			// A changed ChannelConfig the pipeline captured, or a terminal
			// channel a reapply is entitled to try again.
			steps = append(steps, ReconcileStep{
				Channel: id, Action: ReconcileRestart, From: state.ConfigHash, To: hash,
			})
		}
	}

	slices.SortFunc(steps, func(a, b ReconcileStep) int { return cmp.Compare(a.Channel, b.Channel) })
	return steps
}

// sortedIDs lists the channels the hub knows about, in channel order.
func sortedIDs(states map[api.ChannelID]State) []api.ChannelID {
	ids := make([]api.ChannelID, 0, len(states))
	for id := range states {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// updateChannel hands a running channel its new configuration in place. It
// takes no context and cannot fail: there is nothing to drain, because the only
// fields that reach here are ones the channel resolves from the live snapshot
// anyway (config.LiveFields), so this call moves a record and not a pipeline.
//
// A channel that has gone away between the plan and the execution is a no-op
// rather than an error. The plan is a decision about a state that may have moved
// on — the same reading stopChannel already gives an absent channel — and the
// alternative is a reapply that fails because a channel it was going to leave
// alone stopped on its own.
func (h *Hub) updateChannel(id api.ChannelID, cfg config.ChannelConfig) {
	h.mu.RLock()
	channel, running := h.channels[id]
	h.mu.RUnlock()

	if !running {
		return
	}
	channel.Update(cfg)
}

// stopChannel drains a channel and forgets it. The rebuild that follows a
// restart constructs a new one, so a restarted channel's attempt count starts at
// zero — which is what makes a SIGHUP the operator act that recovers a channel
// the storm limit gave up on.
//
// It stops at once rather than at the next position boundary, and that is the
// one place the two stops differ (Channel.StopAtOnce says why). A reapply has
// nobody to finish the position for, and these stops run one after another
// inside the node's single drain budget — so a boundary wait here would cost a
// segment duration per edited channel and then spend the rest of the budget
// failing the ones behind it.
func (h *Hub) stopChannel(ctx context.Context, id api.ChannelID) {
	h.mu.RLock()
	channel, known := h.channels[id]
	h.mu.RUnlock()
	if !known {
		return
	}

	if err := channel.StopAtOnce(ctx); err != nil {
		h.logger.Warn("channel did not finish draining", "channel", id, "error", err)
	}
	h.remove(id)
}

// emit sends one plan line to the trace, stamped on the hub's clock so a
// reconcile trace and a lifecycle trace interleave in the order they happened.
//
// It goes to the trace and not also to the logger: the trace is what a log line
// and a golden fixture are both made from, and a second rendering here would be
// a second mechanism that can disagree with the first — and, in a log an
// operator is reading, the same decision printed twice.
func (h *Hub) emit(step ReconcileStep) {
	if h.trace == nil {
		return
	}
	h.trace(TraceEvent{
		At:      h.clk.Now(),
		Channel: step.Channel,
		Kind:    TraceReconcile,
		Detail:  step.Detail(),
	})
}
