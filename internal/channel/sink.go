package channel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The sink is the whole of the write chain's composition: it runs the anchoring
// stage over the merged unit stream and pushes the placed units into the
// packager, which drives the writer, which drives the store and the timeline.
//
// Both stages are composed here rather than handed to the hub as transforms, for
// the same reason the N-input fan-in happens inside the source: an api.MediaUnit
// is the only currency on a hub edge, and a grid position is not an api.MediaUnit.
// The hub supervises a source and a sink over access units and knows nothing about
// grids, which is what keeps internal/timing and internal/packager separate
// packages with an explicit edge rather than one fused stage.
//
// The generation is built on the first complete track set and not before. Until
// then the sink holds what it has seen: those units are the ones the Configuration
// starts with, so dropping them would open a Configuration whose first segment is
// missing its own opening frames.

// startGraceSegments is how much media has to arrive from the healthy tracks before
// a channel decides that a declared track's input is not coming.
//
// It is counted in the channel's own d rather than in seconds, so an operator sizes
// nothing extra: at the default two-second segment it is ten seconds, which is
// generous against a slow PSI cadence — a mux repeating its program information
// every few hundred milliseconds describes every track inside one second — and
// short enough that someone watching a channel start does not conclude the process
// has hung.
//
// Two readings enforce it, and whichever fires first decides (decideAbsent). One
// is a wall-clock deadline: decideOnDeadline, polled on the sink's ticker, fires
// once the grace has passed since the sink began draining (s.started). It is the
// only one that can fire on a channel where nothing arrives. On a live node it
// falls due first, because arrival stamps are wall readings taken after the sink
// started, so the stamps cannot span the grace before the clock has run it.
// The other is graceExpired, which measures the span between the arrival stamps of
// the units themselves: what the *healthy* tracks covered, five segments of media
// arriving while one declared track said nothing about itself. It fires first
// where the stamps run ahead of the sink's clock: a backlog stamped over the grace
// but delivered in a burst, a first unit stamped before the sink started, or a
// scripted clock that is not ticking. It also fires first on a live node when the
// deadline is polled late: the ticker is created before s.started is read and
// ticks every d/2, so the deadline can fire a tick after it fell due, and a first
// unit stamped within that tick of the sink's start reaches the grace first.
// Neither reading is immune to a descheduled process: the deadline measures
// elapsed time, descheduling included.
//
// Nothing is lost by waiting. The units are held and replayed, and their segment
// numbers come from the grid rather than from when they were published.
const startGraceSegments = 5

// defaultStartGrace is startGraceSegments of the channel's own segment duration.
func defaultStartGrace(segment time.Duration) time.Duration {
	return startGraceSegments * segment
}

// The two start policies. Only the strict one is a policy: mid-stream loss always
// continues degraded (ADR-0012) and there is no field that can change it.
const (
	startPolicyStrict   = "strict"
	startPolicyDegraded = "degraded"
)

// trackSpec is one declared track as the sink knows it: the name the operator
// chose, what it carries, the timescale its samples are counted in, and the
// bitrate the operator declared for it.
//
// The bandwidth is carried here because it is the one manifest value the stream
// does not state: nothing in the parameter sets or the boxes yields it, so the
// only path from the configuration to a Representation's @bandwidth is through
// the InitRef this declaration builds. Zero is "undeclared", which the renderers
// answer with their nominal heuristic.
type trackSpec struct {
	id        api.TrackID
	kind      paramsets.TrackKind
	timescale int64
	bandwidth int

	// language is the RFC 5646 tag the manifests state for this track, or empty.
	// It travels beside bandwidth because it is the same kind of fact: declared
	// by the operator, absent from the stream, and rendered by being omitted
	// when nobody declared it.
	language string

	// width, height and channels are the format this track was declared to
	// carry, or zero. They are read exactly once, by GEN-5's cold start, and
	// never again: a Configuration is what the stream said it was, and these
	// exist only for the channel that has no stream to ask yet.
	width, height, channels int

	// codec is the codec the operator declared an expectation of, or empty. It
	// is read in the same one place and for the same reason — it decides which
	// of internal/slate's backends synthesises this track's parameter sets —
	// and it is deliberately not read anywhere the stream has spoken, where a
	// declared codec is an expectation to alarm on and never a value to use.
	//
	// Empty means AVC for a video track, which is not a default so much as the
	// unchanged behaviour of every channel written before HEVC could be
	// synthesised at all.
	codec string

	// input and address are where this track was declared to come from. They
	// exist for one message: a channel rejected because a declared track never
	// arrived has to name the address that produced nothing, because that is the
	// field the operator mistyped. On a pair they are the track's active, and
	// standbys are the other legs that declare it, in name order: the message
	// names every address that was waited on, the active first (dev-2754).
	input    string
	address  string
	standbys []inputLeg

	// pair is whether the channel declares a standby, which makes every input
	// it declares one leg of a redundant pair: internal/ingest's arbiter
	// answers for them as one, and a SourceLost it says names a declared
	// active (lostTracks, dev-1723). active is, on a pair, the active input that
	// declares this track, and empty for a track no active declares.
	pair   bool
	active string
}

// inputLeg is one standby input a paired track was declared on, and its address.
type inputLeg struct{ input, address string }

// SinkOptions are the write chain's dependencies and the channel's declaration.
type SinkOptions struct {
	// Channel is the channel this sink belongs to, and the Channel field of every
	// write scope it opens.
	Channel api.ChannelID

	// Store is where segment bytes land.
	Store api.SegmentStore

	// Timeline is both where boundary events land and where the ConfigID is
	// projected from, which is why it is the channel-scoped view rather than the
	// frozen interface: the projection is over this channel's rows.
	Timeline ChannelTimeline

	// Clock stamps the boundary events and the freshness readings, and drives
	// the deadline-backstop cadence (PKG-5) — a Scheduler rather than a plain
	// Clock because the sink now waits on it.
	Clock timing.Scheduler

	// Graceful is closed when the channel has been asked to stop at its next
	// position boundary rather than at once (NFR-13). It is a second request the
	// context cannot carry: cancelling stops the sink where it stands, which
	// concludes the position it was writing short of its boundary — the whole of
	// what dev-45 could not fix by reordering the drain's phases.
	//
	// The two are not alternatives. The graceful request is raised first, and
	// cancellation is what the drain deadline degrades it to, so a channel that
	// cannot reach a boundary at all still stops on time.
	//
	// Nil never asks, which is every caller that builds a sink outside a
	// supervised channel.
	Graceful <-chan struct{}

	// Tracks is the declared track set.
	Tracks []trackSpec

	// ReferenceVideo is the video track the channel declared `reference: true`,
	// or empty for a channel that declared none, whose reference is then the
	// first video track in Tracks (referenceTracks). It is stated on the
	// ConfigurationOpened row only when set, so a channel that does not declare
	// one writes the row it wrote before the field existed (dev-1664).
	ReferenceVideo api.TrackID

	// SegmentDuration and ChunkDuration are the grid's d and the CMAF chunk
	// target. NewSink refuses a SegmentDuration that is not positive.
	SegmentDuration time.Duration
	ChunkDuration   time.Duration

	// SegmentGranular says this channel's media arrives a whole segment at a
	// time rather than an access unit at a time, so a healthy track is
	// legitimately silent between deliveries. It is the translated form of the
	// input's transport, the way InheritedTimeline is of its anchor source:
	// internal/ingest owns the property (ingest.SegmentGranular) and stages.go
	// reads it off the inputs that will feed the stage.
	//
	// It reaches exactly one number — the starvation threshold — and through
	// that number both of its consumers, presence's absolute clause and the loss
	// detector's Silence. That is why it is one bit on the sink rather than a
	// second threshold anywhere: dev-175 was a CMAF-Ingest channel reported
	// DEGRADED half the time with nothing wrong with it, and two thresholds
	// would have been two answers to how long its encoder may be quiet.
	SegmentGranular bool

	// SourceSegment is the span one delivery of a segment-granular
	// input carries when it is longer than d: an hls-pull source's EXTINF, read
	// off the first read (config.ChannelConfig.SourceSegmentDuration). Zero, and
	// anything up to d, is one segment per delivery, which is every other
	// transport's and so every channel's before dev-1285. It widens the same one
	// number SegmentGranular does, by k = ceil(EXTINF / d) deliveries' worth.
	SourceSegment time.Duration

	// Pulled says every input of this channel is hls-pull, whose followers deliver
	// each track a whole segment at a time in the order their fetches complete, so
	// audio that fills the anchoring stage's hold before any video is that order's
	// and not the feed's, and a new join is retried (dev-2528). stages.go reads it
	// off the inputs (pulled).
	Pulled bool

	// AnyPulled says at least one input of this channel is hls-pull, so a resumed
	// channel's catch-up (dev-2520) can feed the sink: on the arrival-time anchor an
	// hls-pull leg beside a pushed one joins it too. maxObservationUnits reads it
	// (dev-2677). stages.go reads it off the inputs (anyPulled).
	AnyPulled bool

	// SourceTimescale is the timescale inbound timestamps are counted in — the
	// transport's, not the Configuration's. Zero means timing's own default of
	// 90 kHz, which is every transport-stream input and so every channel this
	// build has had; internal/channel/stages.go reads it off the inputs that
	// will feed the stage, and the loader is what makes a channel's inputs
	// agree about it (the stage holds one value for the whole channel).
	SourceTimescale int64

	// NoTSFraming says no input of the channel is a TS framing, so the stage
	// unwraps no 33-bit timestamp (timing.StageOptions.NoTSFraming, DS2).
	// internal/channel/stages.go reads it off the inputs, as SourceTimescale.
	NoTSFraming bool

	// Window is the live window the stage was built with, and the one it falls
	// back to where LiveWindow resolves none.
	Window time.Duration

	// LiveWindow resolves the channel's window from the live configuration,
	// the one the renderers list an image track's sheets across, read each
	// time the thumbnail stage raises a sheet the window has passed (dev-1142).
	// Nil, or a 0 from it, floors at Window.
	LiveWindow func(api.ChannelID) time.Duration

	// PeriodPolicy is output.WriterOptions.PeriodPolicy, handed to every
	// writer this sink builds. Nil records no policy.
	PeriodPolicy func(api.ChannelID) string

	// TimingInvariants is timing.StageOptions.TimingInvariants, handed to the
	// stage this sink builds (node.timingInvariants, dev-1678).
	TimingInvariants bool

	// Classification is ADR-0008's threshold set, published on
	// ConfigurationOpened so a follower classifies identically (HA-4).
	Classification api.ClassificationPolicy

	// StartPolicy is what a declared track whose input never arrives does to the
	// channel at start: strict rejects it by name, degraded opens a Configuration
	// without that track. Empty means strict, which is the schema's default.
	//
	// It applies at start and nowhere else. A track lost after it has produced
	// media always continues degraded on the rest, and that is ADR-0012's rule
	// rather than this field's value.
	StartPolicy string

	// StartGrace is how long the channel waits for every declared track to
	// describe itself before StartPolicy applies. Zero means
	// defaultStartGrace(SegmentDuration), which is the derivation
	// internal/channel/stages.go hands down — the same shape Classification has,
	// and for the same reason: it is a number derived from the channel's own
	// cadence rather than a knob an operator sizes.
	StartGrace time.Duration

	// AnchorSource is how the channel pins its grid, for the metric ADR-0002 asks
	// for. Empty reports nothing.
	AnchorSource string

	// InheritedTimeline says AnchorSource is the encoder's own timeline, so the
	// anchoring stage takes each fragment's position from its own tfdt over d
	// and estimates nothing (ING-14).
	//
	// It is the translated form of the same declaration AnchorSource carries as
	// a word, translated in stages.go the way fillerThresholds translates
	// config.Filler: this package's stages take facts and not the
	// configuration's vocabulary, and internal/timing must not import
	// internal/config at all.
	InheritedTimeline bool

	// Live says this channel's media comes off a live source rather than out of a
	// replay. It is stated by whatever built the ingest — see channel.Options —
	// and it is what turns on the anchoring stage's pacing.
	Live bool

	// Filler is GEN-7's three thresholds, already translated out of the channel
	// document. Its zero value fills nothing on a clock: LossTimeout <= 0 leaves
	// only the transport's own verdict, which is what a caller that has nothing
	// to say about slate means. Silence is not the caller's to set: NewSink
	// fills it in from the sink's own starvation threshold, so the detector and
	// presence read one number (dev-71).
	Filler fillerPolicy

	// FrameRate is the grid's frame rate as the operator declared it, and the
	// zero Rational for the channel that declared none. It is GEN-5's switch:
	// a channel that stated it — and, with it, every track's coded size or
	// channel count, which internal/config makes inseparable — opens a
	// Configuration on the declaration when nothing arrives, and one that did
	// not still reaches the start deadline's failure by name.
	FrameRate api.Rational

	// Slate is the second producer (GEN-4): where a filled track's units come
	// from. Nil never fills, which is what the sink did before this seam
	// existed and what a test that is not about filler still wants.
	Slate api.SlateGenerator

	// Report receives the MON-11 SLIs. Nil reports nothing.
	Report monitor.Reporter

	// Logger is where the channel-level transitions this sink decides are
	// announced — the max-filler alarm, which is the one MON-11 pages on. Nil
	// discards, which is every box-level test.
	Logger *slog.Logger

	// Resumed is timing.StageOptions.Resumed, handed to the stage this sink
	// runs: which discontinuities the ingest stamped on a session's first unit
	// after a lost one (dev-471). Nil answers no.
	Resumed func(api.MediaUnit) bool

	// PDT is what the channel's hls-pull inputs tell of their PDT, appended to
	// the timeline under the Configuration open when the next deadline poll
	// reads it (dev-1249). Nil tells nothing.
	PDT *ingest.PDTFacts

	// Frontier is the clock an hls-program-date-time channel judges its
	// positions and its silence on: the origin's live edge, read from its
	// inputs' playlists (dev-1342). Nil, every other channel's, is the wall clock,
	// and every call below then passes the tick's own instant through.
	Frontier *inputclock.Frontier

	// Arrivals is the clock a push channel judges its positions and its
	// silence on while input waits in a socket's queue: the oldest waiting
	// datagram's arrival, and the wall clock once nothing waits (dev-2265). Nil
	// reads the wall clock. It is not a Frontier, so no renderer follows it.
	Arrivals *inputclock.Arrivals

	// Schedule is the channel's planned schedule, whose Programmes each
	// generation's writer records (output.WriterOptions.Schedule, dev-1293). Nil
	// records none.
	Schedule output.Schedule

	// Preview is MON-4's IDR tap: the single-slot cell this channel's newest
	// random-access video unit is copied into on its way to the packager. Nil
	// taps nothing, which is every test that is not about the preview and every
	// node that runs without one.
	//
	// It is the media stream and never the store. Reading an init and a media
	// segment back out of api.SegmentStore and reassembling them would let a
	// monitoring feature influence delivery and eviction, and would make
	// /preview.jpg answer differently depending on whether the segment was in
	// RAM, on spill, or already gone.
	Preview *preview.Cell

	// Thumbnails is the decoder a channel declaring thumbnails: true makes its
	// image track's tiles with: the node's one preview.Decoder, so a tile and a
	// /preview.jpg never decode at once (MON-4). Nil opens no image track, which
	// is every channel that did not declare one (see thumbnail.go).
	Thumbnails TileDecoder
	// PredecessorRuns answers true while the process this one takes over from
	// still runs and writes (dev-2264): an opening then records no gap for what
	// that process left unsettled or was building. Nil is never a takeover.
	PredecessorRuns func() bool
}

