package channel

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This package is the one place that imports both a media stage and
// internal/monitor, which makes it the one place these assertions can live.
//
// Each stage declares the slice of monitoring it needs and never imports
// internal/monitor: monitor reads internal/hub's channel snapshots and internal/hub
// builds the stages, so the import would close a cycle. The satisfaction is
// therefore structural, and structural satisfaction is exactly the kind that drifts
// silently — a method renamed on one side becomes a nil field in a struct literal
// somewhere rather than a compile error. Stating it here makes the drift fail by
// name.
var (
	_ packager.Reporter = (monitor.Reporter)(nil)
	_ ingest.Reporter   = (monitor.Reporter)(nil)
	_ timing.Reporter   = (monitor.Reporter)(nil)

	// The packager asks its MissingRecorder for this structurally, so a writer
	// whose RecordResolved drifted would publish no ruling on a PDT channel, and
	// its open spans would stop extending, with nothing failing (#1343).
	_ packager.ResolvedRecorder = (*output.Writer)(nil)

	// fillReporter is this package's own narrow slice rather than another
	// package's, but the drift it can suffer is the same one: loss.go is handed
	// whatever the sink was given, and the sink is given a monitor.Reporter.
	_ fillReporter = (monitor.Reporter)(nil)
)

// Stages is the topology the hub supervises: a source, no transforms, and this
// package's sink.
//
// There are no transforms, and that is the design rather than an omission. The
// N-input fan-in happens inside the source and the trunk's two halves are composed
// inside the sink, so what the hub sees is two stages over api.MediaUnit — which
// is exactly what its charter says it supervises.

// Options are what the composition root hands this package once, for every
// channel it will build stages for.
type Options struct {
	// Store is where every channel's segments land. It is per node rather than per
	// channel because the tiers are shared; what keeps two writers apart is the
	// scope each channel opens, not a store of its own.
	Store api.SegmentStore

	// Timeline is the shared event log, channel-scoped for the ConfigID
	// projection.
	Timeline ChannelTimeline

	// Health is the node's SLI store. Each channel writes through its own handle
	// on it, so a channel's series appear and disappear with the channel.
	Health *monitor.Health

	// Logger is where a channel's transport and demux observations go. Nil
	// discards, which is what a box-level test wants.
	Logger *slog.Logger

	// Live says this node's channels read live sources rather than a replay, and
	// it is the composition root's to state because nothing below it can tell the
	// two apart: internal/channel's own socket test binds a real UDP socket and
	// blasts a committed capture through it as fast as loopback will go, so the
	// transport is not the evidence and neither is any tolerance a replay would
	// not exceed (TestABurstDeliveredFeedIsNotADiscontinuity).
	//
	// What it buys is that a live channel's grid may not run ahead of the wall
	// clock. See timing.StageOptions.PaceToArrival and
	// TestOnlyALiveNodesChannelsArePaced.
	Live bool

	// Slates is the node's table of slate generators. Nil gets a table of this
	// call's own, which is every caller with no second use for a channel's
	// generator; the composition root hands one over because the delivery origin
	// regenerates past filler spans with the same instance (see Slates).
	Slates *Slates

	// Frontiers is the node's table of hls-program-date-time channels'
	// clocks, which the delivery origin reads each one's presentation delay
	// from (#1357). Nil records none.
	Frontiers *Frontiers

	// arrivals records the input clock each channel's ingest and sink share
	// (inputclock.Arrivals), so a test reports a socket's queue into the one the
	// built sink reads (#2367). Nil records none, and no node sets it.
	arrivals *arrivalsTable

	// Schedules is the node's table of channel schedules, which /api/streams
	// reads now/next and the schedule's age from (#1294). Nil builds each
	// channel's schedule anew on every build.
	Schedules *schedule.Schedules

	// Preview is the node's table of MON-4 IDR cells. Nil taps nothing, which is
	// what every test that is not about the preview wants and what a node with
	// the feature switched off runs as; the composition root hands over the same
	// table internal/monitor reads /preview.jpg out of.
	Preview *preview.Cells

	// Thumbnails is the decoder a channel declaring thumbnails: true makes its
	// tiles with: the composition root hands over the same preview.Decoder
	// /preview.jpg is served by, since MON-4's permit is one per channel and
	// shared by its tiles and its preview. Nil opens no image track on any channel.
	Thumbnails TileDecoder

	// PeriodPolicy resolves a channel's periodPolicy from the live
	// configuration, read by the writer as each Interval opens
	// (output.WriterOptions.PeriodPolicy). Nil records none.
	PeriodPolicy func(api.ChannelID) string

	// LiveWindow resolves a channel's window from the live configuration,
	// read by its thumbnail stage each time it floors a jump
	// (SinkOptions.LiveWindow). Nil floors at the window it was built with.
	LiveWindow func(api.ChannelID) time.Duration

	// LiveSchedule resolves a channel's schedule from the live configuration,
	// read by its poll loop once per schedule.PollInterval, so an edit to it
	// applies with no restart (config.LiveFields, #1423). A channel it does not
	// find keeps its schedule: a reapply that removed it is stopping it, and a
	// schedule installed now would outlive the table's Forget. Nil keeps the
	// schedule the channel was built with.
	LiveSchedule func(api.ChannelID) (*config.Schedule, bool)

	// PredecessorRuns is SinkOptions.PredecessorRuns for every channel.
	PredecessorRuns func() bool

	// TimingInvariants is node.timingInvariants: every channel's timing stage
	// judges its state invariants after each unit (SinkOptions.TimingInvariants).
	TimingInvariants bool
}

