package output

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

	// Checkpoints is where the facts that ride beside the log are published, for
	// the readers that are not this writer: the packaged-through watermark and
	// the measured segment bitrate.
	//
	// It is required rather than optional, and that is the whole reason it is a
	// field at all: in every real composition it is the same object as Timeline,
	// but api.Timeline is frozen and cannot carry the verbs, so the wiring has to
	// be stated twice. A nil default would mean the origin — the path that
	// actually serves clients — silently falls back to predicting the live edge,
	// under an outage, which is the one condition no fixture reproduces by
	// accident. That is the defect this mechanism exists to close, so forgetting
	// it fails at construction instead. hub.Options.Stages takes the same posture
	// for the same reason.
	//
	// One field for two verbs rather than two fields, because they are always one
	// object and both failures are silent: a missing watermark advertises
	// positions nothing wrote, and a missing measurement under-declares BANDWIDTH.
	// A second field is a second thing a composition root can wire inconsistently,
	// which is Decision 12's argument at this seam.
	Checkpoints CheckpointPublisher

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

// CheckpointPublisher is where the two facts that ride beside the log are
// published so that a reader which is not this writer — the HTTP origin, a
// follower, a view service — can render from them: which positions exist, and
// what the segments at them weigh. See internal/timeline's packaged.go and
// bitrate.go for why each is a checkpoint rather than a timeline row; the short
// version is the same for both, that a fact moving once per segment per track is
// the one rate ADR-0004 forbids the log to carry.
//
// It is declared here, narrow, rather than taken as an api.Timeline, for the
// reason every stage in this tree declares its own reporter: the writer needs two
// verbs, so it asks for two. It is also not part of api.OutputWriter, for the
// same reason PublishState and RecordMissing are not — the frozen writer
// interface decides protocol shape, and both of these are facts about the
// packaging that every protocol reads and none of them decides.
type CheckpointPublisher interface {
	// PublishPackaged advances a track's watermark to the newest grid position
	// completed in the store. A lower position is not an error; it is ignored,
	// because a watermark that regressed would retract what a client has fetched.
	PublishPackaged(scope api.WriteScope, track api.TrackID, through int64) error

	// PublishBitrate records what a track's segments have weighed: the largest
	// single segment's bit rate and the mean over all of them, both in bits per
	// second. Both are computed here rather than there, because this is the side
	// that has the bytes and the grid.
	PublishBitrate(scope api.WriteScope, track api.TrackID, peak, average int) error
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

	segments    api.SegmentWriteSession
	events      api.TimelineAppender
	checkpoints CheckpointPublisher
	scope       api.WriteScope

	mu       sync.Mutex
	interval api.IntervalID
	inits    map[api.TrackID]api.InitRef
	opened   time.Time
	recorded []api.TimelineEvent
	closed   bool

	// packagedThrough is this writer's own copy of what it has completed, kept
	// for the same reason recorded is: a writer assembles its own manifests, and
	// Manifest must clamp to the same evidence the origin's projection does.
	packagedThrough map[api.TrackID]int64

	// measured is what this writer has weighed, per track. It is the fold itself
	// and not a copy of the published numbers: the writer is where the bytes and
	// the grid are, so the arithmetic lives here and the checkpoint carries the
	// result. Manifest then renders from the same figures the origin will read,
	// which is what keeps a writer-assembled manifest and an origin-assembled one
	// from disagreeing about a bitrate.
	measured map[api.TrackID]*trackBitrate
}

// trackBitrate is one track's running measurement: the peak segment bit rate and
// enough to state the mean.
//
// The mean is kept as a sum and a count rather than as a running average because
// a running average accumulates rounding once per segment, which at the default d
// is 43,200 roundings a day. The sum is bits, so a track would have to deliver
// about 36 million years at 8 Gbit/s to overflow it.
type trackBitrate struct {
	peak     int
	bits     int64
	segments int64
}

