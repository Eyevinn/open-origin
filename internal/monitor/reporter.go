package monitor

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

	// ChannelDegraded is running and not producing media on every declared
	// track, which ADR-0012 makes the mid-stream posture rather than a failure.
	//
	// Including none of them. It read "on some tracks and not others" until a
	// live run showed what that excludes: when every input dies the channel
	// produces nothing, no track is behind any other, and the state stayed LIVE
	// with only segment_freshness_seconds moving — against a milestone criterion
	// that asks for both. A channel serving no media is not live, so the common
	// case is a description and not the definition (internal/channel/presence.go
	// carries the whole argument, including what a fifth state would have cost).
	ChannelDegraded api.ChannelState = "DEGRADED"

	// ChannelFiller is producing media on every declared track, from the
	// generator rather than from the ingest (GEN-1/GEN-4). It is the state
	// presence.go promised this list when it argued why a starved channel had to
	// read DEGRADED in the meantime: DEGRADED was broad because nothing could yet
	// say what was being served while nothing was being served, and slate is the
	// answer that narrows it. DEGRADED keeps the partial case — some tracks
	// filled and some still live — which is AD-5's per-track decision seen from
	// the channel.
	//
	// It is not a verdict about health. A channel on filler is doing the right
	// thing about a dead input; how long it has been doing it is what this
	// state's own time-in-state series and the max-filler alarm are for.
	ChannelFiller api.ChannelState = "FILLER"

	// ChannelStopped is not running. It is the supervisor's word rather than the
	// content's, which is what keeps it apart from a degraded channel that is
	// producing nothing: one has been taken off air and the other is on air with
	// nothing arriving, and an operator does the opposite thing about each.
	//
	// It is also every channel's state before its first report: Health.Channel
	// starts a channel here, so a channel that is running but that no stage has
	// reported on yet reads STOPPED too.
	ChannelStopped api.ChannelState = "STOPPED"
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

	// EdgeTimingReanchor is the media a re-anchor leaves with no Interval to
	// place it in (#645): what the pacer held ahead of the clock for the
	// abandoned anchor, and what maps below the new one. A count here is the
	// cost of a re-anchor that happened, not a fault of its own. The string is
	// the timing stage's, which reports it.
	EdgeTimingReanchor Edge = timing.ReanchorEdge

	// The four below are the stages' own deliberate discards (#658), one edge
	// per stage, each the cost of an event that has a signal of its own. None
	// is a fault by itself; a climb with no such event beside it is.

	// EdgeTiming is what the anchoring stage discards outside a re-anchor: the
	// pacer's tail a stream's end flushes, and what the first anchor leaves
	// behind at a channel's start. The string is the timing stage's.
	EdgeTiming Edge = timing.StageEdge

	// EdgeSink is what the channel's sink discards: a returning feed's media
	// for a position the fill already wrote (live-wins), media below a
	// Configuration's handover, units past a graceful stop's boundary, and a
	// track's units from a format epoch that cannot be packaged.
	EdgeSink Edge = "sink"

	// EdgePackager is what the packager discards: the rest of a position GEN-8
	// cut short, and a position whose head was lost. The string is the
	// packager's.
	EdgePackager Edge = packager.StageEdge

	// EdgeCMAFIngest is what a CMAF-Ingest session still held when it closed —
	// a stopping or restarting channel, a route taken over (#556), or an input
	// reported lost: its buffered units and the rest of any fragment a POST was
	// delivering into it. The string is the door's.
	EdgeCMAFIngest Edge = ingest.CMAFIngestEdge

	// EdgeERTMPIngest is what an Enhanced RTMP publish had handed the branch
	// and a stopping channel never forwarded: the tail of a batch a cancelled
	// forward abandoned (#827). It is not ingest-demux, which A10 pages on,
	// because a stop must never page. The string is the door's.
	EdgeERTMPIngest Edge = ingest.ERTMPIngestEdge

	// EdgeTSIngest is the same tail on the transport-stream doors, UDP, RTP
	// and SRT, which share one demux path (#827): the access units a datagram
	// had demuxed into and a stopping channel never forwarded. It also counts,
	// under track="", each UDP or RTP datagram from an address the input's
	// allowSources does not name (#826): the door's refusal, which belongs to
	// no track and is no demux fault. The string is the doors'.
	EdgeTSIngest Edge = ingest.TSIngestEdge

	// EdgeHLSPull is what an hls-pull input decoded and never offered: a
	// segment that completed after its position's deadline, and what a closing
	// session still held (#1248). A segment never fetched has no units and is
	// not counted here. The string is the transport's.
	EdgeHLSPull Edge = ingest.HLSPullEdge
)

// AllEdges lists the edges in a stable order, so every edge gets a series whether
// or not anything has been reported on it — a missing series and a zero are very
// different things to alert on.
func AllEdges() []Edge {
	return []Edge{
		EdgeIngestDemux, EdgeDemuxTrunk, EdgeTimingReanchor,
		EdgeTiming, EdgeSink, EdgePackager, EdgeCMAFIngest, EdgeERTMPIngest, EdgeTSIngest, EdgeHLSPull,
	}
}

// StageEdges are the edges one stage discards on, each counted per track (#768):
// a stage holds the unit it drops, so it knows the track, and a count an
// operator can turn into seconds needs that track's frame duration. Every other
// edge is a transport's, counted in datagrams or packets that belong to no track,
// and keeps one series with track="".
func StageEdges() []Edge {
	return []Edge{
		EdgeTimingReanchor, EdgeTiming, EdgeSink, EdgePackager, EdgeCMAFIngest, EdgeERTMPIngest, EdgeTSIngest,
		EdgeHLSPull,
	}
}

// Adoption is what a channel did about a format change, and it is the closed
// label vocabulary of open_origin_format_adoptions_total (MON-12, ADR-0008's
// response set).
//
// This type, the series and its help text are the one signature tasks #160 and
// #161 share; a second spelling of either would be two series an operator has
// to add together.
type Adoption string