// Slates is the node's table of channel slate generators: the one place a
// config.FillerAppearance becomes a picture, and one instance per channel to
// render it with.
//
// It is a table rather than a constructor because two callers need one
// generator. This package fills a live span with it, and the delivery origin
// regenerates a past one with it (output.SlateSource). A second generator built
// from the same appearance would be a second translation to drift, and the
// failure mode has no symptom: a valid segment, of the right length, showing a
// different picture — which is exactly what an overlay switch honoured on one
// side and not the other would produce. Sharing the instance also shares its
// frame cache, so a regenerated position costs the encode the live span paid.
//
// A channel's entry is replaced when its appearance changes, so a reconfigure
// renders what the operator now asks for and the table stays one entry per
// channel rather than one per generation.
//
// What sharing buys is agreement going forward, not over positions already
// served. The appearance is not part of a Configuration's identity, so an edit
// resumes the same ConfigID, and regeneration renders the current appearance:
// a past filler position the origin regenerates after an edit — off the ring,
// on a view node, from the durable log after a restart — is a different
// picture from the one that went out live, under the same URL. That is decided
// and documented (#561, the user guide's section 6.6), not keyed away here as
// #499 keyed chunk duration.
type Slates struct {
	// log is the node's logger, handed to every generator this table builds.
	// internal/slate has exactly one thing to say — an HEVC Configuration whose
	// appearance it had to degrade — and this is the only place a node's logger
	// and an operator's appearance are both in scope.
	log *slog.Logger

	mu    sync.Mutex
	built map[api.ChannelID]slateEntry
}

// slateEntry is one channel's generator, the appearance it renders and the fill
// targets its cache is sized for, kept beside it because those are what say
// whether the entry is still the one the configuration asks for.
type slateEntry struct {
	appearance config.FillerAppearance
	targets    int
	generator  api.SlateGenerator
}

// NewSlates returns an empty table logging to log. Nil discards, which is what
// a box-level test wants and what Options.Logger means everywhere else here.
func NewSlates(log *slog.Logger) *Slates {
	return &Slates{log: log, built: map[api.ChannelID]slateEntry{}}
}

// For returns the generator a channel fills with, building it on first sight.
//
// It is answered from the ChannelConfig rather than from what any channel
// happens to be running, so a node that packages nothing — a view role, or a
// channel between restarts — resolves the same generator a filling one would.
func (s *Slates) For(id api.ChannelID, cfg config.ChannelConfig) api.SlateGenerator {
	appearance := cfg.Filler.Appearance

	s.mu.Lock()
	defer s.mu.Unlock()

	options := slateAppearance(appearance, s.log)
	options.Targets = fillTargets(cfg)
	if entry, built := s.built[id]; built && entry.appearance == appearance && entry.targets == options.Targets {
		return entry.generator
	}
	generator := slate.New(options)
	s.built[id] = slateEntry{appearance: appearance, targets: options.Targets, generator: generator}
	return generator
}

// Forget drops a channel's generator, for a channel a reapply removed or no
// longer admits (hub.Options.Forget, #785). Nothing regenerates with it after
// that: the origin's slate lookup reads the snapshot the reapply has already
// swapped, which no longer declares the channel. A channel that comes back is
// built a new entry on its first sight, as For does for any channel.
//
// A channel that failed or stopped and stays configured is not forgotten here
// (hub.Options.Release, #785, #970). It is still declared, so the origin's next
// regeneration of a filler position in its window calls For and rebuilds the
// entry: forgetting it would free nothing for longer than that and would pay
// the frame cache's encodes again. So the table holds at most one entry per
// channel the live snapshot declares — For's two callers are a stage the hub
// admitted and the origin, which asks only for a declared channel — and each
// entry at most its generator's cache, 2·Targets backends of two IDRs each.
// The one way past that bound is an origin read of the snapshot before a
// reapply swapped it, calling For after this ran: one entry, until the id is
// declared and removed again.
func (s *Slates) Forget(id api.ChannelID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.built, id)
}

// Frontiers is the node's table of each hls-program-date-time channel's
// Frontier, so the delivery origin states a delay from the playlists' T when
// the channel's presentationDelay is unwritten (api.ManifestInput.PresentationDelay). A channel built with no
// Frontier has no entry, and a nil table holds nothing.
type Frontiers struct {
	mu   sync.Mutex
	held map[api.ChannelID]*inputclock.Frontier
}

// NewFrontiers returns an empty table.
func NewFrontiers() *Frontiers {
	return &Frontiers{held: map[api.ChannelID]*inputclock.Frontier{}}
}

// set records the Frontier a channel was built with; nil drops its entry.
func (t *Frontiers) set(id api.ChannelID, frontier *inputclock.Frontier) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if frontier == nil {
		delete(t.held, id)
		return
	}
	t.held[id] = frontier
}

// PresentationDelay is the channel's Frontier.Target, zero for a channel
// with none.
func (t *Frontiers) PresentationDelay(id api.ChannelID) time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	frontier := t.held[id]
	t.mu.Unlock()
	return frontier.Target()
}

// Forget drops a channel's entry, for a channel a reapply removed.
func (t *Frontiers) Forget(id api.ChannelID) { t.set(id, nil) }

// arrivalsTable is each channel's input clock as Stages last built it
// (Options.arrivals). A nil table holds nothing.
type arrivalsTable struct {
	mu   sync.Mutex
	held map[api.ChannelID]*inputclock.Arrivals
}

// set records the input clock a channel was built with.
func (t *arrivalsTable) set(id api.ChannelID, arrivals *inputclock.Arrivals) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held[id] = arrivals
}

// fillTargets is how many tracks one Configuration of a channel fills: each
// declared track, and the I-frame track derived from each video one (#667).
func fillTargets(cfg config.ChannelConfig) int {
	targets := 0
	for _, track := range declaredTracks(cfg) {
		targets++
		if track.kind == paramsets.KindVideo {
			targets++
		}
	}
	return targets
}

