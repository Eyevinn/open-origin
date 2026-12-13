package monitor

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// ChannelStates is the read-only view of the running channel set that
// /api/streams, /readyz and the per-channel collectors are built on.
//
// It is an interface rather than *hub.Hub so that this package can only read the
// running channel set. That was true when there was no mutating control
// endpoint at all, and MON-9's transactions did not change it: a transaction
// moves a node by writing its configuration document and calling the reapply
// hook the composition root wires in (transaction.go), never by reaching into a
// running channel — which is what keeps the API's changes and a SIGHUP's the
// same change. The type system is a cheaper way to hold that than a review
// habit. It is also what lets the response goldens be written against scripted
// channel states rather than against a running pipeline.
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

	// At is the instant this whole snapshot was read, on the injected clock. It
	// is stated rather than left implicit because every relative age a reader
	// computes — how long a channel has been on filler, how long since it
	// entered its lifecycle — has to be measured from *this* instant and not
	// from the reader's own clock. Two encodings of one snapshot (this body and
	// the page MON-3 renders) that each read a clock of their own would be two
	// snapshots that disagree about when they were taken.
	At string `json:"at"`

	// PID and StartedAt are the serving process's, and Restart the last
	// press's outcome, absent before the first (#2397).
	PID       int           `json:"pid"`
	StartedAt string        `json:"started_at"`
	Restart   *restartFacts `json:"restart,omitempty"`
}

// restartFacts is node.restart: RestartTakingOver or RestartRefused, the
// instant it took that value, and a refusal's reason.
type restartFacts struct {
	State  string `json:"state"`
	At     string `json:"at"`
	Reason string `json:"reason,omitempty"`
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

	// Budget is the units arithmetic behind an over_budget refusal, and is
	// absent for every other lifecycle and every other rejection reason — so a
	// body that carried none before this field existed still carries none.
	//
	// It is an object and not a sentence inside Reason because the numbers are
	// what a machine renders and subtracts. The sentence exists too, in the log
	// line the refusal wrote, and it is the operator's half; this is the
	// dashboard's.
	Budget *budgetState `json:"budget,omitempty"`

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

	// Tracks is the Configuration's declared track set with what each track is
	// doing, ordered by track id. It is the question FreshnessSeconds above
	// cannot answer: a declared track that has never produced is missing from
	// that map entirely, indistinguishable there from a track the Configuration
	// never declared — and "the ladder declares four renditions and three are
	// producing" is the first thing an operator wants about a DEGRADED channel
	// (MON-11). Empty until a Configuration opens, because before then the
	// channel has no declared tracks to list.
	Tracks []trackState `json:"tracks,omitempty"`

	// Inputs is each of the channel's declared inputs — what it is, and what is
	// arriving on it — ordered by input name (MON-3, ING-8). Empty for a channel
	// that declares none.
	Inputs []inputState `json:"inputs,omitempty"`

	// Service is what the multiplex publishes about the service this channel's
	// stream carries (DEMUX-6, MON-5). It is absent — not present and empty —
	// until an SDT has been read, which is the same distinction HeartbeatAgeMS
	// above makes: never observed and observed as nothing are different facts,
	// and only one of them is an operator's problem.
	Service *serviceBlock `json:"service,omitempty"`

	// Programme is now/next from the channel's planned schedule (MON-5, #1294),
	// whatever its inputs carry. It is absent for an XMLTV schedule not yet read
	// good, for the same reason.
	Programme *programmeBlock `json:"programme,omitempty"`

	ConfigHash string `json:"config_hash"`

	// Since is when the channel entered its *lifecycle*; StateSince is when it
	// entered its content State. The two are separate for the reason the two
	// axes are: a channel that has been running for six hours and on slate for
	// forty seconds has one answer to "since when" per axis, and the second is
	// the one an operator is asking for. StateSince is absent for a channel no
	// stage has reported on.
	Since      string `json:"since"`
	StateSince string `json:"state_since,omitempty"`
}

// budgetState is hub.Budget on the wire: what the refused channel weighs, what
// the admitted channels weighed at the instant of the refusal, and what the
// document allows (OPS-1, internal/hub/cost.go).
type budgetState struct {
	Weight int `json:"weight"`
	Used   int `json:"used"`
	Budget int `json:"budget"`
}