// ChannelTimeline is the timeline as this package uses it: the frozen seam —
// fenced appends and the two checkpoints — plus a projection over one channel's
// rows.
//
// It is an interface rather than *timeline.InProcess because the ConfigID
// projection is the one thing another log would replace wholesale — a
// Postgres-backed log answers the same question — and because a test drives the
// sink over a log it built by hand.
type ChannelTimeline interface {
	api.Timeline

	// QueryChannel returns one channel's events in [from, to). A zero bound is
	// unbounded.
	QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error)
}

// Sink is one channel's write chain.
type Sink struct {
	options SinkOptions
	units   atomic.Int64

	observed observation
	held     []timing.GridUnit
	current  *generation

	// frontier is this sink's reading of the channel's clock (frontierAt), nil
	// on every channel but an hls-program-date-time one.
	frontier *inputclock.FrontierView

	// pending is a ladder-wide reconfiguration being coalesced: one or more
	// declared tracks have already stated a new parameter-set epoch and the sink
	// is holding the boundary open, bounded by grid position, for the sibling
	// legs of the same change to state theirs too — see reconfigureIfChanged.
	// Nil whenever no reconfiguration is being assembled, which is most of the
	// time.
	pending *pendingReconfigure

	// unpackageable is the tracks whose latest parameter-set epoch (before the
	// open, the epoch observe recorded) cannot be represented by the selected
	// CMAF sample entry. Units on one stay
	// quarantined until the stream states another, packageable epoch; otherwise a
	// single hostile header could either restart the whole channel or be written
	// under an init that does not describe it.
	unpackageable map[api.TrackID]bool

	// presence is which declared tracks are producing, and the channel state that
	// follows. It exists from the moment a generation opens, because the declared
	// track set is what it compares against.
	presence *presence

	// stampHold is the catch-up's hold the stamps presence and the loss detector
	// keep were last taken under (letGo).
	stampHold time.Duration

	// published is the state the timeline last recorded, so a transition appends
	// one row rather than one per unit.
	published api.ChannelState

	// waitingCues are the SCTE-35 cues not yet logged, recentCues the newest ones
	// that are, nil until the first is, and cueComplained is whether the log has
	// said that one could not be read (cue.go).
	waitingCues, recentCues []api.SpliceCue
	cueComplained           bool

	// absent are the declared tracks whose inputs never arrived, under the
	// degraded start policy. They are not in the Configuration's track set — a
	// Configuration is the track set as observed — but they are still declared,
	// which is what makes the channel degraded rather than merely small.
	absent map[api.TrackID]bool

	// firstArrival is the arrival stamp of the first unit the sink saw, which is
	// what graceExpired measures the start grace from.
	firstArrival time.Time

	// started is the clock reading the sink began draining at, which is what
	// decideOnDeadline measures the start grace from, whether or not media arrives.
	started time.Time

	// gopJudged is the IDR cadence each track was last judged against d at. Judged
	// again whenever the stage re-locks a different one, because an encoder
	// restarted mid-run with another -g is a new answer (dev-1168): a cadence that
	// no longer divides d is refused exactly as it would be at startup. The stage
	// re-locks only on two agreeing IDR steps that are not torn, and it tears a
	// step on a transport break, a gap in the track's arrivals longer than d, or a
	// step spanning frames that never arrived (timing's cadence, dev-73), so input
	// loss does not move the number this reads.
	//
	// Per track rather than once for the channel, because a ladder is N encodes:
	// two legs at -g 50 and one at -g 48 is a channel where the first cadence
	// measured is correct and a later one is not, so a single value would answer
	// for the wrong stream.
	gopJudged map[api.TrackID]int64

	// segmentOpened is the last grid position each track opened a segment at,
	// sapChecked the tracks that have been found aligned, and sapMissed the run of
	// consecutive segment starts each track has opened off a sync sample without an
	// aligned one since. Together they answer "is this unit the first of a new
	// segment for its track", which is the only moment the startWithSAP claim can
	// be checked against the bytes, and "has it been wrong long enough to be the
	// encoder rather than the moment".
	//
	// All three are per Configuration and are cleared by closeForReconfigure: the
	// grid they were measured against is the Configuration's (ADR-0004), so a
	// judgement carried across that boundary is a judgement about a grid that no
	// longer exists.
	segmentOpened map[api.TrackID]int64
	sapChecked    map[api.TrackID]bool
	sapMissed     map[api.TrackID]int

	// occupied is the floor the next Configuration's handover is pushed past, and
	// unoccupied before this sink has written anything. Two facts raise it, and it
	// is the higher of them because both are positions the next Configuration must
	// not take its numbering over at or below: the handover of the newest
	// Configuration this sink has written a unit under (see handoverFloor for why
	// that moves on the first unit written rather than on the Configuration
	// opening), and — at a reconfiguration — the position below the one the change
	// was first seen at, which is what keeps an inherited anchor from opening a
	// Configuration tens of seconds behind its own first segment (dev-172, see
	// commitReconfigure).
	//
	// It outlives the generation for the same reason configID does: the question it
	// answers is asked while the next generation is being opened, which is after
	// the one that answered it has been closed.
	occupied int64

	// configID is the Configuration the sink last wrote under. It outlives the
	// generation on purpose: after a run ends, "which namespace did this write
	// into" is still the question an operator and a test both ask, and the answer
	// is not zero just because the writer closed.
	configID api.ConfigID

	// detector is GEN-7's decision and slate is GEN-4's switchover; both are in
	// fill.go, and both outlive the generation. See there for why a fill has to
	// cross a Configuration boundary intact.
	detector *lossDetector
	slate    slateState

	// stop is the graceful stop in progress: the position the channel has been
	// asked to finish before it stops, and which tracks have. Nil whenever
	// nobody has asked, which is a channel's whole life but its last segment —
	// see stop.go.
	stop *boundaryStop
}

// NewSink returns the write chain for one channel.
//
// It panics on a SegmentDuration that is not positive. Every channel a stage is
// built for has a d: the loader defaults and floors it, and an hls-pull channel
// whose d is still unread is held out of admission before any stage is built
// (internal/hub's awaitingFirstRead). So a zero here is a caller that passed
// none, and the deadline poll, the filler and the start grace all scale with d.
func NewSink(o SinkOptions) *Sink {
	if o.SegmentDuration <= 0 {
		panic(fmt.Sprintf("channel: a sink's segment duration must be positive, not %s: "+
			"pass the channel's d", o.SegmentDuration))
	}
	s := &Sink{
		options:       o,
		observed:      observation{sets: map[api.TrackID]api.ParamSets{}},
		absent:        map[api.TrackID]bool{},
		unpackageable: map[api.TrackID]bool{},
		occupied:      unoccupied,
		slate:         newSlateState(),
		frontier:      o.Frontier.View(),
	}
	// The detector breaks a filled track's recovery on the silence presence
	// would have seen on a live one, so it is handed presence's own threshold
	// and not a number from the channel document (dev-71, loss.go).
	s.options.Filler.Silence = s.starvationThreshold()
	s.options.Filler.Poll = s.deadlineCheckInterval()
	s.options.Filler.SegmentGranular = s.options.SegmentGranular
	return s
}

// Units counts the placed units the sink has consumed.
func (s *Sink) Units() int64 { return s.units.Load() }

// frontierAt is the channel's clock at wall instant wall: the instant every
// verdict about a position (the packager's backstop, the fill's floor and
// ceiling) and every silence (the loss detector, presence's starvation) is
// judged at. On an hls-program-date-time channel it is the origin's live edge,
// bounded by the media this sink has been handed (inputclock.FrontierView, dev-1342);
// on every other channel it is wall, less the age of the oldest datagram still
// waiting in an input's socket (inputclock.Arrivals, dev-2265), and wall once nothing
// waits.
//
// No renderer reads it. This value moves back k·d at a backward listing, which
// every consumer here tolerates and a renderer does not (a window or a gap mark
// must never retract). So the renderers read what the backstop ruled at it
// instead: the resolved-through checkpoint the writer publishes on this anchor
// alone (output.WriterOptions.Resolved, dev-1343), which is monotone because a
// ruling is never taken back.
func (s *Sink) frontierAt(wall time.Time) time.Time {
	return s.frontier.At(s.options.Arrivals.At(wall))
}

// stampAt is the instant an arrival of track at wall is stamped with for the
// loss detector and presence: that track's own reading of the channel's clock
// (inputclock.FrontierView.AtFor), not frontierAt's minimum over every track. A
// sibling that holds the shared reading back must not age this track's media:
// after a forward step it did, by the sibling's hold, and the fill wrote this
// track's next position over media on its way (dev-1342). Verdicts stay on
// frontierAt; on every other channel both are wall, held by a catch-up's lag as
// frontierAt is (inputclock.Arrivals.Lag, dev-2520).
func (s *Sink) stampAt(track api.TrackID, wall time.Time) time.Time {
	s.letGo()
	return s.frontier.AtFor(track, wall.Add(-s.stampHold))
}