// Stages returns the hub.Stages a node builds its channels with.
//
// It closes over the node-level dependencies and reads the per-channel ones from
// the hub's StageOptions, which is what lets the hub rebuild a channel's whole
// chain on a restart without learning what any of it is.
func Stages(o Options) hub.Stages {
	slates := o.Slates
	if slates == nil {
		slates = NewSlates(o.Logger)
	}
	return func(stage hub.StageOptions) (hub.Source, hub.Sink) {
		var report monitor.Reporter
		var refusals ingest.DoorReporter
		if o.Health != nil {
			// Opened on this Configuration's tracks and inputs, so a restart
			// that dropped a rendition or an input forgets its series and a
			// supervised rebuild of the same one keeps them all (#572); one that
			// turned thumbnails off forgets their failure counts (#1140).
			var tracks []api.TrackID
			for _, track := range declaredTracks(stage.Config) {
				tracks = append(tracks, track.id)
			}
			report = o.Health.Open(stage.ID, tracks, stage.Config.InputNames(), stage.Config.Thumbnails)
			// The node-level half, and it is deliberately not the per-channel
			// reporter above: a door's refusals are the node's series
			// (monitor.Health.DoorRefused says why), and a transport-stream
			// input dropping a codec this build cannot package is the same fact
			// the other two doors already count (#191). A nil *monitor.Health
			// would be a non-nil interface, which is what this branch avoids.
			refusals = o.Health
		}

		// One ingest-and-demux branch per declared input, merged into the single
		// access-unit stream the hub supervises. A channel whose configuration
		// declares no inputs gets a source that carries nothing, which is the
		// honest state of a node being set up rather than a channel that looks
		// alive and carries no media.
		//
		// The edge labels are handed down rather than named in internal/ingest,
		// because a stage that named its own labels would be a second vocabulary
		// for one fact. This is the package that can see both. There are two of
		// them because NFR-3 gives the two edges opposite loss policies: above the
		// merge a bounded window may drop with gap accounting, and below it
		// dropping is forbidden, so the trunk's counter is an assertion that stays
		// at zero rather than a measurement.

		// The anchor source as a fact rather than as the document's word, for
		// the stages that act on it and for what the channel says about its own
		// inputs (inheritedTimeline, below).
		inherited := inheritedTimeline(stage.Config)

		specs := inputs(stage.Config)
		// What the ingest stamped on a session's first unit after a lost one,
		// carried beside the media to the stage that judges it (#471).
		resumptions := &ingest.Resumptions{}
		// What an hls-pull input tells of its PDT, carried to the timeline the
		// sink appends to (#1249).
		pdt := &ingest.PDTFacts{}
		// The clock an hls-program-date-time channel judges its positions on,
		// read from its inputs' playlists (#1342); nil, the wall clock, on
		// every other channel.
		var frontier *inputclock.Frontier
		if stage.Config.AnchorSource == config.AnchorHLSProgramDateTime {
			frontier = inputclock.NewFrontier(stage.Config.Window.Duration(), stage.Config.SegmentDuration.Duration())
		}
		o.Frontiers.set(stage.ID, frontier)
		// The clock a push channel's positions fall due on while input waits
		// in a socket's queue (#2265). Every channel has one and only datagram
		// sockets report into it; it is not a Frontier, so it moves no
		// renderer and no presentation delay.
		arrivals := inputclock.NewArrivals(stage.Config.Window.Duration(), stage.Config.SegmentDuration.Duration())
		o.arrivals.set(stage.ID, arrivals)
		source := ingest.Composite(ingest.CompositeOptions{
			Channel:   stage.ID,
			Inputs:    specs,
			Clock:     stage.Clock,
			Heartbeat: stage.Config.HeartbeatInterval.Duration(),
			Report:    report,
			Refusals:  refusals,
			Edge:      monitor.EdgeIngestDemux,
			TrunkEdge: monitor.EdgeDemuxTrunk,
			Logger:    o.Logger,
			// The grid, for the one check only a door can make: on an inherited
			// timeline a fragment's position is its own tfdt over d, so a
			// boundary that is not a multiple of d is a fragment no anchor can
			// place and it is refused where the bytes are (AD-6). Set only for
			// such a channel — zero states no grid, and every arrival-time
			// channel checks nothing.
			SegmentDuration: segmentDurationFor(inherited, stage.Config),
			Timescale:       timing.VideoTimescale,
			Redundancy:      redundancyFor(stage.Config, specs),
			Resumptions:     resumptions,
			Pull:            ingest.PullOptions{PDT: pdt, ReferenceVideo: timingReference(stage.Config)},
			Frontier:        frontier,
			Arrivals:        arrivals,
			DeadlineBackstop: packager.DeadlineBackstop(stage.Config.Window.Duration(),
				stage.Config.SegmentDuration.Duration()),
		})

		// The anchor source the channel pins its grid with, as the document's own
		// word. Validation refuses every branch this build does not implement, so
		// what reaches here is one of the three it does (config's
		// SupportedAnchorSources) — and the metric ADR-0002 asks for reports what
		// the channel *declared* beside what the build is running on, which is why
		// the word and the translated fact above stay separate. A channel whose
		// two disagreed would be exactly what that series exists to say. None of
		// the sources this build accepts can make them disagree, which is why A25 is
		// listed in docs/runbook.md section 8.
		anchorSource := stage.Config.AnchorSource

		var thumbnails TileDecoder
		if stage.Config.Thumbnails {
			thumbnails = o.Thumbnails
		}

		// The channel's schedule, whose file only its poll loop reads: the sink asks
		// it what is on air at every segment completion and is never the one left
		// waiting on a slow or hung read (#1402). It follows the live
		// configuration's source, which an edit moves with no restart (#1423).
		plan := o.Schedules.Follow(stage.ID, stage.Config.Schedule)

		sink := NewSink(SinkOptions{
			Channel:           stage.ID,
			Store:             o.Store,
			Timeline:          o.Timeline,
			Clock:             stage.Clock,
			Graceful:          stage.Graceful,
			Tracks:            declaredTracks(stage.Config),
			ReferenceVideo:    api.TrackID(stage.Config.ReferenceVideo()),
			SegmentDuration:   stage.Config.SegmentDuration.Duration(),
			ChunkDuration:     stage.Config.ChunkDuration.Duration(),
			SegmentGranular:   segmentGranular(specs),
			Pulled:            pulled(specs),
			AnyPulled:         anyPulled(specs),
			SourceSegment:     stage.Config.SourceSegmentDuration.Duration(),
			SourceTimescale:   sourceTimescale(specs),
			NoTSFraming:       noTSFraming(specs),
			Window:            stage.Config.Window.Duration(),
			PeriodPolicy:      o.PeriodPolicy,
			LiveWindow:        o.LiveWindow,
			Classification:    classificationPolicy(stage.Config),
			StartPolicy:       stage.Config.StartPolicy,
			StartGrace:        defaultStartGrace(stage.Config.SegmentDuration.Duration()),
			AnchorSource:      anchorSource,
			InheritedTimeline: inherited,
			Live:              o.Live,
			Filler:            fillerThresholds(stage.Config.Filler),
			FrameRate:         declaredRate(stage.Config),
			Slate:             slates.For(stage.ID, stage.Config),
			Preview:           o.Preview.For(stage.ID),
			Thumbnails:        thumbnails,
			PredecessorRuns:   o.PredecessorRuns,
			Report:            announceRefusals(report, o.Logger, stage.ID, stage.Clock),
			TimingInvariants:  o.TimingInvariants,
			Logger:            o.Logger,
			Resumed:           resumptions.Resumed,
			PDT:               pdt,
			Frontier:          frontier,
			Arrivals:          arrivals,
			Schedule:          plan,
		})
		// A resume over a volume catches up before it goes live (#2520,
		// D-2520-2), from where the sink decides here, at the build, before any
		// follower joins. The clock held for it is the Frontier on the PDT
		// anchor and Arrivals on the arrival-time one (D-2520-10), where only an
		// hls-pull follower joins a catch-up.
		if frontier != nil || stage.Config.AnchorSource == config.AnchorArrivalTime {
			if from, ok := sink.catchUpFrom(); ok {
				// It ends on the configured tracks, waiting at most the
				// channel's lossTimeout for one that has not joined (D-2520-14).
				resumeCatchUp(frontier, arrivals, from, trackNames(sink.options.Tracks),
					sink.options.Filler.LossTimeout, sink.channelLog())
			}
		}
		if report != nil {
			// What the pipeline discards from the sink's input once the sink
			// has returned is the sink's edge: handed to it, never taken
			// (#885).
			stage.OnDiscard(func(unit api.MediaUnit) {
				report.DroppedOn(monitor.EdgeSink, unit.TrackID, 1)
			})
		}
		// The poll loop runs while the sink does and stops with it, at a stop, a
		// restart or the node's shutdown. It is not waited for: a read that
		// hangs must not hold the channel's stop.
		drain := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			polling, stop := context.WithCancel(ctx)
			defer stop()
			go plan.Run(polling, stage.Clock, o.LiveSchedule)
			return sink.Drain(ctx, in, events)
		}
		return source, drain
	}
}