const (
	// AdoptionAbsorbed is a parameter-set change carried inband that altered no
	// init-defining field: same Configuration, same init, no boundary
	// (m3-contribution AD-8).
	AdoptionAbsorbed Adoption = "absorbed"

	// AdoptionAdopted is a format change that altered one: a new Configuration
	// and a new init, announced.
	AdoptionAdopted Adoption = "adopted"

	// AdoptionRate is a frame rate that settled at a new value: a new
	// Configuration for a change the bitstream states nowhere, since the frame
	// rate belongs to the Configuration (TIME-1) and no parameter set carries
	// it (TIME-5, classify's VerdictRerated).
	AdoptionRate Adoption = "rate"
)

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

	// Anchored reports how the channel established its PTS-to-grid map
	// (ADR-0002). The ADR asks for a metric flagging any channel running on
	// arrival-time anchoring — the set that cannot participate in
	// byte-identical or dual-writer scenarios.
	//
	// The source label is the caller's vocabulary, handed down like the edge
	// labels. deterministic is what the *build* did with it, which is why this
	// is two arguments and not one: the series' whole value is the difference
	// between what a channel declared and what it is running on. Reporting only
	// the word would make the reading derivable from the label, and a gauge that
	// can be computed from its own labels cannot report a fault.
	//
	// So Anchored means "declared, and this build makes it deterministic":
	// arrival-time reads 1, cmaf-ingest-tfdt — the first in-stream source to
	// land (ING-14) — reads 0 and is present at 0, and a 1 under
	// cmaf-ingest-tfdt is a channel that asked for the deterministic anchor and
	// is not on it, which is the only reading of the series that is a fault
	// (docs/runbook.md A25).
	Anchored(source string, deterministic bool)

	// Dropped reports units lost on a transport edge (ING-11, NFR-3), which
	// belong to no track and are counted under track="".
	Dropped(edge Edge, n int)

	// DroppedOn reports units one stage discarded on one of StageEdges, on the
	// track they belonged to (#768).
	DroppedOn(edge Edge, track api.TrackID, n int)

	// QueueDepth reports how much an edge is currently holding.
	QueueDepth(edge Edge, depth int)

	// PTSImplausible reports a unit internal/timing refused to place: its own
	// PTS implied a grid position too far from its wall-clock arrival to be
	// ordinary jitter, its PTS was a segment or more from its DTS, it left its
	// neighbours' timeline (#727), or it repeated the decode time its track
	// placed last without opening a new parameter-set epoch (any input but
	// Enhanced RTMP, which counts the repeat on
	// open_origin_ingest_dts_repeats_total instead; #1702, #1715, #1786).
	// Non-zero means a track is receiving corrupt timestamps — upstream, not a
	// fault here — the same reading SegmentRefused gives for a corruption the
	// store caught one layer later.
	PTSImplausible(track api.TrackID, seg int64)

	// DTSRepeated reports a unit internal/timing passed on although its track
	// had already placed that decode time, on the FLV door, where a sender's
	// muxer clamps a late frame's stamp to the last one it wrote (#1786). Apart
	// from PTSImplausible because the sender is lawful and the stage passes
	// the unit on (the packager then drops an audio repeat and ends a video
	// repeat's position early): every other door refuses such a unit there.
	DTSRepeated(track api.TrackID)

	// UnitsUnanchorable reports a unit of a corroborated timeline shift the
	// anchoring stage would not act on: the track it arrived on cannot break
	// the channel anchor (ADR-0002 anchors on a GOP-start IDR, and only the
	// reference video moves the map, ADR-0012) and could not be given a map
	// of its own either. And a unit of a ladder leg outside the band, its
	// keyframes opening no position the map gives them (#1262). Non-zero
	// means this node is dropping media whose timestamps are *consistent* —
	// which is the opposite reading from PTSImplausible's, and the reason the
	// two are apart (#233).
	UnitsUnanchorable(track api.TrackID, seg int64)

	// GOPOffGrid reports that the channel refused a track because its measured
	// keyframe cadence does not divide segmentDuration (TIME-9), once per
	// refusal, which fails the channel (#1640). It counts on the unanchorable
	// series under reason="gop-off-grid", apart from UnitsUnanchorable's
	// reason="off-map", because it counts a refusal and not units dropped.
	GOPOffGrid(track api.TrackID)

	// SegmentMissed reports that a track's deadline backstop fired: the segment
	// was completed short, with whatever samples had arrived by then, because
	// nothing closed it in the ordinary way (PKG-5).
	SegmentMissed(track api.TrackID, seg int64)

	// Reanchored reports that the channel opened a new Interval under a broken
	// anchor, and why as far as the anchoring stage could tell (#759). The
	// counter is what an operator reads to confirm a re-anchor happened, and
	// how many times, without grepping the timeline for it; the cause is what
	// lets a rule read a rebind apart from an encoder restart.
	Reanchored(intervalID uint64, cause timing.ReanchorCause)

	// IngestClockSkew reports signed PTS-derived grid time minus arrival time.
	IngestClockSkew(track api.TrackID, skew time.Duration)

	// AVDrift reports the absolute difference between the reference audio's and
	// video's grid-minus-arrival skews measured by the timing stage, the audio's
	// read on its PTS and the video's on its DTS.
	AVDrift(drift time.Duration)

	// TrackOffset reports how far the node placed a track off the channel's
	// timing reference track, later positive (#2356): from the timing stage's
	// maps on an arrival-time anchor, from the hls-pull door's move off each
	// track's PDT on the hls-program-date-time anchor. The reference reads 0.
	TrackOffset(track api.TrackID, offset time.Duration)

	// PTSResidual, FrameNoise and JumpWithinNoise are the input's shape on a
	// video track, reported by the timing stage and never acted on (#1259,
	// epic #1254 decision 15): a placed frame's signed distance from its
	// lattice slot, the frame-to-frame noise σ of those distances, and a jump
	// the stage judged that the noise band would have absorbed.
	PTSResidual(track api.TrackID, residual time.Duration)
	FrameNoise(track api.TrackID, sigma time.Duration)
	JumpWithinNoise(track api.TrackID)

	// TimingInvariantViolated adds n to the judgements at which the timing
	// stage's state broke an invariant (#1678): after each unit forward takes,
	// and once when the stage stops (abandon, #1763). Reported only by a node
	// with node.timingInvariants on, at 0 for every invariant as each stage
	// starts.
	TimingInvariantViolated(invariant string, n int)

	// OutputIdentityViolated reports a position the packager wrote that broke
	// one of the output's identities with no timeline row recording why
	// (#1259): its tfdt is not the previous one plus that position's duration,
	// or its media is more than a frame off the EXTINF its row states.
	OutputIdentityViolated(track api.TrackID, identity string)

	// IngestJitter reports an RTP input's RFC 3550 interarrival estimate.
	IngestJitter(input string, jitter time.Duration)

	// MuxDelay reports one mux delay a transport-stream input's demux measured:
	// a video frame's PTS less the PCR last read before its PES start (MON-17).
	MuxDelay(input string, delay time.Duration)

	// InputActive reports which leg of a redundant group is carrying the
	// channel (ING-13, m3-contribution AD-5). It is called once per input when
	// the arbiter is built and twice per switch, so the series is bounded by
	// the input count and carries nothing per switch (MON-12).
	//
	// Every input of the group and not only the live one, because a gauge that
	// only existed for the active leg would be a series that appeared and
	// disappeared under a label — and "which input is live" is a question a
	// dashboard asks by comparing the group, not by looking for an absence.
	InputActive(input string, active bool)

	// DTSRecurred reports one reading that the key a redundant group's merge
	// continues a switch by, DTS equality inside its window, was not unique on
	// a track (internal/ingest's continuity, #1096): a DTS the trunk carried
	// twice inside the window, switch or not, or a leg taking over with two
	// copies of the trunk's last unit. input is the leg
	// that forwarded the unit, or the leg taking over. Bounded by inputs ×
	// tracks (MON-12).
	DTSRecurred(input string, track api.TrackID)

	// IngestRate reports what is arriving on one input over the meter's window:
	// bits per second, datagrams per second, and the instant the window closed
	// (MON-3). The instant travels with the numbers because a silent input
	// publishes no further reading and the last one stands — which is what
	// separates an input arriving at zero from an input that is not arriving.
	IngestRate(input string, bits, packets float64, at time.Time)

	// DialRejected reports one dial this node made that the peer answered with
	// a rejection (#272). reason is internal/ingest's closed vocabulary over
	// the protocol's reject codes (MON-12), never the peer's own string.
	DialRejected(input, reason string)

	// FetchFailed reports one request an hls-pull input made that the origin
	// did not serve (ADR-0015). object and reason are internal/ingest's closed
	// vocabularies (MON-12).
	FetchFailed(input, object, reason string)

	// Hedged reports one hls-pull request with no headers after T/2 that was
	// sent again on a new connection (ADR-0015). object and answered are
	// internal/ingest's closed vocabularies (MON-12).
	Hedged(input, object, outcome string)

	// SRTLatency reports the TSBPD delay one SRT input's connection negotiated,
	// once per connection (#272). It is the larger of the two ends' values, so
	// it can differ from what this node configured.
	SRTLatency(input string, latency time.Duration)

	// UDPReceiveBuffer reports the receive buffer one UDP or RTP input's socket
	// holds, as the kernel reads it back, at each bind (#2266).
	UDPReceiveBuffer(input string, granted int)

	// SRTConnection hands over how to read one SRT input's live connection's
	// own statistics when the connection opens (MON-17), and returns what its
	// close calls to take that read back. The read is called at scrape time,
	// under the lock this call takes.
	SRTConnection(input string, read func() ingest.SRTStats) (closed func())

	// OneWayLatency reports one arrival less the sender's wall clock the
	// packet carried, from an RTCP sender report or a prft box (MON-17).
	OneWayLatency(input, source string, latency time.Duration)

	// Reordered reports RTP packets recovered by the bounded reorder window.
	Reordered(input string, n int)

	// FormatChanged reports parameter-set changes after a track's opening epoch.
	FormatChanged(track api.TrackID, n int)

	// FormatAdopted reports what the channel *did* about a format change, which
	// is the question FormatChanged cannot answer: it is counted at the ingest
	// edge, where the outcome is not yet decided (ADR-0008, m3-contribution
	// AD-8). The vocabulary is closed at three values (MON-12).
	FormatAdopted(track api.TrackID, outcome Adoption)

	// SegmentFilled reports that the generator, rather than the ingest, produced
	// the track's segment (GEN-4).
	//
	// Per track and a counter, because both halves answer a question the channel
	// state cannot. FILLER says every track is on slate right now; DEGRADED says
	// some are, and this says which — the same division open_origin_track_missing
	// draws for the same reason. And a count rather than a gauge because "how
	// much of what this channel published today was slate" is what an operator
	// reconciles an outage against afterwards, when nothing is filled any more.
	//
	// It is also what ARC-2's read side is measured against: a filler segment is
	// never archived, so this counter and the archive's own totals are expected
	// to disagree by exactly this much.
	SegmentFilled(track api.TrackID, seg int64)

	// ServiceObserved reports the service description an SDT published for this
	// channel's stream: the service_id, and the two names beside it (DEMUX-6,
	// MON-5).
	//
	// The instant is a parameter rather than a clock read here for the reason
	// SegmentProduced's is: it is the producer's, so freshness is measured on
	// the same time source the channel runs on. It matters more here than
	// anywhere else on this interface, because a stream that stops carrying an
	// SDT leaves its last section behind and the instant is the only thing that
	// separates "the service is called this" from "was called this".
	//
	// The names are free text off the network. They are bounded and stripped of
	// control characters on their way in (sanitise), and they never become a
	// metric label: this interface is the seam a stage reports through, and what
	// becomes a series is this package's decision, which is the whole of MON-12.
	ServiceObserved(id uint16, name, provider string, at time.Time)

	// ThumbnailFailed counts n blank thumbnail tiles under one reason: a
	// decode that failed, under preview's reasons, or a tile the stage's queue
	// had no room for, under "queue" (PKG-12, #481). The stage reports every
	// reason with n zero when a Configuration opens on a channel that declares
	// thumbnails, so each series is present from zero. It is not DroppedOn: a
	// blank tile discards no media unit.
	ThumbnailFailed(reason string, n int)

	// FillerExceeded reports whether the channel has been wholly on filler for
	// longer than its configured maximum (GEN-7), which is the point the channel
	// is declared dead.
	//
	// A gauge rather than a counter, because what an operator pages on is a
	// channel that is still like this and not one that once was — a counter would
	// keep firing after the input came back. It is separate from the FILLER
	// state's own time-in-state series for the reason the threshold is
	// configurable at all: how long is too long is a judgement made once, in the
	// channel document, and an alert rule that had to restate it would be a
	// second place to keep in step with it.
	FillerExceeded(exceeded bool)
}

