package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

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
//
// On a hub Stop has closed it does nothing and returns no plan. Every channel is
// stopped by then, and stopped is terminal, so a plan would restart the whole
// set for an unchanged document — channels the drain has passed, that nothing
// would stop before the process exits (#573).
func (h *Hub) Reconcile(ctx context.Context, next *config.Config) []ReconcileStep {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		h.logger.Warn("configuration not reconciled: the node has stopped its channels for the drain")
		return nil
	}
	h.cfg = next
	lifetime := h.lifetime
	h.mu.Unlock()

	plan, refusals := h.plan(next)

	// The whole plan is traced before any of it runs. A reader then sees one
	// generation's decision as one block, in channel order, rather than
	// interleaved with the restarts it caused.
	//
	// Emitting first is only honest because nothing below re-decides: every
	// branch of the execution carries out the step it was handed, and a refusal
	// is installed with the very *Rejection plan computed. The trace an operator
	// reads is therefore the node's own outcome and not a forecast of it.
	for _, step := range plan {
		h.emit(step)
	}

	// Updates run first, so a generation that updates one channel and restarts
	// another does not leave the update waiting behind a drain it has nothing
	// to do with. An update moves a record and not a pipeline, so it owes the
	// stops below nothing.
	for _, step := range plan {
		if step.Action == ReconcileUpdate {
			h.updateChannel(step.Channel, next.Channels[step.Channel])
		}
	}
	// Every channel this generation removes or rebuilds is drained and
	// forgotten before any channel is built, and that keeps two orders at once.
	// A generation which removes one channel and adds another does not hold both
	// channels' pipelines, so the node's actual occupancy stays within what the
	// document asked for while the reapply runs. And a rebuilt channel's old
	// pipeline — the same id, the same routes, the same door registrations — is
	// gone before its replacement is installed (#452).
	//
	// Whatever was there goes for a start, a restart and a reject alike: a
	// rejected record, a failed one, or a channel whose ChannelConfig changed.
	// Stopping first is not optional for a reject: a channel the node no longer
	// admits must not keep running behind its own rejection.
	var draining []api.ChannelID
	for _, step := range plan {
		switch step.Action {
		case ReconcileStop, ReconcileStart, ReconcileRestart, ReconcileReject:
			draining = append(draining, step.Channel)
		case ReconcileUnchanged, ReconcileUpdate:
		}
	}
	h.stopChannels(ctx, draining)
	for _, step := range plan {
		// A restart and a start build a pipeline that opens its own
		// Configuration (monitor.Health.Open); a stop and a reject build none,
		// so what is held under the id goes with the pipeline (#572).
		if h.forget != nil && (step.Action == ReconcileStop || step.Action == ReconcileReject) {
			h.forget(step.Channel)
		}
	}
	for _, step := range plan {
		switch step.Action {
		case ReconcileStart, ReconcileRestart, ReconcileReject:
			// installChannel and not startChannel: the decision has been made,
			// and refusals[step.Channel] is it — nil for a start and a restart,
			// and for a reject the *Rejection plan produced, reason and numbers
			// and all. Re-running the gate here is what made the trace say one
			// thing and the node do another, because the gate reads the node's
			// live occupancy and the plan reads the document.
			h.installChannel(lifetime, step.Channel, next.Channels[step.Channel], refusals[step.Channel])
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
// It returns the steps and, beside them, the refusal behind each ReconcileReject
// step. The step carries the reason token an operator reads; the *Rejection
// carries the sentence and the {weight, used, budget} arithmetic that go into
// the rejected channel's record, and Reconcile installs that same value rather
// than deriving a second one.
//
// The occupancy it weighs against is accumulated forward from an empty node over
// next.ChannelIDs(), never from what the node happens to be running, so the plan
// is a function of the document and the channel order and of nothing else. Two
// things follow, and both are the point:
//
//   - Reapplying a document decides the same thing every time. An occupancy that
//     started from the running set did not: a refusal released that channel's
//     weight as the walk passed it, so the next reapply of the very same
//     document started lower and re-admitted a channel it had just taken off
//     air — a channel back on air for an edit nobody made.
//   - A SIGHUP and a restart of the process on the same document admit the same
//     channels. Start walks the same order through the same gate, each channel
//     weighed against what the ones before it took, which is exactly this sum.
//
// So an over-full node sheds from the back: the channels first in channel order
// are the ones it keeps, whichever of them happened to be running. That is the
// rule examples/capacity-limited.cue already states for a cold start.
//
// Removals need no arithmetic here for the same reason: a channel the new
// generation dropped is not in next.ChannelIDs(), so it never enters the sum.
//
// And this sum is now the only admission a reapply performs. Reconcile carries
// out what is decided here and asks the gate nothing, so the plan an operator
// reads in the trace and the channel set the node ends up with are the same
// decision rather than two.
func (h *Hub) plan(next *config.Config) ([]ReconcileStep, map[api.ChannelID]*Rejection) {
	h.mu.RLock()
	admission := AdmissionFrom(next.Node)
	states := make(map[api.ChannelID]State, len(h.channels))
	for id, channel := range h.channels {
		states[id] = channel.State()
	}
	h.mu.RUnlock()

	steps := make([]ReconcileStep, 0, len(states)+len(next.Channels))
	refusals := make(map[api.ChannelID]*Rejection)

	for _, id := range sortedIDs(states) {
		if _, wanted := next.Channels[id]; wanted {
			continue
		}
		steps = append(steps, ReconcileStep{
			Channel: id, Action: ReconcileStop, From: states[id].ConfigHash,
		})
	}

	var running, used int
	for _, id := range next.ChannelIDs() {
		chCfg := next.Channels[id]
		state, known := states[id]
		hash := chCfg.Hash()

		// Every channel is weighed at what its incoming generation costs, and
		// against what the channels before it in this walk took. A channel being
		// restarted is therefore never asked to afford itself twice — its old
		// weight is not in the sum to begin with — which is what the release
		// arithmetic here used to be for.
		weight := Weigh(chCfg)

		// Admission runs even for a channel whose ChannelConfig did not change,
		// because the node's own facts may have: a role change to view, or a
		// lowered maxChannels or maxUnits, has to converge the running set
		// rather than leave channels running behind a configuration that no
		// longer admits them.
		if err := admission.Admit(running, used, weight); err != nil {
			var rejection *Rejection
			if !errors.As(err, &rejection) {
				rejection = &Rejection{Reason: "rejected", Detail: err.Error()}
			}
			steps = append(steps, ReconcileStep{
				Channel: id, Action: ReconcileReject, From: state.ConfigHash,
				To: hash, Reason: rejection.Reason,
			})
			// Kept beside the step rather than in it, so that ReconcileStep stays
			// a comparable value two reapplies of one document can be checked
			// equal, and so that the record Reconcile installs is this rejection
			// and not a second one derived from somewhere else.
			refusals[id] = rejection
			// A refusal adds nothing, so the sum holds the admitted set and only
			// that: a light channel behind a refused heavy one is still weighed
			// against what actually fits, and is admitted if it does.
			continue
		}

		// Admitted, so the node's occupancy moves before the next channel is
		// weighed against it.
		running++
		used += weight

		switch {
		case known && state.ConfigHash == hash && !isTerminal(state.Lifecycle):
			// The isolation claim, as one branch: same hash, still live,
			// untouched and unnotified.
			steps = append(steps, ReconcileStep{Channel: id, Action: ReconcileUnchanged, To: hash})
		case !known || state.Lifecycle == LifecycleRejected:
			// New, or refused last time and admitted now.
			steps = append(steps, ReconcileStep{Channel: id, Action: ReconcileStart, To: hash})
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
	return steps, refusals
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
// nobody to finish the position for, and a rebuilt channel's replacement is
// waiting behind the stop.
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

// stopChannels drains every channel it is handed at once, under the one ctx,
// and returns when each has stopped or run out of time. They stop in parallel
// for the reason Hub.Stop does: the drain deadline is the reapply's and not each
// channel's, so channels drained one after another would give the first the
// whole deadline and each later one only what the others left (#493).
func (h *Hub) stopChannels(ctx context.Context, ids []api.ChannelID) {
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { h.stopChannel(ctx, id) })
	}
	wg.Wait()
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
		Kind:    traceReconcile,
		Detail:  step.Detail(),
	})
}