// DescribeInputs is what a channel's declared inputs say about themselves, in
// declared order — the hub's Options.Describe, beside the Stages above.
//
// It is here because this is the one package that turns a ChannelConfig into
// InputSpecs (inputs, above), and asking the same specs the stages are built
// from is what makes the description and the running source the same fact. The
// hub calls it once per installed channel, before anything starts: a source's
// description is valid before Start by contract, and it does not move while the
// source runs, so a channel that never came up still says which routing key it
// was declared on.
//
// An input whose transport this build has no reader for is left out rather than
// rendered half-answered. The loader refuses such a document before a channel is
// installed, so this is the unreachable branch stated rather than assumed.
//
// Nothing here can carry a credential. The description's Endpoint is the
// ingest.Address rendered (an hls-pull master as its host alone), and
// ingestAddress copies no #SecretRef into that struct — an SRT passphrase and an
// eRTMP stream key are resolved by the composition root for the door that needs
// one and never reach an Address at all (OPS-5).
func DescribeInputs(cfg config.ChannelConfig) []hub.InputDescription {
	specs := inputs(cfg)
	if len(specs) == 0 {
		return nil
	}
	described := make([]hub.InputDescription, 0, len(specs))
	for _, spec := range specs {
		info, err := ingest.Describe(ingest.CompositeOptions{}, spec)
		if err != nil {
			continue
		}
		described = append(described, hub.InputDescription{Name: spec.Name, SourceInfo: info})
	}
	return described
}

// inheritedTimeline is the channel's anchor source as a fact rather than as the
// document's word: does this channel read its grid position from the media's own
// timestamps, or estimate one from arrival (ADR-0002, ING-14)?
//
// It is the translation fillerThresholds is — internal/timing must not import
// internal/config, and neither must a door (its limits.go says why), so this is
// the package that turns "cmaf-ingest-tfdt" into what each of them does about
// it. It is a function rather than a line repeated at each call site because the
// stages and the description of the same channel's inputs must not be able to
// disagree: a description built from a different answer than the running source
// is exactly the operator-facing defect #248 was.
//
// hls-program-date-time is the second such anchor (ADR-0015): a pulled
// segment's position is its tfdt shifted by the playlist's PDT, numbered from
// the media's own timestamps as cmaf-ingest-tfdt's are.
func inheritedTimeline(cfg config.ChannelConfig) bool {
	return cfg.AnchorSource == config.AnchorCMAFIngestTfdt || cfg.AnchorSource == config.AnchorHLSProgramDateTime
}

// segmentDurationFor is the channel's d as a door needs it, and zero for a
// channel that does not want its fragment boundaries checked.
//
// The condition is on the anchor and not on the transport, which is the whole of
// what makes this safe to add to every door at once: a cmaf-ingest channel
// anchored on arrival is numbered from arrival instants, so a fragment boundary
// between two grid positions costs it nothing and refusing one would break a
// channel that works today.
func segmentDurationFor(inherited bool, cfg config.ChannelConfig) time.Duration {
	if !inherited {
		return 0
	}
	return cfg.SegmentDuration.Duration()
}

// fillerThresholds is GEN-7's three durations as the detector states them.
//
// A translation and not a shared type, which is the whole of fillerPolicy's own
// argument: the config plane validates and defaults these (#3) and this package
// decides what to do about them, so a detector that imported the decoded shape
// would make every test in loss_test.go construct a channel document to say "two
// seconds".
func fillerThresholds(cfg config.Filler) fillerPolicy {
	return fillerPolicy{
		Policy: loss.Policy{
			LossTimeout: cfg.LossTimeout.Duration(),
			Hysteresis:  cfg.Hysteresis.Duration(),
		},
		MaxDuration: cfg.MaxDuration.Duration(),
		GOPPolicy:   cfg.GOPPolicy,
	}
}

