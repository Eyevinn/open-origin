package monitor

import (
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// MON-11 exists because request histograms show green while a channel is dead, so
// its series have to be produced deep inside the media stages. Those stages depend
// on this interface and never on prometheus: the counters and gauges are turned
// into series at scrape time, from a snapshot, which buys two properties that are
// hard to get any other way.
//
// A series cannot go stale, because a channel that stops being reported stops
// existing in the export rather than freezing at its last pushed value — and there
// is no DeleteLabelValues discipline to remember. And freshness is computed against
// the injected clock, so the deterministic-time tests keep working: a scripted
// clock that has not moved reports a freshness of zero rather than however long
// the test itself took.
//
// The same split the /api/streams surface is on: a stage publishes state, this
// package decides what to say about it.

// The content states a channel publishes (MON-11). They are api.ChannelState
// values rather than a type of this package's own, because the same word has to
// mean the same thing in a metric and in the api.StateChange the writer appends —
// two enums would be two vocabularies for one fact, and a view service reading
// the log would have to translate.
//
// The constants live here because pkg/api is frozen and a value set is not a type:
// this is the package that decides what the node says about itself.
const (
	// ChannelLive is producing media on every declared track.
	ChannelLive api.ChannelState = "LIVE"

	// ChannelDegraded is producing media on some tracks and not others, which
	// ADR-0012 makes the mid-stream posture rather than a failure.
	ChannelDegraded api.ChannelState = "DEGRADED"

	// ChannelStopped is producing nothing.
	ChannelStopped api.ChannelState = "STOPPED"

	// ChannelFiller is producing slate on the continuous grid. It is declared so
	// the enum is complete and a dashboard's query does not have to be rewritten
	// when slate ships; nothing in M1 sets it, because M1 has no slate generator
	// (GEN-1 lands in M3).
	ChannelFiller api.ChannelState = "FILLER"
)

// AllChannelStates lists the states in a stable order, so every state gets a
// series whether or not it has ever been entered — a missing series and a zero are
// very different things to alert on.
func AllChannelStates() []api.ChannelState {
	return []api.ChannelState{ChannelLive, ChannelFiller, ChannelDegraded, ChannelStopped}
}

// Edge names one edge of the pipeline, which is the unit NFR-3 states its two
// loss policies in: the ingest-to-demux edge may drop with gap accounting, and the
// edge below it may not.
//
// It is an alias for string rather than a type of its own, and that is load-bearing
// rather than lazy. A media stage declares the slice of this interface it needs and
// never imports this package — internal/monitor reads internal/hub's snapshots and
// internal/hub builds the stages, so the import would be a cycle. Structural
// satisfaction across that boundary needs identical parameter types, and an alias is
// how this package keeps the vocabulary while a stage keeps its independence. The
// label values below are the vocabulary; internal/channel hands them down to the
// stage that reports on them, so there is one set of strings and not two.
type Edge = string

const (
	// EdgeIngestDemux is where a bounded reorder window drops with gap accounting
	// (ING-11). A non-zero count here is normal operation on a lossy network.
	EdgeIngestDemux Edge = "ingest-demux"

	// EdgeDemuxTrunk is the merge point below it, where dropping is forbidden. A
	// non-zero count here is a bug, which is the whole reason it has a series.
	EdgeDemuxTrunk Edge = "demux-trunk"
)

// AllEdges lists the edges in a stable order, so every edge gets a series whether
// or not anything has been reported on it — a missing series and a zero are very
// different things to alert on.
func AllEdges() []Edge { return []Edge{EdgeIngestDemux, EdgeDemuxTrunk} }

// Reporter is what one channel's media stages see of monitoring. Later phases add
// methods — missed deadlines, re-anchors — and each one is a method here rather
// than a metric in the stage, so label cardinality stays a decision this package
// makes.
//
// A stage never depends on the whole of it. internal/packager declares the one
// method it calls and internal/ingest declares the two it calls, each satisfied
// structurally by this interface, with the assertions in internal/channel — the one
// package that imports both.
type Reporter interface {
	// SegmentProduced reports that a track's segment is complete in the store.
	// The instant is the producer's, read from the injected clock, so freshness
	// is measured on the same time source the channel runs on.
	SegmentProduced(track api.TrackID, seg int64, at time.Time)

	// SegmentRefused reports a segment the archive would not take because the
	// unit that opened it contradicts what the key already holds — a regressed
	// segment number, or a rewrite of completed bytes with different ones.
	//
	// It exists so that dropping a corrupt span stays visible. The packager drops
	// rather than failing the stage, because hostile input must not be able to
	// restart a channel (ING-12); a drop nobody counts would make that silence
	// indistinguishable from health.
	SegmentRefused(track api.TrackID, seg int64, cause error)

	// State reports the channel's content condition.
	State(s api.ChannelState)

	// TrackMissing reports whether a declared track is producing nothing.
	//
	// It is per track because the channel-level state cannot answer the question
	// an operator asks next: DEGRADED says some track is not producing, and this
	// says which. A ladder loses one rendition far more often than it loses a
	// channel, and the two need different responses.
	//
	// Both values are reported. Unlike freshness, where an absent series is the
	// honest answer before a track's first segment, the declared track set is
	// known the moment a Configuration opens — so a present track is a meaningful
	// zero, and "is any track missing on this node" is a query that should not
	// depend on whether one ever was.
	TrackMissing(track api.TrackID, missing bool)

	// Anchored reports how the channel established its PTS-to-grid map, and
	// whether that source is deterministic across nodes (ADR-0002).
	//
	// The ADR asks for a metric flagging any channel running on arrival-time
	// anchoring, because that is the set of channels that cannot participate in
	// byte-identical or dual-writer scenarios: two NTP-synced nodes agree on the
	// anchor unless their arrival of the same IDR straddles a grid boundary, and
	// when it does they differ by exactly one segment for the life of the anchor.
	//
	// The determinism is the caller's to state rather than this package's to
	// derive, for the same reason the edge labels are handed down: the anchor
	// hierarchy is internal/config's vocabulary, and a copy of it here would be a
	// second list to keep equal by eye. internal/channel imports both.
	Anchored(source string, deterministic bool)

	// Dropped reports units lost on an edge (ING-11, NFR-3).
	Dropped(edge Edge, n int)

	// QueueDepth reports how much an edge is currently holding.
	QueueDepth(edge Edge, depth int)
}

// Health holds the packager-health SLIs for every channel on the node and turns
// them into series when Prometheus scrapes.
//
// It is one object rather than one per channel because the collector has to walk
// every channel in one Collect, and because forgetting a channel has to be a
// single act — a per-channel collector would have to be unregistered, which is the
// stale-series problem again in a different shape.
type Health struct {
	clk timing.Clock

	mu       sync.RWMutex
	channels map[api.ChannelID]*channelHealth
}

type channelHealth struct {
	state api.ChannelState

	// produced is the last instant each track completed a segment. A track with
	// no entry has no freshness series at all, which is the "absent beats zero"
	// rule heartbeat_age_seconds already sets: before the first segment, a
	// freshness of zero would read as "perfectly fresh".
	produced map[api.TrackID]time.Time

	// segments counts completions per track, which is what a production-rate
	// query divides by the grid arithmetic.
	segments map[api.TrackID]int64

	// refused counts spans the archive would not take, per track. Absent until
	// the first refusal, like freshness: a zero on every healthy track would bury
	// the one channel that is losing spans among all the ones that are not.
	refused map[api.TrackID]int64

	// missing is the declared tracks and whether each is currently producing. It
	// carries an entry per declared track from the moment a Configuration opens,
	// because the track set is known then and a present track's zero is a fact
	// rather than an absence.
	missing map[api.TrackID]bool

	// anchor is how this channel's grid was pinned, and whether that is
	// reproducible on another node. Empty until a generation has opened, because
	// before then the channel has no anchor to describe.
	anchor        string
	deterministic bool

	// dropped and depth are the per-edge NFR-3 evidence. Unlike the freshness
	// map, both carry a zero for every declared edge from the moment a channel
	// exists: "nothing has been dropped" is the assertion the trunk edge is there
	// to make, and an absent series could not make it.
	dropped map[Edge]int64
	depth   map[Edge]int64
}

// NewHealth builds the SLI store over the node's clock.
func NewHealth(clk timing.Clock) *Health {
	return &Health{clk: clk, channels: map[api.ChannelID]*channelHealth{}}
}

// Channel returns the Reporter one channel's stages write through. Calling it
// twice for one channel returns two handles onto the same state, which is what a
// restart needs: the channel's series continue across a supervised rebuild rather
// than resetting.
func (h *Health) Channel(id api.ChannelID) Reporter {
	h.mu.Lock()
	defer h.mu.Unlock()

	if _, known := h.channels[id]; !known {
		channel := &channelHealth{
			state:    ChannelStopped,
			produced: map[api.TrackID]time.Time{},
			segments: map[api.TrackID]int64{},
			refused:  map[api.TrackID]int64{},
			missing:  map[api.TrackID]bool{},
			dropped:  map[Edge]int64{},
			depth:    map[Edge]int64{},
		}
		for _, edge := range AllEdges() {
			channel.dropped[edge] = 0
			channel.depth[edge] = 0
		}
		h.channels[id] = channel
	}
	return channelReporter{health: h, channel: id}
}

// Forget drops a channel's series. A channel that no longer exists must stop being
// exported rather than go stale, and this is the one place that decides it.
func (h *Health) Forget(id api.ChannelID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.channels, id)
}

