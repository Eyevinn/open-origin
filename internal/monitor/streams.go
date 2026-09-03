package monitor

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// ChannelStates is the read-only view of the running channel set that
// /api/streams, /readyz and the per-channel collectors are built on.
//
// It is an interface rather than *hub.Hub so that this package can only read:
// there is no mutating control endpoint at M0, and the type system is a cheaper
// way to keep it that way than a review habit. It is also what lets the response
// goldens be written against scripted channel states rather than against a
// running pipeline.
type ChannelStates interface {
	// Snapshot returns one consistent picture of every channel, in a stable
	// order.
	Snapshot() []hub.State
}

// streamsResponse is GET /api/streams: node facts, then per-channel state.
//
// The node block is what makes an accepted-but-inert HA profile visible to
// monitoring without walking the channel list, and what lets a load balancer
// steering off this endpoint (MON-14) tell two nodes' generations apart.
type streamsResponse struct {
	Node     nodeFacts      `json:"node"`
	Channels []channelState `json:"channels"`
}

type nodeFacts struct {
	Role       string `json:"role"`
	HAProfile  string `json:"ha_profile"`
	Generation uint64 `json:"generation"`
}

type channelState struct {
	ID        string `json:"id"`
	Lifecycle string `json:"lifecycle"`

	// State is the content axis beside the supervision one (MON-11): what the
	// channel is producing, as against whether its stages are wired. The two
	// disagree in exactly the case MON-14 exists for — a channel generating
	// slate for a dead input is lifecycle running and state FILLER — and a
	// surface that carried only the first is the surface that reported a node
	// with five dead inputs as healthy.
	//
	// STOPPED for a channel no stage has reported on: rejected, or admitted and
	// not yet started.
	State string `json:"state"`

	// Healthy is this channel's own readiness verdict, under the same policy
	// /readyz answers the node's question with — so an LB steering per channel
	// and one steering per node cannot disagree about what ready means. Under
	// node and strict it is "live and inside the freshness bound"; under
	// freshness it is the bound alone.
	//
	// It is not what /readyz answers. The node's answer quantifies this one over
	// the admitted channels — any for node, every for strict and freshness — so
	// a false here is a channel to steer away from and not necessarily a node to
	// drain, and a rejected channel is false here while holding nothing down.
	Healthy bool `json:"healthy"`

	// Reason is present only for the lifecycles that have one — the admission
	// reason for rejected, the cause for failed.
	Reason string `json:"reason,omitempty"`

	Restarts int `json:"restarts"`

	// FreshnessSeconds is how long ago each track last completed a segment
	// (MON-11's primary liveness SLI), which is the evidence behind Healthy
	// rather than a restatement of it: it is what tells an operator whether a
	// channel is one late segment from unhealthy or has been off the grid for a
	// minute. A track absent here has never completed a segment — a different
	// fact from a freshness of zero, kept different for the reason the series
	// keeps it different.
	FreshnessSeconds map[string]float64 `json:"freshness_seconds,omitempty"`

	// HeartbeatAgeMS is absent until the channel's source has reported once,
	// which is a different thing from an age of zero.
	HeartbeatAgeMS *int64 `json:"heartbeat_age_ms,omitempty"`

	// Service is what the multiplex publishes about the service this channel's
	// stream carries (DEMUX-6, MON-5). It is absent — not present and empty —
	// until an SDT has been read, which is the same distinction HeartbeatAgeMS
	// above makes: never observed and observed as nothing are different facts,
	// and only one of them is an operator's problem.
	Service *serviceBlock `json:"service,omitempty"`

	// Programme is the EIT present/following readout, absent until an EIT has
	// been read, for the same reason.
	Programme *programmeBlock `json:"programme,omitempty"`

	ConfigHash string `json:"config_hash"`
	Since      string `json:"since"`
}