// Health holds the packager-health SLIs for every channel on the node and turns
// them into series when Prometheus scrapes.
//
// It is one object rather than one per channel because the collector has to walk
// every channel in one Collect, and because forgetting a channel has to be a
// single act — a per-channel collector would have to be unregistered, which is the
// stale-series problem again in a different shape.
//
// It plays a second role, below Channel: it is also the concrete type that
// satisfies store.Reporter, the store's own narrow interface for its janitor's
// three series (partition.go). That interface is shaped differently from this
// package's own Reporter — store.Reporter's methods carry an api.TrackRef and
// answer for the whole node in one call, because the store is node-wide and
// names a channel by looking inside the ref, while a media stage's Reporter is
// handed out pre-scoped to one channel by Channel below. Health is what both
// shapes resolve to: it already holds every channel, so there is nothing a
// second, per-channel handle onto it would buy that a channel-keyed method on
// this type does not already give the store for free. The three methods live
// beside Channel's rather than on channelReporter for exactly that reason — the
// store never receives a per-channel handle, only this one, channel-keying
// itself out of api.TrackRef on every call.
type Health struct {
	clk timing.Clock

	mu       sync.RWMutex
	channels map[api.ChannelID]*channelHealth

	// doorRefusals is the one node-level fact this store holds, and it is here
	// rather than in channelHealth because a contribution door is not a
	// channel's (m3-contribution AD-4, AD-9): the door is bound by the node,
	// it outlives and predates every channel routed through it, and a
	// connection refused at admission has not named a channel it could be
	// counted against — a hostile one never will.
	//
	// So it is keyed by transport and reason and nothing else, which is also
	// what MON-12 asks of it: both halves are closed vocabularies
	// internal/ingest declares, and neither is a string the peer chose.
	doorRefusals map[doorRefusal]int64

	// segmentsRecovered is the other node-level fact: what the start-up sweep
	// recovered from footerless spill packs, which belong to no TrackRef the
	// sweep can name (SpillSegmentsRecovered).
	segmentsRecovered int64
}

// doorRefusal is one cell of open_origin_ingest_refusals_total: which door, and
// which of the reasons that door may refuse for.
//
// A struct key rather than two nested maps, because every use of it walks the
// whole set and nothing ever asks for one door's refusals alone.
type doorRefusal struct{ transport, reason string }

type channelHealth struct {
	state      api.ChannelState
	stateSince time.Time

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

	// filled counts the segments the generator produced for each track. Absent
	// until the first one, like refused and missed: a zero on every healthy
	// channel would bury the one that is on slate.
	filled map[api.TrackID]int64

	// fillerExceeded is whether this channel has outrun its max-filler duration.
	// A plain bool rather than an instant to subtract from: the detector owns
	// that arithmetic, against the clock the channel actually runs on, and
	// re-deriving the verdict here from a second clock is how one question grows
	// two answers.
	fillerExceeded bool

	// missing is the declared tracks and whether each is currently producing. It
	// carries an entry per declared track from the moment a Configuration opens,
	// because the track set is known then and a present track's zero is a fact
	// rather than an absence.
	missing map[api.TrackID]bool

	// anchor is how this channel's grid was pinned. Empty until a generation
	// has opened, because before then the channel has no anchor to describe.
	anchor string

	// anchorDeterministic is whether the anchor the channel is actually running
	// on is reproducible on another node — reported beside the word rather than
	// derived from it, see Reporter.Anchored.
	anchorDeterministic bool

	// dropped and depth are the per-edge NFR-3 evidence. Unlike the freshness
	// map, both carry a zero for every declared edge from the moment a channel
	// exists: "nothing has been dropped" is the assertion the trunk edge is there
	// to make, and an absent series could not make it. dropped is per track as
	// well (#768): a transport edge holds one entry, under "", and a stage edge
	// one per track the open Configuration declares, at zero until something is
	// dropped (Open).
	dropped map[Edge]map[api.TrackID]int64
	depth   map[Edge]int64

	// implausible and missed are per-track counters, absent until the first
	// occurrence like refused: a healthy track must not grow a zero series that
	// buries the one track that is losing spans.
	implausible map[api.TrackID]int64

	// dtsRepeats is DTSRepeated's, apart from implausible because the stage
	// passed the units on (#1786), and absent until the first like it.
	dtsRepeats map[api.TrackID]int64

	// unanchorable is refuse's own series, apart from implausible for the
	// reason the two counters are apart (#233): one says the feed's timestamps
	// disagree with when they arrived, the other says they agree with each
	// other and this node dropped the media anyway. It is exported under
	// reason="off-map", and gopOffGrid, GOPOffGrid's, under
	// reason="gop-off-grid" on the same series (#1640).
	unanchorable map[api.TrackID]int64
	gopOffGrid   map[api.TrackID]int64
	missed       map[api.TrackID]int64

	// reanchors is channel-scoped rather than per-track: a re-anchor is the
	// channel's Interval boundary, not a fact about one rendition. Per cause,
	// every cause from zero (zeroCauses).
	reanchors map[timing.ReanchorCause]int64
	clockSkew map[api.TrackID]time.Duration

	// residuals, frameNoise and jumpsWithinNoise are the input's shape on each
	// declared video track (#1259), present at zero from the stage's first
	// report (FrameNoise at 0), which is how a video track is told from an
	// audio one here. identityViolations is every declared track's, at zero
	// for each identity from Open (MON-11's first-increment trap).
	residuals          map[api.TrackID]*residualHistogram
	frameNoise         map[api.TrackID]time.Duration
	jumpsWithinNoise   map[api.TrackID]int64
	identityViolations map[api.TrackID]map[string]int64

	// invariantViolations is per invariant, channel-scoped like reanchors: the
	// stage's state is the channel's. Absent unless node.timingInvariants is
	// on, and then present at zero from the stage's start (#1678).
	invariantViolations map[string]int64

	// thumbnailFailures is per reason, channel-scoped like reanchors: a
	// channel has one image track. Present from the stage's first report,
	// which it makes at zero (ThumbnailFailed).
	thumbnailFailures map[string]int64

	avDrift      time.Duration
	hasAVDrift   bool
	trackOffset  map[api.TrackID]time.Duration
	ingestJitter map[string]time.Duration
	inputActive  map[string]bool
	reordered    map[string]int64

	// muxDelays is per input, absent until the input's first measured frame
	// (MuxDelay).
	muxDelays map[string]*muxDelayHistogram

	// dtsRecurrences is per input and per track, absent until the first
	// reading (DTSRecurred).
	dtsRecurrences map[string]map[api.TrackID]int64

	// ingestRate is the last arrival reading per input, with the instant its
	// window closed. It is a reading and not a rate held live: nothing here
	// re-derives it against a second clock, for the reason fillerExceeded is a
	// bool rather than an instant to subtract from.
	ingestRate map[string]InputRate

	// dialRejections is per input and per reason, absent until the first
	// rejection for refused's reason; srtLatency is the latency each SRT
	// input's most recent connection negotiated, absent until its first one
	// (#272).
	dialRejections map[string]map[string]int64
	srtLatency     map[string]time.Duration

	// udpBuffer is each UDP or RTP input's socket receive buffer as the
	// kernel read it back at its last bind, absent until its first (#2266).
	udpBuffer map[string]int

	// srt is each SRT input's connection statistics (SRTConnection), absent
	// until its first connection; oneWay is the last one-way latency per input
	// and source (OneWayLatency), absent until the first reading.
	srt    map[string]*srtReading
	oneWay map[string]map[string]time.Duration

	// fetchFailures is per input, then per object and reason, absent until the
	// input's first failed request (FetchFailed, #1248).
	fetchFailures map[string]map[fetchFailure]int64

	// hedges is per input, then per object and outcome, absent until the input's
	// first hedged request (Hedged).
	hedges map[string]map[hedgeOutcome]int64

	// A format change is detected by one input's demux session on one track.
	// Keeping that scope identifies which independently encoded ladder leg moved.
	formatChanges map[api.TrackID]int64

	// adoptions is what the channel did about each of them, per track and per
	// outcome, absent until the first one for refused's reason.
	adoptions map[api.TrackID]map[Adoption]int64

	// resident and evictions are the janitor's own two per-track series
	// (internal/store/partition.go). resident is a gauge — zero is a real
	// answer once a sweep has run, the same "present track's zero is a fact"
	// reasoning missing takes — while evictions follows refused and missed:
	// absent until the first eviction, because a healthy track must not grow
	// a zero series that buries the one that is actually losing segments.
	//
	// resident is kept per Configuration and exported as the sum, because a
	// reconfiguration that keeps a track's id leaves two namespaces under one
	// {channel, track} for a window, each sweep reporting its own (#786).
	resident  map[api.TrackID]map[api.ConfigID]int64
	evictions map[api.TrackID]int64

	// heldByCommit is the partitions the ring keeps past its hot tail because
	// their pack's commit has not settled (#2322), per Configuration for
	// resident's reason. It is reported only with a spill tier attached.
	heldByCommit map[api.TrackID]map[api.ConfigID]int64

	// spillResident, packs and packsRefused are the disk tier's own three
	// per-track series (internal/store/spill.go). spillResident is a gauge and
	// carries a zero once the tier has looked at the track at all, for
	// resident's reason: "this track has no packs" is a fact about a
	// configured spill tier, and absent instead would be indistinguishable
	// from no spill tier at all. The two counters follow evictions: absent
	// until the first occurrence, so a fleet of healthy tracks does not bury
	// the one whose volume is full. spillResident is per Configuration for
	// resident's reason.
	spillResident map[api.TrackID]map[api.ConfigID]int64
	packs         map[api.TrackID]int64
	packsRefused  map[api.TrackID]int64

	// spillReadFailures is reads the disk tier could not answer for a reason
	// other than a miss (#570), absent until the first for packsRefused's
	// reason.
	spillReadFailures map[api.TrackID]int64

	// declared is the tracks the Configuration this channel's stages last
	// opened declares (Open). Released keeps a released namespace's store
	// counters for a track in it, because the live namespace reports under the
	// same channel and track (#579).
	declared []api.TrackID

	// service is what the multiplex publishes about this channel — the SDT's
	// identity and names (DEMUX-6, MON-5).
	//
	// A pointer, because "no SDT has ever arrived on this channel" and "an SDT
	// arrived saying nothing" are different facts and only the second one has an
	// instant. That is the same absent-beats-zero rule produced and refused are
	// on, drawn one level up: a zero-valued struct here would surface as a
	// present-and-empty block, which is precisely what /api/streams must not
	// serve.
	//
	// Nothing expires it. How old is too old is a rendering decision, made
	// against the instant it carries and the instant the snapshot was taken —
	// never against a clock read while the response is being written.
	service *serviceReading

	// timeShiftDepth is the janitor's one channel-scoped series: the depth its
	// retention arithmetic keeps the node to, which is not a reading of what
	// the tiers hold. hasTimeShiftDepth gates it the way anchor's own emptiness
	// does — absent until eviction is configured for this channel and at least
	// one partition has rolled, because before that there is no depth to
	// report, predicted or otherwise.
	timeShiftDepth    time.Duration
	hasTimeShiftDepth bool
}

