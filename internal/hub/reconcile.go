package hub

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/pkg/api"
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
	// running pipeline captured (an hls-pull channel's anchorSource,
	// segmentDuration, window or pulled input is a ReconcileReject instead, see
	// config.LiveFields), or one in a terminal lifecycle that a reapply
	// is entitled to try again — which is how an operator recovers a failed
	// channel.
	ReconcileRestart ReconcileAction = "restart"

	// ReconcileUpdate is a channel whose ChannelConfig changed only in fields it
	// re-reads from the live snapshot (config.LiveFields), and which is not
	// awaiting a first read. The goroutine is not touched: the edit is already in
	// effect, because each consumer of those fields resolves them per use
	// (config.LiveFields and RestartHash say which, and why). On a channel with
	// an hls-pull input a window edit is a ReconcileReject, not an update: see
	// config.LiveFields.
	// The only thing left to do is record the new hash so /api/streams stops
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

	// Unfinished is set on a step whose stop the reapply's deadline cut: the
	// channel's old pipeline was cancelled and had not ended when Reconcile
	// returned, so the hub keeps it as a leftover and waits for it (dev-771). A
	// restart's replacement and a start's channel run beside it all the same.
	// It is false in the trace, which is written before anything runs.
	Unfinished bool
}

// UnfinishedStop is what a step whose Unfinished is set says, in the answer to a
// transaction, its audit line and the reload's "channels reconciled" line.
const UnfinishedStop = "did not finish stopping"