// serviceBlock is the SDT readout: who this stream says it is, when it last said
// so, and whether that was long enough ago to stop believing.
type serviceBlock struct {
	// ServiceID is the DVB service_id, which is the PAT's program_number for the
	// same service. It is what makes the names checkable against the program the
	// channel was configured on rather than merely informative.
	ServiceID uint16 `json:"service_id"`

	// Name and Provider are absent when the multiplex published a service with
	// no service descriptor, which is legal and does happen. They are bounded,
	// control-free text (monitor.sanitise) and never a metric label (MON-12).
	Name     string `json:"name,omitempty"`
	Provider string `json:"provider,omitempty"`

	// ObservedAt is when the multiplex last said this, not when the response was
	// written. The two are the whole of what Stale is computed from, and an
	// operator reading a stale block needs the first one to know how stale.
	ObservedAt string `json:"observed_at"`

	// Stale says the multiplex has not repeated this in serviceStaleAfter. The
	// block is still served, because a name that was true a minute ago is more
	// use than no name at all — but it is served with the flag, so a stream that
	// stopped carrying an SDT cannot leave its name standing as current.
	Stale bool `json:"stale"`
}

// programmeBlock is the EIT present/following readout.
//
// Both entries are omitted individually, which is what lets this block say the
// one thing a schedule readout must be able to say: an EIT arrived, and nothing
// it announced is on air now. A block with an ObservedAt and no Now is that
// sentence; a channel that has never carried an EIT has no block at all.
type programmeBlock struct {
	Now  *programmeEntry `json:"now,omitempty"`
	Next *programmeEntry `json:"next,omitempty"`

	ObservedAt string `json:"observed_at"`
	Stale      bool   `json:"stale"`
}