// trackState is one declared track: whether it is producing, and how much of
// what it has produced came from the generator rather than the ingest.
//
// Freshness is deliberately not repeated here. It is already in the channel's
// FreshnessSeconds map, keyed by exactly these ids, and one fact written twice
// in one body is one fact that can be written two ways; the renderer that wants
// both reads the map (see channelState.FreshnessOf).
type trackState struct {
	ID string `json:"id"`

	// Producing is whether the track is currently landing media. Both values are
	// carried, unlike freshness: the declared track set is known the moment a
	// Configuration opens, so a present false is a fact and not an absence.
	Producing bool `json:"producing"`

	// Filled is how many of this track's segments the slate generator produced
	// instead of the ingest (GEN-4), absent until the first one. Read beside the
	// channel's state it is what a partial loss looks like from the outside:
	// video's count climbing while audio's stays where it was.
	Filled int64 `json:"filled,omitempty"`
}

// inputState is one of a channel's declared inputs: what it is, and what last
// arrived on it (MON-3, ING-8).
//
// Both halves are here because neither answers the other's question. The
// description says which door a feed is expected at — an operator who has to
// know which streamid to point an encoder at, or which of two redundant legs a
// channel is declared on, is asking this and not a bitrate — and it is answered
// for every input from the moment the channel is installed. The arrival reading
// says whether anything is coming, and only the datagram transports have one.
type inputState struct {
	Name string `json:"name"`

	// Transport is the transport's own name — "udp", "rtp", "srt", "ertmp",
	// "cmaf-ingest" — as api.SourceInfo states it.
	Transport string `json:"transport,omitempty"`

	// Endpoint is where this input is read from: the routing key on the three
	// transports whose listener is node-level (an SRT streamid, an eRTMP app, a
	// CMAF-Ingest path), the address on the two that bind a socket of their
	// own, and the master's host on hls-pull. It never carries a credential — an
	// SRT passphrase and an eRTMP stream key are #SecretRefs that never reach the
	// Address this renders, and an hls-pull master's path and query, where an
	// origin's token rides, are not rendered (OPS-5, #2538).
	Endpoint string `json:"endpoint,omitempty"`

	// TimelineInherited says this node reads the input's grid position from the
	// media's own timestamps rather than estimating one from arrival (ING-14).
	// It is the channel's declared anchor and not the input's transport: a
	// cmaf-ingest input on a channel that declared no anchorSource reads false
	// here, because its timing stage estimates the grid like every other
	// channel on the default anchor (#248). It is always stated rather than
	// omitted when false, because false is that default and an absent field
	// would read as "not known".
	TimelineInherited bool `json:"timeline_inherited"`

	// Carrying is whether this input carries the channel now: of a redundant
	// group, the leg InputActive last reported live (Health.Carrying, ING-13);
	// of a channel with no group, every input, since each carries the tracks it
	// declares. The group's arbiter reports its legs when it is built, before a
	// first unit, and moves them only on a switch, so in FILLER it is still the
	// leg the channel last took media from. The console's Restart confirm names
	// a channel only for an SRT, eRTMP or CMAF-Ingest input that carries it
	// (#2471). Always stated, as timeline_inherited is: false is a fact.
	Carrying bool `json:"carrying"`

	// SRTLatencyMS is the TSBPD delay, in milliseconds, that this SRT input's
	// most recent connection negotiated in either mode (#272). SRT uses the
	// larger of the two ends' values, so it can exceed the configured latency.
	// It is absent on any other transport and before the first connection:
	// a zero would read as "no latency", which no SRT connection has.
	SRTLatencyMS *int64 `json:"srt_latency_ms,omitempty"`

	// The arrival reading, absent for an input that has no meter or has not yet
	// closed a window.
	//
	// It is an embedded pointer so that the four fields stay where they have
	// always been in this body rather than moving into an object, while an input
	// that was never metered carries none of them: a CMAF-Ingest input rendered
	// with "bits_per_second": 0 would be a healthy channel reporting that
	// nothing is arriving, which is the one reading this block exists to make.
	*arrivalReading
}