// letGo moves the stamps presence and the loss detector keep forward by as
// much of the catch-up's hold as was let go since they were taken (dev-2520).
// Taken Lag behind the wall, they would read that much as silence: a
// catch-up ending at once let 2·d go and filled the next position on every
// track over its own media.
func (s *Sink) letGo() {
	lag := s.options.Arrivals.Lag()
	if drop := s.stampHold - lag; drop > 0 {
		if s.presence != nil {
			for track, at := range s.presence.lastSeen {
				s.presence.lastSeen[track] = at.Add(drop)
			}
		}
		if s.detector != nil {
			s.detector.core.Shift(drop)
		}
	}
	s.stampHold = lag
}

// ConfigID reports the Configuration the sink is writing under, or last wrote
// under. It is 0 only before a generation was ever opened.
func (s *Sink) ConfigID() api.ConfigID { return s.configID }

// Drain is the hub's Sink stage: it runs the anchoring stage over its input,
// consumes the placed units, and closes the generation on the way out.
//
// A cancelled stop is not a failure: the supervisor cancels the pipeline context
// to stop a channel, and reporting that as an error would make every deliberate
// stop look like a fault in the logs, the restart counter, and /api/streams.
//
// A stale term is the one error that is not about this run at all. It says another
// writer holds the channel, so it is returned as-is for the supervisor to
// recognize as a demotion — retrying it with backoff would be a node arguing with
// the fence.
func (s *Sink) Drain(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
	if len(s.options.Tracks) == 0 {
		// A channel that declares no tracks has no Configuration to open: a
		// Configuration is a track set, and an empty one is not one. It drains
		// instead of failing, because the supervision shell is a legitimate thing
		// to run — a node whose channels have no inputs yet is a node being set up,
		// not a node with a fault. What makes it visible is that channel_state
		// never leaves STOPPED and no segment freshness series ever appears.
		return s.drainOnly(ctx, in, events)
	}

	referenceVideo, referenceAudio := s.referenceTracks()
	// Written by the stage's goroutine before it closes what it owns, and read
	// below only after consume has seen that close, so the close is the
	// happens-before edge between the two and no lock is needed. A stage that
	// stops for any other reason never calls it and leaves this nil.
	var gaveUp error
	placed, err := timing.Stage(ctx, in, timing.StageOptions{
		SegmentDuration: s.gridDuration(),
		Timescale:       timing.VideoTimescale,
		SourceTimescale: s.options.SourceTimescale,
		NoTSFraming:     s.options.NoTSFraming,
		// TIME-3's "operator config overrides" reaches the stage that locks the
		// rate, not only the cold-start synthesis that reads it today
		// (generation.go). The stage takes the declaration and warns once if
		// the stream's own steps contradict it — see StageOptions.FrameRate.
		FrameRate: s.options.FrameRate,
		// ING-14's channel builds its grid from that declaration before the
		// first unit and estimates nothing after it — see
		// timing.StageOptions.InheritedTimeline.
		InheritedTimeline: s.options.InheritedTimeline,
		ChunkDuration:     s.options.ChunkDuration,
		Tracks:            s.stageTracks(),
		ReferenceVideo:    referenceVideo,
		ReferenceAudio:    referenceAudio,
		// ADR-0008's thresholds go to the stage that holds the evidence. They are
		// the same values published on ConfigurationOpened, which is what makes a
		// follower replaying the log reach this stage's verdicts rather than
		// recompute them from a threshold of its own (HA-4).
		Classification: s.options.Classification,
		// A live ingest's grid may not run ahead of the wall clock: media placed
		// at positions the clock has not reached is media a restart's
		// arrival-snapped anchor lands behind. A replay is ahead by design and is
		// not paced.
		PaceToArrival: s.options.Live,
		Clock:         s.options.Clock,
		Report:        s.options.Report,
		Logger:        s.channelLog(),
		// node.timingInvariants (dev-1678): counted and logged, nothing else.
		TimingInvariants: s.options.TimingInvariants,
		Resumed:          s.options.Resumed,
		// OUT-8 (dev-2260): the map the log was left on, kept if the feed continues it.
		Adopt: s.leftAnchor(),
		// ING-12 calls giving up "the supervisor's to report"; this is what the
		// supervisor gets to report it with. Without it the closed output is
		// indistinguishable from the source having ended, and consume returns
		// nil for both (dev-75).
		Fault: func(err error) { gaveUp = err },
	})
	if err != nil {
		return fmt.Errorf("channel: starting %s's anchoring stage: %w", s.options.Channel, err)
	}

	// The generation closes on every exit from here, including the one nobody
	// plans for. internal/hub recovers a stage panic (ErrStagePanic) and the
	// supervisor restarts the channel, so a panic below this point leaves the
	// process alive and the channel coming back — and an unclosed write session
	// belonging to the dead generation holding every reader parked at its live
	// edge, forever. Nothing below the store bounds that wait: store.segment's
	// ReadAt takes no deadline by design (OUT-3/OUT-7), and the public
	// listener's writeTimeout is 0s for the same reason.
	//
	// closeGeneration is idempotent — it nils s.current — so on the ordinary
	// path the explicit call below runs first and this is a no-op. It is a
	// safety net, not the close, which is why the error path still reads from
	// the call rather than from here.
	defer func() { _ = s.closeGeneration() }()

	consumed := s.consume(ctx, placed, events)
	// What the sink still holds here was waiting for a Configuration that never
	// opened — a strict refusal, or a pipeline that ended first — so it is
	// dropped, and counted (dev-764).
	for _, held := range s.held {
		s.discarded(held.Unit.TrackID)
	}
	s.held = nil
	var closed error
	if ctx.Err() != nil && (s.stopOverran() || s.takenOver(ctx)) {
		closed = s.abandonGeneration()
	} else {
		closed = s.closeGeneration()
	}

	if errors.Is(consumed, api.ErrStaleTerm) {
		return consumed
	}
	// Before the cancellation clause, because this is not one: the stage only
	// says it gave up when it chose to, and a channel that cannot be packaged
	// has to say so whether or not it was being drained by the time it was
	// asked. consume read the same close as a finished source and returned nil.
	if gaveUp != nil && consumed == nil {
		consumed = unanchorableStream(gaveUp, s.options.Pulled)
	}
	if ctx.Err() != nil && consumed == nil {
		return nil
	}
	return errors.Join(consumed, closed)
}

// drainOnly consumes the input and nothing else, for a channel with no declared
// tracks.
//
// It discards the source's events rather than ignoring the channel, because the
// pipeline's tap blocks on the fork until somebody takes it: a channel being set
// up would otherwise fill the source's event buffer and log a drop per
// heartbeat. There is nothing to decide with them — no track set means no
// detector.
func (s *Sink) drainOnly(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.options.Graceful:
			// A channel with no track set has never opened a position, so there
			// is nothing in flight for the boundary to be about.
			return nil
		case <-events:
		case _, open := <-in:
			if !open {
				return nil
			}
			s.units.Add(1)
		}
	}
}

// consume reads the placed units, opening the generation as soon as the stream has
// described itself.
func (s *Sink) consume(ctx context.Context, in <-chan timing.GridUnit, events <-chan api.SourceEvent) error {
	ticker := s.options.Clock.NewTicker(s.deadlineCheckInterval())
	defer ticker.Stop()

	s.started = s.options.Clock.Now()

	// Taken once and then nilled, which takes the arm out of the select: a
	// closed channel is ready forever, and an arm that stayed would win every
	// race against the media it is waiting for.
	graceful := s.options.Graceful

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-graceful:
			graceful = nil
			// From here the channel runs exactly as it did — ticks, fill,
			// backstop, input — until every track has finished the position it
			// had open. See stop.go.
			if s.stopAtBoundary() {
				return nil
			}
		case now := <-ticker.Ticks():
			if ctx.Err() != nil {
				// A tick and a cancellation that arrive together are a coin
				// flip in select, and this is where the tie is broken:
				// STOPPED wins. A channel being drained deliberately is not
				// producing media because somebody stopped it, and a
				// deadline resolved on the way out would report DEGRADED one
				// instant before STOPPED — paging whoever is on call for
				// every planned stop. The other order costs nothing: a
				// channel that really was starved before the stop has
				// already said so on an earlier poll, and closeGeneration
				// completes the open segments and closes the missing span
				// whether this ran or not.
				return nil
			}
			s.letGo()
			// A stalled track's deadline is checked on this cadence rather than
			// on unit arrival, because a track that stalls has stopped
			// producing anything to arrive on — the very case the backstop
			// exists for (PKG-5). A generation that has not opened yet has
			// nothing to check — but it does have a start verdict of its own
			// that nothing arriving would otherwise never reach.
			if s.current == nil {
				if s.stop != nil {
					// The Configuration the stop was declared against is gone,
					// so there is no position left for it to finish.
					return nil
				}
				if err := s.decideOnDeadline(ctx, now); err != nil {
					return err
				}
				continue
			}
			if err := s.recordPDT(); err != nil {
				return err
			}
			// From here every verdict is on the channel's clock, which is now
			// itself on every channel but an hls-program-date-time one (dev-1342)
			// while no input waits in a socket's queue (dev-2265).
			at := s.frontierAt(now)
			s.presence.checkStarvation(at, s.starvationThreshold())
			// Before the backstop, not after (GEN-4). A silent loss is decided
			// the loss timeout after a track's last arrival, and the position
			// that arrival landed in falls due its grace after its end, so the
			// two can come due on one tick. The fill running first delivers
			// into the next position, which closes the landed one the ordinary
			// way; the backstop running first gives it up, and the
			// missed-deadline count moves by one on that track for media that
			// arrived in time. It is a count, not a hole: the landed position
			// holds media, and the fill's reach-back (fillBacklog) keeps every
			// position it writes ahead of the backstop in either order
			// (tickorder_test.go).
			if err := s.fillLost(at); err != nil {
				return err
			}
			if err := s.current.packager.CheckDeadlines(at); err != nil {
				return err
			}
			// A silence or deadline verdict moves the content condition, so the log
			// has to hear about it here. push publishes for the unit path, and a
			// starved channel has no unit path left: without this the metric
			// would say DEGRADED while the timeline still said LIVE, and a view
			// service replaying the log could not say when the input died.
			if err := s.publishState(); err != nil {
				return err
			}
			// Last, because everything above it is what reaches a boundary on a
			// channel with no input left: the fill takes over the position after
			// the one in flight, which closes it, and the backstop concludes a
			// track nothing can fill.
			if s.stop != nil && s.boundaryReached() {
				return nil
			}
		case event, open := <-events:
			if !open {
				// The source stopped, so no further event is coming. Nilling the
				// channel takes this case out of the select rather than
				// spinning on a closed one; the media half is what ends the
				// loop, exactly as it did before.
				events = nil
				continue
			}
			if err := s.sourceSaid(event); err != nil {
				return err
			}
		case placed, open := <-in:
			if !open {
				return nil
			}
			s.units.Add(1)
			if s.beyondBoundary(placed) {
				// Dropped, but not unseen: the track is still producing, and
				// the thresholds the tick arm evaluates are measured from when
				// it was last seen. Counted, because it is media the stop
				// cost (dev-658).
				s.stillArriving(placed)
				s.discarded(placed.Unit.TrackID)
				if s.boundaryReached() {
					return nil
				}
				continue
			}
			// Before the unit is placed, so a forward step told for its
			// segment is known when its first unit is pushed (fillStep).
			if err := s.recordPDT(); err != nil {
				return err
			}
			if err := s.place(ctx, placed); err != nil {
				return err
			}
			// After the unit is placed, which may be what opens the generation
			// the cues are logged under.
			if err := s.noteCues(placed); err != nil {
				return err
			}
			// After the unit is placed, so a forward move of the channel's
			// clock reaches this sink only behind the stepped segment's first
			// unit, whose fillStep reads the clock as it stood (dev-1342).
			if s.frontier != nil {
				s.frontier.Handed(placed.Unit.TrackID, ingest.UnitEnd(placed.Unit), s.arrival(placed.Unit))
			}
		}
	}
}

// arrival is a unit's arrival stamp, or now for a unit that carries none.
func (s *Sink) arrival(unit api.MediaUnit) time.Time {
	if unit.ArrivalTS.IsZero() {
		return s.options.Clock.Now()
	}
	return unit.ArrivalTS
}