// observe folds one completed segment in: bits over the wall-clock duration the
// manifests state for it.
//
// The duration is the grid's d and not the media's, deliberately. HLS defines a
// segment's bit rate as its size over its EXTINF, DASH's @bandwidth is against
// the same nominal cell, and a validator divides by what the playlist says — so
// measuring against anything else would produce a number that is more accurate
// about the media and wrong about the manifest.
func (b *trackBitrate) observe(bytes int64, d time.Duration) {
	if bytes <= 0 || d <= 0 {
		return
	}
	bits := bytes * 8
	rate := int(bits * int64(time.Second) / int64(d))
	if rate > b.peak {
		b.peak = rate
	}
	b.bits += bits
	b.segments++
}

// average is the mean segment bit rate, or zero when nothing has been weighed.
// It divides by the segment count times d rather than by an accumulated
// duration, because every cell on a Configuration's grid is exactly d — the
// short final segment of a reconfiguration still occupies a whole cell, and its
// EXTINF says so.
func (b *trackBitrate) average(d time.Duration) int {
	if b.segments <= 0 || d <= 0 {
		return 0
	}
	return int(b.bits * int64(time.Second) / (b.segments * int64(d)))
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
	case o.Checkpoints == nil:
		return nil, errors.New(
			"output: a writer needs somewhere to publish its checkpoints; without them the " +
				"origin advertises positions nothing wrote and declares a bitrate nothing measured")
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
		channel:         o.Channel,
		configID:        o.ConfigID,
		clk:             o.Clock,
		grid:            o.Grid,
		window:          o.Window,
		segments:        segments,
		events:          events,
		checkpoints:     o.Checkpoints,
		scope:           scope,
		interval:        firstInterval,
		inits:           make(map[api.TrackID]api.InitRef, len(o.Inits)),
		packagedThrough: make(map[api.TrackID]int64, len(o.Inits)),
		measured:        make(map[api.TrackID]*trackBitrate, len(o.Inits)),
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

	// Before the Configuration is announced, not after: the log's order is what a
	// follower replays, and a ConfigurationOpened whose tracks have no watermark
	// yet is a window in which the renderer predicts on a namespace that has
	// produced nothing — the same reasoning the init bytes are stored first for.
	if err := w.seedPackaged(o); err != nil {
		return err
	}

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

// seedPackaged states, for every track, that this Configuration has produced
// nothing yet: the position before the first one its opening anchor could have
// placed a unit in.
//
// It is not a formality, and it is not fabricated evidence — it is the true
// statement a fresh Configuration can make, and the case it covers is the one
// that was actually reproduced. A reconfiguration mints a new ConfigID whose
// grid positions run from its anchor, and the predictive window starts listing
// them the instant their nominal ends pass. If the encoder dies across that
// boundary, every one of those positions is advertised before anything has
// written a byte into the new namespace and long before any deadline can fire —
// which is exactly how a resolution change froze hls.js on a bare 404
// (17-manual-verification-players-phase-4.md, item 2).
//
// Without this, an absent watermark would read as "no evidence" and the renderer
// would fall back to predicting, so the newest Configuration — the one at the
// live edge, where the race is — would be the one least protected.
//
// The caller must hold w.mu.
func (w *Writer) seedPackaged(o WriterOptions) error {
	floor := timing.SegmentAt(o.Grid, o.Anchor.At) - 1
	for _, init := range o.Inits {
		w.packagedThrough[init.Ref.Track] = floor
		if w.checkpoints == nil {
			continue
		}
		if err := w.checkpoints.PublishPackaged(w.scope, init.Ref.Track, floor); err != nil {
			return fmt.Errorf("output: seeding %s/%s's watermark: %w", w.channel, init.Ref.Track, err)
		}
	}
	return nil
}

// advancePackaged records that a grid position is complete in the store, in this
// writer's own copy and wherever the watermark is published.
//
// A publish failure is deliberately not returned to the packager. The bytes are
// already in the store and already fetchable (OUT-7), so failing the completion
// would take back a segment that exists — and the failure this whole mechanism
// exists to prevent is a manifest promising bytes that are not there, never the
// reverse. A stale term is the realistic cause, and the writer's next append
// surfaces it as the demotion it is.
func (w *Writer) advancePackaged(track api.TrackID, seg int64) {
	w.mu.Lock()
	if current, known := w.packagedThrough[track]; !known || seg > current {
		w.packagedThrough[track] = seg
	}
	publisher, scope := w.checkpoints, w.scope
	w.mu.Unlock()

	if publisher != nil {
		_ = publisher.PublishPackaged(scope, track, seg)
	}
}

// observeBitrate folds one completed segment's weight into the track's running
// measurement and publishes the result.
//
// It is called on Complete and never on Append, which is the opposite of the
// watermark beside it and is right for the opposite reason. A watermark answers
// "can a client fetch this position", so it must move on the first chunk — a
// segment being written is readable. A bitrate is a statement about a whole
// segment, and a chunk-by-chunk figure would state a fraction of one as if it
// were the whole, publishing a peak a third of the real one and dragging the
// mean down with it for the life of the Configuration.
//
// A publish failure is not returned, for the reason advancePackaged states: the
// bytes are already in the store and already fetchable, and failing a completion
// over a manifest attribute would take back a segment that exists. A stale term
// is the realistic cause and the next append surfaces it as the demotion it is.
func (w *Writer) observeBitrate(track api.TrackID, bytes int64) {
	segment := segmentDuration(w.grid)

	w.mu.Lock()
	running := w.measured[track]
	if running == nil {
		running = &trackBitrate{}
		w.measured[track] = running
	}
	running.observe(bytes, segment)
	peak, average := running.peak, running.average(segment)
	publisher, scope := w.checkpoints, w.scope
	w.mu.Unlock()

	if publisher != nil && peak > 0 {
		_ = publisher.PublishBitrate(scope, track, peak, average)
	}
}

// segmentDuration is the grid's d as a wall-clock duration: what a manifest
// states as EXTINF and as @duration, and therefore what a bit rate is measured
// against.
func segmentDuration(grid api.GridConfig) time.Duration {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return 0
	}
	return time.Duration(grid.SegmentDuration) * time.Second / time.Duration(grid.Timescale)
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

// RecordMissing appends a span the packager's deadline backstop could not
// produce.
//
// It is not part of api.OutputWriter, for the same reason PublishState is not:
// the frozen writer interface decides protocol shape, and a missing span is a
// channel-level fact about the packaging rather than a decision any protocol
// makes. internal/packager depends on this structurally, through the narrow
// MissingRecorder interface it declares for itself.
func (w *Writer) RecordMissing(event api.SegmentsMissing) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(event)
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
//
// It does not advance the watermark, and finding out why cost a live run. This
// call creates nothing: the store's segment comes into existence on the first
// AppendChunk, so between the two the position is a 404. Advertising it in
// between put a bare 404 in the playlist in *healthy* operation — the failure the
// watermark exists to prevent, introduced by the watermark itself. See
// segmentWriter.Append, which is where a position genuinely becomes fetchable.
func (w *Writer) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	return &segmentWriter{session: w.segments, writer: w, track: track, seg: seg}, nil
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
	peak, average := w.measuredBitrate()
	input := api.ManifestInput{
		Grid:            w.grid,
		Inits:           cloneInits(w.inits),
		Events:          slices.Clone(w.recorded),
		PackagedThrough: maps.Clone(w.packagedThrough),
		MeasuredPeak:    peak,
		MeasuredAverage: average,
		Window:          api.Window{From: windowStart(time.UnixMilli(nowMS).UTC(), w.window, w.opened)},
		Protocol:        protocol,
		NowMS:           nowMS,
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

// CloseForReconfigure ends this writer's Configuration the way ADR-0004 says a
// reconfiguration ends one: the open Interval closes with Reason
// IntervalReconfigured rather than IntervalChannelStopped, and no StateChange
// is appended at all — the channel is not stopping, it is continuing under a
// new ConfigID the caller is about to open, and a StateChange to STOPPED
// followed immediately by one back to LIVE would record a transition that
// never happened.
//
// It is not part of api.OutputWriter, for the same reason PublishState and
// RecordMissing are not: the frozen writer interface has no verb for "this
// Configuration is ending because a new one is starting", and internal/channel
// — the one caller that can tell a reconfiguration apart from a channel
// stopping — depends on this concrete method rather than on the interface.
func (w *Writer) CloseForReconfigure() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true

	appendErr := w.record(api.IntervalClosed{
		ConfigID:   w.configID,
		IntervalID: w.interval,
		Reason:     api.IntervalReconfigured,
		Closed:     w.clk.Now(),
	})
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

// measuredBitrate is this writer's measurements in the shape api.ManifestInput
// takes them. A track that has not been weighed is absent rather than zero, which
// is what a renderer falls back to the operator's declaration on.
//
// The caller must hold w.mu.
func (w *Writer) measuredBitrate() (peak, average map[api.TrackID]int) {
	segment := segmentDuration(w.grid)
	for track, running := range w.measured {
		if running.peak <= 0 {
			continue
		}
		if peak == nil {
			peak = make(map[api.TrackID]int, len(w.measured))
		}
		peak[track] = running.peak
		if mean := running.average(segment); mean > 0 {
			if average == nil {
				average = make(map[api.TrackID]int, len(w.measured))
			}
			average[track] = mean
		}
	}
	return peak, average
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
	writer  *Writer
	track   api.TrackID
	seg     int64

	// bytes is what this segment has weighed so far. It is counted here because
	// this is the one place the whole segment passes through as bytes: the store
	// concatenates the chunks, so this sum is the size a client will fetch and
	// the size a validator will divide by. Nothing else on the write path knows
	// it — the packager knows samples, and the store knows a growing buffer it
	// never reports the length of.
	bytes int64
}

var _ api.SegmentWriter = (*segmentWriter)(nil)

// Append writes a chunk and, once the store has taken one, advances the track's
// packaged-through watermark to this position.
//
// This is the instant a grid position becomes fetchable: the segment now exists,
// and a reader at the live edge gets its bytes and blocks for the rest rather than
// a 404 (OUT-7, OUT-3). Advancing here rather than on Complete is what keeps the
// watermark from costing live latency, and the reason is ADR-0002's snap residual
// — the anchor is snapped down to a grid boundary, so a segment's units finish
// arriving up to a whole d after its nominal wall-clock end, measured live at
// 1.02 s into each 2 s cell on the baseline feed. A watermark counting only
// completions sits one position behind the predictive edge for that fraction of
// every cell, which is the "drop the upper bound by one d" cost this design exists
// to avoid, arriving indirectly and varying with wherever the anchor snapped.
//
// The advance is monotonic, so every chunk after the first is a no-op.
func (s *segmentWriter) Append(chunk []byte) error {
	if err := s.session.AppendChunk(s.track, s.seg, chunk); err != nil {
		return err
	}
	s.bytes += int64(len(chunk))
	s.writer.advancePackaged(s.track, s.seg)
	return nil
}

// Complete hands the segment to the store and restates the watermark.
//
// Append has already advanced it to this position for any segment that carried
// bytes, so this is ordinarily a no-op. It is here for the one segment that does
// not: a position the deadline backstop completes having never flushed a chunk.
func (s *segmentWriter) Complete() error {
	if err := s.session.CompleteSegment(s.track, s.seg); err != nil {
		return err
	}
	s.writer.advancePackaged(s.track, s.seg)
	// After the store has taken it, and only here: a segment's bit rate is a
	// statement about the whole segment, so a refused completion must not weigh
	// one and a chunk must not weigh a fraction of one. A segment that carried no
	// bytes — the deadline backstop completing a position that never flushed — is
	// no measurement at all, which observe() drops rather than counts as a zero.
	s.writer.observeBitrate(s.track, s.bytes)
	return nil
}
