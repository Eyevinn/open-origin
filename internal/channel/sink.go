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

	// Clock stamps the boundary events and the freshness readings.
	Clock timing.Clock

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
}

// Sink is one channel's write chain.
type Sink struct {
	options SinkOptions
	units   atomic.Int64

	observed observation
	held     []timing.GridUnit
	current  *generation

	// configID is the Configuration the sink last wrote under. It outlives the
	// generation on purpose: after a run ends, "which namespace did this write
	// into" is still the question an operator and a test both ask, and the answer
	// is not zero just because the writer closed.
	configID api.ConfigID
}

// NewSink returns the write chain for one channel.
func NewSink(o SinkOptions) *Sink {
	return &Sink{options: o, observed: observation{sets: map[api.TrackID]api.ParamSets{}}}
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
	for {
		select {
		case <-ctx.Done():
			return nil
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

// place either holds a unit against the observation or pushes it into the open
// generation.
func (s *Sink) place(ctx context.Context, placed timing.GridUnit) error {
	if s.current == nil {
		return s.observe(ctx, placed)
	}
	return s.push(placed)
}

// observe records what a unit says about the Configuration and opens the
// generation once every declared track has spoken.
func (s *Sink) observe(ctx context.Context, placed timing.GridUnit) error {
	s.observed.grid = placed.Grid
	s.observed.anchor = placed.Anchor
	if placed.Unit.ParamSets != nil {
		s.observed.sets[placed.Unit.TrackID] = *placed.Unit.ParamSets
	}

	if len(s.held) >= maxObservationUnits {
		return fmt.Errorf(
			"channel: %s held %d units without every declared track stating its parameter sets",
			s.options.Channel, len(s.held))
	}
	s.held = append(s.held, placed)

	if !s.observed.complete(s.options.Tracks) {
		return nil
	}

	generation, err := s.open(ctx, s.observed)
	if err != nil {
		return err
	}
	s.current, s.configID = generation, generation.configID

	held := s.held
	s.held = nil
	for _, pending := range held {
		if err := s.push(pending); err != nil {
			return err
		}
	}
	return nil
}

// push stamps the generation's identity onto a unit and hands it to the packager.
//
// The identity is stamped here rather than in the anchoring stage because it is
// the generation's: a ConfigID is projected from the log, and the stage that
// places a unit on the grid has no log to project.
func (s *Sink) push(placed timing.GridUnit) error {
	placed.ConfigID = s.current.configID
	placed.IntervalID = s.current.interval
	return s.current.packager.Push(placed)
}

// closeGeneration tears down whatever Configuration was open and reports the
// channel stopped.
func (s *Sink) closeGeneration() error {
	if s.current == nil {
		return nil
	}
	err := s.current.close()
	s.current = nil

	if s.options.Report != nil {
		s.options.Report.State(monitor.ChannelStopped)
	}
	return err
}

// gridDuration is d in grid ticks.
func (s *Sink) gridDuration() int64 {
	return int64(s.options.SegmentDuration) * timing.VideoTimescale / int64(time.Second)
}

// stageTracks is the declaration as the anchoring stage needs it.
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