// sourceSaid folds one transport event into GEN-7's decision, on the same
// goroutine every other threshold is evaluated on.
//
// It evaluates rather than only recording, and that is the whole of MEDIA-2's
// value here: a closed transport is a fact, and a channel that waited out the
// next poll to act on it would be spending half a segment re-deriving what it
// already knows. The evaluation is the tick's, minus the packager's deadline
// backstop — that one is a statement about a segment being overdue, which no
// event makes true.
//
// A heartbeat does not earn one. It moves the edge and nothing else (internal/
// loss's package doc), and a decision it triggered was a second decision inside
// the tick's poll: the delivery evidence the tick had already spent, and an edge
// moved past stamps the pacer's lead holds behind the clock (dev-185), read a track
// still delivering as silent and broke the run its recovery needs. Every five
// seconds against a five-second hysteresis that broke every run, and an eRTMP
// channel that came back from filler stayed DEGRADED for as long as its feed ran
// (dev-268). The other kinds keep their evaluation: dropping it for every kind but
// SourceLost gapped audio positions in the twenty-cycle failover lane, three runs
// of three.
//
// What it is honestly worth is bounded by the transport. UDP and RTP hold a
// bound socket whether or not anything is sending into it, so a sender that goes
// away produces no read error and no SourceLost: what fills those channels is
// the silence clause, and this path carries the bind and read failures, the
// rebinds, and the connection-oriented transports.
func (s *Sink) sourceSaid(event api.SourceEvent) error {
	// The detector is built only as the first Configuration opens (open,
	// coldStart), and a reconfiguration closes and opens in one call, so past
	// this return one is always open. An event before it is dropped (dev-2767).
	if s.detector == nil {
		return nil
	}
	// On the channel's clock (frontierAt). An arrival is stamped on its
	// track's own reading instead (stampAt), which on a push channel is the
	// wall clock, at or ahead of this one while input waits (dev-2265); the
	// detector keeps its edge as a maximum, so the event's earlier instant
	// moves nothing back.
	if !event.At.IsZero() {
		event.At = s.frontierAt(event.At)
	}
	s.detector.observe(event, s.lostTracks(event)...)
	if event.Kind == api.SourceHeartbeat {
		// Nothing to decide: the event moved the detector's leading edge, and
		// the next tick decides on it.
		return nil
	}
	if err := s.fillLost(event.At); err != nil {
		return err
	}
	return s.publishState()
}

// lostTracks is the declared tracks a SourceLost speaks for: those of the input
// whose socket closed (dev-349). On a channel fed by one input that is every
// track, as it always was. On one fed by several it is not, and reading it as
// every track was a whole-channel fill for one input's loss: the audio input of
// a two-input channel went away, the video input's open position was padded
// out with slate pictures while its video was still arriving, and the channel
// said FILLER until the video's hysteresis ran out — where the schema promises
// "video present with audio gone fills audio only, and the channel reports
// DEGRADED rather than FILLER".
//
// On a redundant pair it is the tracks the named active declares, and every
// track no active declares: a track's input says where it was declared, not
// which leg carries it now, and the arbiter says a loss
// for each active whose tracks no leg carries (dev-1723). On a split ladder that is
// one active's tracks while a sibling still carries its own (dev-1992).
//
// Nil, which is every track, for any other event, and for an input that
// declared none of them.
func (s *Sink) lostTracks(event api.SourceEvent) []api.TrackID {
	input, named := ingest.LostInput(event)
	if !named {
		return nil
	}
	var tracks []api.TrackID
	for _, track := range s.options.Tracks {
		if track.pair && (track.active == "" || track.active == input) || !track.pair && track.input == input {
			tracks = append(tracks, track.id)
		}
	}
	return tracks
}

// recordPDT appends what the channel's hls-pull inputs told of their PDT, under
// the open Configuration (dev-1249): the input numbers positions but knows no
// ConfigID. It runs before each unit is placed, so a step's row lands beside the
// first unit it placed and a forward step is noted before that unit is pushed
// (noteStep, fillStep), and on each deadline poll, so a fact with no unit
// behind it lands too. A fact told before a generation opened waits for one:
// the input tells it before it offers the first unit at the new offset.
func (s *Sink) recordPDT() error {
	if s.current == nil {
		return nil
	}
	for _, fact := range s.options.PDT.Take() {
		var event api.TimelineEvent = api.PDTOffsetChanged{ConfigID: s.current.configID, Track: fact.Track,
			Position: fact.Position, Step: fact.Step, Changed: fact.At}
		if fact.Missing {
			event = api.PDTMissing{ConfigID: s.current.configID, Track: fact.Track, Detected: fact.At}
		}
		if err := s.current.writer.RecordPDT(event); err != nil {
			return err
		}
		s.noteStep(fact)
	}
	return nil
}

// deadlineCheckInterval is how often the deadline backstop is polled: twice a
// segment, which is generous against the grace CheckDeadlines itself applies
// and cheap enough that a channel with no stalled track never notices it.
func (s *Sink) deadlineCheckInterval() time.Duration {
	return s.segmentDuration() / 2
}

// segmentDuration is d, which NewSink refused unless positive.
func (s *Sink) segmentDuration() time.Duration {
	return s.options.SegmentDuration
}

// starvationThreshold compensates for the existing deadline poll cadence so
// the next poll is guaranteed to publish silence no later than d after the last
// accepted unit. Segment publication keeps its independent, longer deadline.
func (s *Sink) starvationThreshold() time.Duration {
	return starvationThreshold(s.segmentDuration(), s.deadlineCheckInterval(),
		s.options.SegmentGranular, s.options.SourceSegment)
}

// starvationThreshold is the same arithmetic as a free function, because a
// second consumer of it exists and is not a Sink: the redundancy arbiter reaches
// the loss verdict per input and needs the same silence threshold per channel
// (ING-13, stages.go's redundancyFor). Two spellings of it would be the two
// thresholds an operator reading a switch beside a fill could not reconcile.
//
// # What a segment-granular input costs it
//
// Everything above is written about a producer that delivers many times a
// second, which is every transport this build read before CMAF-Ingest
// (ingest.SegmentGranular is where that property is stated, and why). A producer
// that delivers a whole segment at a time is silent between deliveries by
// construction, so a threshold below d cannot be met by a healthy track at all:
// dev-175 measured a CMAF-Ingest channel that never missed a fragment, never
// disconnected and produced every position, reporting DEGRADED for about half of
// every fragment interval for as long as it ran.
//
// It is widened by missingLag deliveries, and that constant is here for the
// reason its own comment gives rather than by analogy. One delivery behind is
// where a track spends most of the interval between two of them, and it is also
// where the pipeline holds a track whose neighbour is the one the grid is
// anchored on — dev-175's lane measured its audio track a whole fragment behind its
// video for exactly that reason (TIME-4), with nothing wrong with either. Two
// means a whole delivery was skipped.
//
// The poll compensation stays on top of that rather than inside it, because it
// is the same statement it always was: the verdict is guaranteed at the next
// poll and not the one after.
//
// source is the delivery's length when it carries more than one segment (below);
// 0 is one segment per delivery, which is what a CMAF-Ingest object is.
//
// A delivery may carry more than one segment: an hls-pull source whose EXTINF is longer than
// the channel's d, which d defaulting to 2 s on arrival-time makes of any longer source with
// nothing pinned (dev-1285). A delivery is then k = ceil(source / d) segments, so a healthy track
// is silent for k·d between two of them, and missingLag deliveries is 2·k·d: d/2 + 2·k·d on
// the d/2 poll, which is the 2.5·d above at k = 1 (dev-1285; ADR-0015).
func starvationThreshold(segment, poll time.Duration, granular bool, source time.Duration) time.Duration {
	threshold := segment - poll
	if threshold <= 0 {
		threshold = segment
	}
	if granular {
		threshold += time.Duration(missingLag*segmentsPerDelivery(segment, source)) * segment
	}
	return threshold
}

// segmentsPerDelivery is k = ceil(source / segment), and one for a source no
// longer than the segment or not known.
func segmentsPerDelivery(segment, source time.Duration) int64 {
	if segment <= 0 || source <= segment {
		return 1
	}
	return int64((source + segment - 1) / segment)
}

// place either holds a unit against the observation or pushes it into the open
// generation.
//
// The IDR cadence is judged here rather than in either branch, because it becomes
// knowable a whole GOP after the grid does and a channel may or may not have opened
// by then. Judging it in one place means a misaligned encoder fails the same way
// whichever it is.
func (s *Sink) place(ctx context.Context, placed timing.GridUnit) error {
	if err := s.checkGOP(placed); err != nil {
		return err
	}
	if err := s.checkSegmentStart(placed); err != nil {
		return err
	}
	if s.current == nil {
		return s.observe(ctx, placed)
	}
	return s.push(ctx, placed)
}

// checkGOP judges one track's measured cadence against d, once per cadence the
// stage locks on that track: at startup and again on every mid-run change.
//
// A zero cadence is not a verdict: the stage locks one only when two consecutive
// IDR intervals agree on that track, so zero means that encoder's cadence was
// never established and there is nothing to divide d by. Failing a channel on
// that would be failing it on a number nobody measured.
//
// On a channel whose anchor is its encoder's own timeline the cadence is *always*
// zero, and that is not an oversight: the stage measures no cadence there because
// it estimates nothing (ING-14, timing.StageOptions.InheritedTimeline), so this
// check and checkSegmentStart below both return early for every unit of such a
// channel. Neither PKG-6 check runs on it. What pays for that is the door: a
// cmaf-ingest video fragment that opens a position on a sample that is not a sync
// sample, or lies in no position one opened, is refused there by name, before
// any of it is packaged (ingest.RefusedOffGrid, ingest.RefusedNotSyncStart),
// which is the same two facts these two checks would otherwise be looking for.
//
// Every video track is judged, not just the first to lock one. A ladder is N
// encodes and one leg's -g can be wrong by itself, which is a channel that cannot
// be packaged as configured however correct its siblings are — and the reason has
// to name the leg, because that is the ffmpeg invocation the operator edits.
func (s *Sink) checkGOP(placed timing.GridUnit) error {
	track := placed.Unit.TrackID
	if placed.GOP == 0 || s.gopJudged[track] == placed.GOP {
		return nil
	}
	if s.gopJudged == nil {
		s.gopJudged = map[api.TrackID]int64{}
	}
	s.gopJudged[track] = placed.GOP

	if err := timing.GOPDividesSegment(placed.Grid, placed.GOP); err != nil {
		if s.options.Report != nil {
			s.options.Report.GOPOffGrid(track)
		}
		return misalignedGOP(track, err)
	}
	return nil
}

// checkSegmentStart judges whether a video track's segment boundaries fall on its
// random access points, once per track per Configuration.
//
// Every MPD this renders asserts startWithSAP="1" and every HLS media playlist is
// read as if it were true: a client switching rendition fetches segment N from the
// new one and decodes from its first sample. A segment whose first sample is not a
// sync sample makes that claim false, and the client has no way to find out except
// by failing to decode.
//
// This is the third alignment fact, and the two checks beside it cannot see it. A
// rendition can hold a clean cadence that divides d exactly, count in a timescale
// that is exact, be numbered on the one shared grid so that every variant agrees
// about which instant segment N names — and still put its random access points
// halfway between the grid's boundaries. GOPDividesSegment measures an interval and
// SegmentInstantsAgree measures a timescale; neither measures a phase.
//
// It is reachable because the anchor is one per Interval, snapped from whichever
// GOP-start IDR arrived first (ADR-0002), and nothing then obliges a second video
// track's encoder to have chosen the same phase. One ffmpeg process over a shared
// source aligns them by construction, which is why the committed ladder feed does
// not expose it and two independent encoders would.
//
// Two conditions narrow it to the fact it names, and both are load-bearing rather
// than defensive — each one is a case where a missing sync sample is honestly
// explained by something else, and reporting it as a phase fault would send the
// operator to a number that is right:
//
//   - The track's cadence must already be locked and must divide d. Until then a
//     mid-segment segment start is a symptom of the cadence, not of the phase, and
//     the reason this returns would claim "its IDRs hold their cadence" about a
//     stream whose cadence is the actual defect. Requiring the lock also fixes the
//     order between the two checks without either one knowing about the other.
//   - The segment must be the immediate successor of the last one this track
//     opened. A skip means the track joined or resumed, and every join lands
//     mid-GOP: that is what an input coming back after a loss looks like, and
//     ADR-0012 makes that degraded rather than fatal.
//
// A Configuration boundary is the third such case, and it used to be missed. The
// grid is per Configuration (ADR-0004) — new d, new anchor, a handover that may
// have been pushed — so a new Configuration's first segment start is a join by
// every argument above, and the state that would have exempted it lives in
// closeForReconfigure's hands rather than here.
//
// An aligned verdict is reached once per track per Configuration, which is
// deliberately the narrow half of the problem. A leg that drifts out of phase after
// minutes of correct output is an anchor break rather than a misconfiguration, and
// it belongs with the re-anchor that can close an Interval and open a new one
// rather than with a check that can only refuse the channel.
//
// A misaligned verdict is reached only after sapMissesForDefect consecutive
// segments have opened off a sync sample, because that is the only reading of the
// bytes that says "misconfiguration" rather than "moment" — see the constant, which
// is where this check's half of a P0 classification is argued.
func (s *Sink) checkSegmentStart(placed timing.GridUnit) error {
	track := placed.Unit.TrackID
	if !s.isVideo(track) {
		return nil
	}
	if s.segmentOpened == nil {
		s.segmentOpened = map[api.TrackID]int64{}
	}

	previous, seen := s.segmentOpened[track]
	if seen && previous == placed.Segment {
		return nil
	}
	s.segmentOpened[track] = placed.Segment

	switch {
	case s.sapChecked[track]:
		return nil
	case !seen || placed.Segment != previous+1:
		// A join or a resumption, not a phase. It is also not evidence against
		// one: the run this counts is a run of *consecutive* segments, and a gap
		// in the middle of it means the segments either side were opened by two
		// different attachments to the input.
		delete(s.sapMissed, track)
		return nil
	case placed.GOP == 0 || timing.GOPDividesSegment(placed.Grid, placed.GOP) != nil:
		// The cadence is unknown or is itself the defect; checkGOP answers for it.
		return nil
	}

	if placed.Unit.RandomAccess {
		if s.sapChecked == nil {
			s.sapChecked = map[api.TrackID]bool{}
		}
		s.sapChecked[track] = true
		return nil
	}

	if s.sapMissed == nil {
		s.sapMissed = map[api.TrackID]int{}
	}
	s.sapMissed[track]++
	if s.sapMissed[track] < sapMissesForDefect {
		return nil
	}
	return misalignedSegmentStart(track, placed.Segment)
}