// programmeEntry is one event. Start and DurationMS are absent when the
// multiplex did not state them — an event whose name is good and whose clock is
// nonsense is still the answer to "what is on" (psi.Event), and a zero duration
// rendered as a duration would be a programme of no length.
type programmeEntry struct {
	Title      string `json:"title,omitempty"`
	Start      string `json:"start,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// serviceStaleAfter is how long a service or programme readout stands before it
// is served with a stale flag.
//
// It is a stated bound rather than a knob, for the reason the demux limits are
// (internal/channel/stages.go): a bound an operator can raise is a bound an
// operator can turn off, and this one exists to stop a dead stream's name
// standing on a screen as current. The value is derived rather than picked. ETSI
// TR 101 211 puts the maximum repetition interval of an SDT actual and an EIT
// present/following actual at two seconds, so thirty is fifteen consecutive
// repetitions missed — far past any jitter or single lost datagram, and well
// inside the time an operator would take to notice the stream had changed under
// them.
const serviceStaleAfter = 30 * time.Second

func (h *controlHandler) getStreams(w http.ResponseWriter, _ *http.Request) {
	cfg, generation := h.store.Current()
	states := h.channels.Snapshot()
	content := h.health.Content()

	response := streamsResponse{
		Node: nodeFacts{
			Role:       cfg.Node.Role,
			HAProfile:  cfg.Node.HAProfile(),
			Generation: generation,
		},
		Channels: make([]channelState, 0, len(states)),
	}
	for _, state := range states {
		response.Channels = append(response.Channels,
			renderChannel(state, contentOf(content, state.ID), cfg.Readiness))
	}

	h.writeJSON(w, http.StatusOK, response)
}

func renderChannel(state hub.State, content ContentHealth, policy config.ReadinessConfig) channelState {
	rendered := channelState{
		ID:         string(state.ID),
		Lifecycle:  string(state.Lifecycle),
		State:      string(content.State),
		Healthy:    healthy(content, policy),
		Reason:     state.Reason,
		Restarts:   state.Restarts,
		ConfigHash: state.ConfigHash,
		Since:      state.Since.UTC().Format(time.RFC3339),
	}
	if len(content.Freshness) > 0 {
		rendered.FreshnessSeconds = make(map[string]float64, len(content.Freshness))
		for track, age := range content.Freshness {
			rendered.FreshnessSeconds[string(track)] = age.Seconds()
		}
	}
	if state.Beating() {
		age := state.HeartbeatAge.Milliseconds()
		rendered.HeartbeatAgeMS = &age
	}
	rendered.Service = renderService(content)
	rendered.Programme = renderProgramme(content)
	return rendered
}

// renderService is the SDT readout, or nil for a stream that has never carried
// one.
func renderService(content ContentHealth) *serviceBlock {
	if content.Service == nil {
		return nil
	}
	return &serviceBlock{
		ServiceID:  content.Service.ID,
		Name:       content.Service.Name,
		Provider:   content.Service.Provider,
		ObservedAt: content.Service.At.UTC().Format(time.RFC3339),
		Stale:      goneStale(content.Service.At, content.At),
	}
}

// renderProgramme is the EIT present/following readout, rolled over onto the
// snapshot's instant.
func renderProgramme(content ContentHealth) *programmeBlock {
	if content.Present == nil && content.Following == nil {
		return nil
	}
	now, next := rollOver(content.Present, content.Following, content.At)
	observed := lastSpoken(content.Present, content.Following)

	return &programmeBlock{
		Now:        renderEvent(now),
		Next:       renderEvent(next),
		ObservedAt: observed.UTC().Format(time.RFC3339),
		Stale:      goneStale(observed, content.At),
	}
}

// rollOver is the rule that keeps a readout from claiming a finished programme
// is on air.
//
// An EIT present/following table is a statement about the moment it was sent,
// and a stream that stops repeating it — or repeats it unchanged through a
// junction — leaves a "now" that has ended behind. Serving it anyway is the
// failure this exists to prevent: an operator reading "now: Nyheterna" twenty
// minutes after Nyheterna finished has been told something false by a surface
// that had everything it needed to know better.
//
// So a finished present event is retired, and the following one takes its place
// if its own window has opened. What is deliberately not done is to invent a
// window: an event the multiplex gave no start for cannot be shown to have begun
// and is never promoted, and one it gave no duration for never ends. Both are
// the "did not state" that psi.Event is careful to keep distinct from zero.
func rollOver(
	present, following *ProgrammeReading, at time.Time,
) (now, next *ProgrammeReading) {
	now, next = present, following

	if next != nil && next.Ended(at) {
		next = nil
	}
	if now != nil && !now.Ended(at) {
		return now, next
	}

	now = nil
	if next != nil && next.Started(at) {
		now, next = next, nil
	}
	return now, next
}

// renderEvent is one entry, or nil when there is nothing to say. A reading with
// neither a title nor a start is a slot the multiplex emptied: the withdrawal is
// carried as the block's instant moving, not as an entry with nothing in it.
func renderEvent(p *ProgrammeReading) *programmeEntry {
	if p == nil || (p.Title == "" && p.Start.IsZero()) {
		return nil
	}
	entry := &programmeEntry{Title: p.Title, DurationMS: p.Duration.Milliseconds()}
	if !p.Start.IsZero() {
		entry.Start = p.Start.UTC().Format(time.RFC3339)
	}
	return entry
}

// lastSpoken is the later of two observation instants — when the multiplex last
// said anything about this service's schedule.
func lastSpoken(present, following *ProgrammeReading) time.Time {
	var latest time.Time
	for _, reading := range []*ProgrammeReading{present, following} {
		if reading != nil && reading.At.After(latest) {
			latest = reading.At
		}
	}
	return latest
}

// goneStale reports whether an observation has gone unrefreshed past the bound,
// measured against the instant the snapshot was taken and never against a clock
// read while the response is being written. Two renderings of one snapshot have
// to agree, and a response whose channels were judged at different instants
// would be a response an operator could not reason about.
func goneStale(observed, at time.Time) bool { return at.Sub(observed) > serviceStaleAfter }

// contentOf is one channel's content reading, ChannelStopped for a channel no
// stage has ever reported on. Stopped rather than an empty string because it is
// the true answer and the one already in the vocabulary: a rejected channel and
// an admitted one whose stages have not been built are both not running, which
// is what the supervisor's word for it means (see ChannelStopped).
func contentOf(content map[api.ChannelID]ContentHealth, id api.ChannelID) ContentHealth {
	reading, known := content[id]
	if !known {
		reading.State = ChannelStopped
	}
	return reading
}

// notReady reports what is holding readiness down, or an empty string when this
// node should receive traffic (MON-14).
//
// It reads the content axis and not the supervision one. A channel generating
// slate for a dead input is lifecycle running, so a node with five dead inputs
// serving five slates used to report itself ready — and a rolling deploy would
// then drain the one node that still had live content. The first half of M2 made
// that more likely rather than less: filler is what keeps the surface green.
//
// The lifecycle is still read for one thing: only admitted channels are judged. A
// channel rejected for shard ownership — normal under HA — or for capacity — an
// operator sizing error — is not this node's to run, so holding readiness down
// for it would take a healthy node out of rotation over a configuration line
// meant for its neighbour. It shows up as a rejected entry with a reason in
// /api/streams instead. Nothing else about the lifecycle is consulted, because
// nothing else needs to be: a channel that is not running cannot be live, and its
// freshness climbs on its own.
//
// Zero admitted channels is not ready. That reverses M0's answer, which was that
// a node with nothing to run has nothing that could fail to run — true, and the
// wrong question. Readiness is whether to send this node traffic, and there is no
// traffic a node with no channels can serve; a freshly started node stays out of
// rotation until its first channel is actually on the grid, which is the same
// answer it gives while that channel is still coming up.
func notReady(
	policy config.ReadinessConfig, states []hub.State, content map[api.ChannelID]ContentHealth,
) string {
	admitted := 0
	var holding []string
	for _, state := range states {
		if state.Lifecycle == hub.LifecycleRejected {
			continue
		}
		admitted++

		reading := contentOf(content, state.ID)
		if healthy(reading, policy) {
			// One is the whole of what the node policy asks for, so the walk
			// stops at the first: A-1's argument is that a node serving four of
			// five channels is a node worth sending traffic to.
			if policy.Policy == config.ReadinessPolicyNode {
				return ""
			}
			continue
		}
		holding = append(holding, because(state.ID, reading, policy))
	}

	named := "policy " + strconv.Quote(policy.Policy) + ": "
	switch {
	case admitted == 0:
		return named + "this node has no admitted channel, and nothing to serve is not readiness"
	case len(holding) == 0:
		// Reachable only under strict and freshness; the node policy has
		// already returned above.
		return ""
	case policy.Policy == config.ReadinessPolicyNode:
		// Every admitted channel is named rather than the first. Under this
		// policy any one of them coming back makes the node ready again, so the
		// whole list is what an operator has to look at — and on a node with one
		// channel it is the same one line the other policies print.
		return named + "no admitted channel is on the grid (" + strings.Join(holding, "; ") + ")"
	default:
		return named + holding[0]
	}
}

// because says what disqualified one channel, in the words the operator's own
// configuration uses. A probe that only says 503 sends an operator to the logs
// for something the response could have told them.
func because(id api.ChannelID, content ContentHealth, policy config.ReadinessConfig) string {
	holding := string(id) + " is " + string(content.State)
	switch track, age, stale := stalest(content, policy.FreshnessBound.Duration()); {
	case len(content.Freshness) == 0:
		return holding + " and has completed no segment"
	case stale:
		return fmt.Sprintf("%s and last completed a segment on %s %s ago (bound %s)",
			holding, track, age.Round(time.Millisecond), policy.FreshnessBound.Duration())
	default:
		return holding
	}
}

// stalest is the track holding the channel out of its bound: the oldest, and on
// a tie the first by name, so the message a probe prints is the same message on
// every scrape rather than whichever key the map handed back first.
func stalest(content ContentHealth, bound time.Duration) (api.TrackID, time.Duration, bool) {
	var worst api.TrackID
	var age time.Duration
	for track, since := range content.Freshness {
		if worst == "" || since > age || (since == age && track < worst) {
			worst, age = track, since
		}
	}
	return worst, age, age > bound
}

// healthy is the per-channel predicate every readiness policy is built from.
// The three policies differ only in the quantifier notReady applies to it and in
// whether it reads the state at all, which is what keeps /readyz and the
// per-channel healthy flag from being two rules that drift apart.
//
// A channel that has completed no segment at all is not healthy under any
// policy. That is not the same rule as the bound: an empty freshness map is a
// channel that has never been on the grid, and starting up is exactly when a
// node must not claim to be ready.
func healthy(content ContentHealth, policy config.ReadinessConfig) bool {
	// DEGRADED is not live, including the case where it means every track is
	// dead rather than some (see ChannelDegraded). FILLER is not live either: a
	// channel serving slate for a dead input is doing the right thing and is
	// still not a channel this node should be sent viewers for — that judgement
	// is the freshness policy's, and it is the one policy that does not ask.
	if policy.Policy != config.ReadinessPolicyFreshness && content.State != ChannelLive {
		return false
	}
	if len(content.Freshness) == 0 {
		return false
	}
	for _, age := range content.Freshness {
		if age > policy.FreshnessBound.Duration() {
			return false
		}
	}
	return true
}
