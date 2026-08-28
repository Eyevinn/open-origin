package channel

import (
	"log/slog"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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

	// Term is the fencing term every channel's writer opens under. 0 is the
	// standalone profile (HA-1).
	Term api.Term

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
}

// Stages returns the hub.Stages a node builds its channels with.
//
// It closes over the node-level dependencies and reads the per-channel ones from
// the hub's StageOptions, which is what lets the hub rebuild a channel's whole
// chain on a restart without learning what any of it is.
func Stages(o Options) hub.Stages {
	return func(stage hub.StageOptions) (hub.Source, []hub.Transform, hub.Sink) {
		var report monitor.Reporter
		if o.Health != nil {
			report = o.Health.Channel(stage.ID)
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
		source := ingest.Composite(ingest.CompositeOptions{
			Channel:   stage.ID,
			Inputs:    inputs(stage.Config),
			Clock:     stage.Clock,
			Heartbeat: stage.Config.HeartbeatInterval.Duration(),
			Report:    report,
			Edge:      monitor.EdgeIngestDemux,
			TrunkEdge: monitor.EdgeDemuxTrunk,
			Logger:    o.Logger,
		})

		// The anchor source the channel pins its grid with. Validation refuses
		// every branch this build does not implement, so what reaches here is
		// arrival-time — but the metric ADR-0002 asks for reports what the channel
		// declared rather than what the build supports, so the two stay separate.
		anchorSource := stage.Config.AnchorSource

		sink := NewSink(SinkOptions{
			Channel:         stage.ID,
			Term:            o.Term,
			Store:           o.Store,
			Timeline:        o.Timeline,
			Clock:           stage.Clock,
			Tracks:          declaredTracks(stage.Config),
			SegmentDuration: stage.Config.SegmentDuration.Duration(),
			ChunkDuration:   stage.Config.ChunkDuration.Duration(),
			Window:          stage.Config.Window.Duration(),
			Classification:  classificationPolicy(stage.Config),
			StartPolicy:     stage.Config.StartPolicy,
			StartGrace:      defaultStartGrace(stage.Config.SegmentDuration.Duration()),
			AnchorSource:    anchorSource,
			// Every M1 channel is on arrival-time anchoring, so this is false
			// for all of them today. It is computed rather than hardcoded
			// because the series exists to say which channels stop carrying
			// the ±1-segment risk as the in-stream sources land.
			DeterministicAnchor: config.DeterministicAnchor(anchorSource),
			Live:                o.Live,
			Report:              announceRefusals(report, o.Logger, stage.ID),
		})
		return source, nil, sink.Drain
	}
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
			Address: ingest.Address{
				Transport:    input.Address.Transport,
				Host:         input.Address.Host,
				Port:         input.Address.Port,
				Interface:    input.Address.Interface,
				AllowSources: input.Address.AllowSources,
			},
			Tracks: bindings(input),
			Limits: demux.DefaultLimits(),
		})
	}
	return specs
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

// declaredTracks flattens the ChannelConfig's inputs into the one track set a
// Configuration has.
//
// A track is declared once and appears in one input, because a track name is a
// storage-key component: the same name arriving on two inputs would be two streams
// of bytes competing for one key. internal/config refuses that at validation, so
// the dedup below is a belt rather than a rule — a ChannelConfig that reached here
// has already been checked.
func declaredTracks(cfg config.ChannelConfig) []trackSpec {
	seen := map[api.TrackID]bool{}
	tracks := make([]trackSpec, 0, len(cfg.Inputs))

	for _, name := range cfg.InputNames() {
		input := cfg.Inputs[name]
		for _, declared := range input.Tracks {
			id := api.TrackID(declared.Name)
			if seen[id] {
				continue
			}
			seen[id] = true
			tracks = append(tracks, trackSpec{
				id:   id,
				kind: kindOf(declared.Kind),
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
			})
		}
	}
	return tracks
}

// address renders an input's address the way a log line and a rejection reason
// want it. It is this package's rendering rather than internal/ingest's because a
// channel can be rejected before a source is ever built.
func address(a config.Address) string {
	return a.Transport + "://" + net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// kindOf maps the declared kind onto the packager's.
func kindOf(kind string) packager.TrackKind {
	if kind == string(packager.KindAudio) {
		return packager.KindAudio
	}
	return packager.KindVideo
}

// classificationPolicy is ADR-0008's threshold set for a channel.
//
// It is derived rather than configured, and stays that way until a requirement
// asks otherwise: the thresholds ride on ConfigurationOpened so a follower adopts
// them, and a knob an operator can turn per node is precisely the thing that would
// let two correctly configured nodes classify one discontinuity differently.
func classificationPolicy(cfg config.ChannelConfig) api.ClassificationPolicy {
	segment := cfg.SegmentDuration.Duration()
	if segment <= 0 {
		segment = 2 * time.Second
	}
	return api.ClassificationPolicy{
		// Half a segment of drift is absorbable; more than that cannot be
		// concealed inside one segment by definition.
		DriftTolerance: segment / 2,
		// Eight frames at 25 fps is about 320 ms — long enough that a single late
		// packet is never a boundary, short enough that a real re-anchor costs
		// less than a segment.
		Debounce: 8,
	}
}

// Timescales is the track timescale table a Configuration uses: the grid's own for
// video, 48000 for audio (TIME-2). It is exported so the composition root and the
// tests describe tracks the same way.
func Timescales(kind packager.TrackKind) int64 {
	if kind == packager.KindAudio {
		return timing.AudioTimescale
	}
	return timing.VideoTimescale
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
// Once per track, like every other announcement on this path. A corrupt input
// produces one refusal per segment, and a line per segment is a log nobody reads.
func announceRefusals(report monitor.Reporter, log *slog.Logger, channel api.ChannelID) monitor.Reporter {
	if log == nil {
		return report
	}
	return &refusalAnnouncer{
		Reporter:  report,
		log:       log.With("channel", string(channel)),
		announced: map[api.TrackID]bool{},
	}
}

type refusalAnnouncer struct {
	monitor.Reporter

	log *slog.Logger

	mu        sync.Mutex
	announced map[api.TrackID]bool
}

func (a *refusalAnnouncer) SegmentRefused(track api.TrackID, seg int64, cause error) {
	a.mu.Lock()
	first := !a.announced[track]
	a.announced[track] = true
	a.mu.Unlock()

	if first {
		a.log.Warn("the archive refused this track's segment; the span is dropped and the track continues",
			"track", string(track), "segment", seg, "error", cause)
	}
	a.Reporter.SegmentRefused(track, seg, cause)
}