// isVideo reports whether a declared track carries video. Only video has sync
// samples to miss: every audio unit is a random access point.
func (s *Sink) isVideo(track api.TrackID) bool {
	for _, declared := range s.options.Tracks {
		if declared.id == track {
			return declared.kind == paramsets.KindVideo
		}
	}
	return false
}

// observe records what a unit says about the Configuration and opens the
// generation once every declared track has spoken.
func (s *Sink) observe(ctx context.Context, placed timing.GridUnit) error {
	// The Configuration opens on the map the oldest held unit was placed on, so
	// every held unit replays as if it arrived after the open: a re-anchor judged
	// while the sink waited opens Interval 2 through the re-anchor path rather
	// than Interval 1, which left the media held before it below the handover,
	// dropped (dev-1952). Each track keeps the first packageable parameter sets it
	// stated for the same reason: a held restatement replays as a reconfiguration,
	// not as the init of a Configuration opened on an older grid, and a held epoch
	// no sample entry can carry replays into the quarantine, not into the open's
	// failure (dev-2101). A track with no packageable epoch keeps its last one, which
	// fails the open as it always did.
	if len(s.held) == 0 {
		s.observed.grid, s.observed.anchor, s.observed.drift = placed.Grid, placed.Anchor, placed.Drift
	}
	if sets, track := placed.Unit.ParamSets, placed.Unit.TrackID; sets != nil {
		if _, stated := s.observed.sets[track]; !stated || s.unpackageable[track] {
			s.observed.sets[track] = *sets
			_, _, err := s.describeTrack(track, *sets, s.observed.grid)
			s.unpackageable[track] = err != nil
		}
	}

	if s.firstArrival.IsZero() {
		s.firstArrival = placed.Unit.ArrivalTS
	}

	if len(s.held) >= s.maxObservationUnits() {
		s.discarded(placed.Unit.TrackID)
		return fmt.Errorf(
			"channel: %s held %d units without every declared track stating its parameter sets",
			s.options.Channel, len(s.held))
	}
	s.held = append(s.held, placed)

	if !s.observed.complete(s.presentTracks()) {
		if !s.graceExpired(placed) {
			return nil
		}
		// The arrival stamps span the grace (ten seconds at the default d) and a
		// declared track has still not described itself. Under strict that is a
		// rejection naming the address that produced nothing; under degraded the
		// Configuration opens without it and the channel says so.
		if err := s.decideAbsent(); err != nil {
			return err
		}
	}

	return s.openWithHeld(ctx)
}

// maxObservationUnits bounds what the sink holds while it waits for every declared
// track to state its parameter sets (ING-12): what the declared tracks carry, at
// timing.UnitRate's rate each (the grid's frame rate for video, 48 kHz over 256
// samples for any other track, described or not), over the start grace and one
// segment more. A stream arriving at its own pace therefore meets the grace first,
// at every d and on any ladder, and a stream past this count is not describing its
// tracks. At the default d = 2 s one 50 fps video and one audio track hold 2850
// (dev-2677); a fixed 4096 fired before the grace on a ladder at d = 6 s.
//
// The span also covers the window of a channel with an hls-pull input. A resumed
// hls-pull input fetches its catch-up back to back, so the stamps span the
// fetches and not the media, and its audio joins after its video (on the PDT
// anchor once the video is placed and T/2 later), so the sink can hold a
// catch-up's video before any grace fires. The catch-up starts no further back
// than the window (internal/ingest's catchUpStart), so the window is its extent;
// the reader's playlist cap of W/d + 3 segments is what bounds such a channel's
// hold where the window is long (dev-2677).
func (s *Sink) maxObservationUnits() int {
	fps := s.observed.grid.Config().FrameRate
	rate := 0.0
	for _, track := range s.options.Tracks {
		rate += timing.UnitRate(track.kind == paramsets.KindVideo, track.timescaleOn(s.observed.grid), fps)
	}
	span := s.startGrace() + s.options.SegmentDuration
	if s.options.AnyPulled {
		span += s.options.Window
	}
	return int(math.Ceil(rate * span.Seconds()))
}

// openWithHeld opens the generation over what the stream revealed and pushes
// everything the sink held while it waited for it.
func (s *Sink) openWithHeld(ctx context.Context) error {
	generation, err := s.open(ctx, s.observed)
	if err != nil {
		return err
	}
	s.current, s.configID = generation, generation.configID
	s.adoptFills()
	// A catch-up starts before the channel opens on anything else, or never: a
	// session that joins later, a failover's or a first dial that failed, would
	// fetch from a seed the volume has moved past (dev-2520).
	s.options.Frontier.Disarm()
	s.options.Arrivals.Disarm()

	held := s.held
	s.held = nil
	for _, pending := range held {
		if err := s.push(ctx, pending); err != nil {
			return err
		}
	}
	return nil
}

// decideOnDeadline applies the start policy on a wall-clock deadline measured from
// s.started, for the channel that has not opened a Configuration yet.
//
// It is the other half of graceExpired, which measures the span between *arrival
// stamps* and is unreachable in the case that matters most: a channel where **no**
// input arrives at all produces nothing to measure, so no unit ever gets as far as
// being asked whether the grace expired. Before this, such a channel fell through
// to maxObservationUnits, a bound on units that never come, and waited forever on
// a mistyped address.
//
// So the two live side by side rather than one replacing the other, and both reach
// the same verdict through the same decideAbsent. This one is a reading of the
// clock, so it does not wait for media: on a live node it falls due first, the
// grace after the channel started, while media may still be arriving, because
// arrival stamps are wall readings taken after s.started and cannot span the grace
// sooner. It is polled every d/2 from a ticker created before s.started is read,
// so it can fire a tick after it fell due, and graceExpired can win in that
// window as well as where the stamps run ahead of the sink's clock, as
// startGraceSegments lists.
//
// A channel where nothing arrived has no grid, so it cannot describe a
// Configuration at all — decideAbsent answers that with the strict rejection
// naming every declared input, whatever the policy says, because a Configuration
// is a track set and an empty one is not one.
//
// Unless the operator described it instead. A channel that declared its format
// reaches a different verdict here, and reaches it sooner: it opens the
// Configuration it was declared and goes on air on slate (GEN-5). That is the
// first question asked below, because for such a channel none of the reasoning
// above applies — there is no description to wait for.
func (s *Sink) decideOnDeadline(ctx context.Context, now time.Time) error {
	if s.started.IsZero() {
		return nil
	}
	if s.coldStartDue(now) {
		return s.coldStart(ctx, now)
	}
	if now.Sub(s.started) < s.startGrace() {
		return nil
	}
	if s.observed.complete(s.presentTracks()) {
		// The stream described itself on this very tick's boundary; the arrival
		// path is about to open the Configuration and this one must not race it.
		return nil
	}
	if err := s.decideAbsent(); err != nil {
		return err
	}
	if !s.observed.complete(s.presentTracks()) {
		// Nothing arrived, so there is no grid and no Configuration to open. This
		// is unreachable in practice — decideAbsent rejects an all-absent track
		// set by name — and returning rather than opening keeps it that way
		// instead of handing output.NewWriter a zero grid.
		return nil
	}
	return s.openWithHeld(ctx)
}

// coldStartDue reports whether this is a channel that may open a Configuration
// it was declared rather than told, and has waited long enough to.
//
// Three conditions, and each one is a different sentence. The declaration is
// what separates a channel that may synthesise its ladder from one that must
// still fail loudly (see generation.go). A generator has to exist, because a
// Configuration opened with nothing to fill it would be a channel that went on
// air to serve nothing. And nothing may have arrived: a channel that has begun
// to describe itself is discovering its format, and the start grace is what
// waits for the rest of that description — synthesising over the top of it would
// be answering a question the stream is in the middle of answering.
func (s *Sink) coldStartDue(now time.Time) bool {
	return s.options.FrameRate.Num > 0 && s.options.Slate != nil &&
		s.observed.grid == (timing.Grid{}) &&
		!now.Before(s.started.Add(s.coldStartGrace()))
}

// coldStartGrace is how long a declaring channel waits before it synthesises:
// its own loss timeout, and the start grace only for a channel that switched the
// clock-driven timeout off.
//
// The loss timeout and not the start grace, because the two waits are for
// different things. The start grace waits for the *stream to describe itself* —
// five segments of it, generously, since a slow PSI cadence is not a fault — and
// a channel that wrote its format down has nothing to wait for. What is left to
// establish is only that the input is not delivering, which is precisely the
// question GEN-7's loss timeout answers everywhere else in this package, and
// answering it with a second number would be a second threshold for one fact.
// At the schema's defaults that is two segments, so a channel with no feed is
// serving slate inside the ten seconds GEN-5 asks for rather than at the end of
// the ten the start deadline spends.
func (s *Sink) coldStartGrace() time.Duration {
	if s.options.Filler.LossTimeout > 0 {
		return s.options.Filler.LossTimeout
	}
	return s.startGrace()
}

// coldStart opens the declared Configuration and enters the fill that is already
// true of it.
//
// The detector is built here rather than left to open, and it is built already
// filled. A cold start is not a gap that has to time out — there is no ingest to
// have lost — so the fill is the Configuration's opening condition, which is
// what lets presence report FILLER on its first row instead of flickering
// through LIVE for the one tick it would take a timeout to elapse. Recovery is
// unaffected: no track has transitioned, so the first real media ends the fill
// on the hysteresis alone, exactly as it would after any outage.
func (s *Sink) coldStart(ctx context.Context, now time.Time) error {
	observed, err := s.synthesise(now)
	if err != nil {
		return err
	}
	s.observed = observed

	s.detector = newLossDetector(s.options.Filler, s.options.Report, s.channelLog(),
		s.options.Tracks, s.frontierAt(now))
	s.detector.coldStart()
	return s.openWithHeld(ctx)
}

// graceExpired reports whether the healthy tracks have covered the start grace.
//
// The span is between the arrival stamps of the first unit and this one, not
// between clock readings. It is the reading that does not fire on a live node
// before decideOnDeadline does (see there and at startGraceSegments): it matters
// where the stamps outrun the sink's clock, a backlog delivered in a burst or a
// scripted clock.
func (s *Sink) graceExpired(placed timing.GridUnit) bool {
	if s.firstArrival.IsZero() || placed.Unit.ArrivalTS.IsZero() {
		return false
	}
	return placed.Unit.ArrivalTS.Sub(s.firstArrival) >= s.startGrace()
}

