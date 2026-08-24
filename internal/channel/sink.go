package channel

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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

// maxObservationUnits bounds what the sink holds while it waits for every declared
// track to state its parameter sets. It is generous against interleaving and tight
// against amplification (ING-12): a stream that has not described every track
// within this many units is not describing them.
const maxObservationUnits = 4096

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
// The span is measured on the arrival stamps the units carry and never on a clock
// reading, which is what makes the verdict a fact about the stream. A dead input
// produces nothing to measure, so what is measured is what the *healthy* tracks
// covered: five segments of media arrived and one declared track still said nothing
// about itself. That reading is identical on a scripted clock and on a live node,
// and it cannot fire on a process that was merely descheduled.
//
// Nothing is lost by waiting. The units are held and replayed, and their segment
// numbers come from the grid rather than from when they were published.
const startGraceSegments = 5

// defaultStartGrace is startGraceSegments of the channel's own segment duration.
func defaultStartGrace(segment time.Duration) time.Duration {
	if segment <= 0 {
		return startGraceSegments * 2 * time.Second
	}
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
	kind      packager.TrackKind
	timescale int64
	bandwidth int

	// language is the RFC 5646 tag the manifests state for this track, or empty.
	// It travels beside bandwidth because it is the same kind of fact: declared
	// by the operator, absent from the stream, and rendered by being omitted
	// when nobody declared it.
	language string

	// input and address are where this track was declared to come from. They
	// exist for one message: a channel rejected because a declared track never
	// arrived has to name the address that produced nothing, because that is the
	// field the operator mistyped.
	input   string
	address string
}

// SinkOptions are the write chain's dependencies and the channel's declaration.
type SinkOptions struct {
	// Channel is the channel this sink belongs to, and the Channel field of every
	// write scope it opens.
	Channel api.ChannelID

	// Term is the writer's fencing term. It is 0 in the standalone profile and
	// the lease's term once Milestone HA has one to give (HA-1, HA-3).
	Term api.Term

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

	// Tracks is the declared track set.
	Tracks []trackSpec

	// SegmentDuration and ChunkDuration are the grid's d and the CMAF chunk
	// target.
	SegmentDuration time.Duration
	ChunkDuration   time.Duration

	// Window is the live window the manifests advertise.
	Window time.Duration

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

	// DeterministicAnchor says whether that source yields the same grid on every
	// node. It is stated by the caller because the anchor vocabulary is
	// internal/config's.
	DeterministicAnchor bool

	// Report receives the MON-11 SLIs. Nil reports nothing.
	Report monitor.Reporter
}

// ChannelTimeline is the timeline as this package uses it: appends under a fenced
// scope, and a projection over one channel's rows.
//
// It is an interface rather than *timeline.InProcess because the ConfigID
// projection is the one thing Milestone HA replaces wholesale — a Postgres-backed
// log answers the same two questions — and because a test drives the sink over a
// log it built by hand.
type ChannelTimeline interface {
	api.Timeline

	// QueryChannel returns one channel's events in [from, to). A zero bound is
	// unbounded.
	QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error)

	// PublishPackaged advances a track's packaged-through watermark. It is the
	// log's checkpoint companion rather than a row, because it moves once per
	// segment (internal/timeline's packaged.go); the writer is what calls it, and
	// this package is only the wiring that hands it over.
	PublishPackaged(scope api.WriteScope, track api.TrackID, through int64) error

	// PublishBitrate records what a track's segments have weighed, and is the
	// log's second checkpoint for the same reason as the first: it moves once per
	// segment (internal/timeline's bitrate.go). Same wiring, same writer, and the
	// same object satisfies both.
	PublishBitrate(scope api.WriteScope, track api.TrackID, peak, average int) error
}

