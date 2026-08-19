package output

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The null writer is the protocol face with no protocol behind it yet: it opens
// the fenced store session and the timeline appender, records the boundary
// events a channel's lifetime produces, and renders through the manifest
// registry — where the only renderer at M0 is the null one beside it.
//
// Its value at M0 is that the write chain is exercised by a running channel
// rather than by unit tests alone. Fencing, monotonicity, coalesce-on-complete
// and the sealed event codec all have a live caller from the first commit, and
// M1's real writer replaces this file's body without moving the seam: the
// packager already talks to an api.OutputWriter, and the store and timeline
// already see a writer's traffic.
//
// What it deliberately does not do is invent media facts. The Configuration it
// opens carries an empty grid, because M0 has no stream to derive a grid from
// and a plausible-looking 240000/2s would be a number nobody chose. An empty
// grid in a trace reads as "no stream yet", which is true.

// firstInterval is the interval a channel opens when it starts. Interval IDs are
// monotonically increasing within a Configuration and start at 1, so 0 can mean
// "no interval open" in a projection (see api.TimingLock.HasInterval).
const firstInterval api.IntervalID = 1

// NullWriterOptions are the null writer's dependencies. Every one is injected:
// nothing here constructs a store, a timeline, or a clock.
type NullWriterOptions struct {
	// Channel is the channel being written.
	Channel api.ChannelID

	// ConfigID is the media Configuration the writer opens. M0 has one per
	// channel lifetime, because nothing yet detects a Configuration change.
	ConfigID api.ConfigID

	// Term is the writer's fencing term; 0 is the standalone profile (HA-1).
	Term api.Term

	// Store and Timeline are the two sinks a writer owns a session on.
	Store    api.SegmentStore
	Timeline api.Timeline

	// Clock stamps the boundary events. It is a Clock rather than a Scheduler
	// because the writer never waits.
	Clock timing.Clock
}

// NullWriter is the M0 api.OutputWriter.
type NullWriter struct {
	channel  api.ChannelID
	configID api.ConfigID
	clk      timing.Clock

	segments api.SegmentWriteSession
	events   api.TimelineAppender

	mu       sync.Mutex
	interval api.IntervalID
	opened   time.Time
	recorded []api.TimelineEvent
	closed   bool
}

var _ api.OutputWriter = (*NullWriter)(nil)

// NewNullWriter opens the fenced session pair and records the channel opening.
//
// Opening the sessions in the constructor rather than lazily is what makes a
// demotion visible at channel start: a writer whose term is already superseded
// fails here, before a pipeline is reported running.
func NewNullWriter(ctx context.Context, o NullWriterOptions) (*NullWriter, error) {
	if o.Store == nil || o.Timeline == nil || o.Clock == nil {
		return nil, errors.New("output: a writer needs a store, a timeline, and a clock")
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

	writer := &NullWriter{
		channel:  o.Channel,
		configID: o.ConfigID,
		clk:      o.Clock,
		segments: segments,
		events:   events,
		interval: firstInterval,
	}

	if err := writer.openChannel(); err != nil {
		_ = events.Close()
		_ = segments.Close()
		return nil, err
	}
	return writer, nil
}

// openChannel records the three events a channel start produces: the
// Configuration taking effect, the first Interval opening under it, and the
// state the channel entered.
func (w *NullWriter) openChannel() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	at := w.clk.Now()
	w.opened = at

	return w.record(
		api.ConfigurationOpened{
			ConfigID: w.configID,
			Opened:   at,
		},
		api.IntervalOpened{
			ConfigID:   w.configID,
			IntervalID: w.interval,
			Opened:     at,
		},
		api.StateChange{
			ChannelID: w.channel,
			State:     api.ChannelState("running"),
			Changed:   at,
		},
	)
}

// record appends events to the timeline and keeps them, because a writer is
// also the assembler of its own manifests: OutputWriter.Manifest renders from
// the in-process state the writer produced, while a view service renders the
// same events read back from the archive (ARC-3, ARC-4).
//
// Keeping them costs nothing at M0 — a channel appends three rows when it opens
// and two when it closes, and only a boundary adds more. M1's writer, which
// appends per Interval rather than per lifetime, holds the Interval's events
// rather than the channel's.
//
// The caller must hold w.mu, so the kept order is the appended order.
func (w *NullWriter) record(events ...api.TimelineEvent) error {
	for _, event := range events {
		if err := w.events.Append(event); err != nil {
			return err
		}
		w.recorded = append(w.recorded, event)
	}
	return nil
}

// WriteInit stores a track's init segment.
func (w *NullWriter) WriteInit(track api.TrackID, version int, data []byte) error {
	return w.segments.PutInit(track, version, data)
}

// BeginSegment opens a segment for appending.
func (w *NullWriter) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	return &segmentWriter{session: w.segments, track: track, seg: seg}, nil
}

// StartPeriod closes the open Interval and opens the boundary's. Both are
// appends: the span that ended keeps its opening row, which is what makes the
// log replayable (HA-4).
func (w *NullWriter) StartPeriod(boundary api.PeriodBoundary) error {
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

// RemoveSegment drops a segment from the store. At M0 nothing lists segments, so
// there is no playlist to remove it from as well.
func (w *NullWriter) RemoveSegment(track api.TrackID, seg int64) error {
	return w.segments.RemoveSegment(track, seg)
}

// Manifest assembles the channel's in-process state into an api.ManifestInput
// and dispatches through the renderer registry. This is the live half of ARC-3:
// the view half assembles the same input from the archive and calls the same
// function, so byte equality between them is true by construction rather than
// checked.
//
// nowMS is view time and is passed through untouched. The writer reads no clock
// here — that is what keeps a request from being able to move a channel's grid
// (NFR-5, OUT-6).
//
// At M0 the input is honest about being empty: no grid, because nothing has
// derived one from a stream; no inits, because nothing has written one. Only
// dash, hls and moq-catalog have no renderer, so those protocols come back as
// api.ErrNoRenderer, which is the state of the milestone rather than the state
// of the channel.
func (w *NullWriter) Manifest(protocol api.Protocol, nowMS int64) ([]byte, string, error) {
	w.mu.Lock()
	input := api.ManifestInput{
		// A live tail: the window opens where the channel did and has no upper
		// bound but the view instant.
		Window:   api.Window{From: w.opened},
		Events:   slices.Clone(w.recorded),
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

// Close records the channel stopping and releases both sessions.
//
// A demotion on the way out is not reported: a writer that has been fenced
// cannot append its own closing rows, and surfacing that as a close failure
// would make every demotion look like two faults instead of one.
func (w *NullWriter) Close() error {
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
			State:     api.ChannelState("stopped"),
			Changed:   at,
		},
	)
	w.mu.Unlock()

	if errors.Is(appendErr, api.ErrStaleTerm) {
		appendErr = nil
	}

	return errors.Join(appendErr, w.events.Close(), w.segments.Close())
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