// redundancyFor is the hot/standby group's policy as internal/ingest states it
// (ING-13, m3-contribution AD-5).
//
// The three thresholds are the channel's filler thresholds and not a second
// set, which is the whole of m3-contribution AD-3: "has this input stopped
// producing, and may the channel act on that yet" has one answer per channel,
// and an arbiter with thresholds of its own would let a channel switch away
// from an input its own filler still believed in.
//
// Silence is derived here the way the sink derives it for the detector, from the
// same free function, because a caller may not spell it (see fillerPolicy's
// field and sink.go's starvationThreshold). It matters more here than it looks:
// it is the arbiter's entry condition — there is no presence tracker below the
// merge — so a zero would leave the arbiter with only the transport's own
// SourceLost and no starvation verdict at all, which is a wedged encoder that
// never fails over.
// The specs are here for the same reason: the threshold a segment-granular input
// needs is the sink's threshold, so the arbiter has to be told the same thing
// about the same inputs or it would reach a loss verdict on a healthy encoder
// that the channel's own filler did not believe (#175).
func redundancyFor(cfg config.ChannelConfig, specs []ingest.InputSpec) ingest.Redundancy {
	policy := fillerThresholds(cfg.Filler).Policy
	segment := cfg.SegmentDuration.Duration()
	policy.Silence = starvationThreshold(segment, segment/2, segmentGranular(specs),
		cfg.SourceSegmentDuration.Duration())
	return ingest.Redundancy{Loss: policy, SwitchBack: cfg.SwitchBack}
}

// declaredRate is GEN-5's switch: the grid's frame rate for a channel that
// declared the whole of its media format, and the zero Rational for one that did
// not.
//
// The whole of it, asked of internal/config rather than restated here, because
// the rule that a declaration is all or nothing is the loader's — it is what the
// loader refuses a half-declared channel by name against, and a second reading
// of the same fact in this package would be a second answer to "may this channel
// go on air before its first ingest".
//
// The parse is the loader's too, for the same reason: the schema's "25" or
// "30000/1001" is one string with one meaning, and ChannelConfig.Rate is where it
// is read. A value that does not parse is a document that did not come through
// Load, and answers zero — the same answer as "declared nothing", so the channel
// keeps the start deadline's failure by name, which is the safe half of the two.
func declaredRate(cfg config.ChannelConfig) api.Rational {
	if !cfg.DeclaresFormat() {
		return api.Rational{}
	}

	rate, _ := cfg.Rate()
	return rate
}

// declaredSize is a video track's declared coded size, as the schema's
// "WIDTHxHEIGHT". Zeroes for a track that declared none, which SynthesiseAVC
// refuses by name if a cold start ever reaches it with them.
func declaredSize(resolution string) (width, height int) {
	w, h, sized := strings.Cut(resolution, "x")
	if !sized {
		return 0, 0
	}
	width, widthErr := strconv.Atoi(w)
	height, heightErr := strconv.Atoi(h)
	if widthErr != nil || heightErr != nil {
		return 0, 0
	}
	return width, height
}

// slateAppearance is the operator's picture as internal/slate renders it.
//
// Everything that decides how the picture is *encoded* is deliberately absent:
// resolution, frame rate and codec come from the live Configuration through
// api.SlateTarget, which is what makes slate and live share one init (GEN-4).
// What is here is only what an operator authored.
//
// The logger is the one argument that is not an operator's authoring. It travels
// with the appearance because this is where the two meet: internal/slate degrades
// an HEVC appearance it cannot draw and says so once per Configuration, and a
// line nobody can see is a degrade nobody can diagnose.
//
// A colour that is not six hex digits behind a hash reaches this as black. The
// loader has already refused it by name (#3), so this is the belt rather than the
// rule — and a slate that renders black is a better answer to an impossible value
// than one that refuses to render at all on a channel whose input has just died.
func slateAppearance(a config.FillerAppearance, log *slog.Logger) slate.Options {
	o := slate.Options{Logger: log}
	if a.Pattern == "color" {
		o.Pattern = slate.PatternSolid
		o.Colour = parseColour(a.Color)
	}
	if !a.Overlay {
		// The schema defaults the field to true and the loader applies that
		// default, so a false arriving here is an operator who turned the clock
		// off — and until #13 it was a knob that validated and did nothing,
		// which is worse than one that does not exist: an operator who sees the
		// clock anyway cannot tell a broken setting from a stale slate.
		o.Overlay = slate.OverlayNone
	}
	return o
}

// parseColour reads the schema's "#rrggbb".
func parseColour(hex string) slate.Colour {
	rgb, err := strconv.ParseUint(strings.TrimPrefix(hex, "#"), 16, 32)
	if err != nil || len(hex) != 7 {
		return slate.Colour{}
	}
	return slate.Colour{R: uint8(rgb >> 16), G: uint8(rgb >> 8), B: uint8(rgb)}
}