// Sink is one channel's write chain.
type Sink struct {
	options SinkOptions
	units   atomic.Int64

	observed observation
	held     []timing.GridUnit
	current  *generation

	// presence is which declared tracks are producing, and the channel state that
	// follows. It exists from the moment a generation opens, because the declared
	// track set is what it compares against.
	presence *presence

	// published is the state the timeline last recorded, so a transition appends
	// one row rather than one per unit.
	published api.ChannelState

	// absent are the declared tracks whose inputs never arrived, under the
	// degraded start policy. They are not in the Configuration's track set — a
	// Configuration is the track set as observed — but they are still declared,
	// which is what makes the channel degraded rather than merely small.
	absent map[api.TrackID]bool

	// firstArrival is the arrival stamp of the first unit the sink saw, which is
	// what the start grace is measured from while media is arriving.
	firstArrival time.Time

	// started is the clock reading the sink began draining at, which is what the
	// start grace is measured from when nothing is arriving at all — see
	// decideOnDeadline.
	started time.Time

	// gopChecked is the tracks whose measured IDR cadence has been judged against
	// d. Once per track, because the answer cannot change: both numbers are
	// stable, and a cadence that divides d divides it forever.
	//
	// Per track rather than once for the channel, because a ladder is N encodes:
	// two legs at -g 50 and one at -g 48 is a channel where the first cadence
	// measured is correct and a later one is not, so a single flag would answer
	// for the wrong stream and then stop asking.
	gopChecked map[api.TrackID]bool

	// segmentOpened is the last grid position each track opened a segment at, and
	// sapChecked the tracks whose segment starts have been judged. Together they
	// answer "is this unit the first of a new segment for its track", which is the
	// only moment the startWithSAP claim can be checked against the bytes.
	segmentOpened map[api.TrackID]int64
	sapChecked    map[api.TrackID]bool

	// configID is the Configuration the sink last wrote under. It outlives the
	// generation on purpose: after a run ends, "which namespace did this write
	// into" is still the question an operator and a test both ask, and the answer
	// is not zero just because the writer closed.
	configID api.ConfigID
}

// NewSink returns the write chain for one channel.
func NewSink(o SinkOptions) *Sink {
	return &Sink{
		options:  o,
		observed: observation{sets: map[api.TrackID]api.ParamSets{}},
		absent:   map[api.TrackID]bool{},
	}
}

// Units counts the placed units the sink has consumed.
func (s *Sink) Units() int64 { return s.units.Load() }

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
func (s *Sink) Drain(ctx context.Context, in <-chan api.MediaUnit) error {
	if len(s.options.Tracks) == 0 {
		// A channel that declares no tracks has no Configuration to open: a
		// Configuration is a track set, and an empty one is not one. It drains
		// instead of failing, because the supervision shell is a legitimate thing
		// to run — a node whose channels have no inputs yet is a node being set up,
		// not a node with a fault. What makes it visible is that channel_state
		// never leaves STOPPED and no segment freshness series ever appears.
		return s.drainOnly(ctx, in)
	}

	placed, err := timing.Stage(ctx, in, timing.StageOptions{
		SegmentDuration: s.gridDuration(),
		Timescale:       timing.VideoTimescale,
		ChunkDuration:   s.options.ChunkDuration,
		Tracks:          s.stageTracks(),
		// ADR-0008's thresholds go to the stage that holds the evidence. They are
		// the same values published on ConfigurationOpened, which is what makes a
		// follower replaying the log reach this stage's verdicts rather than
		// recompute them from a threshold of its own (HA-4).
		Classification: s.options.Classification,
		Report:         s.options.Report,
	})
	if err != nil {
		return fmt.Errorf("channel: starting %s's anchoring stage: %w", s.options.Channel, err)
	}

	consumed := s.consume(ctx, placed)
	closed := s.closeGeneration()

	if errors.Is(consumed, api.ErrStaleTerm) {
		return consumed
	}
	if ctx.Err() != nil && consumed == nil {
		return nil
	}
	return errors.Join(consumed, closed)
}

