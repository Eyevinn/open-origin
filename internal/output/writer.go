package output

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// One writer is one Configuration. The frozen surface already draws that line:
// api.WriteScope is stated once per store session, and api.PeriodBoundary carries
// an IntervalID with no ConfigID — so an Interval boundary is expressible on a
// live writer and a Configuration boundary is not.
//
// Which makes the two boundary kinds two different operations rather than an
// interleaving. StartPeriod closes one Interval and opens the next on the same
// session under the same namespace; a Configuration boundary closes this writer
// and opens another (ADR-0004). No component ever holds state for two
// Configurations at once, which is the property that lets "boundaries land exactly
// at the change" be a plain sequence — flush short, close, open.
//
// Manifest renders through api.RenderManifest, which is the same function the
// public origin calls. There is exactly one implementation of a channel's bytes,
// so the live tail and a stateless view over the same events cannot disagree
// (ARC-3, ARC-4); the only difference between them is where the events came from.

// firstInterval is the interval a Configuration opens with. Interval IDs are
// monotonic within a Configuration and start at 1, so 0 can mean "no interval
// open" in a projection (see api.TimingLock.HasInterval).
const firstInterval api.IntervalID = 1

// WriterOptions are the writer's dependencies and the Configuration it opens.
//
// Every media fact here was observed from the stream before the writer was built:
// that is what the lazily-built generation buys. M0's placeholder wrote an empty
// grid on purpose, because "a plausible-looking 240000/2s would be a number nobody
// chose"; this writer never has to, because it is not constructed until the stream
// has said what it is.
type WriterOptions struct {
	// Channel is the channel being written.
	Channel api.ChannelID

	// ConfigID is the Configuration this writer is, and the storage namespace its
	// segments land in.
	ConfigID api.ConfigID

	// Term is the writer's fencing term; 0 is the standalone profile (HA-1).
	Term api.Term

	// Store and Timeline are the two sinks a writer owns a session on.
	Store    api.SegmentStore
	Timeline api.Timeline

	// Clock stamps the boundary events. It is a Clock rather than a Scheduler
	// because the writer never waits.
	Clock timing.Clock

	// Grid is the Configuration's wall-clock grid, as observed from the stream.
	Grid api.GridConfig

	// Tracks and Inits describe the track set. Inits carry the bytes as well as
	// the reference, because the writer stores them before it announces them: a
	// ConfigurationOpened naming an init a client cannot fetch would be a manifest
	// promising bytes that are not there.
	Tracks []api.TrackID
	Inits  []Init

	// Classification is ADR-0008's threshold set, published with the grid so a
	// follower classifies identically (HA-4).
	Classification api.ClassificationPolicy

	// Anchor is the opening Interval's PTS-to-grid map.
	Anchor api.TimingAnchor

	// Window is the live window the manifests advertise.
	Window time.Duration

	// State is the content condition the channel opens in. Zero means
	// api.ChannelState(monitor.ChannelLive), which is what a Configuration built
	// from a complete track set is.
	//
	// It is an option rather than always LIVE because a Configuration can open
	// thinner than it was declared: under startPolicy degraded a track whose input
	// never arrived is simply not in the track set, and a log that said LIVE and
	// then DEGRADED at the same instant would record a transition that never
	// happened.
	State api.ChannelState
}

// Init is one track's init segment: the reference the timeline records and the
// bytes the store keeps.
type Init struct {
	Ref  api.InitRef
	Data []byte
}

// Writer is the real api.OutputWriter.
type Writer struct {
	channel  api.ChannelID
	configID api.ConfigID
	clk      timing.Clock
	grid     api.GridConfig
	window   time.Duration

	segments api.SegmentWriteSession
	events   api.TimelineAppender

	mu       sync.Mutex
	interval api.IntervalID
	inits    map[api.TrackID]api.InitRef
	opened   time.Time
	recorded []api.TimelineEvent
	closed   bool
}

var _ api.OutputWriter = (*Writer)(nil)