// inputs turns the ChannelConfig's inputs into what the composite source binds.
//
// The demux limits are the defaults rather than a configured value, and stay that
// way until a requirement asks otherwise: they are the bounds that make hostile
// input safe, and an operator who can lower them is an operator who can turn the
// hardening off. They are passed explicitly all the same, so the seam a future
// schema field lands on already exists.
func inputs(cfg config.ChannelConfig) []ingest.InputSpec {
	specs := make([]ingest.InputSpec, 0, len(cfg.Inputs))
	for _, name := range cfg.InputNames() {
		input := cfg.Inputs[name]
		specs = append(specs, ingest.InputSpec{
			Name: name,
			// Every routing field of every transport, through the one
			// translation ingestAddress is (below). They are copied in one
			// place rather than by each transport's task because three tasks
			// each adding a field to one literal is three tasks queueing on
			// one line — and because the message that names a declared
			// address renders it from the same value, which is how the two
			// came to disagree before ingestAddress existed.
			//
			// What is deliberately *not* copied is any credential. An SRT
			// passphrase and an eRTMP stream key are #SecretRefs in the
			// document and the composition root resolves them for the
			// transport that needs one; ingest.Address carries none, which is
			// what makes its String() safe in a log line and in
			// api.SourceInfo.Endpoint with no redaction pass to remember
			// (OPS-5).
			Address: ingestAddress(input.Address),
			// ING-13's one bit: whether merge forwards what this branch
			// produces. Everything else about a standby is an ordinary input.
			Standby: input.Standby(),
			Tracks:  bindings(input),
			Limits:  demux.DefaultLimits(),
			// The transport's timescale, read here because this is the one
			// place an InputSpec is built. It is never the operator's: a
			// document able to declare it would be a document able to tell
			// the stage that a 90 kHz feed counts in milliseconds.
			Timescale: ingest.SourceTimescale(input.Address.Transport),
			// Whether this channel reads its grid position or estimates one, on
			// the same footing and read here for the same reason: the branch is
			// what answers api.SourceInfo.TimelineInherited, and this is the one
			// place an InputSpec is built — so the description DescribeInputs
			// hands the control plane and the source the channel actually runs
			// are built from one value and cannot disagree.
			//
			// It is the channel's anchor and not the input's transport, which is
			// #248: a cmaf-ingest input on a channel that declared no
			// anchorSource is anchored from arrival like any other, and the
			// operator surface said the opposite of its own timing stage.
			InheritedTimeline: inheritedTimeline(cfg),
			// An hls-pull input's bindings and its playlist bound (ING-15).
			Pull: pullSpec(input, cfg),
		})
	}
	return specs
}

// InputSpecs is what the composition root's first read of a channel's hls-pull
// inputs reads them as (ADR-0015): the same specs the channel's source is built
// from, so the read and the running source bind tracks to renditions alike.
func InputSpecs(cfg config.ChannelConfig) []ingest.InputSpec { return inputs(cfg) }

// pullSpec is what an hls-pull input is told of its document and its channel,
// and the zero value for any other transport.
func pullSpec(input config.Input, cfg config.ChannelConfig) ingest.PullSpec {
	if input.Address.Transport != ingest.TransportHLSPull {
		return ingest.PullSpec{}
	}
	renditions := make(map[api.TrackID]string, len(input.Tracks))
	for _, track := range input.Tracks {
		renditions[api.TrackID(track.Name)] = track.Rendition
	}
	return ingest.PullSpec{
		Renditions:      renditions,
		PlaylistEntries: playlistEntries(cfg),
		SegmentDuration: cfg.SegmentDuration.Duration(),
	}
}

// playlistEntries is the most segments an hls-pull input's media playlist may
// list: the channel's window over its d, plus the three of the live-edge rule
// (the user's bound on #1248). While the source's d is unread it is the
// loader's floor, timing.MinSegmentDuration, the smallest d any channel can
// have, so the bound never refuses what the read value would admit (the lead's
// decision 3 on #1248).
func playlistEntries(cfg config.ChannelConfig) int {
	d := cfg.SegmentDuration.Duration()
	if d <= 0 {
		d = timing.MinSegmentDuration
	}
	return int(cfg.Window.Duration()/d) + 3
}

// sourceTimescale is the one timescale the anchoring stage counts inbound
// timestamps in, taken off the inputs that will feed it.
//
// The stage holds one value and a channel may bind N inputs, so this reads the
// first input that has an answer rather than reconciling them: making them
// agree is the loader's job (internal/config's checkTimescales refuses a channel
// whose inputs disagree, by name), and a disagreement that reached here would
// already be a document the loader let through.
//
// Two cases fall back to the transport-stream clock, which is also
// timing.StageOptions.SourceTimescale's own default, so this function changes
// nothing about them. A channel with no inputs has no transport to ask — it is a
// node being set up, and it opens no Configuration anyway. A transport with no
// reader in this build reports zero, and the loader refuses such a document
// before a stage is ever built ("declared, not built").
func sourceTimescale(specs []ingest.InputSpec) int64 {
	for _, spec := range specs {
		if spec.Timescale > 0 {
			return spec.Timescale
		}
	}
	return timing.MPEG2TSTimescale
}

// segmentGranular is whether this channel's media arrives a whole segment at a
// time, which is ingest.SegmentGranular asked of the inputs that will feed the
// stage — the same translation sourceTimescale above is, and for the same reason
// (internal/channel is the package that can see both vocabularies).
//
// Any input, not every one. A redundant pair may mix transports, and the
// threshold is per channel: a group whose hot input is CMAF-Ingest and whose
// standby is SRT has to tolerate the coarser of the two, because the coarser one
// is what a healthy channel looks like whenever the arbiter is on it. Sizing it
// to the finer input would put the channel back where #175 found it for half of
// its operating life.
func segmentGranular(specs []ingest.InputSpec) bool {
	for _, spec := range specs {
		if ingest.SegmentGranular(spec.Address.Transport) {
			return true
		}
	}
	return false
}

// pulled is whether every input that will feed the stage is hls-pull
// (SinkOptions.Pulled). Not segmentGranular's any-input rule, which sizes a
// tolerance whose safe direction is the coarser input: this one chooses a retry
// and a sentence naming the cause, and the held units carry no input, so a pushed
// leg of a mixed pair keeps "the feed carries no video" and fails at once
// (D-2528-2; review r1 of #2531, B1).
func pulled(specs []ingest.InputSpec) bool {
	for _, spec := range specs {
		if spec.Address.Transport != ingest.TransportHLSPull {
			return false
		}
	}
	return len(specs) > 0
}

// anyPulled is whether any input that will feed the stage is hls-pull
// (SinkOptions.AnyPulled): pulled's every-input rule would leave a mixed
// channel's resumed catch-up to the pushed bound (review r2 of #2778).
func anyPulled(specs []ingest.InputSpec) bool {
	for _, spec := range specs {
		if spec.Address.Transport == ingest.TransportHLSPull {
			return true
		}
	}
	return false
}