// arrivalReading is what last arrived on an input (MON-3).
//
// The two rates travel with the instant they were measured at and with the
// staleness verdict drawn from it, for the reason serviceBlock's do: an input
// that goes silent publishes no further reading, so a rate served without its
// age would leave a dead multicast group's last healthy number standing on a
// screen as current.
type arrivalReading struct {
	BitsPerSecond      float64 `json:"bits_per_second"`
	DatagramsPerSecond float64 `json:"datagrams_per_second"`

	ObservedAt string `json:"observed_at"`
	Stale      bool   `json:"stale"`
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

// programmeBlock is now/next from the channel's planned schedule.
//
// Both entries are omitted individually, which is what lets this block say the
// one thing a schedule readout must be able to say: the schedule was read, and
// it has nothing on air now — past an XMLTV file's last entry, both are. A block
// with an ObservedAt and no Now is that sentence.
//
// ObservedAt is the schedule's last good read: for an XMLTV file, when a rewrite
// of it was last read and parsed; for the hourly default, which reads nothing,
// the snapshot's own instant. Stale says the read is older than twice the
// file's refresh (decision, user, 2026-10-22, #1294); the hourly default is
// never stale.
type programmeBlock struct {
	Now  *programmeEntry `json:"now,omitempty"`
	Next *programmeEntry `json:"next,omitempty"`

	ObservedAt string `json:"observed_at"`
	Stale      bool   `json:"stale"`
}

// programmeEntry is one Programme: its title, start and length. A schedule
// entry states all three.
type programmeEntry struct {
	Title      string `json:"title,omitempty"`
	Start      string `json:"start,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
}

// serviceStaleAfter is how long a service readout stands before it is served
// with a stale flag.
//
// It is a stated bound rather than a knob, for the reason the demux limits are
// (internal/channel/stages.go): a bound an operator can raise is a bound an
// operator can turn off, and this one exists to stop a dead stream's name
// standing on a screen as current. The value is derived rather than picked. ETSI
// TR 101 211 puts the maximum repetition interval of an SDT actual at two
// seconds, so thirty is fifteen consecutive repetitions missed — far past any
// jitter or single lost datagram, and well inside the time an operator would
// take to notice the stream had changed under them.
const serviceStaleAfter = 30 * time.Second

// rateStaleAfter is how long an input's arrival reading stands before it is
// served with a stale flag: a quarter of the channel's lossTimeout, so the
// page's account of the input stays ahead of the channel's switch to filler,
// and never under two of the ingest meter's windows (ingest.RateWindow).
//
// Two and not one, because the meter publishes a window only on the first
// arrival at least one window after it opened (internal/ingest/rate.go), so a
// healthy reading ages to one window plus one inter-arrival gap before the next
// replaces it; a floor of one window flags a live low-rate feed stale between
// readings (#2677). At the default lossTimeout of 2·d = 4 s this is 2 s.
func rateStaleAfter(lossTimeout time.Duration) time.Duration {
	return max(lossTimeout/4, 2*ingest.RateWindow)
}

func (h *controlHandler) getStreams(w http.ResponseWriter, _ *http.Request) {
	h.writeJSON(w, http.StatusOK, h.snapshot())
}

// snapshot is the node's read-only picture of itself: /api/streams marshals it,
// and the console MON-3 asks for renders that body in the browser, so the page
// cannot show a fact the body does not carry.
//
// The clock is read exactly once, here, and handed to the health store rather
// than read again inside it. Everything downstream that needs "now" — a
// staleness verdict, a time in state, an age on a page — measures from this one
// instant, which is what stops one rendering of one snapshot contradicting
// itself and what lets a golden pin a whole page: there is one instant to
// script, and scripting the handler's clock fixes every age in the document.
//
// That clock is the injected one and never a request's. ?nowMS is view time and
// belongs to the delivery origin (monitor.ViewTime, OUT-6): it leaves that
// function as an int64 on api.ManifestInput precisely so nothing can hand a
// caller's instant to something that reads the node's own state. A control
// surface that honoured it would be answering "how healthy was this node at an
// instant of your choosing", which is not a question this node keeps the history
// to answer.
func (h *controlHandler) snapshot() streamsResponse {
	cfg, generation := h.store.Current()
	states := h.channels.Snapshot()
	at := h.clock.Now()
	content := h.health.ContentAsOf(at)

	response := streamsResponse{
		Node: nodeFacts{
			Role:       cfg.Node.Role,
			HAProfile:  cfg.Node.HAProfile(),
			Generation: generation,
			At:         at.UTC().Format(time.RFC3339),
			PID:        h.pid,
			StartedAt:  h.startedAt.UTC().Format(time.RFC3339),
		},
		Channels: make([]channelState, 0, len(states)),
	}
	if h.restartNode != nil {
		if last := h.restartNode.Last(); last != nil {
			response.Node.Restart = &restartFacts{State: last.State, At: last.At.UTC().Format(time.RFC3339),
				Reason: last.Reason}
		}
	}
	for _, state := range states {
		channel := renderChannel(state, contentOf(content, state.ID), cfg.Readiness,
			rateStaleAfter(time.Duration(cfg.Channels[state.ID].Filler.LossTimeout)))
		carrying := h.health.Carrying(state.ID)
		for i, input := range channel.Inputs {
			channel.Inputs[i].Carrying = carrying == nil || carrying[input.Name]
		}
		channel.Reason = h.reason(state, cfg.Channels[state.ID])
		channel.Programme = renderProgramme(h.schedules, cfg, state.ID, at)
		response.Channels = append(response.Channels, channel)
	}
	return response
}

// reason is the channel's reason token, and for a channel held out for its first
// read while a failure of that read is held, the token and the failure's
// sentence after it, through sanitise like the other free text here (#1639).
// The hub's State.Reason stays the token: only this body carries the sentence.
// Either shows the channel's hls-pull masters as their hosts alone, as the
// endpoint does (the user's D-2538-1 on #2538); the logs keep the path.
func (h *controlHandler) reason(state hub.State, channel config.ChannelConfig) string {
	var masters []string
	for _, input := range channel.Inputs {
		if input.Address.Transport == ingest.TransportHLSPull {
			masters = append(masters, input.Address.URL)
		}
	}
	if state.Reason != hub.ReasonAwaitingFirstRead || h.firstReadFailure == nil {
		return ingest.MastersAsHosts(state.Reason, masters...)
	}
	if failure := h.firstReadFailure(state.ID); failure != "" {
		return state.Reason + ": " + sanitise(ingest.MastersAsHosts(failure, masters...))
	}
	return state.Reason
}

func renderChannel(
	state hub.State, content ContentHealth, policy config.ReadinessConfig, staleAfter time.Duration,
) channelState {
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
	if state.Budget != nil {
		rendered.Budget = &budgetState{
			Weight: state.Budget.Weight,
			Used:   state.Budget.Used,
			Budget: state.Budget.Budget,
		}
	}
	if !content.StateSince.IsZero() {
		rendered.StateSince = content.StateSince.UTC().Format(time.RFC3339)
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
	rendered.Tracks = renderTracks(content)
	rendered.Inputs = renderInputs(state, content, staleAfter)
	rendered.Service = renderService(content)
	return rendered
}

// FreshnessOf is how long ago one track last completed a segment, or nil for a
// track that never has.
//
// It is a method rather than something a renderer indexes the map with, because
// indexing a Go map for a missing key yields a zero — and a freshness of zero is
// "perfectly fresh", which is the exact opposite of what an absent entry means.
// A pointer rather than a second boolean return for a duller reason: a template
// cannot destructure two results, and this is the one caller.
func (c channelState) FreshnessOf(track string) *float64 {
	age, produced := c.FreshnessSeconds[track]
	if !produced {
		return nil
	}
	return &age
}

// renderTracks is the declared track set, ordered by id so the page and the body
// list a ladder the same way on every read.
func renderTracks(content ContentHealth) []trackState {
	if len(content.Declared) == 0 {
		return nil
	}
	tracks := make([]trackState, 0, len(content.Declared))
	for track, producing := range content.Declared {
		tracks = append(tracks, trackState{
			ID:        string(track),
			Producing: producing,
			Filled:    content.Filled[track],
		})
	}
	slices.SortFunc(tracks, func(a, b trackState) int { return strings.Compare(a.ID, b.ID) })
	return tracks
}

// renderInputs is the channel's declared inputs, each carrying its arrival
// reading where there is one.
//
// The list is the *declared* inputs and not the metered ones, which is the whole
// of what makes it an answer on every transport. Only the datagram readers meter
// arrival — an access-unit producer counts no packets — so a list built from the
// readings showed a UDP, RTP or SRT input and nothing at all for an eRTMP or
// CMAF-Ingest one, however live it was.
//
// A metered input with no description is still listed. That is a node wired
// without a describer rather than a real channel (hub.Options.Describe), and
// dropping its reading would make this rendering worse than the one it replaces.
//
// Both halves come from one snapshot: the descriptions off the hub state, the
// readings off the same content reading every other block here is rendered from,
// judged stale against the snapshot's own instant and never against a clock read
// while the response is being written — the rule goneStale states for the
// service block, and for the same reason.
func renderInputs(state hub.State, content ContentHealth, staleAfter time.Duration) []inputState {
	if len(state.Inputs) == 0 && len(content.Inputs) == 0 {
		return nil
	}

	readings := make(map[string]InputRate, len(content.Inputs))
	for _, rate := range content.Inputs {
		readings[rate.Name] = rate
	}

	inputs := make([]inputState, 0, max(len(state.Inputs), len(content.Inputs)))
	for _, described := range state.Inputs {
		rendered := inputState{
			Name:              described.Name,
			Transport:         described.Transport,
			Endpoint:          described.Endpoint,
			TimelineInherited: described.TimelineInherited,
		}
		if latency, negotiated := content.SRTLatency[described.Name]; negotiated {
			ms := latency.Milliseconds()
			rendered.SRTLatencyMS = &ms
		}
		if rate, metered := readings[described.Name]; metered {
			rendered.arrivalReading = arrival(rate, content.At, staleAfter)
			delete(readings, described.Name)
		}
		inputs = append(inputs, rendered)
	}
	for _, rate := range content.Inputs {
		if _, undescribed := readings[rate.Name]; undescribed {
			inputs = append(inputs, inputState{Name: rate.Name, arrivalReading: arrival(rate, content.At, staleAfter)})
		}
	}
	slices.SortFunc(inputs, func(a, b inputState) int { return strings.Compare(a.Name, b.Name) })
	return inputs
}

// arrival is one reading on the wire, judged stale against the instant the
// snapshot was taken.
func arrival(rate InputRate, at time.Time, staleAfter time.Duration) *arrivalReading {
	return &arrivalReading{
		BitsPerSecond:      rate.Bits,
		DatagramsPerSecond: rate.Packets,
		ObservedAt:         rate.At.UTC().Format(time.RFC3339),
		Stale:              at.Sub(rate.At) > staleAfter,
	}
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

// renderProgramme is the channel's planned schedule asked at the snapshot's
// instant, or nil for a channel the configuration does not declare or whose
// XMLTV file has not been read good yet.
func renderProgramme(
	schedules *schedule.Schedules, cfg *config.Config, id api.ChannelID, at time.Time,
) *programmeBlock {
	plan, source, observed, read := observedSchedule(schedules, cfg, id, at)
	if !read {
		return nil
	}
	now, next := plan.NowNext(at)
	return &programmeBlock{
		Now:        renderEntry(now),
		Next:       renderEntry(next),
		ObservedAt: observed.UTC().Format(time.RFC3339),
		// Stale past twice the file's refresh; the hourly default is never stale (decision, user, 2026-10-22, #1294).
		Stale: source != nil && at.Sub(observed) > 2*source.XMLTV.Refresh.Duration(),
	}
}

// NowNext is a channel's now/next and nothing else: the public listener's
// channel list serves it (OUT-13), where the schedule's age is not shown
// (#2393), so it is programmeBlock without ObservedAt and Stale.
type NowNext struct {
	Now  *programmeEntry `json:"now,omitempty"`
	Next *programmeEntry `json:"next,omitempty"`
}

// ProgrammeNowNext is renderProgramme's now/next for channel id as of at, or
// nil where renderProgramme has no block.
func ProgrammeNowNext(schedules *schedule.Schedules, cfg *config.Config, id api.ChannelID, at time.Time) *NowNext {
	block := renderProgramme(schedules, cfg, id, at)
	if block == nil {
		return nil
	}
	return &NowNext{Now: block.Now, Next: block.Next}
}

// observedSchedule is channel id's planned schedule as cfg declares it, the
// source cfg names for it, and when it was last read good as of at. read is
// false for a channel cfg does not declare or whose XMLTV file has not been read
// good yet. The monitor's two readers, /api/streams and the schedule age
// metric, both ask through it.
func observedSchedule(
	schedules *schedule.Schedules, cfg *config.Config, id api.ChannelID, at time.Time,
) (plan *schedule.Schedule, source *config.Schedule, observed time.Time, read bool) {
	declared, known := cfg.Channels[id]
	if !known {
		return nil, nil, time.Time{}, false
	}
	plan = schedules.Lookup(id, declared.Schedule)
	observed, read = plan.Observed(at)
	return plan, declared.Schedule, observed, read
}

// renderEntry is one Programme, or nil when there is none. The title is a
// file's free text, so it is bounded and stripped like a service name.
func renderEntry(p *api.ProgrammeEntry) *programmeEntry {
	if p == nil {
		return nil
	}
	return &programmeEntry{
		Title:      sanitise(p.Title),
		Start:      p.From.UTC().Format(time.RFC3339),
		DurationMS: p.To.Sub(p.From).Milliseconds(),
	}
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

// ContentStateOf is one channel's content state as /api/streams reports it, for
// the public channel list (OUT-13), so the default has one home: contentOf.
func ContentStateOf(content map[api.ChannelID]ContentHealth, id api.ChannelID) api.ChannelState {
	return contentOf(content, id).State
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