// decideAbsent applies the start policy to the declared tracks that have said
// nothing.
//
// Under strict it returns the defect. Under degraded it records them, so the
// Configuration opens with the track set the stream actually described and the
// channel reports DEGRADED from its first scrape rather than looking thin and
// healthy.
func (s *Sink) decideAbsent() error {
	var absent []trackSpec
	for _, track := range s.options.Tracks {
		if _, stated := s.observed.sets[track.id]; !stated {
			absent = append(absent, track)
		}
	}
	if len(absent) == 0 {
		return nil
	}

	// A channel where *nothing* described itself is not degraded, it is not a
	// channel: a Configuration is a track set, and the degraded policy is about
	// serving a thinner ladder rather than an empty one. So the strict rejection
	// applies whatever the policy says.
	if s.startPolicy() != startPolicyDegraded || len(absent) == len(s.options.Tracks) {
		return absentInputs(absent, s.startGrace())
	}
	for _, track := range absent {
		s.absent[track.id] = true
	}
	return nil
}

// startGrace is the configured wait, or the derivation from d.
func (s *Sink) startGrace() time.Duration {
	if s.options.StartGrace > 0 {
		return s.options.StartGrace
	}
	return defaultStartGrace(s.options.SegmentDuration)
}

// startPolicy is the configured policy, defaulting to the schema's default rather
// than to the zero value — an empty string reaching here is a caller that built a
// SinkOptions by hand, and the safer of the two answers is the one that refuses to
// go on air quietly.
func (s *Sink) startPolicy() string {
	if s.options.StartPolicy == "" {
		return startPolicyStrict
	}
	return s.options.StartPolicy
}

// presentTracks is the declared set minus whatever the degraded policy excluded. It
// is what a Configuration's track set is: what the stream described, not what the
// operator asked for.
func (s *Sink) presentTracks() []trackSpec {
	if len(s.absent) == 0 {
		return s.options.Tracks
	}
	present := make([]trackSpec, 0, len(s.options.Tracks))
	for _, track := range s.options.Tracks {
		if !s.absent[track.id] {
			present = append(present, track)
		}
	}
	return present
}

// push stamps the generation's identity onto a unit and hands it to the packager.
//
// The identity is stamped here rather than in the anchoring stage because it is
// the generation's: a ConfigID is projected from the log, and the stage that
// places a unit on the grid has no log to project.
//
// A unit carrying a paramset epoch is folded into any reconfiguration already
// being assembled, or starts one, before anything else happens to it — a
// genuine change has to be reconfigured into a new Configuration before it is
// pushed anywhere, ADR-0008's "boundaries truncate at the change" (a track-set
// add's boundary waits for the video instead: see pendingReconfigure.adds). While that
// reconfiguration is still being assembled every unit, whichever track it
// belongs to, is held rather than pushed: see reconfigureIfChanged and
// commitReconfigure for why, and holdPending for where they land.
//
// A unit below the open Configuration's handover is dropped, and so is a
// quarantined track's and an absent one's; every unit this function drops is
// counted on the sink edge (dev-658, dev-764). The handover drop is the write side of the rule open states: a
// Configuration whose handover had to be pushed past its predecessor's does not
// own the positions it was pushed over, so it must not write into them either.
func (s *Sink) push(ctx context.Context, placed timing.GridUnit) error {
	track := placed.Unit.TrackID
	// A track whose epoch cannot be packaged is quarantined until one that can
	// arrives: the epoch's own unit and every one after it are dropped, and
	// counted (dev-658).
	if s.unpackageable[track] && placed.Unit.ParamSets == nil {
		s.discarded(track)
		return nil
	}
	if placed.Unit.ParamSets != nil {
		if !s.reconfigureIfChanged(placed) {
			s.discarded(track)
			return nil
		}
	}
	if placed.Reconfigures && s.pending == nil && placed.Grid.Config() != s.observed.grid.Config() {
		s.reconfigureForRate(placed)
	}
	if s.pending != nil && !s.pending.keepsOld(placed) {
		return s.holdPending(ctx, placed)
	}

	seenAt := s.arrival(placed.Unit)
	stamp := s.stampAt(track, seenAt)
	// The fill runs up to meet returning media before the media is written, so
	// the positions between where slate stood and where the feed came back are
	// not left to nobody. Before the re-anchor as well as before the push: the
	// tail of a filler span belongs to the Interval that was in force while it
	// ran, not to the one the returning feed is about to open.
	if err := s.fillToMeet(track, placed.Segment); err != nil {
		return err
	}
	if err := s.fillStep(track, placed.Segment); err != nil {
		return err
	}
	if err := s.fillSilence(track, placed.Segment, stamp); err != nil {
		return err
	}

	if placed.Boundary {
		if err := s.reanchor(placed); err != nil {
			return err
		}
	}
	if err := s.recordDrift(placed, seenAt); err != nil {
		return err
	}

	// The detector learns that real media is flowing here and nowhere else, which
	// is what keeps a fill from ending itself: the generator's own units reach
	// the packager through deliver below, and deliver never tells the detector
	// anything. A quarantined epoch has already returned above, because media
	// this Configuration cannot package is not media coming back.
	if s.detector != nil {
		s.detector.saw(track, stamp)
	}
	if at, produced := s.slate.produced[track]; !produced || placed.Segment > at {
		s.slate.produced[track] = placed.Segment
	}

	if at, generated := s.slate.generated[track]; generated && placed.Segment <= at {
		// The generator already wrote this position, and a position is one
		// producer's or the other's — never half filler (internal/store's
		// filler.go states the rule the archive is built on). This is the half
		// of live-wins that fillOpen cannot decide: the fill writes the
		// position the clock is in, on the tick, and the returning feed's
		// media for that position arrives after it, later than the clock by
		// ADR-0002's snap residual plus the pipeline. So a recovery usually
		// comes back into a position the fill has reached, but not always: a
		// return that re-anchors on a boundary before the fill's tick owns the
		// position, and none of its video is dropped here (dev-913). A unit that
		// presents ahead of its first IDR, an audio frame (dev-933), can still
		// map into the fill's last position and be dropped here: 1 to 52
		// audio units in the runs archived on dev-2074 and dev-2075.
		// Where the fill did write the unit's position, writing the media
		// anyway was dev-79: refused by the archive where the fill had completed
		// the position — a corruption ticket (runbook A7) per outage on a
		// healthy input — and appended behind the slate where the fill still
		// held it open, a hundred frames in a fifty-frame position that nothing
		// counted. The live run begins at the first position the fill did not
		// reach, which is at most two positions on, and fillTracks
		// stops running ahead of a flowing feed so that it is only ever the
		// boundary and not the whole hysteresis window.
		//
		// After the facts above and not before them: the detector has seen
		// real media, which is what ends the fill, and produced records that
		// the ingest reached the position, which is true. Not an SLI, like
		// the handover drop below — what an operator sees is the filler span
		// closing — but counted, because it is real media that never reaches
		// a viewer (dev-658).
		s.discarded(track)
		return nil
	}

	if placed.Segment < s.current.handover {
		// Below this Configuration's handover, which means the Configuration
		// before it owns this position and has very likely already published it.
		// The unit is dropped, on whichever track it arrived, for the same reason
		// internal/timing's place drops a unit that maps before its own Interval
		// opened: media from before a boundary was never the far side's to
		// produce. Writing it anyway would put a segment in a namespace whose own
		// document can never advertise it — internal/dash/period.go bounds a
		// Period below by the handover and internal/hls/media.go floors a playlist
		// at it — and would leave two Configurations holding real content for one
		// wall-clock cell, which is an overlap the archive has no way to resolve
		// at harvest (ADR-0004: a Configuration's content is [handover, next
		// handover)).
		//
		// It is only ever reachable on a Configuration whose handover was pushed
		// (see open), so it is bounded by that push: one whole cell of that
		// Configuration's own media per cell it was pushed by, at a boundary where
		// the encoder had already restarted. The alternative — leaving the
		// handover where it collided — costs a Period that a playing client is
		// holding, measured as a permanent dash.js freeze (internal/dash/period.go's
		// header), which is not a trade between equals.
		//
		// Not an SLI, like place's own drop and for the same reading: a frame
		// of media from before a boundary is not one. What is visible is the
		// boundary itself, which is a ConfigurationOpened row, and the units
		// are counted (dev-658).
		s.discarded(track)
		return nil
	}
	if placed.Segment < s.current.held[track] {
		// At or below the newest position the namespace already holds for this
		// track: a restart's returning feed, back inside a cell the previous
		// process packaged. That position was served, and a URL a player or a
		// CDN already holds keeps its bytes (OUT-8), so the unit is dropped and
		// counted as one below the handover is, and the position is served from
		// the pack (dev-2271).
		s.discarded(track)
		return nil
	}
	if s.absent[track] {
		// A track the degraded start opened without, still undescribed: the
		// Configuration has no fragmenter for it, so the unit is dropped here and
		// counted rather than handed to a packager that would ignore it (dev-764).
		// Its sets, when they arrive, adopt it above.
		s.discarded(track)
		return nil
	}
	return s.deliver(placed, seenAt)
}

// discarded counts one unit of track the sink dropped, on monitor.EdgeSink
// (dev-658, dev-768).
func (s *Sink) discarded(track api.TrackID) {
	if s.options.Report != nil {
		s.options.Report.DroppedOn(monitor.EdgeSink, track, 1)
	}
}

// deliver stamps the generation's identity onto a placed unit and hands it to the
// packager.
//
// It is the half of push that does not care where the unit came from, and that
// is fill.go's rule stated as a function: a generated unit and an ingested one
// arrive here alike, are stamped with the same ConfigID and IntervalID, and
// reach the same packager — so the store, the chunker, the spill and both
// manifest views cannot tell which producer was on air, and never learn that a
// second one exists.
func (s *Sink) deliver(placed timing.GridUnit, seenAt time.Time) error {
	placed.ConfigID = s.current.configID
	placed.IntervalID = s.current.interval
	if err := s.current.packager.Push(placed); err != nil {
		return err
	}

	// After the push, not before: a unit the packager refused has not been
	// produced, and counting it as presence would report a track that is losing
	// every span as healthy. The Configuration's claim on its own handover is
	// recorded on the same terms and for the same reason — it is a claim about
	// content that exists, and it is not made until every track this
	// Configuration describes has made it (see generation.wrote).
	s.presence.saw(placed.Unit.TrackID, placed.Segment, s.stampAt(placed.Unit.TrackID, seenAt))
	s.tapPreview(placed, seenAt)
	s.current.thumbs.tap(placed, s.observed.sets[placed.Unit.TrackID], seenAt)
	// After the push too: a position closes, and its pad is coded, while the
	// first unit of the next one is pushed, so the sets that unit carries must
	// not yet be in force for it.
	s.current.hear(placed, s.observed.sets[placed.Unit.TrackID])
	s.current.wrote[placed.Unit.TrackID] = true
	if len(s.current.wrote) == s.current.tracks &&
		(s.occupied == unoccupied || s.current.handover > s.occupied) {
		s.occupied = s.current.handover
	}
	return s.publishState()
}

// tapPreview copies a random-access video unit into the channel's preview cell
// (MON-4). It is the whole of the media path's knowledge of the preview: one
// pointer check, one comparison, and a lock-free store.
//
// It runs here — after the packager accepted the unit — for the same reason
// presence does. A unit the packager refused was never produced, and showing an
// operator a frame that no client can be served is showing them the wrong thing
// at the one moment they most need the right thing.
//
// It taps the *delivered* stream and so it sees generated units as well as
// ingested ones, which is not an accident of where the call sits: fill.go's
// whole claim is that the two are indistinguishable below this point, and an
// operator looking at a channel in filler wants to see "No input 00:01:23"
// rather than the last live frame from four minutes ago.
//
// One video track, not the ladder. ADR-0010 generates from one video variant, and
// previewing every rendition would multiply the decode budget by the ladder's
// width to show N pictures of one picture.
func (s *Sink) tapPreview(placed timing.GridUnit, seenAt time.Time) {
	if s.options.Preview == nil || !placed.Unit.RandomAccess {
		return
	}
	// isVideo first: every audio unit is a random access point, and previewTrack
	// measures each video track's SPS.
	track := placed.Unit.TrackID
	if !s.isVideo(track) || track != s.previewTrack() {
		return
	}
	sets, described := s.observed.sets[track]
	if !described {
		// Unreachable through push, which observes before it delivers, but the
		// cell must never be handed an access unit whose parameter sets nobody
		// has: the decoder refuses a sample it cannot bound the picture size of,
		// and a cell full of undecodable bytes is a preview that is permanently
		// 503 with the wrong reason.
		return
	}
	s.options.Preview.Put(sets.Codec, sets.Records, placed.Unit.Payload, seenAt)
}

