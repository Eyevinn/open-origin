package channel

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A generation is one ConfigID and everything scoped to it. Building it needs
// facts only the stream can supply — the frame rate, the anchor, and every
// declared track's parameter sets — so it is built lazily, on the first complete
// track set, and not at sink start.
//
// That is also what retires M0's placeholder. The null writer opened a
// Configuration with an empty grid on purpose, because "a plausible-looking
// 240000/2s would be a number nobody chose". A generation is never opened before
// the stream has said what it is, so it never has to choose one.
//
// The ConfigID itself is projected from the log rather than counted:
//
//	prior := api.TimingLockAt(timeline events for this channel, now)
//	  ErrNoTimingLock                → this channel has never run: ConfigID 1
//	  prior matches what we observed  → reuse prior.ConfigID
//	  otherwise                      → prior.ConfigID + 1
//
// Reusing a ConfigID across a restart is the point, not an optimization: ADR-0004
// says two runs of content that differ only by an outage between them share one
// Configuration, and the store's monotonic cursor is what keeps the resumed run
// from rewriting the outage's numbers.

// observation is what the stream revealed before the generation was opened: the
// grid the anchoring stage derived, the anchor it snapped, and each declared
// track's parameter-set epoch.
type observation struct {
	grid   timing.Grid
	anchor timing.Anchor
	sets   map[api.TrackID]api.ParamSets
}

// complete reports whether every declared track has stated its parameter sets. A
// Configuration is {framerate, GOP, track set, codec, init} as observed from the
// stream, so a missing track's init is a Configuration that cannot be described.
func (o observation) complete(tracks []trackSpec) bool {
	if o.grid == (timing.Grid{}) {
		return false
	}
	for _, track := range tracks {
		if _, stated := o.sets[track.id]; !stated {
			return false
		}
	}
	return true
}

// generation is one Configuration's worth of state.
type generation struct {
	configID api.ConfigID
	grid     timing.Grid
	writer   *output.Writer
	packager *packager.Packager
	interval api.IntervalID

	// anchor is the open Interval's PTS-to-grid map, in the form the log records
	// it. It is kept so that a unit arriving with a boundary can be asked the one
	// question that decides what the boundary was: did the anchor actually move.
	// A re-anchor and a reconfiguration both reach the sink as a run whose
	// timestamps left the old anchor, and a Configuration that was just minted
	// has already opened its first Interval on the new one — so without this
	// comparison a reconfiguration would record a second Interval with no content
	// in it.
	anchor api.TimingAnchor
}

// open projects the log, compares it against what the stream revealed, and builds
// the generation: a ConfigID, a writer over a fenced session pair, and a packager
// over that writer.
func (s *Sink) open(ctx context.Context, observed observation) (*generation, error) {
	configID, err := s.nextConfigID(observed)
	if err != nil {
		return nil, err
	}

	specs, inits, err := s.describeTracks(observed)
	if err != nil {
		return nil, err
	}

	// PKG-6, before a single byte is written. A track set whose timescales put
	// segment N at two different instants cannot be switched between, and the
	// arithmetic that says so is a function of the grid and the declaration —
	// both known here, neither improved by waiting.
	if err := checkTrackAlignment(observed.grid, specs); err != nil {
		return nil, err
	}

	// The presence tracker is built before the writer because the writer needs the
	// state it derives: a Configuration that opened without a declared track is
	// degraded from its first row, and a log that said LIVE and then DEGRADED at
	// one instant would record a transition that never happened.
	presence := newPresence(s.options.Report, s.options.Tracks, s.absent)

	writer, err := output.NewWriter(ctx, output.WriterOptions{
		Channel:        s.options.Channel,
		ConfigID:       configID,
		Term:           s.options.Term,
		Store:          s.options.Store,
		Timeline:       s.options.Timeline,
		Checkpoints:    s.options.Timeline,
		Clock:          s.options.Clock,
		Grid:           observed.grid.Config(),
		Tracks:         specNames(specs),
		Inits:          inits,
		Classification: s.options.Classification,
		Anchor:         observed.anchor.Published(observed.grid),
		Window:         s.options.Window,
		State:          presence.State(),
	})
	if err != nil {
		return nil, err
	}

	media, err := packager.New(packager.Options{
		Writer: writer,
		Tracks: specs,
		Clock:  s.options.Clock,
		// Through the tracker rather than straight to the node's reporter. The
		// packager's deadline backstop is what decides that a track stopped
		// producing when no neighbour is producing either — the case the
		// leading-edge comparison cannot see — and routing its verdict through
		// one tee is what keeps channel_state and the SegmentsMissing rows from
		// disagreeing about when that happened. Everything else forwards
		// unchanged.
		Report:  stallWatch{report: s.options.Report, to: presence},
		Missing: writer,
	})
	if err != nil {
		// The writer already holds the channel's fence and has announced a
		// Configuration; leaving it open behind a failed packager would advertise
		// a Configuration nothing writes into.
		_ = writer.Close()
		return nil, err
	}

	if s.options.Report != nil && s.options.AnchorSource != "" {
		// ADR-0002's flag, reported once a generation exists rather than at sink
		// start: before the grid is pinned there is no anchor to describe, and a
		// series claiming a channel's numbering is reproducible before any
		// numbering has happened would be a claim about nothing.
		s.options.Report.Anchored(s.options.AnchorSource, s.options.DeterministicAnchor)
	}

	// The generation exists, so the tracker may speak. Reporting from its
	// constructor would have left a metric claiming a channel is live behind a
	// writer or a packager that then failed to build.
	presence.announce()
	s.presence, s.published = presence, presence.State()

	return &generation{
		configID: configID,
		grid:     observed.grid,
		writer:   writer,
		packager: media,
		interval: firstInterval,
		anchor:   observed.anchor.Published(observed.grid),
	}, nil
}