// Detail renders the step as the one line that reaches the trace, the log, and
// the golden fixture.
func (s ReconcileStep) Detail() string {
	if s.Unfinished {
		s.Unfinished = false
		return s.Detail() + ", " + UnfinishedStop
	}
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
// would stop before the process exits (dev-573).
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
	// gone before its replacement is installed (dev-452).
	//
	// Whatever was there goes for a start, a restart and a reject alike: a
	// rejected record, a failed one, or a channel whose ChannelConfig changed.
	// Stopping first is not optional for a reject: a channel the node no longer
	// admits must not keep running behind its own rejection.
	var draining []int
	for i, step := range plan {
		switch step.Action {
		case ReconcileStop, ReconcileStart, ReconcileRestart, ReconcileReject:
			draining = append(draining, i)
		case ReconcileUnchanged, ReconcileUpdate:
		}
	}
	h.stopChannels(ctx, plan, draining)
	for _, step := range plan {
		// A restart and a start build a pipeline that opens its own
		// Configuration (monitor.Health.Open); a stop and a reject build none,
		// so what is held under the id goes with the pipeline (dev-572). An
		// unfinished stop's pipeline has not gone yet, so its leftover forgets
		// it when it ends (awaitLeftover, dev-771).
		if h.forget != nil && !step.Unfinished && (step.Action == ReconcileStop || step.Action == ReconcileReject) {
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
			var wait func()
			if step.Unfinished && step.Action == ReconcileRestart {
				wait = h.leftoverEndOrBound(step.Channel, next.Listeners.DrainTimeout.Duration())
			}
			h.installChannel(lifetime, step.Channel, next.Channels[step.Channel], refusals[step.Channel], wait)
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
		// Before the digest and the weight: an unresolved channel has neither
		// yet, and one taken here would panic the whole reconcile (dev-1248).
		if rejection := awaitingFirstRead(chCfg); rejection != nil {
			steps = append(steps, ReconcileStep{
				Channel: id, Action: ReconcileReject, From: state.ConfigHash, Reason: rejection.Reason,
			})
			refusals[id] = rejection
			continue
		}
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
			// (config.LiveFields), the channel is healthy and is not awaiting a
			// first read (the reject case above this one) — so the edit is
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

// stopChannel drains a channel and takes it out of the set. The rebuild that follows a
// restart constructs a new one, so a restarted channel's attempt count starts at
// zero — which is what makes a SIGHUP the operator act that recovers a channel
// the storm limit gave up on.
//
// It stops at once rather than at the next position boundary, and that is the
// one place the two stops differ (Channel.StopAtOnce says why). A reapply has
// nobody to finish the position for, and a rebuilt channel's replacement is
// waiting behind the stop.
//
// A stop the deadline cuts reports true. The channel leaves the set all the
// same, so its replacement can be installed and settle can run, but not the
// hub's books: it goes on the leftover list in the same critical section, so
// Stop sees it in one place or the other, and awaitLeftover takes it off when
// its pipeline ends (dev-771). forget is whether the step is one that forgets the
// channel, which then waits for that end too.
func (h *Hub) stopChannel(ctx context.Context, id api.ChannelID, forget bool) (unfinished bool) {
	h.mu.Lock()
	channel, known := h.channels[id]
	if known {
		channel.reapplied = true
	}
	h.mu.Unlock()
	if !known {
		return false
	}

	err := channel.StopAtOnce(ctx)
	if err == nil {
		h.remove(id)
		return false
	}
	h.logger.Warn("channel did not finish draining", "channel", id, "error", err)
	h.mu.Lock()
	h.removeLocked(id)
	h.leftovers[channel] = struct{}{}
	h.mu.Unlock()
	go h.awaitLeftover(channel, forget)
	return true
}

// awaitLeftover takes a channel off the leftover list once its pipeline ends,
// and forgets it then if its step was a stop or a reject. A later reapply that
// started a pipeline under the same id is left alone: that pipeline opened its
// own Configuration, and forgetting the id would drop the new channel's series.
// So is another leftover under the same id, which forgets it when it ends.
// It releases the id when the set's channel under it failed or stopped while
// this one was still running (releaseLocked, dev-785).
//
// The look and the Forget are one critical section. This runs outside the
// control plane's lock, so a reapply that re-installs the id could otherwise
// put and start its channel between the two, and Forget would erase the new
// channel's health, preview cell and store namespaces (dev-771). Calling Forget
// under h.mu is safe: each of its targets takes only its own lock and calls
// nothing in this package (cmd/open-origin's hub.Options.Forget).
func (h *Hub) awaitLeftover(channel *Channel, forget bool) {
	<-channel.ended()
	if h.betweenLeftoverEndAndForget != nil {
		h.betweenLeftoverEndAndForget()
	}
	h.mu.Lock()
	delete(h.leftovers, channel)
	if forget && h.forget != nil && !h.heldLocked(channel.id) {
		h.forget(channel.id)
	}
	h.releaseLocked(channel.id)
	h.mu.Unlock()
	h.logger.Info("channel finished stopping after its reapply had moved on", "channel", channel.id)
}

// leftoverEndOrBound returns what a restart's replacement waits on when the
// reapply's deadline cut the stop before it (dev-971): the end of the leftover
// under id (each, if a reapply cut more than one), or bound on the hub's clock, whichever comes first. A replacement
// that opened beside a still-running predecessor read the timeline before the
// predecessor's IntervalClosed row landed — every standalone writer holds term
// 0, so nothing fences that row — and started its Period before positions the
// predecessor had listed (dev-611, dev-724). bound is one more drain deadline, so a
// leftover stuck in a write cannot keep the channel off air: at the bound the
// replacement starts as it did before. The ticker is made here, before the
// reapply returns, so a scripted clock's advance after it is not missed.
func (h *Hub) leftoverEndOrBound(id api.ChannelID, bound time.Duration) func() {
	var ended []<-chan struct{}
	h.mu.RLock()
	for leftover := range h.leftovers {
		if leftover.id == id {
			ended = append(ended, leftover.ended())
		}
	}
	h.mu.RUnlock()
	if len(ended) == 0 || bound <= 0 {
		return nil
	}
	ticker := h.clk.NewTicker(bound)
	return func() {
		defer ticker.Stop()
		for _, done := range ended {
			select {
			case <-done:
			case <-ticker.Ticks():
				return
			}
		}
	}
}

// heldLocked reports whether something under id still owns what Forget would
// drop: a channel in the set with a pipeline, or another leftover.
func (h *Hub) heldLocked(id api.ChannelID) bool {
	if current, ok := h.channels[id]; ok && current.stages != nil {
		return true
	}
	for leftover := range h.leftovers {
		if leftover.id == id {
			return true
		}
	}
	return false
}

// channelEnded is each channel's onEnd: its pipeline has ended in a failed or
// stopped lifecycle. A channel no reapply stopped is one that stays configured
// with nothing running, and the store releases what it holds one window later
// (Options.Release, dev-785).
//
// The look and the mark are one critical section under h.mu, as awaitLeftover's
// are. A channel a reapply stopped is left alone: every channel that leaves the
// set leaves through stopChannel, which sets reapplied first, so this also
// covers a leftover, whose end can land after its replacement opened its write
// session; a mark then would have SweepRemoved seal a live writer's open pack
// (dev-586).
func (h *Hub) channelEnded(c *Channel) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c.reapplied {
		return
	}
	c.pipelineEnded = true
	h.releaseLocked(c.id)
}

// releaseLocked releases id when the set's channel under it has ended on its
// own and no leftover under it is still running. awaitLeftover calls it too:
// a channel that failed while an older pipeline under its id was still stuck
// in a write is released once that one ends.
//
// A closed hub releases nothing. Its channels end because the node is
// draining, and the process exits long before a window passes, so a release
// buys nothing; it would cost the drain its own seal, because the removed-
// channel sweeper seals a marked channel's open packs on its next tick, ahead
// of the drain's CommitOpenPacks and inside a channels-phase overrun that is
// meant to leave them footerless (dev-785).
func (h *Hub) releaseLocked(id api.ChannelID) {
	if h.release == nil || h.closed {
		return
	}
	if current, ok := h.channels[id]; !ok || !current.pipelineEnded {
		return
	}
	for leftover := range h.leftovers {
		if leftover.id == id {
			return
		}
	}
	h.release(id)
}

// stopChannels drains every channel the plan's steps at indices name at once,
// under the one ctx, and returns when each has stopped or run out of time,
// marking the steps whose stop ran out. They stop in parallel for the reason
// Hub.Stop does: the drain deadline is the reapply's and not each channel's, so
// channels drained one after another would give the first the whole deadline
// and each later one only what the others left (dev-493).
func (h *Hub) stopChannels(ctx context.Context, plan []ReconcileStep, indices []int) {
	var wg sync.WaitGroup
	for _, i := range indices {
		step := &plan[i]
		forget := step.Action == ReconcileStop || step.Action == ReconcileReject
		wg.Go(func() { step.Unfinished = h.stopChannel(ctx, step.Channel, forget) })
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