// NewHealth builds the SLI store over the node's clock.
func NewHealth(clk timing.Clock) *Health {
	return &Health{
		clk:          clk,
		channels:     map[api.ChannelID]*channelHealth{},
		doorRefusals: map[doorRefusal]int64{},
	}
}

// Channel returns the Reporter one channel's stages write through. Calling it
// twice for one channel returns two handles onto the same state, which is what a
// restart needs: the channel's series continue across a supervised rebuild rather
// than resetting.
//
// Nothing here ends a channel's series. Open cuts them back to the Configuration
// a stage build opens, and Forget drops a channel the hub has removed (#572).
func (h *Health) Channel(id api.ChannelID) Reporter {
	h.mu.Lock()
	defer h.mu.Unlock()

	if _, known := h.channels[id]; !known {
		channel := &channelHealth{
			state:        ChannelStopped,
			stateSince:   h.clk.Now(),
			produced:     map[api.TrackID]time.Time{},
			segments:     map[api.TrackID]int64{},
			refused:      map[api.TrackID]int64{},
			missing:      map[api.TrackID]bool{},
			dropped:      map[Edge]map[api.TrackID]int64{},
			depth:        map[Edge]int64{},
			implausible:  map[api.TrackID]int64{},
			dtsRepeats:   map[api.TrackID]int64{},
			unanchorable: map[api.TrackID]int64{},
			gopOffGrid:   map[api.TrackID]int64{},
			missed:       map[api.TrackID]int64{},
			clockSkew:    map[api.TrackID]time.Duration{},
			trackOffset:  map[api.TrackID]time.Duration{},
			reanchors:    zeroCauses(),

			residuals:          map[api.TrackID]*residualHistogram{},
			frameNoise:         map[api.TrackID]time.Duration{},
			jumpsWithinNoise:   map[api.TrackID]int64{},
			identityViolations: map[api.TrackID]map[string]int64{},

			invariantViolations: map[string]int64{},

			thumbnailFailures: map[string]int64{},

			ingestJitter:   map[string]time.Duration{},
			inputActive:    map[string]bool{},
			muxDelays:      map[string]*muxDelayHistogram{},
			ingestRate:     map[string]InputRate{},
			dialRejections: map[string]map[string]int64{},
			fetchFailures:  map[string]map[fetchFailure]int64{},
			hedges:         map[string]map[hedgeOutcome]int64{},
			srtLatency:     map[string]time.Duration{},
			udpBuffer:      map[string]int{},
			srt:            map[string]*srtReading{},
			oneWay:         map[string]map[string]time.Duration{},
			reordered:      map[string]int64{},
			dtsRecurrences: map[string]map[api.TrackID]int64{},
			formatChanges:  map[api.TrackID]int64{},
			adoptions:      map[api.TrackID]map[Adoption]int64{},
			resident:       map[api.TrackID]map[api.ConfigID]int64{},
			evictions:      map[api.TrackID]int64{},
			heldByCommit:   map[api.TrackID]map[api.ConfigID]int64{},

			spillResident:     map[api.TrackID]map[api.ConfigID]int64{},
			packs:             map[api.TrackID]int64{},
			packsRefused:      map[api.TrackID]int64{},
			spillReadFailures: map[api.TrackID]int64{},
		}
		for _, edge := range AllEdges() {
			channel.dropped[edge] = map[api.TrackID]int64{}
			if !slices.Contains(StageEdges(), edge) {
				channel.dropped[edge][""] = 0
			}
			channel.depth[edge] = 0
		}
		h.channels[id] = channel
	}
	return channelReporter{health: h, channel: id}
}

// Open is Channel for a stage build of one Configuration: the same handle, with
// every per-track and per-input series cut back to the tracks and inputs that
// Configuration declares (#572).
//
// A supervised rebuild opens the Configuration it already ran, so nothing is cut
// and its series continue as Channel promises. A restart onto a Configuration
// that dropped a rendition or renamed an input forgets the one it dropped — and
// it has to, because readiness requires every track in Freshness to be inside
// the bound, so a track that can never produce again would hold its channel
// unhealthy for the life of the process and page A5 for it.
//
// The channel-scoped readings (state, anchor, the SDT readout, the
// transport edges' counters, every edge's depth) are not keyed by a track or an
// input and are left alone. A stage edge's counters are, and get a zero for
// each declared track (#768). The exceptions are the thumbnail-failures
// family, which describes an optional feature: a Configuration without
// thumbnails drops it, and one with them keeps its counts (#1140); and the A/V
// drift gauge, which is the latest reading of a stage now replaced and which an
// inherited-timeline stage never makes again, so it is dropped until the new
// stage places both reference tracks (#1672); and the track offset gauge, for
// the same reason, dropped until the new stage places each track (#2356); and
// which leg of a redundant group carries, dropped until the new stage's
// arbiter reports its legs, and never reported by a stage with no standby
// (#2471).
func (h *Health) Open(id api.ChannelID, tracks []api.TrackID, inputs []string, thumbnails bool) Reporter {
	reporter := h.Channel(id)
	h.edit(id, func(c *channelHealth) {
		c.declared = slices.Clone(tracks)
		for _, series := range []map[api.TrackID]int64{
			c.segments, c.refused, c.filled, c.implausible, c.dtsRepeats, c.unanchorable, c.gopOffGrid, c.missed,
			c.formatChanges, c.evictions,
			c.packs, c.packsRefused, c.spillReadFailures,
		} {
			retain(series, tracks)
		}
		retain(c.resident, tracks)
		retain(c.heldByCommit, tracks)
		retain(c.spillResident, tracks)
		retain(c.produced, tracks)
		retain(c.missing, tracks)
		retain(c.clockSkew, tracks)
		retain(c.adoptions, tracks)
		retain(c.residuals, tracks)
		retain(c.frameNoise, tracks)
		retain(c.jumpsWithinNoise, tracks)
		retain(c.identityViolations, tracks)
		for _, track := range tracks {
			if c.identityViolations[track] == nil {
				c.identityViolations[track] = map[string]int64{}
			}
			for _, identity := range packager.Identities() {
				c.identityViolations[track][identity] += 0
			}
		}
		// A stage edge's series is one per declared track, always (#768).
		// track="" is kept: only ts-ingest has one, its allowlist drops, which
		// are no track's and are not cut by a reopen (#826).
		for _, edge := range StageEdges() {
			retain(c.dropped[edge], append(slices.Clone(tracks), ""))
			for _, track := range tracks {
				c.dropped[edge][track] += 0
			}
		}

		retain(c.reordered, inputs)
		retain(c.ingestJitter, inputs)
		retain(c.muxDelays, inputs)
		// Cleared, not retained: the redundancy arbiter a stage builds after
		// this reports every leg again, and a stage with no standby builds
		// none, so a retained leg would say a group no longer declared still
		// chooses (#2471).
		clear(c.inputActive)
		retain(c.ingestRate, inputs)
		retain(c.dialRejections, inputs)
		retain(c.fetchFailures, inputs)
		retain(c.hedges, inputs)
		retain(c.srtLatency, inputs)
		retain(c.udpBuffer, inputs)
		retain(c.srt, inputs)
		retain(c.oneWay, inputs)
		retain(c.dtsRecurrences, inputs)
		for _, byTrack := range c.dtsRecurrences {
			retain(byTrack, tracks)
		}

		if !thumbnails {
			clear(c.thumbnailFailures)
		}
		c.avDrift, c.hasAVDrift = 0, false
		clear(c.trackOffset)
	})
	return reporter
}