// drainOnly consumes the input and nothing else, for a channel with no declared
// tracks.
func (s *Sink) drainOnly(ctx context.Context, in <-chan api.MediaUnit) error {
	for {
		select {
		case <-ctx.Done():
			return nil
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
func (s *Sink) consume(ctx context.Context, in <-chan timing.GridUnit) error {
	ticker := s.options.Clock.NewTicker(s.deadlineCheckInterval())
	defer ticker.Stop()

	s.started = s.options.Clock.Now()

	for {
		select {
		case <-ctx.Done():
			return nil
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
			// A stalled track's deadline is checked on this cadence rather than
			// on unit arrival, because a track that stalls has stopped
			// producing anything to arrive on — the very case the backstop
			// exists for (PKG-5). A generation that has not opened yet has
			// nothing to check — but it does have a start verdict of its own
			// that nothing arriving would otherwise never reach.
			if s.current == nil {
				if err := s.decideOnDeadline(ctx, now); err != nil {
					return err
				}
				continue
			}
			if err := s.current.packager.CheckDeadlines(now); err != nil {
				return err
			}
			// A fired deadline moves the content condition — that is the whole
			// of how a wholly starved channel is seen at all — so the log has
			// to hear about it here. push publishes for the unit path, and a
			// starved channel has no unit path left: without this the metric
			// would say DEGRADED while the timeline still said LIVE, and a view
			// service replaying the log could not say when the input died.
			if err := s.publishState(); err != nil {
				return err
			}
		case placed, open := <-in:
			if !open {
				return nil
			}
			s.units.Add(1)
			if err := s.place(ctx, placed); err != nil {
				return err
			}
		}
	}
}

// deadlineCheckInterval is how often the deadline backstop is polled: twice a
// segment, which is generous against the grace CheckDeadlines itself applies
// and cheap enough that a channel with no stalled track never notices it.
func (s *Sink) deadlineCheckInterval() time.Duration {
	segment := s.options.SegmentDuration
	if segment <= 0 {
		segment = 2 * time.Second
	}
	if interval := segment / 2; interval > 0 {
		return interval
	}
	return time.Second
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

// checkGOP judges one track's measured cadence against d, once per track.
//
// A zero cadence is not a verdict: the stage locks one only when two consecutive
// IDR intervals agree on that track, so zero means that encoder's cadence was
// never established and there is nothing to divide d by. Failing a channel on
// that would be failing it on a number nobody measured.
//
// Every video track is judged, not just the first to lock one. A ladder is N
// encodes and one leg's -g can be wrong by itself, which is a channel that cannot
// be packaged as configured however correct its siblings are — and the reason has
// to name the leg, because that is the ffmpeg invocation the operator edits.
func (s *Sink) checkGOP(placed timing.GridUnit) error {
	track := placed.Unit.TrackID
	if placed.GOP == 0 || s.gopChecked[track] {
		return nil
	}
	if s.gopChecked == nil {
		s.gopChecked = map[api.TrackID]bool{}
	}
	s.gopChecked[track] = true

	if err := timing.GOPDividesSegment(placed.Grid, placed.GOP); err != nil {
		return misalignedGOP(track, err)
	}
	return nil
}

// checkSegmentStart judges whether a video track's segment boundaries fall on its
// random access points, once per track.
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
//     opened. A jump means the track joined or resumed, and every join lands
//     mid-GOP: that is what an input coming back after a loss looks like, and
//     ADR-0012 makes that degraded rather than fatal.
//
// The verdict is reached once per track, which is deliberately the narrow half of
// the problem. A leg that drifts out of phase after minutes of correct output is an
// anchor break rather than a misconfiguration, and it belongs with the re-anchor
// that can close an Interval and open a new one rather than with a check that can
// only refuse the channel.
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
		// A join or a resumption, not a phase.
		return nil
	case placed.GOP == 0 || timing.GOPDividesSegment(placed.Grid, placed.GOP) != nil:
		// The cadence is unknown or is itself the defect; checkGOP answers for it.
		return nil
	}

	if s.sapChecked == nil {
		s.sapChecked = map[api.TrackID]bool{}
	}
	s.sapChecked[track] = true

	if placed.Unit.RandomAccess {
		return nil
	}
	return misalignedSegmentStart(track, placed.Segment)
}

// isVideo reports whether a declared track carries video. Only video has sync
// samples to miss: every audio unit is a random access point.
func (s *Sink) isVideo(track api.TrackID) bool {
	for _, declared := range s.options.Tracks {
		if declared.id == track {
			return declared.kind == packager.KindVideo
		}
	}
	return false
}

// observe records what a unit says about the Configuration and opens the
// generation once every declared track has spoken.
func (s *Sink) observe(ctx context.Context, placed timing.GridUnit) error {
	s.observed.grid = placed.Grid
	s.observed.anchor = placed.Anchor
	if placed.Unit.ParamSets != nil {
		s.observed.sets[placed.Unit.TrackID] = *placed.Unit.ParamSets
	}

	if s.firstArrival.IsZero() {
		s.firstArrival = placed.Unit.ArrivalTS
	}

	if len(s.held) >= maxObservationUnits {
		return fmt.Errorf(
			"channel: %s held %d units without every declared track stating its parameter sets",
			s.options.Channel, len(s.held))
	}
	s.held = append(s.held, placed)

	if !s.observed.complete(s.presentTracks()) {
		if !s.graceExpired(placed) {
			return nil
		}
		// Ten seconds of media has arrived and a declared track has still not
		// described itself. Under strict that is a rejection naming the address
		// that produced nothing; under degraded the Configuration opens without
		// it and the channel says so.
		if err := s.decideAbsent(); err != nil {
			return err
		}
	}

	return s.openWithHeld(ctx)
}

// openWithHeld opens the generation over what the stream revealed and pushes
// everything the sink held while it waited for it.
func (s *Sink) openWithHeld(ctx context.Context) error {
	generation, err := s.open(ctx, s.observed)
	if err != nil {
		return err
	}
	s.current, s.configID = generation, generation.configID

	held := s.held
	s.held = nil
	for _, pending := range held {
		if err := s.push(ctx, pending); err != nil {
			return err
		}
	}
	return nil
}

// decideOnDeadline applies the start policy on a wall-clock deadline, for the
// channel that has not opened a Configuration yet.
//
// It is the other half of graceExpired, and it exists because that one measures
// the span between *arrival stamps*. That is the right measurement when media is
// arriving — it makes the verdict a fact about the stream rather than about how
// this process was scheduled — but it is unreachable in the case it matters most:
// a channel where **no** input arrives at all produces nothing to measure, so no
// unit ever gets as far as being asked whether the grace expired. Before this,
// such a channel fell through to maxObservationUnits, a bound on units that never
// come, and waited forever on a mistyped address.
//
// So the two live side by side rather than one replacing the other. Whichever
// fires first reaches the same verdict through the same decideAbsent, and a
// channel that is receiving media still reaches it on the stream's own timeline.
//
// A channel where nothing arrived has no grid, so it cannot describe a
// Configuration at all — decideAbsent answers that with the strict rejection
// naming every declared input, whatever the policy says, because a Configuration
// is a track set and an empty one is not one.
func (s *Sink) decideOnDeadline(ctx context.Context, now time.Time) error {
	if s.started.IsZero() || now.Sub(s.started) < s.startGrace() {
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

// graceExpired reports whether the healthy tracks have covered the start grace.
//
// The span is between arrival stamps and never between clock readings, so the
// verdict is a fact about the stream: a channel whose process was descheduled for
// eleven seconds has not learned anything new about its inputs.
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
// A unit carrying a paramset epoch is checked against the open generation's
// description first, because a genuine change has to be reconfigured into a
// new Configuration before it is pushed anywhere — ADR-0008's "boundaries
// truncate at the change" is what makes the order matter: the trailing
// segment of the old generation has to close short before this unit's own
// segment can open in the new one.
func (s *Sink) push(ctx context.Context, placed timing.GridUnit) error {
	if placed.Unit.ParamSets != nil {
		if err := s.reconfigureIfChanged(ctx, placed); err != nil {
			return err
		}
	}
	if placed.Boundary != timing.BoundaryNone {
		if err := s.reanchor(placed); err != nil {
			return err
		}
	}

	placed.ConfigID = s.current.configID
	placed.IntervalID = s.current.interval
	if err := s.current.packager.Push(placed); err != nil {
		return err
	}

	// After the push, not before: a unit the packager refused has not been
	// produced, and counting it as presence would report a track that is losing
	// every span as healthy.
	s.presence.saw(placed.Unit.TrackID, placed.Segment)
	return s.publishState()
}

// reconfigureIfChanged mints a new Configuration when a unit's paramset epoch
// is not what the open generation already describes for that track —
// including a track this Configuration opened without, under the degraded
// start policy: adopting an input that was absent is a new Configuration
// rather than an adjustment to this one, exactly as declaredTracks'
// stageTracks comment already promises.
//
// It never runs the classifier: M1 never absorbs an inband paramset change,
// so ADR-0008 decides this one the moment it is seen rather than after
// policy.Debounce agrees about it.
func (s *Sink) reconfigureIfChanged(ctx context.Context, placed timing.GridUnit) error {
	track := placed.Unit.TrackID
	incoming := *placed.Unit.ParamSets

	if current, described := s.observed.sets[track]; described && sameParamSets(current, incoming) {
		return nil
	}

	next := observation{
		grid:   placed.Grid,
		anchor: placed.Anchor,
		sets:   make(map[api.TrackID]api.ParamSets, len(s.observed.sets)+1),
	}
	for id, sets := range s.observed.sets {
		next.sets[id] = sets
	}
	next.sets[track] = incoming
	delete(s.absent, track)

	if err := s.closeForReconfigure(); err != nil {
		return err
	}
	generation, err := s.open(ctx, next)
	if err != nil {
		return err
	}
	s.current, s.configID, s.observed = generation, generation.configID, next
	return nil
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
// StartPeriod on the live writer, not a new one: the grid, the storage namespace
// and the ConfigID all stay, and only the map from the encoder's timeline onto
// the grid moves (TIME-1). availabilityStartTime cannot move here because it is
// the grid's, and the grid is the writer's — which is the whole reason ADR-0004's
// two boundary kinds land on opposite sides of the OutputWriter seam.
func (s *Sink) reanchor(placed timing.GridUnit) error {
	anchor := placed.Anchor.Published(placed.Grid)
	if anchor == s.current.anchor {
		return nil
	}

	next := s.current.interval + 1
	err := s.current.writer.StartPeriod(api.PeriodBoundary{
		IntervalID: next,
		Anchor:     anchor,
		Reason:     api.IntervalAnchorBroken,
		// The boundary instant is the grid boundary the new anchor snapped to,
		// not the clock reading at which the verdict was reached. They differ by
		// however long the evidence took to corroborate, and the log has to name
		// where the content actually changed — a follower replaying these rows
		// derives its own timing lock from them.
		At: anchor.At,
	})
	if err != nil {
		return err
	}

	s.current.interval, s.current.anchor = next, anchor
	if s.options.Report != nil {
		s.options.Report.Reanchored(uint64(next))
	}
	return nil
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
	err := s.current.close()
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
// returns.
func (s *Sink) closeForReconfigure() error {
	if s.current == nil {
		return nil
	}
	err := s.current.closeForReconfigure()
	s.current, s.presence, s.published = nil, nil, ""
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
// on the grid — the packager holds no fragmenter for it, so its units are ignored
// rather than misfiled, and adopting it would be a new Configuration rather than an
// adjustment to this one.
func (s *Sink) stageTracks() map[api.TrackID]timing.Track {
	tracks := make(map[api.TrackID]timing.Track, len(s.options.Tracks))
	for _, track := range s.options.Tracks {
		timescale := track.timescale
		if timescale == 0 {
			timescale = timing.AudioTimescale
			if track.kind == packager.KindVideo {
				timescale = timing.VideoTimescale
			}
		}
		tracks[track.id] = timing.Track{
			Timescale: timescale,
			Video:     track.kind == packager.KindVideo,
		}
	}
	return tracks
}