// channelReporter is one channel's write handle. It carries no state of its own,
// so a stage holding one across a restart cannot resurrect a stale reading.
type channelReporter struct {
	health  *Health
	channel api.ChannelID
}

var _ Reporter = channelReporter{}

func (r channelReporter) SegmentProduced(track api.TrackID, _ int64, at time.Time) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	channel, known := r.health.channels[r.channel]
	if !known {
		return
	}
	channel.produced[track] = at
	channel.segments[track]++
}

func (r channelReporter) SegmentRefused(track api.TrackID, _ int64, _ error) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	if channel, known := r.health.channels[r.channel]; known {
		channel.refused[track]++
	}
}

func (r channelReporter) State(s api.ChannelState) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	if channel, known := r.health.channels[r.channel]; known {
		channel.state = s
	}
}

func (r channelReporter) TrackMissing(track api.TrackID, missing bool) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	if channel, known := r.health.channels[r.channel]; known {
		channel.missing[track] = missing
	}
}

func (r channelReporter) Anchored(source string, deterministic bool) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	if channel, known := r.health.channels[r.channel]; known {
		channel.anchor, channel.deterministic = source, deterministic
	}
}

func (r channelReporter) Dropped(edge Edge, n int) {
	if n <= 0 {
		return
	}

	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	if channel, known := r.health.channels[r.channel]; known {
		channel.dropped[edge] += int64(n)
	}
}

func (r channelReporter) QueueDepth(edge Edge, depth int) {
	r.health.mu.Lock()
	defer r.health.mu.Unlock()

	if channel, known := r.health.channels[r.channel]; known {
		channel.depth[edge] = int64(depth)
	}
}