// Forget drops a channel and every series under it. The composition root calls
// it for each channel a reapply takes down without rebuilding — one the
// generation removed, or one it no longer admits (hub.Options.Forget) — so a
// removed channel leaves /readyz, /api/streams and the scrape rather than
// freezing in all three at its last reading (#572).
//
// A rejected channel keeps its lifecycle and its reason, because those are the
// hub's and /api/streams reads them from the hub; what goes is the content
// reading behind them, which describes a pipeline that no longer runs. A handle
// a stage still holds writes nothing afterwards, because edit is a no-op for an
// unknown channel.
func (h *Health) Forget(id api.ChannelID) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.channels, id)
}

// Carrying is whether each input of a channel's redundant group carries it now,
// as InputActive last reported; nil for a channel with no group, or a nil store.
func (h *Health) Carrying(id api.ChannelID) map[string]bool {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if channel, known := h.channels[id]; known && len(channel.inputActive) > 0 {
		return maps.Clone(channel.inputActive)
	}
	return nil
}

// retain deletes every key of series that keep does not name.
func retain[K comparable, V any](series map[K]V, keep []K) {
	maps.DeleteFunc(series, func(key K, _ V) bool { return !slices.Contains(keep, key) })
}

// channelReporter is one channel's write handle. It carries no state of its own,
// so a stage holding one across a restart cannot resurrect a stale reading.
type channelReporter struct {
	health  *Health
	channel api.ChannelID
}

var _ Reporter = channelReporter{}

// edit applies f to this channel's SLI state under the store's lock. Every
// Reporter method is one fact recorded; this is the lock-and-lookup they share.
// An unknown channel is a no-op, so a stale handle cannot resurrect series.
func (r channelReporter) edit(f func(*channelHealth)) {
	r.health.edit(r.channel, f)
}

// edit is the channel-keyed form the store-facing methods use: the store names
// the channel per call (out of an api.TrackRef) instead of holding a handle.
func (h *Health) edit(id api.ChannelID, f func(*channelHealth)) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if channel, known := h.channels[id]; known {
		f(channel)
	}
}

func (r channelReporter) SegmentProduced(track api.TrackID, _ int64, at time.Time) {
	r.edit(func(c *channelHealth) {
		c.produced[track] = at
		c.segments[track]++
	})
}

func (r channelReporter) SegmentRefused(track api.TrackID, _ int64, _ error) {
	r.edit(func(c *channelHealth) { c.refused[track]++ })
}

func (r channelReporter) State(s api.ChannelState) {
	r.edit(func(c *channelHealth) {
		if c.state != s {
			c.state = s
			c.stateSince = r.health.clk.Now()
		}
	})
}

func (r channelReporter) TrackMissing(track api.TrackID, missing bool) {
	r.edit(func(c *channelHealth) { c.missing[track] = missing })
}

func (r channelReporter) SegmentFilled(track api.TrackID, _ int64) {
	r.edit(func(c *channelHealth) {
		if c.filled == nil {
			c.filled = map[api.TrackID]int64{}
		}
		c.filled[track]++
	})
}

func (r channelReporter) FillerExceeded(exceeded bool) {
	r.edit(func(c *channelHealth) { c.fillerExceeded = exceeded })
}

func (r channelReporter) Anchored(source string, deterministic bool) {
	r.edit(func(c *channelHealth) { c.anchor, c.anchorDeterministic = source, deterministic })
}

func (r channelReporter) Dropped(edge Edge, n int) {
	r.DroppedOn(edge, "", n)
}

func (r channelReporter) DroppedOn(edge Edge, track api.TrackID, n int) {
	if n <= 0 {
		return
	}
	r.edit(func(c *channelHealth) {
		if c.dropped[edge] == nil {
			c.dropped[edge] = map[api.TrackID]int64{}
		}
		c.dropped[edge][track] += int64(n)
	})
}

func (r channelReporter) QueueDepth(edge Edge, depth int) {
	r.edit(func(c *channelHealth) { c.depth[edge] = int64(depth) })
}

func (r channelReporter) PTSImplausible(track api.TrackID, _ int64) {
	r.edit(func(c *channelHealth) { c.implausible[track]++ })
}

func (r channelReporter) DTSRepeated(track api.TrackID) {
	r.edit(func(c *channelHealth) { c.dtsRepeats[track]++ })
}

func (r channelReporter) UnitsUnanchorable(track api.TrackID, _ int64) {
	r.edit(func(c *channelHealth) { c.unanchorable[track]++ })
}

func (r channelReporter) GOPOffGrid(track api.TrackID) {
	r.edit(func(c *channelHealth) { c.gopOffGrid[track]++ })
}

func (r channelReporter) SegmentMissed(track api.TrackID, _ int64) {
	r.edit(func(c *channelHealth) { c.missed[track]++ })
}

// zeroCauses is a channel's re-anchor counts before its first: every cause
// the stage names, at zero, so each is exported from the channel's first
// scrape (MON-11).
func zeroCauses() map[timing.ReanchorCause]int64 {
	counts := map[timing.ReanchorCause]int64{}
	for _, cause := range timing.ReanchorCauses() {
		counts[cause] = 0
	}
	return counts
}

// ThumbnailFailed counts blank thumbnail tiles under their reason.
func (r channelReporter) ThumbnailFailed(reason string, n int) {
	r.edit(func(c *channelHealth) { c.thumbnailFailures[reason] += int64(n) })
}

// Reanchored counts a re-anchor under its cause. One with none is the
// anchoring stage's promise broken (#759), which the sink says as an ERROR
// naming the channel and the track; it is counted under timeline, so the label
// set stays the stage's (D4.5 on #955).
func (r channelReporter) Reanchored(_ uint64, cause timing.ReanchorCause) {
	if cause == "" {
		cause = timing.CauseTimeline
	}
	r.edit(func(c *channelHealth) { c.reanchors[cause]++ })
}

func (r channelReporter) IngestClockSkew(track api.TrackID, skew time.Duration) {
	r.edit(func(c *channelHealth) { c.clockSkew[track] = skew })
}

func (r channelReporter) AVDrift(drift time.Duration) {
	r.edit(func(c *channelHealth) { c.avDrift, c.hasAVDrift = drift, true })
}

func (r channelReporter) TrackOffset(track api.TrackID, offset time.Duration) {
	r.edit(func(c *channelHealth) { c.trackOffset[track] = offset })
}

func (r channelReporter) PTSResidual(track api.TrackID, residual time.Duration) {
	r.edit(func(c *channelHealth) { c.residualOf(track).observe(residual) })
}

func (r channelReporter) FrameNoise(track api.TrackID, sigma time.Duration) {
	r.edit(func(c *channelHealth) {
		c.residualOf(track)
		c.frameNoise[track] = sigma
	})
}

func (r channelReporter) JumpWithinNoise(track api.TrackID) {
	r.edit(func(c *channelHealth) {
		c.residualOf(track)
		c.jumpsWithinNoise[track]++
	})
}

func (r channelReporter) TimingInvariantViolated(invariant string, n int) {
	r.edit(func(c *channelHealth) { c.invariantViolations[invariant] += int64(n) })
}

func (r channelReporter) OutputIdentityViolated(track api.TrackID, identity string) {
	r.edit(func(c *channelHealth) {
		if c.identityViolations[track] == nil {
			c.identityViolations[track] = map[string]int64{}
		}
		c.identityViolations[track][identity]++
	})
}