// noTSFraming is whether none of the inputs that will feed the stage is an
// MPEG-2 TS framing (ingest.TSFramed), so the stage unwraps no 33-bit timestamp
// (timing.StageOptions.NoTSFraming, DS2).
//
// Any TS input makes the stage unwrap, by segmentGranular's any-input rule and
// for DEMUX-4's sake: the TS leg of a pair whose other leg is CMAF-Ingest must
// still cross 2^33, and a unit carries no framing to decide by, so the 64-bit
// leg of such a channel keeps the timescale's domain (user, 2026-11-13). A
// channel with no inputs keeps it too, as sourceTimescale's fallback does.
func noTSFraming(specs []ingest.InputSpec) bool {
	for _, spec := range specs {
		if ingest.TSFramed(spec.Address.Transport) {
			return false
		}
	}
	return len(specs) > 0
}

// bindings is one input's declared tracks as the demux matches them: by kind, with
// a PID selector where the operator gave one.
func bindings(input config.Input) []demux.TrackBinding {
	out := make([]demux.TrackBinding, 0, len(input.Tracks))
	for _, track := range input.Tracks {
		out = append(out, demux.TrackBinding{
			ID:    api.TrackID(track.Name),
			Kind:  demux.Kind(track.Kind),
			PID:   track.PID,
			Codec: track.Codec,
		})
	}
	return out
}

// timingReference is the track the channel's sink hands its timing stage as the
// reference video, from the same declaration (Stages builds the sink with
// both), for the hls-pull door to measure each track's move against (#2356).
func timingReference(cfg config.ChannelConfig) api.TrackID {
	video, _ := referenceTracks(api.TrackID(cfg.ReferenceVideo()), declaredTracks(cfg))
	return video
}

// declaredTracks flattens the ChannelConfig's inputs into the one track set a
// Configuration has.
//
// A track is declared once here and may be declared by more than one input,
// because a track name is a storage-key component: the same name arriving on two
// inputs would be two streams of bytes competing for one key, and a redundant
// channel is exactly the case where two inputs carry the same names on purpose.
//
// internal/config's checkTrackNames refuses a name declared on two *active*
// inputs and admits a standby redeclaring an active's name, refusing it where the
// kind or a declared bandwidth, language, codec, resolution or channels differs
// (#2736, #2740), so which input sorts first does not change those fields below.
// Its pid, rendition and reference mark may differ. Its input and address below
// are its active's where one declares it, else the first input's, and every other
// leg is a standby (#2754). The dedup is not a belt: for a channel with a
// standby leg it is the only thing that stops the packager being handed one
// track twice. #242 deleted it on the reading that the loader already refused
// every duplicate, and two redundancy lanes in the live suite failed with "track
// stream0 is declared twice" while make check stayed green.
func declaredTracks(cfg config.ChannelConfig) []trackSpec {
	seen := map[api.TrackID]int{}
	tracks := make([]trackSpec, 0, len(cfg.Inputs))
	pair := false
	active := map[string]string{}
	for name, input := range cfg.Inputs {
		if input.Standby() {
			pair = true
			continue
		}
		for _, declared := range input.Tracks {
			active[declared.Name] = name
		}
	}

	for _, name := range cfg.InputNames() {
		input := cfg.Inputs[name]
		for _, declared := range input.Tracks {
			id := api.TrackID(declared.Name)
			if i, dup := seen[id]; dup {
				// Another leg of a pair. Inputs are walked in name order, so
				// the leg seen first precedes every standby appended after it.
				track := &tracks[i]
				if name == track.active {
					track.standbys = slices.Insert(track.standbys, 0, inputLeg{track.input, track.address})
					track.input, track.address = name, address(input.Address)
				} else {
					track.standbys = append(track.standbys, inputLeg{name, address(input.Address)})
				}
				continue
			}
			seen[id] = len(tracks)
			width, height := declaredSize(declared.Resolution)
			tracks = append(tracks, trackSpec{
				id:   id,
				kind: kindOf(declared.Kind),
				// The declared format, for the channel that has not been fed
				// yet (GEN-5). It is carried on every channel and read only by
				// the cold start, because whether this channel is one is a
				// question about the whole document rather than about a track.
				width:    width,
				height:   height,
				channels: declared.Channels,
				codec:    declared.Codec,
				// The declared bitrate travels no other way. It is not in the
				// stream and not in the boxes, so if it is dropped here the
				// manifest states a heuristic and nothing says so.
				bandwidth: declared.Bandwidth,
				language:  declared.Language,
				// Where this track was meant to come from. It travels with the
				// declaration because the one message a rejected start has to
				// carry is which address produced nothing — a track name alone
				// sends an operator looking through the config for it.
				input:   name,
				address: address(input.Address),
				pair:    pair,
				active:  active[declared.Name],
			})
		}
	}
	return tracks
}

// address renders an input's address the way a log line and a rejection reason
// want it. It is this package's rendering rather than internal/ingest's because a
// channel can be rejected before a source is ever built.
// address is how a declared input is named in the one message that names it: the
// start-deadline defect, which tells an operator which address produced nothing.
//
// It renders through ingest.Address.String() and no longer has a rendering of
// its own. The private one it replaced predated per-transport rendering and was
// wrong for three of the five transports the schema now has: a listener-mode
// SRT input, an eRTMP publish and a CMAF-Ingest POST each declare a routing key
// and no host or port, so `host:port` came out as ":0" and a channel whose
// eRTMP encoder never arrived reported "no input at ertmp://:0" — an address the
// operator cannot find in their document because it is not in it. `4ad96a8`
// added the per-transport rendering for exactly that reason and this was the
// second renderer it did not know about. Measured on a real node, 2026-09-15,
// while bringing up the eRTMP door.
//
// One renderer and not two is the point rather than a tidy-up: both call sites
// now build the same ingest.Address from the same fields, so a sixth transport
// is rendered correctly in this message by being rendered correctly once.
func address(a config.Address) string { return ingestAddress(a).String() }