// previewTrack is the video track the preview is taken from: of the declared
// video tracks this Configuration opened, the one with the smallest picture in
// luma samples, ties going to declaration order (ADR-0010 O8). A track absent
// under the degraded start policy is no candidate, and neither is one whose
// parameter sets cannot be measured.
//
// The size is read off the parameter sets the Configuration opened with, and not
// off a bandwidth hint, because the answer has to be the same on every node and
// across every restart (HA-4) — an operator comparing two nodes' previews is
// comparing two pictures, and a rule that read a number the operator edits would
// silently change which rendition it showed. A new Configuration can change the
// answer, when an encoder rescales a rendition, and that is intended.
func (s *Sink) previewTrack() api.TrackID { return s.smallestVideo(s.observed.sets) }

// smallestVideo is previewTrack's rule over a given set of parameter sets: a
// Configuration being opened asks it of the observation it opens with, before
// that observation is the sink's (see thumbnailInit).
func (s *Sink) smallestVideo(observed map[api.TrackID]api.ParamSets) api.TrackID {
	var chosen api.TrackID
	smallest := 0
	for _, declared := range s.presentTracks() {
		if declared.kind != paramsets.KindVideo {
			continue
		}
		sets, described := observed[declared.id]
		if !described {
			continue
		}
		width, height, err := paramsets.VideoDimensions(sets)
		if err != nil {
			continue
		}
		if luma := width * height; chosen == "" || luma < smallest {
			chosen, smallest = declared.id, luma
		}
	}
	return chosen
}

// reconfigureIfChanged folds a unit's paramset epoch into the reconfiguration
// being assembled, starting one if none is open, when the epoch is not what
// the open generation already describes for that track — including a track
// this Configuration opened without, under the degraded start policy:
// adopting an input that was absent is a new Configuration rather than an
// adjustment to this one, exactly as declaredTracks' stageTracks comment
// already promises.
//
// It never runs the classifier, and it does not need to: what decides is
// whether the epoch describes a different init, which is a comparison of this
// unit's records against the ones in force and not a judgement about a run of
// units (describesTheSameInit). An epoch that alters an init-defining field is
// definitive the instant it is seen, under either carriage; one that alters
// none is absorbed, under either carriage. What is decided separately, and only
// once every track that is going to speak has had the chance to, is *when the
// Configuration those epochs describe actually opens* — see pendingReconfigure
// and holdPending.
//
// The absorbed case returns early here, before s.observed.sets is touched, and
// that is the invariant rather than a shortcut: the Configuration's records are
// what its inits were built from and what an inband track's samples carry, so
// an absorbed epoch must reach neither. Updating them would leave Sink.matches
// comparing a restart against records no init was ever built from, and would
// leave an inband channel prepending sets its own init does not describe. Under
// inband carriage the Configuration's records are frozen for its life: an
// absorbed epoch is counted and changes no byte.
//
// It is still an epoch everywhere else. timing's carry/drop pair moves a
// dropped unit's sets onto that track's next emitted unit because "dropping the
// one frame carrying the audio ASC once silenced both tracks of a healthy
// channel for a whole run" (stage.go), and nothing here changes that — only the
// sink's verdict about what the epoch costs.
// reconfigureForRate starts a Configuration change for a frame rate that
// settled at a new value: the one Configuration-opening change no unit carries
// a parameter-set epoch for.
//
// It is reconfigureIfChanged's path and not a second one — the same
// pendingReconfigure, the same commit, the same ladder-wide assembly — with the
// two differences a rate change actually has.
//
// The change is the *grid*, which is where Configuration identity already lives:
// Sink.matches compares prior.Grid against the observation's first thing, and
// api.GridConfig carries FrameRate. So the guard at the call site is that the
// placed unit's grid differs from the open Configuration's, which is also what
// makes this terminate: commitReconfigure re-pushes the triggering unit, and by
// then the observation holds the new grid.
//
// And there is nothing to assemble. A parameter-set change reaches this sink as
// N separate units on a pre-encoded ladder and pendingReconfigure exists to
// coalesce them; a frame rate is one number on one grid, decided by the stage
// for the whole channel, so every present track's epoch is recorded unchanged
// at once and `ready` commits on this unit rather than idling out a segment
// waiting for siblings that have nothing to say.
//
// No Interval opens for it: Sink.reanchor returns early when the published
// anchor already matches the generation's, and the generation this opens was
// opened with exactly that anchor — so open_origin_reanchors_total does not move
// for a rate change, which is the whole point of distinguishing the two.
func (s *Sink) reconfigureForRate(placed timing.GridUnit) {
	s.pending = newPendingReconfigure(placed, s.videoTrackNames(s.presentTracks()))
	for track, sets := range s.observed.sets {
		s.pending.record(track, sets)
	}
	// The unit that settled the rate can carry an epoch of its own: an encoder
	// reconfigured for a new rate restates its SPS with new VUI timing, which
	// reconfigureIfChanged has just absorbed and counted. Those sets are the
	// encoder's current ones, so the new init holds them. Keeping the old ones
	// would also count the absorption again when the commit replays this unit
	// (dev-1864).
	if incoming := placed.Unit.ParamSets; incoming != nil {
		s.pending.record(placed.Unit.TrackID, *incoming)
	}
	if s.options.Report != nil {
		s.options.Report.FormatAdopted(placed.Unit.TrackID, monitor.AdoptionRate)
	}
}

func (s *Sink) reconfigureIfChanged(placed timing.GridUnit) bool {
	track := placed.Unit.TrackID
	incoming := *placed.Unit.ParamSets

	if current, described := s.observed.sets[track]; described && absorbs(current, incoming, placed.Unit.Payload) {
		delete(s.unpackageable, track)
		// Counted only when the records actually moved. Every sync sample of an
		// avc3 feed restates its parameter sets and most encoders restate them on
		// every IDR out-of-band too, so counting this branch wholesale would
		// report one absorption per GOP forever and say nothing about anything.
		// An absorption is a change the channel did not have to pay for, which
		// means there has to have been a change: different bytes, same init.
		if s.options.Report != nil && !sameParamSets(current, incoming) {
			s.options.Report.FormatAdopted(track, monitor.AdoptionAbsorbed)
		}
		return true
	}
	if s.pending != nil && s.pending.states(track, incoming) {
		delete(s.unpackageable, track)
		return true
	}
	if _, _, err := s.describeTrack(track, incoming, placed.Grid); err != nil {
		s.unpackageable[track] = true
		return false
	}
	delete(s.unpackageable, track)

	if s.pending == nil {
		s.pending = newPendingReconfigure(placed, s.videoTrackNames(s.presentTracks()))
		s.pending.adds = s.absent[track] && !s.isVideo(track) && len(s.pending.expectedVideo) > 0
		maps.Copy(s.pending.last, s.segmentOpened)
	}
	s.pending.record(track, incoming)
	delete(s.absent, track)
	// The epoch altered an init-defining field, so this track is adopting a
	// new init and the Configuration this pending reconfiguration will commit
	// is announced. Counted here, per track, where the verdict is reached —
	// not at the commit, which is one event for a whole ladder and could not
	// say which leg changed. The two earlier returns are why one epoch is
	// counted once: a re-sent epoch already in the pending reconfiguration
	// leaves through states(), and one that changed no field leaves through
	// the absorbed branch.
	if s.options.Report != nil {
		s.options.Report.FormatAdopted(track, monitor.AdoptionAdopted)
	}
	return true
}

// videoTrackNames narrows a track set to the video tracks' names, in the order
// they were declared.
func (s *Sink) videoTrackNames(tracks []trackSpec) []api.TrackID {
	var video []api.TrackID
	for _, track := range tracks {
		if track.kind == paramsets.KindVideo {
			video = append(video, track.id)
		}
	}
	return video
}

// holdPending buffers one unit against the reconfiguration being assembled
// and commits it once every track that is going to speak has, or the bound
// expires.
//
// Every unit is held here while a reconfiguration is pending, not only the
// ones that carry a new epoch. A Configuration boundary is one atomic instant
// for the whole channel — one new init, one new DASH Period, one HLS
// discontinuity — so a track that has not itself changed still has to move to
// the new Configuration at the same instant its siblings do, rather than a
// segment early under the old one and the next under the new. The cost is
// bounded by the same wait that bounds everything else here: at most the
// span between the first leg's evidence and the last one this reconfiguration
// waits for.
func (s *Sink) holdPending(ctx context.Context, placed timing.GridUnit) error {
	if !s.pending.ready(placed, s.isVideo) {
		s.pending.hold(placed)
		return nil
	}
	return s.commitReconfigure(ctx, placed)
}

// commitReconfigure mints the Configuration the pending reconfiguration
// describes: the old generation closes at the boundary it holds, its
// trailing position answered by gopPolicy (ADR-0008's 2026-11-18 note), the
// new one opens over the observation pendingReconfigure.next merged, and
// every unit held while the wait ran, including the one that just completed
// it, is replayed into whichever generation is current once that is done.
//
// The replay goes through push and not the packager directly, which is what
// lets it be the ordinary path rather than a second one: a held unit that
// itself carries a now-stale epoch (the very units that assembled this
// reconfiguration) compares equal to what commitReconfigure just wrote into
// s.observed and folds into nothing, and a held unit whose track never
// changed proceeds straight to the packager under the Configuration that is
// current by the time its turn comes — which, for every held unit, is the new
// one.
func (s *Sink) commitReconfigure(ctx context.Context, placed timing.GridUnit) error {
	pending := s.pending
	s.pending = nil
	next, held := pending.next(s.observed)

	// Where the new Configuration's numbering has to take over, stated before it
	// opens because Sink.open cannot work it out from the anchor alone.
	//
	// The anchor a reconfiguration inherits is the *channel's*, not the change's:
	// a paramset epoch spliced into a continuous feed breaks no anchor, so
	// observed.anchor still pins the map where the first Interval pinned it and
	// timing.PushPast clears only s.occupied — the predecessor's own handover. A
	// Configuration that changed format twenty-eight seconds into a run therefore
	// opened one position after the channel started, twenty-eight seconds behind
	// its own first segment (dev-172, measured on dev-161's adoption lane: cfg-2 opened
	// at 12:15:56 announcing a takeover at 12:15:28). What that costs is not
	// latency — it is a Period claiming a run of positions its own namespace holds
	// nothing in, and the predecessor's Period truncated to the same run of its
	// own real content, which is what left a 20 s window with one Period where it
	// should have carried two.
	//
	// pendingReconfigure.opened is the answer and is already held: the position
	// the first evidence of the change arrived at, which is where every replayed
	// unit is at or above and so where this Configuration's content begins —
	// ADR-0008's "the boundary belongs where the change was first seen", one
	// identity up from the grid and anchor pendingReconfigure already takes from
	// the triggering unit. Raised rather than assigned, so the collision rule the
	// floor already enforced — a Configuration minted inside the cell its
	// predecessor handed over in is still pushed past it — keeps its answer.
	if floor := pending.opened - 1; s.occupied == unoccupied || floor > s.occupied {
		s.occupied = floor
	}

	if err := s.closeForReconfigure(); err != nil {
		return errors.Join(err, s.stoppedBetweenConfigurations(ctx))
	}
	generation, err := s.open(ctx, next)
	if err != nil {
		return errors.Join(err, s.stoppedBetweenConfigurations(ctx))
	}
	s.current, s.configID, s.observed = generation, generation.configID, next
	s.adoptFills()

	for _, unit := range append(held, placed) {
		if err := s.push(ctx, unit); err != nil {
			return err
		}
	}
	return nil
}

// recordDrift appends the open Interval's drift when the stage read it again
// on the same anchor: a same-map release (dev-1421) judges the feed's gaps from
// the new reading, so the log records it for a restart to be judged from the
// same one (OUT-8, dev-2260). A boundary records its drift on its IntervalOpened.
func (s *Sink) recordDrift(placed timing.GridUnit, at time.Time) error {
	if placed.Drift == nil || s.current.drift == nil || *placed.Drift == *s.current.drift ||
		placed.Anchor.Published(placed.Grid) != s.current.anchor {
		return nil
	}
	s.current.drift = placed.Drift
	return s.current.writer.RecordDrift(api.IntervalDriftMeasured{
		ConfigID:   s.current.configID,
		IntervalID: s.current.interval,
		Drift:      *placed.Drift,
		Measured:   at,
	})
}