// residualOf is a video track's residual histogram, made with its noise gauge
// and shadow counter at zero the first time the stage reports on the track, and
// kept across a supervised rebuild as every other series is.
func (c *channelHealth) residualOf(track api.TrackID) *residualHistogram {
	h := c.residuals[track]
	if h == nil {
		h = &residualHistogram{}
		c.residuals[track] = h
		c.frameNoise[track] += 0
		c.jumpsWithinNoise[track] += 0
	}
	return h
}

// ResidualBuckets are open_origin_ingest_pts_residual_seconds's upper bounds, in
// seconds (the user's decision of 2026-10-21 on #1259): the contract's 1 ms
// (RTMP's millisecond stamps) and half a frame (10 ms at 50 fps, 20 ms at 25),
// one frame at 25 fps (40 ms), and the edges between. The residual is the
// distance to the nearest frame slot, so it never exceeds half a frame and a
// step is not visible in it (docs/runbook.md, Reading the input's shape). Half
// a frame at 29.97 and 59.94 fps falls between edges and is read at the next
// one up (decision 6 on #1259).
var ResidualBuckets = [...]float64{0.0005, 0.001, 0.002, 0.005, 0.01, 0.02, 0.04}

// residualSides are the histogram's side label values: an early residual is
// negative, and 0 is late, so a clean feed fills side="late"'s first bucket.
var residualSides = [2]string{"early", "late"}

// residualHistogram is one track's residual distribution, per side, held as
// cumulative-ready bucket counts over ResidualBuckets.
type residualHistogram struct {
	buckets [2][len(ResidualBuckets)]uint64
	count   [2]uint64
	sum     [2]float64
}

func (h *residualHistogram) observe(residual time.Duration) {
	// 0 is late, as the band counts it: its edges are more than half a frame
	// early and a frame or more late, so an offset of 0 sits on its late side
	// (#1262; ADR-0012's note of 2026-10-28).
	side := 1
	if residual < 0 {
		side, residual = 0, -residual
	}
	seconds := residual.Seconds()
	for i, bound := range ResidualBuckets {
		if seconds <= bound {
			h.buckets[side][i]++
		}
	}
	h.count[side]++
	h.sum[side] += seconds
}

// side is one side's cumulative counts as the Prometheus client takes them.
func (h *residualHistogram) side(side int) (count uint64, sum float64, buckets map[float64]uint64) {
	buckets = make(map[float64]uint64, len(ResidualBuckets))
	for i, bound := range ResidualBuckets {
		buckets[bound] = h.buckets[side][i]
	}
	return h.count[side], h.sum[side], buckets
}

func (r channelReporter) IngestJitter(input string, jitter time.Duration) {
	r.edit(func(c *channelHealth) { c.ingestJitter[input] = jitter })
}

// muxDelayBuckets are open_origin_ingest_mux_delay_seconds's upper bounds, in
// seconds: 0.05 s steps from 0.1 to 2 s, the user's decision on #1662
// (2026-11-12). Each is a count of twentieths divided once, so 0.15 is the
// float 0.15 and not 3 × 0.05.
var muxDelayBuckets = func() []float64 {
	bounds := make([]float64, 0, 39)
	for twentieths := 2; twentieths <= 40; twentieths++ {
		bounds = append(bounds, float64(twentieths)/20)
	}
	return bounds
}()

// muxDelayHistogram is one input's mux delay distribution, held as
// cumulative-ready bucket counts over muxDelayBuckets.
type muxDelayHistogram struct {
	buckets []uint64
	count   uint64
	sum     float64
}

func (h *muxDelayHistogram) observe(delay time.Duration) {
	seconds := delay.Seconds()
	for i, bound := range muxDelayBuckets {
		if seconds <= bound {
			h.buckets[i]++
		}
	}
	h.count++
	h.sum += seconds
}

// cumulative is the counts as the Prometheus client takes them, in a map of its
// own: the client reads it after the collector has let go of the lock.
func (h *muxDelayHistogram) cumulative() (count uint64, sum float64, buckets map[float64]uint64) {
	buckets = make(map[float64]uint64, len(muxDelayBuckets))
	for i, bound := range muxDelayBuckets {
		buckets[bound] = h.buckets[i]
	}
	return h.count, h.sum, buckets
}

func (r channelReporter) MuxDelay(input string, delay time.Duration) {
	r.edit(func(c *channelHealth) {
		h := c.muxDelays[input]
		if h == nil {
			h = &muxDelayHistogram{buckets: make([]uint64, len(muxDelayBuckets))}
			c.muxDelays[input] = h
		}
		h.observe(delay)
	})
}

func (r channelReporter) InputActive(input string, active bool) {
	r.edit(func(c *channelHealth) { c.inputActive[input] = active })
}

func (r channelReporter) DTSRecurred(input string, track api.TrackID) {
	r.edit(func(c *channelHealth) {
		if c.dtsRecurrences[input] == nil {
			c.dtsRecurrences[input] = map[api.TrackID]int64{}
		}
		c.dtsRecurrences[input][track]++
	})
}

func (r channelReporter) IngestRate(input string, bits, packets float64, at time.Time) {
	r.edit(func(c *channelHealth) {
		c.ingestRate[input] = InputRate{Name: input, Bits: bits, Packets: packets, At: at}
	})
}

func (r channelReporter) DialRejected(input, reason string) {
	r.edit(func(c *channelHealth) {
		if c.dialRejections[input] == nil {
			c.dialRejections[input] = map[string]int64{}
		}
		c.dialRejections[input][reason]++
	})
}

// fetchFailure is one series of open_origin_pull_fetch_failures_total under its
// input: the object and the reason.
type fetchFailure struct{ object, reason string }

func (r channelReporter) FetchFailed(input, object, reason string) {
	r.edit(func(c *channelHealth) {
		if c.fetchFailures[input] == nil {
			c.fetchFailures[input] = map[fetchFailure]int64{}
		}
		c.fetchFailures[input][fetchFailure{object, reason}]++
	})
}

// hedgeOutcome is one series of open_origin_pull_hedges_total under its input:
// the object and which request answered.
type hedgeOutcome struct{ object, outcome string }

func (r channelReporter) Hedged(input, object, outcome string) {
	r.edit(func(c *channelHealth) {
		if c.hedges[input] == nil {
			c.hedges[input] = map[hedgeOutcome]int64{}
		}
		c.hedges[input][hedgeOutcome{object, outcome}]++
	})
}

func (r channelReporter) SRTLatency(input string, latency time.Duration) {
	r.edit(func(c *channelHealth) { c.srtLatency[input] = latency })
}

func (r channelReporter) UDPReceiveBuffer(input string, granted int) {
	r.edit(func(c *channelHealth) { c.udpBuffer[input] = granted })
}

// srtReading is one SRT input's statistics across its connections: the live
// connection, nil between connections, and the counts every closed connection
// ended on, so the exported counters only ever rise (MON-17).
type srtReading struct {
	live          *srtConnection
	dropped, lost uint64
}

// srtConnection is one connection's read. Its address is the connection's
// identity: a close takes back its own read and never a newer connection's.
type srtConnection struct{ read func() ingest.SRTStats }

// replace makes conn the live connection, nil for none, keeping the counts the
// one it replaces ended on.
func (s *srtReading) replace(conn *srtConnection) {
	if s.live != nil {
		last := s.live.read()
		s.dropped += last.Dropped
		s.lost += last.Lost
	}
	s.live = conn
}

// now is the statistics a scrape exports: the closed connections' counts plus
// the live one's, and whether a connection is live to give an RTT.
func (s *srtReading) now() (stats ingest.SRTStats, live bool) {
	if s.live != nil {
		stats, live = s.live.read(), true
	}
	stats.Dropped += s.dropped
	stats.Lost += s.lost
	return stats, live
}

// SRTConnection makes read the input's live connection. A connection's read is
// still safe after it closed, so the one replaced is read a last time and its
// counts kept: by the closing connection's own call, or by a new connection's
// if that came first. A close that comes after a newer connection registered,
// a reapply's leftover pipeline's (#771), finds its read already replaced and
// leaves the newer one alone.
func (r channelReporter) SRTConnection(input string, read func() ingest.SRTStats) (closed func()) {
	conn := &srtConnection{read: read}
	r.edit(func(c *channelHealth) {
		s := c.srt[input]
		if s == nil {
			s = &srtReading{}
			c.srt[input] = s
		}
		s.replace(conn)
	})
	return func() {
		r.edit(func(c *channelHealth) {
			if s := c.srt[input]; s != nil && s.live == conn {
				s.replace(nil)
			}
		})
	}
}

func (r channelReporter) OneWayLatency(input, source string, latency time.Duration) {
	r.edit(func(c *channelHealth) {
		if c.oneWay[input] == nil {
			c.oneWay[input] = map[string]time.Duration{}
		}
		c.oneWay[input][source] = latency
	})
}

func (r channelReporter) Reordered(input string, n int) {
	if n <= 0 {
		return
	}
	r.edit(func(c *channelHealth) { c.reordered[input] += int64(n) })
}