// NewWriter opens the fenced session pair, stores every track's init, and records
// the Configuration opening.
//
// Opening in the constructor rather than lazily is what makes a demotion visible
// before any media is written: a writer whose term is already superseded fails
// here, and ErrStaleTerm survives in the error chain so the supervisor reads it as
// a demotion rather than a fault to retry.
func NewWriter(ctx context.Context, o WriterOptions) (*Writer, error) {
	switch {
	case o.Store == nil || o.Timeline == nil || o.Clock == nil:
		return nil, errors.New("output: a writer needs a store, a timeline, and a clock")
	case o.ConfigID == 0:
		return nil, errors.New("output: a writer needs a ConfigID; 0 reads as unset in a storage key")
	case len(o.Inits) == 0:
		return nil, errors.New("output: a Configuration opens with at least one track's init")
	}

	scope := api.WriteScope{Channel: o.Channel, ConfigID: o.ConfigID, Term: o.Term}

	segments, err := o.Store.OpenWrite(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("output: opening the write session for %s: %w", o.Channel, err)
	}
	events, err := o.Timeline.OpenAppend(ctx, scope)
	if err != nil {
		// The store session is already open; leaving it behind would hold the
		// channel's fence with nothing writing through it.
		_ = segments.Close()
		return nil, fmt.Errorf("output: opening the timeline session for %s: %w", o.Channel, err)
	}

	w := &Writer{
		channel:  o.Channel,
		configID: o.ConfigID,
		clk:      o.Clock,
		grid:     o.Grid,
		window:   o.Window,
		segments: segments,
		events:   events,
		interval: firstInterval,
		inits:    make(map[api.TrackID]api.InitRef, len(o.Inits)),
	}

	if err := w.open(o); err != nil {
		_ = events.Close()
		_ = segments.Close()
		return nil, err
	}
	return w, nil
}

// open stores the inits and records the three events a Configuration starts with:
// the Configuration taking effect, the first Interval opening under it, and the
// state the channel entered.
//
// The inits are stored first, deliberately. The order in the log is what a
// follower replays, and an announced init that is not yet fetchable is a window in
// which a manifest is a promise the store cannot keep.
func (w *Writer) open(o WriterOptions) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	refs := make([]api.InitRef, 0, len(o.Inits))
	for _, init := range o.Inits {
		if err := w.segments.PutInit(init.Ref.Track, init.Ref.Version, init.Data); err != nil {
			return fmt.Errorf("output: storing the init for %s/%s: %w", w.channel, init.Ref.Track, err)
		}
		w.inits[init.Ref.Track] = init.Ref
		refs = append(refs, init.Ref)
	}
	slices.SortFunc(refs, func(a, b api.InitRef) int {
		return compareTracks(a.Track, b.Track)
	})

	tracks := slices.Clone(o.Tracks)
	slices.Sort(tracks)

	at := w.clk.Now()
	w.opened = at

	return w.record(
		api.ConfigurationOpened{
			ConfigID:       w.configID,
			Grid:           o.Grid,
			Tracks:         tracks,
			Inits:          refs,
			Classification: o.Classification,
			Opened:         at,
		},
		api.IntervalOpened{
			ConfigID:   w.configID,
			IntervalID: w.interval,
			Anchor:     o.Anchor,
			Opened:     at,
		},
		api.StateChange{
			ChannelID: w.channel,
			State:     openingState(o.State),
			Changed:   at,
		},
	)
}

// openingState is the state a Configuration opens in, defaulting to LIVE.
func openingState(state api.ChannelState) api.ChannelState {
	if state == "" {
		return monitor.ChannelLive
	}
	return state
}

// PublishState records the channel's content condition changing.
//
// It is here rather than on the packager or the sink because this writer is what
// appends the rows a channel's history is regenerated from, and the opening
// StateChange is already one of them. A state a metric knew and the log did not
// would leave a view service reading the archive unable to say a channel was ever
// degraded — which is exactly the span someone reading the log afterwards is
// looking for.
//
// It is not part of api.OutputWriter. The frozen surface has no state verb, and it
// does not need one: a state change is a channel-level fact rather than a
// protocol-shape decision, so nothing on the read side has to know it happened to
// render a manifest.
func (w *Writer) PublishState(state api.ChannelState) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(api.StateChange{
		ChannelID: w.channel,
		State:     state,
		Changed:   w.clk.Now(),
	})
}

// record appends events to the timeline and keeps them, because a writer is also
// the assembler of its own manifests: Manifest renders from what this writer
// produced, while a view service renders the same events read back from the
// archive (ARC-3, ARC-4).
//
// The caller must hold w.mu, so the kept order is the appended order.
func (w *Writer) record(events ...api.TimelineEvent) error {
	for _, event := range events {
		if err := w.events.Append(event); err != nil {
			return err
		}
		w.recorded = append(w.recorded, event)
	}
	return nil
}