// nextConfigID is the projection. It runs over the channel's own events, because a
// node runs many channels into one log and another channel's Configuration says
// nothing about this one's.
func (s *Sink) nextConfigID(observed observation) (api.ConfigID, error) {
	events, err := s.options.Timeline.QueryChannel(s.options.Channel, time.Time{}, time.Time{})
	if err != nil {
		return 0, fmt.Errorf("channel: projecting %s's timeline: %w", s.options.Channel, err)
	}

	prior, err := api.TimingLockAt(events, s.options.Clock.Now())
	if errors.Is(err, api.ErrNoTimingLock) {
		// The channel has never run. ConfigID 1 rather than 0: a configID appears
		// in storage keys, where a leading zero reads as "unset" to the first
		// person who greps for one.
		return 1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("channel: projecting %s's timeline: %w", s.options.Channel, err)
	}

	if s.matches(prior, observed) {
		return prior.ConfigID, nil
	}
	return prior.ConfigID + 1, nil
}

// matches asks whether what the stream revealed is the Configuration the log
// already holds. A Configuration is its grid, its track set and its inits, so
// those are what is compared — and nothing else, because a restart that changed
// nothing must not mint a namespace.
func (s *Sink) matches(prior api.TimingLock, observed observation) bool {
	if prior.Grid != observed.grid.Config() {
		return false
	}

	priorTracks := slices.Clone(prior.Tracks)
	slices.Sort(priorTracks)
	observedTracks := trackNames(s.presentTracks())
	slices.Sort(observedTracks)
	if !slices.Equal(priorTracks, observedTracks) {
		return false
	}

	for _, ref := range prior.Inits {
		stated, known := observed.sets[ref.Track]
		if !known || !sameParamSets(ref.ParamSets, stated) {
			return false
		}
	}
	return true
}

// describeTracks turns the declaration plus the observation into the packager's
// track specs and the init bytes the writer stores.
func (s *Sink) describeTracks(observed observation) ([]packager.TrackSpec, []output.Init, error) {
	present := s.presentTracks()
	specs := make([]packager.TrackSpec, 0, len(present))
	inits := make([]output.Init, 0, len(present))

	ordered := slices.Clone(present)
	slices.SortFunc(ordered, func(a, b trackSpec) int {
		switch {
		case a.id < b.id:
			return -1
		case a.id > b.id:
			return 1
		default:
			return 0
		}
	})

	for _, track := range ordered {
		sets, stated := observed.sets[track.id]
		if !stated {
			return nil, nil, fmt.Errorf("channel: track %s stated no parameter sets", track.id)
		}

		timescale := track.timescale
		if timescale == 0 {
			timescale = timing.AudioTimescale
			if track.kind == packager.KindVideo {
				timescale = observed.grid.Config().Timescale
			}
		}

		spec := packager.TrackSpec{
			ID:        track.id,
			Kind:      track.kind,
			Timescale: timescale,
			ParamSets: sets,
		}
		data, err := packager.InitSegment(spec)
		if err != nil {
			return nil, nil, err
		}

		specs = append(specs, spec)
		inits = append(inits, output.Init{
			Ref: api.InitRef{
				Track:     track.id,
				Version:   firstInitVersion,
				ParamSets: sets,
				Bandwidth: track.bandwidth,
				Language:  track.language,
			},
			Data: data,
		})
	}
	return specs, inits, nil
}

// close tears the generation down: the packager completes what it has, then the
// writer records the Configuration ending and releases both sessions. The order
// matters — a writer closed first would have no session for the segments the
// packager is still completing.
func (g *generation) close() error {
	if g == nil {
		return nil
	}
	packagerErr := g.packager.Close()
	writerErr := g.writer.Close()
	return errors.Join(packagerErr, writerErr)
}

// closeForReconfigure tears the generation down the way a Configuration
// boundary does: the packager completes its trailing segments short exactly
// as close does, but the writer records the ending as ADR-0004's
// reconfiguration rather than as the channel stopping — see
// output.Writer.CloseForReconfigure.
func (g *generation) closeForReconfigure() error {
	if g == nil {
		return nil
	}
	packagerErr := g.packager.Close()
	writerErr := g.writer.CloseForReconfigure()
	return errors.Join(packagerErr, writerErr)
}

// firstInitVersion is the version every Configuration's first init is stored
// under. Versions move within a Configuration only in ways that do not need a new
// one (TIME-6), and M1 never moves one.
const firstInitVersion = 1

// firstInterval is the Interval a Configuration opens with; 0 means "none open".
const firstInterval api.IntervalID = 1

// sameParamSets compares two epochs by codec and raw records. It is bytes rather
// than a derived codec string because the records are what an init was built
// from, and two inits built from different records are two inits.
func sameParamSets(a, b api.ParamSets) bool {
	if a.Codec != b.Codec || len(a.Records) != len(b.Records) {
		return false
	}
	for i := range a.Records {
		if !slices.Equal(a.Records[i], b.Records[i]) {
			return false
		}
	}
	return true
}

// specNames and trackNames list a track set's names. Two small functions rather
// than one generic one: the two slices are different types for a reason, and a
// constraint that unified them would be longer than both bodies.
func specNames(specs []packager.TrackSpec) []api.TrackID {
	ids := make([]api.TrackID, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ID)
	}
	return ids
}

func trackNames(tracks []trackSpec) []api.TrackID {
	ids := make([]api.TrackID, 0, len(tracks))
	for _, track := range tracks {
		ids = append(ids, track.id)
	}
	return ids
}