func (r channelReporter) FormatAdopted(track api.TrackID, outcome Adoption) {
	r.edit(func(c *channelHealth) {
		if c.adoptions[track] == nil {
			c.adoptions[track] = map[Adoption]int64{}
		}
		c.adoptions[track][outcome]++
	})
}

func (r channelReporter) FormatChanged(track api.TrackID, n int) {
	if n <= 0 {
		return
	}
	r.edit(func(c *channelHealth) { c.formatChanges[track] += int64(n) })
}

// The eight methods below are Health's other interface: internal/store's own
// narrow Reporter (Decision 6), satisfied directly rather than through a
// per-channel handle — see the doc comment on Health for why. Each keys the
// channel out of the api.TrackRef the store already had to build to identify
// the segments it evicted, rather than being handed one, because the store is
// node-wide and has no per-channel handle to be handed in the first place.
//
// The per-track ones key it through editTrack rather than edit, because a
// derived track raises no series here either.

// editTrack is that keying plus the one rule every per-track method below
// are under: an I-frame track (PKG-12's second mechanism) gets no series.
//
// It is the store's half of what fragmenter.reporter states for the packager's,
// and it has to be stated twice because the store cannot state it once: the
// store is name-blind by design, so a derived track writes partitions and packs
// under its own keys exactly like a declared one (AD-3) and reaches every method
// below. MON-12 is what makes that not merely redundant but wrong — one derived
// track per video rendition doubles the video side of a per-track family's
// cardinality on every ladder. One place rather than five spellings, for the
// reason internal/iframe exists at all: the next family added here inherits the
// rule instead of having to remember it.
//
// A thumbnail track gets none either, for the same cardinality (PKG-12's rule
// for production rows): it is a derived sibling, not a rendition.
func (h *Health) editTrack(ref api.TrackRef, f func(*channelHealth)) {
	switch _, kind := iframe.ParentOf(ref.Track); kind {
	case iframe.KindIFrame, iframe.KindThumbnail:
		return
	case iframe.KindNone:
	}
	h.edit(ref.Channel, f)
}

// PartitionEvicted records the janitor's own eviction count. A zero-segment
// eviction — a partition the track never wrote into — moves nothing: the
// same "n <= 0 means nothing happened" reading Dropped already gives, and for
// the same reason an alert should not have to explain a counter that ticks on
// partitions with nothing in them.
func (h *Health) PartitionEvicted(ref api.TrackRef, _ int64, segments int) {
	if segments <= 0 {
		return
	}
	h.editTrack(ref, func(c *channelHealth) { c.evictions[ref.Track] += int64(segments) })
}

// Resident records the ring fill right after a sweep. Unlike evictions, a
// zero here is written: once the janitor has run for a track at all, "this
// track's ring currently holds nothing" is itself the fact worth a memory
// graph seeing, not an absence of one.
func (h *Health) Resident(ref api.TrackRef, segments int) {
	h.editTrack(ref, func(c *channelHealth) { setNamespace(c.resident, ref, int64(segments)) })
}

// HeldByCommit records the partitions the ring keeps past its hot tail
// because their pack's commit has not settled (#2322). A zero is written, as
// for Resident: it is the steady state, and the reading a stalled commit moves.
func (h *Health) HeldByCommit(ref api.TrackRef, partitions int) {
	h.editTrack(ref, func(c *channelHealth) { setNamespace(c.heldByCommit, ref, int64(partitions)) })
}

// setNamespace sets one namespace's figure of a per-Configuration gauge.
func setNamespace(series map[api.TrackID]map[api.ConfigID]int64, ref api.TrackRef, value int64) {
	if series[ref.Track] == nil {
		series[ref.Track] = map[api.ConfigID]int64{}
	}
	series[ref.Track][ref.ConfigID] = value
}

// releaseNamespace deletes one namespace's figure, and the track's entry with
// its last one: a track no namespace reports for has no series (#579).
func releaseNamespace(series map[api.TrackID]map[api.ConfigID]int64, ref api.TrackRef) {
	delete(series[ref.Track], ref.ConfigID)
	if len(series[ref.Track]) == 0 {
		delete(series, ref.Track)
	}
}

// TimeShiftDepth records the depth this channel's retention arithmetic keeps
// the node to across its tiers — what window bought, not what the tiers were
// able to hold, so a refused pack does not move it. It is channel-scoped, not
// per-track, because it is the number a SIGHUP-driven window change is verified
// against as one figure per channel — the same granularity the manifest's own
// timeShiftBufferDepth reports at.
func (h *Health) TimeShiftDepth(channel api.ChannelID, depth time.Duration) {
	h.edit(channel, func(c *channelHealth) {
		c.timeShiftDepth = depth
		c.hasTimeShiftDepth = true
	})
}

// SpillResident records the bytes the disk tier holds for the track. It is
// set rather than added: the store reports a total it already keeps, so
// accumulating here would double-count every roll.
func (h *Health) SpillResident(ref api.TrackRef, bytes int64) {
	h.editTrack(ref, func(c *channelHealth) { setNamespace(c.spillResident, ref, bytes) })
}

// PackWritten records one committed pack. The byte count is not kept beside
// the counter: SpillResident already carries the total, and a second series
// summing pack sizes would be the same number arrived at differently — which
// is how two graphs disagree.
func (h *Health) PackWritten(ref api.TrackRef, _ int64, _ int64) {
	h.editTrack(ref, func(c *channelHealth) { c.packs[ref.Track]++ })
}

// PackRefused records one pack the disk tier would not write. This is the
// series that says a spill tier is degraded — the resident gauge beside it
// merely stops growing, which is also what a quiet channel looks like.
func (h *Health) PackRefused(ref api.TrackRef, _ int64) {
	h.editTrack(ref, func(c *channelHealth) { c.packsRefused[ref.Track]++ })
}

// SpillReadFailed records one read the disk tier could not answer for a reason
// other than a miss — a pack that does not read back (#570). The client got a
// 404 either way; this is the series that tells a failing volume from an
// evicted position.
func (h *Health) SpillReadFailed(ref api.TrackRef) {
	h.editTrack(ref, func(c *channelHealth) { c.spillReadFailures[ref.Track]++ })
}

// Released drops the store's series for a track whose namespace the store has
// forgotten (#579). The two resident gauges lose that namespace's share, and go
// with the track's last one (#786). The counters stay while the Configuration
// the channel last opened still declares the track: its live namespace counts
// under the same channel and track, so those series are still its. Until the
// release they stay, because the ring still holds that namespace's segments
// and the series say so.
func (h *Health) Released(ref api.TrackRef) {
	h.editTrack(ref, func(c *channelHealth) {
		releaseNamespace(c.resident, ref)
		releaseNamespace(c.heldByCommit, ref)
		releaseNamespace(c.spillResident, ref)
		if slices.Contains(c.declared, ref.Track) {
			return
		}
		for _, series := range []map[api.TrackID]int64{
			c.evictions, c.packs, c.packsRefused, c.spillReadFailures,
		} {
			delete(series, ref.Track)
		}
	})
}

// SpillSegmentsRecovered records the whole segments the start-up sweep kept out
// of a previous run's footerless spill packs (store.RecoveryReporter, #2261). It
// is node-level for DoorRefused's first two reasons: the sweep runs before any
// channel and knows directory names, not tracks.
func (h *Health) SpillSegmentsRecovered(segments int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.segmentsRecovered += int64(segments)
}

// DoorRefused records one connection a contribution door turned away, under the
// transport that refused it and the reason it refused for (ING-12,
// m3-contribution AD-9).
//
// It is a method on this type and not on the per-channel Reporter, which is the
// one place this file departs from the interface every media stage writes
// through. Three reasons, and they compound:
//
//   - The fact is not a channel's. A door is bound by the node and its
//     refusals happen before, after and between the channels routed through it;
//     a refusal at admission has usually not named a channel at all, and a
//     hostile connection never will. channelReporter.edit is a no-op for an
//     unknown channel, so routing this through it would silently discard
//     exactly the refusals that matter most.
//   - The composition root is the caller. All three doors are bound in
//     cmd/open-origin, which already holds this object and already asserts that
//     it satisfies store.Reporter in the same way — one more narrow interface
//     resolving to this type is the pattern and not an exception.
//   - Adding it to the Reporter interface would break every implementation of
//     that interface, which is what internal/channel's own recording fakes are.
//
// `door` is the transport name from #Address's vocabulary — "srt", "ertmp",
// "cmaf-ingest" — so the label and the document's own word for the transport
// are the same string. `reason` is a closed set internal/ingest declares.
// Neither is ever anything the peer supplied: one attacker who could choose a
// label value would be a thousand series (MON-12).
func (h *Health) DoorRefused(door, reason string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.doorRefusals[doorRefusal{transport: door, reason: reason}]++
}