// WriteInit stores a later init version for a track within this Configuration
// (TIME-6). The version is the caller's: an init that changes in a way that needs
// a new grid is a new Configuration and therefore a new writer.
func (w *Writer) WriteInit(track api.TrackID, version int, data []byte) error {
	if err := w.segments.PutInit(track, version, data); err != nil {
		return fmt.Errorf("output: storing init v%d for %s/%s: %w", version, w.channel, track, err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	existing := w.inits[track]
	existing.Track, existing.Version = track, version
	w.inits[track] = existing
	return nil
}

// BeginSegment opens a segment for appending.
func (w *Writer) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	return &segmentWriter{session: w.segments, track: track, seg: seg}, nil
}

// StartPeriod closes the open Interval and opens the boundary's. Both are appends:
// the span that ended keeps its opening row, which is what makes the log replayable
// (HA-4).
func (w *Writer) StartPeriod(boundary api.PeriodBoundary) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return errors.New("output: the writer is closed")
	}

	err := w.record(
		api.IntervalClosed{
			ConfigID:   w.configID,
			IntervalID: w.interval,
			Reason:     boundary.Reason,
			Closed:     boundary.At,
		},
		api.IntervalOpened{
			ConfigID:   w.configID,
			IntervalID: boundary.IntervalID,
			Anchor:     boundary.Anchor,
			Opened:     boundary.At,
		},
	)
	if err != nil {
		return err
	}

	w.interval = boundary.IntervalID
	return nil
}

// RemoveSegment drops a segment from the store. The $Number$ manifest lists no
// segments, so there is nothing to remove it from as well: a client that asks for
// an evicted number gets a 404 and falls back, which is ADR-0012's mechanism.
func (w *Writer) RemoveSegment(track api.TrackID, seg int64) error {
	return w.segments.RemoveSegment(track, seg)
}

// Manifest assembles this writer's Configuration into an api.ManifestInput and
// dispatches through the renderer registry.
//
// nowMS is view time and is passed through untouched. The writer reads no clock
// here — that is what keeps a request from being able to move a channel's grid
// (NFR-5, OUT-6).
func (w *Writer) Manifest(protocol api.Protocol, nowMS int64) ([]byte, string, error) {
	w.mu.Lock()
	input := api.ManifestInput{
		Grid:     w.grid,
		Inits:    cloneInits(w.inits),
		Events:   slices.Clone(w.recorded),
		Window:   api.Window{From: windowStart(time.UnixMilli(nowMS).UTC(), w.window, w.opened)},
		Protocol: protocol,
		NowMS:    nowMS,
	}
	w.mu.Unlock()

	body, contentType, err := api.RenderManifest(input)
	if err != nil {
		return nil, "", fmt.Errorf("output: rendering %s for %s: %w", protocol, w.channel, err)
	}
	return body, contentType, nil
}

// Close records the Configuration ending and releases both sessions.
//
// A demotion on the way out is not reported: a writer that has been fenced cannot
// append its own closing rows, and surfacing that as a close failure would make
// every demotion look like two faults instead of one.
func (w *Writer) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true

	at := w.clk.Now()
	appendErr := w.record(
		api.IntervalClosed{
			ConfigID:   w.configID,
			IntervalID: w.interval,
			Reason:     api.IntervalChannelStopped,
			Closed:     at,
		},
		api.StateChange{
			ChannelID: w.channel,
			State:     monitor.ChannelStopped,
			Changed:   at,
		},
	)
	w.mu.Unlock()

	if errors.Is(appendErr, api.ErrStaleTerm) {
		appendErr = nil
	}
	return errors.Join(appendErr, w.events.Close(), w.segments.Close())
}

// windowStart is where a live tail begins: one window back from the view instant,
// but never before the Configuration opened — a manifest that advertised depth it
// does not have is one a player seeks into and 404s.
func windowStart(now time.Time, window time.Duration, opened time.Time) time.Time {
	if window <= 0 {
		return opened
	}
	from := now.Add(-window)
	if from.Before(opened) {
		return opened
	}
	return from
}

// cloneInits copies the init map so a renderer cannot be handed the writer's own.
func cloneInits(inits map[api.TrackID]api.InitRef) map[api.TrackID]api.InitRef {
	copied := make(map[api.TrackID]api.InitRef, len(inits))
	for track, ref := range inits {
		copied[track] = ref
	}
	return copied
}

// compareTracks orders track IDs. Sorting is not cosmetic: ConfigurationOpened's
// Inits is a slice a follower replays and a manifest is rendered from, so the
// order has to be a function of the names rather than of a map walk (HA-4).
func compareTracks(a, b api.TrackID) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// segmentWriter is one segment being written through the store session.
type segmentWriter struct {
	session api.SegmentWriteSession
	track   api.TrackID
	seg     int64
}

var _ api.SegmentWriter = (*segmentWriter)(nil)

func (s *segmentWriter) Append(chunk []byte) error {
	return s.session.AppendChunk(s.track, s.seg, chunk)
}

func (s *segmentWriter) Complete() error {
	return s.session.CompleteSegment(s.track, s.seg)
}