// reanchor opens the next Interval when the anchoring stage broke the anchor and
// the Configuration did not change under it.
//
// The stage decides *that* a boundary happened, because it holds the evidence;
// this decides *which* boundary it was, because that depends on a fact only the
// open generation holds. A re-anchor and a reconfiguration both arrive as a run
// of units whose timestamps left the anchor in force, and whether the parameter
// sets that rode in with them are new is a question about the epoch this
// Configuration already describes. So the anchor is the test: a reconfiguration
// has already minted a generation whose first Interval opened on the new anchor,
// and opening a second one on top of it would record an Interval with no content
// in it.
//
// StartInterval on the live writer, not a new one: the grid, the storage namespace
// and the ConfigID all stay, and only the map from the encoder's timeline onto
// the grid moves (TIME-1). availabilityStartTime cannot move here because it is
// the grid's, and the grid is the writer's — which is the whole reason ADR-0004's
// two boundary kinds land on opposite sides of the OutputWriter seam.
func (s *Sink) reanchor(placed timing.GridUnit) error {
	anchor := placed.Anchor.Published(placed.Grid)
	if anchor == s.current.anchor {
		return nil
	}

	// The Interval takes its numbering over after every position the fill has
	// already written, as a new Configuration's handover does (handoverFloor,
	// timing.PushPast, ADR-0004). The fill ran up to meet this unit just before
	// (fillToMeet), so on a recovery the snapped anchor usually lands on a
	// position the fill wrote, or one before it. Those positions stay the
	// earlier Interval's: their media from the returning feed is dropped
	// (live-wins), and a document has already listed them. Left at the snapped
	// anchor, the Interval's boundary landed in the past. HLS inserted an
	// EXT-X-DISCONTINUITY before a segment it had already listed without one
	// (dev-1080), and under periodPolicy "interval" DASH cut the end off a Period
	// it had published (dev-1063). PushPast moves both halves of the map by whole
	// cells, so every unit lands on the position it did before. Only where the
	// Interval begins moves: to the first position the fill did not write,
	// which is where the content breaks. The stage's own anchor stays in
	// s.current.anchor, because that is what the next unit is compared with.
	published := timing.PushPast(anchor, placed.Grid.Config(), s.handoverFloor(unoccupied))

	next := s.current.interval + 1
	err := s.current.writer.StartInterval(api.IntervalBoundary{
		IntervalID: next,
		Anchor:     published,
		Drift:      placed.Drift,
		Reason:     api.IntervalAnchorBroken,
		// The boundary instant is the grid boundary the anchor snapped to,
		// not the clock reading at which the verdict was reached. They differ
		// by however long the evidence took to corroborate, and the log has to
		// name where the content actually changed — a follower replaying these
		// rows derives its own timing lock from them. The writer floors the
		// *stamp* on the rows at the instant its Configuration opened (a
		// re-anchor in the first cell snaps to before it, dev-222); the Anchor
		// carried here is what says where the content changed.
		//
		// The snapped anchor, not the pushed one. ADR-0002 snaps down, so the
		// snapped instant is never ahead of the clock, and the push can put
		// the pushed one up to a cell ahead of it. Stamped there, the rows
		// sorted after every row the channel appended at the clock inside
		// that cell: a reconfiguration's Configuration opened ahead of the
		// Interval in front of it, the projection read an Interval opening
		// under a Configuration no longer in force, and every manifest answered
		// 500 for good (dev-1063, dev-222 from the other side).
		At: anchor.At,
	})
	if err != nil {
		return err
	}

	s.current.interval, s.current.anchor, s.current.drift = next, anchor, placed.Drift
	cause := s.reanchorCause(placed, next)
	if s.options.Report != nil {
		s.options.Report.Reanchored(uint64(next), cause)
	}
	return nil
}

// reanchorCause is the cause a re-anchor is counted under. The anchoring stage
// stamps one on every boundary it opens (dev-759), so a boundary with none is that
// promise broken: it is said once, as an ERROR naming the channel and the track
// whose unit opened it, and counted under timeline, every corroborated break
// that is not a rebind (dev-955). A label of its own, cause="unknown", was a
// series nobody read for a fault the log names.
func (s *Sink) reanchorCause(placed timing.GridUnit, interval api.IntervalID) timing.ReanchorCause {
	if placed.Cause != "" {
		return placed.Cause
	}
	if log := s.channelLog(); log != nil {
		log.Error("the anchoring stage opened an Interval with no re-anchor cause, which it stamps on every "+
			"boundary; counted as timeline", "track", string(placed.Unit.TrackID), "interval", uint64(interval))
	}
	return timing.CauseTimeline
}

// channelLog is this sink's logger, scoped to the channel, and nil when the
// caller named none. The scope is here rather than at every call site because a
// channel-level line an operator reads is not worth reading without the channel
// on it.
func (s *Sink) channelLog() *slog.Logger {
	if s.options.Logger == nil {
		return nil
	}
	return s.options.Logger.With("channel", string(s.options.Channel))
}

// publishState appends a StateChange row when the content condition moved.
//
// The metric is the presence tracker's to write and this row is the writer's, and
// they carry the same api.ChannelState value. A dashboard that knew a channel had
// been degraded while the archive did not would leave a view service replaying the
// log unable to say when — which is precisely the span someone reads a log for.
func (s *Sink) publishState() error {
	state := s.presence.State()
	if state == s.published {
		return nil
	}
	s.published = state
	return s.current.writer.PublishState(state)
}

// closeGeneration tears down whatever Configuration was open and reports the
// channel stopped.
//
// The presence tracker goes with it. It is scoped to a Configuration's track set,
// and a channel that comes back with a different one is a different comparison.
func (s *Sink) closeGeneration() error {
	if s.current == nil {
		return nil
	}
	err := errors.Join(s.closeFillerSpan(), s.current.close())
	s.current, s.presence, s.published = nil, nil, ""

	if s.options.Report != nil {
		s.options.Report.State(monitor.ChannelStopped)
	}
	return err
}

// stopOverran reports whether the channel was asked to stop at its boundary and
// was cancelled before every track reached it: the drain deadline cut a graceful
// stop short (dev-2318). The request may still be untaken when the cancellation
// wins consume's select, so it is read here as well. A channel with nothing
// open has nothing to cut short.
func (s *Sink) stopOverran() bool {
	select {
	case <-s.options.Graceful:
	default:
		return false
	}
	if s.stop == nil {
		return !s.stopAtBoundary()
	}
	return !s.boundaryReached()
}

// takenOver reports whether the channel was stopped because the node was taken
// over (hub.ErrTakenOver). The taker writes from the answer on, so the position
// open here is finished for no one and is abandoned as an overrun stop's is: a
// reader of it retries against the taker rather than being served a copy
// concealed here that differs from the taker's (dev-2770). A channel with nothing
// open has nothing to abandon.
func (s *Sink) takenOver(ctx context.Context) bool {
	return s.current != nil && errors.Is(context.Cause(ctx), hub.ErrTakenOver)
}

// abandonGeneration ends the open Configuration as a SIGKILL would have
// (generation.abandon): nothing is completed or recorded, so the position the
// stop could not finish is the next process's gap (dev-2318). The units that
// position held are dropped by that decision, so they are counted where the
// sink counts the other units its teardown drops (dev-764): on monitor.EdgeSink.
func (s *Sink) abandonGeneration() error {
	if s.current != nil && s.options.Report != nil {
		for track, n := range s.current.packager.OpenUnits() {
			s.options.Report.DroppedOn(monitor.EdgeSink, track, n)
		}
	}
	err := s.current.abandon()
	s.current, s.presence, s.published = nil, nil, ""
	if s.options.Report != nil {
		s.options.Report.State(monitor.ChannelStopped)
	}
	return err
}

// closeForReconfigure tears down the open Configuration the way a
// reconfiguration does: the presence tracker goes with it, exactly as
// closeGeneration's does, but nothing reports the channel stopped — it is
// not, and the caller opens the next generation immediately after this
// returns. If this close or that open fails, stoppedBetweenConfigurations says
// so instead.
//
// The boundary-aware stop (stop.go) deliberately does not apply here, and that is
// the same question with a different answer. A channel being stopped has nothing
// else waiting on the position it holds, so finishing it costs a few seconds of a
// drain and buys a whole segment. A reconfiguration has the *new* Configuration's
// media already arriving: holding the old position open to its boundary would
// delay everything the new one describes by up to a segment, on a channel that is
// staying on air — and the discontinuity is published either way. So the position
// is concluded here rather than completed.
func (s *Sink) closeForReconfigure() error {
	// The segment-start judgement is the Configuration's, so it goes with it. See
	// Sink.segmentOpened, and misalignedSegmentStart for why this is the line
	// between a defect that is permanent and one that is not.
	s.segmentOpened, s.sapChecked, s.sapMissed = nil, nil, nil

	if s.current == nil {
		return nil
	}
	err := errors.Join(s.closeFillerSpan(), s.current.closeForReconfigure())
	s.current, s.presence, s.published = nil, nil, ""
	return err
}

// stoppedBetweenConfigurations reports the channel stopped when a
// reconfiguration failed to close the old Configuration (dev-1978) or to open the
// next one (dev-1720). No Configuration is open, which is what STOPPED means, and
// closeGeneration, which says so on every other way out, finds nothing to close.
//
// The old writer has already closed its Interval with reason reconfigured and
// released its session, so the StateChange goes through a session of its own,
// under the old Configuration's scope, after that row rather than over it. A
// demoted writer's refusal is not reported, as Writer.Close does not report it.
func (s *Sink) stoppedBetweenConfigurations(ctx context.Context) error {
	if s.options.Report != nil {
		s.options.Report.State(monitor.ChannelStopped)
	}
	// The scope's Term is 0 because no writer is given one: Sink.open leaves
	// output.WriterOptions.Term unset. Once a term is passed there it must be
	// passed here too, or this append is refused as stale below the fence and
	// the refusal, swallowed below, loses the STOPPED row silently.
	events, err := s.options.Timeline.OpenAppend(context.WithoutCancel(ctx),
		api.WriteScope{Channel: s.options.Channel, ConfigID: s.configID})
	if err == nil {
		err = errors.Join(events.Append(api.StateChange{
			ChannelID: s.options.Channel,
			State:     monitor.ChannelStopped,
			Changed:   s.options.Clock.Now(),
		}), events.Close())
	}
	if errors.Is(err, api.ErrStaleTerm) {
		return nil
	}
	return err
}

// gridDuration is d in grid ticks.
func (s *Sink) gridDuration() int64 {
	return int64(s.options.SegmentDuration) * timing.VideoTimescale / int64(time.Second)
}

// stageTracks is the declaration as the anchoring stage needs it.
//
// It is the whole declared set and not the present one, deliberately. The stage
// runs before the sink has decided anything about absence, and a track that starts
// arriving after a degraded Configuration opened without it still has to be placed
// on the grid — the packager holds no fragmenter for it, so push drops its units,
// counted, rather than misfiling them (dev-764), and adopting it would be a new
// Configuration rather than an adjustment to this one.
func (s *Sink) stageTracks() map[api.TrackID]timing.Track {
	tracks := make(map[api.TrackID]timing.Track, len(s.options.Tracks))
	for _, track := range s.options.Tracks {
		timescale := track.timescale
		if timescale == 0 {
			timescale = timing.AudioTimescale
			if track.kind == paramsets.KindVideo {
				timescale = timing.VideoTimescale
			}
		}
		tracks[track.id] = timing.Track{
			Timescale: timescale,
			Video:     track.kind == paramsets.KindVideo,
		}
	}
	return tracks
}

// referenceTracks chooses the declared reference video, or the first declared
// video when the channel declared none, and the first declared audio.
// s.options.Tracks preserves declaredTracks' deterministic input-name/track-list
// order, so the channel-scoped gauge has one stable meaning across runs and nodes.
func (s *Sink) referenceTracks() (video, audio api.TrackID) {
	return referenceTracks(s.options.ReferenceVideo, s.options.Tracks)
}

// referenceTracks is Sink.referenceTracks over a declaration.
func referenceTracks(declared api.TrackID, tracks []trackSpec) (video, audio api.TrackID) {
	video = declared
	for _, track := range tracks {
		if video == "" && track.kind == paramsets.KindVideo {
			video = track.id
		}
		if audio == "" && track.kind == paramsets.KindAudio {
			audio = track.id
		}
	}
	return video, audio
}