// ContentHealth is one channel's content axis at one instant: what it is
// producing, and how long ago each of its tracks last landed a segment on the
// grid.
//
// It is the whole of what readiness reads (MON-14). Both halves have existed
// since M1 as Prometheus series and nothing in the product read either to decide
// anything; this type is what makes them a decision rather than a graph, and it
// deliberately adds no signal — AD-2 — because everything readiness needs was
// already being reported by the stages that report these two.
//
// The two halves disagree, and that is the point of carrying both. A channel on
// slate is FILLER with perfectly fresh segments: the state says the input is
// gone and the freshness says bytes are landing, and which of those readiness
// believes is exactly what the policy chooses. A channel whose every track has
// died is DEGRADED — not LIVE, see the constant above — with freshness climbing
// on every track, and there the two agree.
type ContentHealth struct {
	// State is the channel's content condition, ChannelStopped for a channel no
	// stage has reported on yet.
	State api.ChannelState

	// StateSince is when it entered that condition, zero for a channel no stage
	// has reported on. It is the instant and not the elapsed time, so every
	// reader subtracts it from the one instant At carries rather than from a
	// clock of its own — which is what stops two lines of one page disagreeing
	// about how long a channel has been on slate.
	StateSince time.Time

	// Freshness is now minus each track's last completed segment, measured on
	// the injected clock at the instant Content was called. A track with no
	// entry has never completed a segment, which is a different fact from a
	// freshness of zero and is kept different here for the reason the series
	// keeps it different: before the first segment, a zero would read as
	// perfectly fresh.
	Freshness map[api.TrackID]time.Duration

	// At is the instant this reading was taken, on the injected clock. It is
	// what the service block is judged stale against, and what the programme
	// block's schedule is asked at — so every channel in one response is judged
	// at one instant, and re-rendering the same snapshot twice cannot produce
	// two answers (MON-5).
	At time.Time

	// Service is what the multiplex last published about this channel's service,
	// nil when no SDT has been read on any of its inputs.
	Service *serviceReading

	// Declared is every track the channel's Configuration declares, with
	// whether each is currently producing. It carries an entry from the moment a
	// Configuration opens, so a declared track that has never produced is a
	// present false rather than an absence — which is the whole question the
	// page's "declared vs producing" line asks, and the one Freshness alone
	// cannot answer, because a track that has never landed a segment is simply
	// missing from it.
	Declared map[api.TrackID]bool

	// Filled is how many of each track's segments came from the generator rather
	// than the ingest (GEN-4), absent until a track's first filled segment for
	// the reason the series is: a zero on every healthy track would bury the one
	// channel that is on slate.
	Filled map[api.TrackID]int64

	// Inputs is the last arrival reading per input, in a stable order by name.
	// Empty for a channel whose inputs have never delivered a full window.
	Inputs []InputRate

	// SRTLatency is the TSBPD delay each SRT input's most recent connection
	// negotiated (#272), absent for an input that is not SRT or has not
	// connected yet.
	SRTLatency map[string]time.Duration
}

// InputRate is what one input was delivering when its meter's window last
// closed: bits per second, datagrams per second, and when that was (MON-3).
//
// The instant is carried rather than turned into an age here for the reason
// serviceReading's is: staleness is a rendering decision, made against the
// instant the snapshot was taken, and a reading judged against a clock read
// while the response is being written would let two fields of one page disagree
// about when they were read.
type InputRate struct {
	Name    string
	Bits    float64
	Packets float64
	At      time.Time
}

// Content returns the content axis for every channel the stages have reported
// on, computed against the injected clock — the same snapshot-at-read-time
// discipline the collector is on, and for the same two reasons: an answer cannot
// go stale, and a scripted clock that has not moved reports a freshness of zero
// rather than however long the test itself took.
//
// A nil receiver returns nil rather than panicking. Readiness then reads every
// channel as stopped and never fresh, which is the honest answer for a node
// whose composition root has no health store at all.
func (h *Health) Content() map[api.ChannelID]ContentHealth {
	if h == nil {
		return nil
	}
	return h.ContentAsOf(h.clk.Now())
}

// ContentAsOf is Content computed against an instant the caller already holds.
//
// It exists so a surface that renders more than one thing out of one snapshot
// can pin every one of them to the same instant. /api/streams and the page
// (MON-3) both do: the page states a channel's time-in-state beside the same
// channel's freshness, and two clock reads a microsecond apart would let the two
// be answered as of different moments. Content above is this with the store's
// own clock read, which is what every caller that only needs one answer uses.
func (h *Health) ContentAsOf(now time.Time) map[api.ChannelID]ContentHealth {
	if h == nil {
		return nil
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	content := make(map[api.ChannelID]ContentHealth, len(h.channels))
	for id, channel := range h.channels {
		reading := ContentHealth{
			State:      channel.state,
			StateSince: channel.stateSince,

			At:       now,
			Service:  channel.service,
			Declared: maps.Clone(channel.missing),
			Filled:   maps.Clone(channel.filled),
			Inputs:   inputRates(channel.ingestRate),

			SRTLatency: maps.Clone(channel.srtLatency),
		}
		for track, missing := range reading.Declared {
			// The store records "is this track missing", which is the negation
			// of what a reader wants to know. Flipping it here rather than in
			// every reader is what stops one of them getting it backwards.
			reading.Declared[track] = !missing
		}
		if len(channel.produced) > 0 {
			reading.Freshness = make(map[api.TrackID]time.Duration, len(channel.produced))
			for track, at := range channel.produced {
				reading.Freshness[track] = now.Sub(at)
			}
		}
		content[id] = reading
	}
	return content
}

// serviceReading is what an SDT last published about a channel's service: the
// DVB identity, and the two operator-visible names beside it (DEMUX-6).
//
// The identity travels with the names because it is what makes them checkable.
// An operator running twenty channels off one multicast group is asking whether
// the program the channel demuxed is the service they meant, and a name alone
// cannot answer that — only the service_id, which is the same number as the
// PAT's program_number for the same service, can.
//
// Name and Provider are bounded, control-free text: they arrive from the network
// and are sanitised on their way in here (see sanitise), so every consumer of
// this type — the JSON body, and the page #34 renders from the same snapshot —
// gets the same string rather than each applying its own idea of safe.
type serviceReading struct {
	ID       uint16
	Name     string
	Provider string

	// At is when the section carrying this was parsed, on the injected clock the
	// ingest branch stamped it with. Staleness is measured against it and is
	// decided in streams.go, which is the surface that has to say something
	// about it.
	At time.Time
}

func (r channelReporter) ServiceObserved(id uint16, name, provider string, at time.Time) {
	r.edit(func(c *channelHealth) {
		c.service = &serviceReading{
			ID:       id,
			Name:     sanitise(name),
			Provider: sanitise(provider),
			At:       at,
		}
	})
}

// maxNameRunes bounds a service or programme name on its way into the published
// state.
//
// A DVB text field is at most 255 bytes, so nothing legal is near this; what the
// bound is for is a field that decodes to far more runes than it had bytes, and
// for the general rule that a string off the network gets a length before it
// gets a reader. Sixty-four is a screen's worth — the SDT names real multiplexes
// carry are under twenty characters — and it is deliberately not so generous
// that an operator would have to scroll a name to see the channel next to it.
const maxNameRunes = 64

// ellipsis marks a name this package shortened. It is one character rather than
// none for the reason psi.serviceNames refuses a name whose length field
// overruns instead of clamping it: a silently clamped name is still a name, it
// would be displayed, and it would be wrong. A visible mark makes the loss part
// of the answer.
const ellipsis = "…"

// sanitise makes one free-text field off the network safe to put in a JSON body
// and on a page.
//
// Two things are done to it and nothing else. Control characters are dropped —
// the decoder in internal/demux/psi already maps most of the DVB control range
// to a replacement character, but the UTF-8 and UTF-16 selectors pass code
// points through unchanged, so a service name really can arrive carrying a NUL,
// an escape, or a bidirectional override that reverses the operator's line. And
// the field is bounded, visibly.
//
// It happens here rather than at parse time deliberately. The parser's job is to
// report what the multiplex sent, and its own doc comments argue that a name's
// length is the last true thing left about an unreadable one — a bound applied
// there would destroy evidence the fuzz corpus and the demux tests depend on.
// This is the boundary where the fact stops being a parse and starts being
// something a person reads, and both surfaces that read it — the response body
// and the page #34 renders — read it from here (ING-12, MON-12).
func sanitise(text string) string {
	cleaned := strings.Map(func(r rune) rune {
		// Cf is the format class: the zero-width joiners, the byte-order mark,
		// and the bidirectional overrides that can reverse a line of an
		// operator's screen without leaving a visible character behind.
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(text, string(utf8.RuneError)))

	if utf8.RuneCountInString(cleaned) <= maxNameRunes {
		return cleaned
	}
	return string([]rune(cleaned)[:maxNameRunes]) + ellipsis
}

// inputRates is one channel's arrival readings, ordered by input name so the
// page and the response body list them the same way on every read rather than
// in whichever order the map handed them back.
func inputRates(readings map[string]InputRate) []InputRate {
	if len(readings) == 0 {
		return nil
	}
	rates := slices.Collect(maps.Values(readings))
	slices.SortFunc(rates, func(a, b InputRate) int { return strings.Compare(a.Name, b.Name) })
	return rates
}