// ingestAddress is the one translation from the document's address to the
// reader's, shared by the InputSpec every channel is built from and by the
// message above. A second copy of this mapping is how the two came to disagree.
func ingestAddress(a config.Address) ingest.Address {
	return ingest.Address{
		Transport:    a.Transport,
		Host:         a.Host,
		Port:         a.Port,
		Interface:    a.Interface,
		AllowSources: a.AllowSources,
		Mode:         a.Mode,
		StreamID:     a.StreamID,
		Latency:      a.Latency.Duration(),
		App:          a.App,
		Republish:    a.Republish,
		Path:         a.Path,
		URL:          a.URL,
		MaxBandwidth: a.MaxBandwidth,
		AllowHosts:   a.AllowHosts,
	}
}

// kindOf maps the declared kind onto internal/paramsets'.
func kindOf(kind string) paramsets.TrackKind {
	if kind == string(paramsets.KindAudio) {
		return paramsets.KindAudio
	}
	return paramsets.KindVideo
}

// classificationPolicy is ADR-0008's threshold set for a channel.
//
// It is derived rather than configured, and stays that way until a requirement
// asks otherwise: the thresholds ride on ConfigurationOpened so a follower adopts
// them, and a knob an operator can turn per node is precisely the thing that would
// let two correctly configured nodes classify one discontinuity differently.
func classificationPolicy(cfg config.ChannelConfig) api.ClassificationPolicy {
	segment := cfg.SegmentDuration.Duration()
	return api.ClassificationPolicy{
		// Half a segment of drift is absorbable; more than that cannot be
		// concealed inside one segment by definition.
		DriftTolerance: segment / 2,
		// Eight frames at 25 fps is about 320 ms — long enough that a single late
		// packet is never a boundary, short enough that a real re-anchor costs
		// less than a segment.
		Debounce: 8,
		// The one field of this policy an operator does state, and the reason
		// it is on the policy rather than beside it: carriage decides whether a
		// parameter-set epoch is definitive at all, so it has to reach a
		// follower with the Configuration (PKG-1, HA-4).
		InbandParamSets: cfg.Carriage == config.CarriageInband,
		// One frame after a keyframe whose offset moved decides jump or
		// jitter: the least that can tell them apart, and a hold of one frame
		// (epic #1254, decision 13). Written explicitly (decision 25).
		JudgeFrames: api.DerivedJudgeFrames,
	}
}

// resumeCatchUp sets a resumed channel's catch-up on both its clocks (#2520),
// and log, nil for none, is told of its end by the clock that holds it (#2665):
// Arrivals, never joined on the PDT anchor, would tell a disarm there.
func resumeCatchUp(frontier *inputclock.Frontier, arrivals *inputclock.Arrivals, from int64, tracks []api.TrackID,
	loss time.Duration, log *slog.Logger) {
	frontier.Resume(from, tracks, loss, log) // nil on arrival-time
	if frontier != nil {
		log = nil
	}
	arrivals.Resume(from, tracks, loss, log) // joined by an arrival-time follower only
}

// announceRefusals wraps the channel's Reporter so the first span a track loses
// says why in the log.
//
// The packager drops a span the archive would not take rather than failing the
// stage, because hostile input must not be able to restart a channel (ING-12).
// That is the right trade and it has a cost: a track can stop producing with
// every lifecycle indicator green. The counter answers "is this happening"; an
// operator looking at a track that went quiet also needs "because the archive
// refused segment N, and here is what it said".
//
// Once per track per minute, with a count. Once per track for the life of the
// process was written against a corrupt input refusing every segment, where a
// line per segment is a log nobody reads — and it hid the fault that recurs
// instead: thirty refusals over four ordinary recoveries produced two lines,
// and an operator sent to the log by runbook A7 found no sense of scale there
// (#79). So the first refusal on a track is announced at once, a refusal a
// minute or more after the track's last line is announced again, and every line
// says how many refusals the silence before it covered and how many in all.
func announceRefusals(report monitor.Reporter, log *slog.Logger, channel api.ChannelID,
	clk timing.Clock) monitor.Reporter {
	// A node with no health store has nothing to forward to, and the packager's
	// contract for a nil Reporter is already "nothing is reported". Wrapping the
	// nil would promise more: every method the wrapper does not define becomes a
	// call on a nil embedded interface.
	if report == nil || log == nil {
		return report
	}
	return &refusalAnnouncer{
		Reporter: report,
		log:      log.With("channel", string(channel)),
		clk:      clk,
		tracks:   map[api.TrackID]*refusalTally{},
	}
}

// refusalAnnounceEvery is how long a track's refusals are folded into its next
// line: long enough that a corrupt input is one line a minute rather than one a
// segment, short enough that an operator reading the log during an incident is
// reading this incident.
const refusalAnnounceEvery = time.Minute

type refusalAnnouncer struct {
	monitor.Reporter

	log *slog.Logger
	clk timing.Clock

	mu     sync.Mutex
	tracks map[api.TrackID]*refusalTally
}

// refusalTally is one track's account: when it last spoke, how many refusals
// it has folded since, and how many it has seen in all.
type refusalTally struct {
	announced time.Time
	sinceLast int
	total     int
}

func (a *refusalAnnouncer) SegmentRefused(track api.TrackID, seg int64, cause error) {
	now := a.clk.Now()

	a.mu.Lock()
	tally := a.tracks[track]
	if tally == nil {
		tally = &refusalTally{}
		a.tracks[track] = tally
	}
	tally.sinceLast++
	tally.total++
	announce := tally.announced.IsZero() || !now.Before(tally.announced.Add(refusalAnnounceEvery))
	sinceLast, total := tally.sinceLast, tally.total
	if announce {
		tally.announced, tally.sinceLast = now, 0
	}
	a.mu.Unlock()

	if announce {
		a.log.Warn("the archive refused this track's segment; the span is dropped and the track continues",
			"track", string(track), "segment", seg, "sinceLast", sinceLast, "total", total, "error", cause)
	}
	a.Reporter.SegmentRefused(track, seg, cause)
}
