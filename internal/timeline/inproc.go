package timeline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/held"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The in-process sink is a slice and a set of watchers. What makes it worth its
// own type rather than a slice in the hub is the discipline it enforces, which
// the Postgres backend will enforce the same way: appends are fenced, spans are
// closed by appending, and a query is ordered by event time rather than by
// arrival — because a timeline legitimately carries future-dated rows.
//
// The watcher policy is the one genuinely contentious decision here, and it is
// deliberate: a watcher that falls behind is disconnected rather than allowed to
// stall the writer. Blocking on a slow consumer would put a monitor's stall on
// the packager's write path. Silently dropping events would leave a follower
// with a log it believes is complete. Closing the channel is the honest third
// option — the consumer sees the end, and recovers with WatchRecordsFrom: the
// records from the position it had read up to, plus a fresh watch, which is the
// same path it takes after a reconnect. QueryChannel cannot be that recovery: it
// reads one channel, without scopes, in event-time order (dev-1686).
//
// The sink also floors an Interval row's stamp at its Configuration's (dev-1093), so
// no appender can write one, after its Configuration, that sorts ahead of it and
// fails api.TimingLockAt. A row appended before its ConfigurationOpened passes
// through unseen. A Postgres adapter's append must apply the same floor: the
// latest ConfigurationOpened for the {channel, configID}, silently, Interval rows
// only, read inside the same transaction as the append, not from a process-local
// cache.

// ErrClosed reports an append to a timeline that has been closed.
var ErrClosed = errors.New("timeline: the timeline is closed")

// ErrSessionClosed reports an append through a session that has already ended.
var ErrSessionClosed = errors.New("timeline: the append session is closed")

// watcherBuffer is how many events a watcher may fall behind by before it is
// disconnected. It is generous relative to a steady event rate — a few rows per
// channel per day (ADR-0004) — but a burst reaches it: one resume appended about
// 65 rows at once (dev-1686). So a disconnect does not mean the consumer stopped
// reading, only that it was behind for a burst, and it recovers with
// WatchRecordsFrom (see the header comment).
const watcherBuffer = 64

// Record is an appended event together with the scope it was written under. It
// is what the log actually stores, and it mirrors the columns ADR-0001's
// Postgres backend will: channel, configuration, term, type, payload, instant.
//
// The frozen contract hands out bare events, because a consumer replaying one
// channel's log does not need to be told which channel it asked for. Keeping the
// scope here is what lets this node's own surfaces — a log line, an operator
// endpoint — say which channel an Interval belonged to when several share the
// log.
type Record struct {
	// Scope is the write scope the event was appended under.
	Scope api.WriteScope

	// Event is the event itself.
	Event api.TimelineEvent
}

// InProcess is the in-process timeline: an append-only log in memory, with
// query and watch over it.
type InProcess struct {
	mu      sync.Mutex
	records []Record
	closed  bool

	// terms is the highest term seen per channel — the same fence internal/store
	// keeps, for the same reason (HA-3).
	terms map[api.ChannelID]api.Term

	// writers is each channel's writer term as this process last took or read
	// it (database.go's TakeTerm): what the term is once there is no file.
	writers map[api.ChannelID]api.Term

	// configOpened is the latest ConfigurationOpened instant per {channel,
	// Configuration}: the floor an Interval row's stamp is raised to.
	configOpened map[configKey]time.Time

	// produced is the packaged-through watermark per {channel, Configuration,
	// track} — the log's checkpoint companion, and the one piece of state here
	// that is updated in place rather than appended. See packaged.go for why a
	// fact moving once per segment cannot be a row.
	produced map[packagedKey]int64

	// resolved is the resolved-through checkpoint, keyed as produced is: the
	// newest position the packager ruled on, on an hls-program-date-time
	// channel alone (dev-1343). See packaged.go.
	resolved map[packagedKey]int64

	// bitrates is the measured segment bitrate per {channel, Configuration,
	// track}: the same key the watermark uses, because it is the same kind of
	// fact about the same thing. See bitrate.go for why a manifest states a
	// measurement at all, given that a bitrate is not derivable from anything
	// the stream declares.
	bitrates map[packagedKey]trackBitrate

	nextWatcher int
	watchers    map[int]chan Record

	// file is the database the log is written to (database.go), nil for a log
	// that lives only in memory or whose file has stopped taking rows; replayed
	// is how many records were read back from it at Open.
	file     *database
	replayed int

	// held is a takeover's hold on the file (takeover.go), Off when rows go
	// straight to it. It keeps each held row's index in records, not a copy, so
	// Release names the very row it withdraws.
	held held.Kept[int]
	// heldFrom is the index in records of the first row the hold kept: every row
	// appended while it is On is held, in order. through is the indices of held
	// rows WriteUnkept has already written to the file, which Release does not
	// write again (dev-2576).
	heldFrom int
	through  map[int]bool

	// withdrawn is the indices in records of the rows a takeover's Release
	// withdrew (takeover.go): they keep their place, since records is never
	// trimmed, but QueryChannel no longer reads them.
	withdrawn map[int]bool
	// withdrawnSpans is each segments.missing span Release withdrew, with the
	// indices of its rows, and fromVolume the release's answer, which judges a
	// later row of one of them (closeWithdrawnSpan, dev-2501).
	withdrawnSpans map[missingSpan][]int
	fromVolume     func(api.TrackRef, int64) bool
}

// New builds an empty timeline.
func New() *InProcess {
	return &InProcess{
		terms:        make(map[api.ChannelID]api.Term),
		writers:      make(map[api.ChannelID]api.Term),
		configOpened: make(map[configKey]time.Time),
		produced:     make(map[packagedKey]int64),
		resolved:     make(map[packagedKey]int64),
		bitrates:     make(map[packagedKey]trackBitrate),
		watchers:     make(map[int]chan Record),
	}
}

var _ api.Timeline = (*InProcess)(nil)

// OpenAppend begins a fenced append session.
func (t *InProcess) OpenAppend(ctx context.Context, scope api.WriteScope) (api.TimelineAppender, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("timeline: opening an append session for %s: %w", scope.Channel, err)
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return nil, ErrClosed
	}
	if err := t.fence(scope); err != nil {
		return nil, err
	}

	return &appender{timeline: t, scope: scope}, nil
}

// fence checks and adopts the channel's term. The caller holds t.mu. It is
// checked *and* adopted because there is one fence per channel and every fenced
// write raises it: checking without adopting would fence a write only where an
// append session had already raised the term — a silent hole the moment a
// writer publishes before it appends.
func (t *InProcess) fence(scope api.WriteScope) error {
	if highest := t.terms[scope.Channel]; scope.Term < highest {
		return fmt.Errorf("timeline: channel %s is held at term %d, this writer has term %d: %w",
			scope.Channel, highest, scope.Term, api.ErrStaleTerm)
	}
	t.terms[scope.Channel] = scope.Term
	return nil
}

// QueryChannel returns one channel's events in [from, to), ordered by their
// instant — the event's own time rather than the append order, because an EPG
// entry is appended when it is learned and belongs where the programme is. It is
// not part of api.Timeline: most event variants have no ChannelID field to
// filter on, but a Record already holds the api.WriteScope the event was
// appended under, so the scope is here to be read.
//
// The origin is the caller that needs it. A manifest is a pure function of one
// channel's grid, inits, events and window (ARC-3), and a node runs many
// channels into one log, so projecting a channel means selecting its rows. Doing
// that by filtering events on a field they mostly lack would have meant adding
// one to the frozen surface for a question the storage layer can already answer.
func (t *InProcess) QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	matched := make([]api.TimelineEvent, 0, len(t.records))
	for i, record := range t.records {
		if record.Scope.Channel != channel || t.withdrawn[i] {
			continue
		}
		at := record.Event.At()
		if at.Before(from) || (!to.IsZero() && !at.Before(to)) {
			continue
		}
		matched = append(matched, record.Event)
	}
	slices.SortStableFunc(matched, func(a, b api.TimelineEvent) int {
		return a.At().Compare(b.At())
	})
	return matched, nil
}

// WatchRecords follows the log from now on, with each event's scope, so a
// consumer can say which channel an event belonged to. The channel is closed
// when ctx is done, when the timeline closes, or when the watcher falls too far
// behind. A consumer that must not lose a record recovers with
// WatchRecordsFrom instead.
func (t *InProcess) WatchRecords(ctx context.Context) (<-chan Record, error) {
	_, records, err := t.WatchRecordsFrom(ctx, math.MaxInt)
	return records, err
}

// WatchRecordsFrom is that recovery in one step, for a consumer that counts
// the records it has read: the records appended at offset from or later, in
// append order, and a watch that follows on from the last of them. Both are
// taken under one lock, so no record falls between the two and none reaches
// both. An offset is an index into the append order, so a backend that adopts
// this read owes a total order of appends.
//
// An offset past the log's end returns no records. That is sound only because
// this log is never trimmed: a count of what was read can never pass the end.
// A backend that trims must refuse an offset it no longer holds rather than
// inherit this clamp, which would then drop the trimmed rows silently.
func (t *InProcess) WatchRecordsFrom(ctx context.Context, from int) ([]Record, <-chan Record, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("timeline: watching: %w", err)
	}

	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil, nil, ErrClosed
	}
	missed := slices.Clone(t.records[min(max(from, 0), len(t.records)):])
	id := t.nextWatcher
	t.nextWatcher++
	records := make(chan Record, watcherBuffer)
	t.watchers[id] = records
	t.mu.Unlock()

	// The watcher's lifetime is the caller's context. Unregistering here rather
	// than on the next append is what makes "no goroutine and no channel left
	// after the context is cancelled" true the moment it is cancelled.
	go func() {
		<-ctx.Done()
		t.disconnect(id)
	}()

	return missed, records, nil
}

// Close ends the timeline and releases every watcher.
func (t *InProcess) Close() error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closed = true
	watchers := t.watchers
	t.watchers = make(map[int]chan Record)
	file := t.file
	t.file = nil
	t.mu.Unlock()

	for _, records := range watchers {
		close(records)
	}
	if file != nil {
		return file.db.Close()
	}
	return nil
}

// append adds an event and fans it out. Fan-out happens under the lock so that
// two concurrent appends cannot reach one watcher in an order that contradicts
// the log.
func (t *InProcess) append(scope api.WriteScope, event api.TimelineEvent) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrClosed
	}
	if highest := t.terms[scope.Channel]; highest > scope.Term {
		return fmt.Errorf("timeline: channel %s has moved to term %d, this writer holds %d: %w",
			scope.Channel, highest, scope.Term, api.ErrStaleTerm)
	}

	event = t.floored(scope.Channel, event)
	record := Record{Scope: scope, Event: event}
	switch t.held.State() {
	case held.Dropped:
		// The file is another process's now, and so are the rows: one this
		// node writes for its last position, as it stops, would only be
		// printed here (dev-2389).
		return nil
	case held.On:
		t.held.Keep(len(t.records))
	case held.Off:
		if !t.closeWithdrawnSpan(len(t.records), record) {
			t.insert(record)
		}
	}
	t.records = append(t.records, record)

	for id, records := range t.watchers {
		select {
		case records <- record:
		default:
			// The watcher is behind. Disconnecting it is what keeps a stalled
			// consumer off the writer's path.
			delete(t.watchers, id)
			close(records)
		}
	}
	return nil
}

type configKey struct {
	channel api.ChannelID
	config  api.ConfigID
}

// floored raises an Interval row's stamp to its Configuration's opening, as
// output.Writer.StartInterval does (dev-222): the stamp only orders the log, and a row
// sorted ahead of its Configuration fails api.TimingLockAt. Other rows keep their
// stamps, which are their content, and so does a row whose Configuration is unseen.
// It also records each ConfigurationOpened. The caller holds t.mu.
func (t *InProcess) floored(channel api.ChannelID, event api.TimelineEvent) api.TimelineEvent {
	switch e := event.(type) {
	case api.ConfigurationOpened:
		t.configOpened[configKey{channel, e.ConfigID}] = e.Opened
	case api.IntervalOpened:
		if floor, ok := t.configOpened[configKey{channel, e.ConfigID}]; ok && e.Opened.Before(floor) {
			e.Opened = floor
			return e
		}
	case api.IntervalClosed:
		if floor, ok := t.configOpened[configKey{channel, e.ConfigID}]; ok && e.Closed.Before(floor) {
			e.Closed = floor
			return e
		}
	}
	return event
}

func (t *InProcess) disconnect(id int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	records, watching := t.watchers[id]
	if !watching {
		return
	}
	delete(t.watchers, id)
	close(records)
}

// appender is one writer's fenced append session.
type appender struct {
	timeline *InProcess
	scope    api.WriteScope

	mu     sync.Mutex
	closed bool
}

var _ api.TimelineAppender = (*appender)(nil)

// Append adds one event under the session's scope.
func (a *appender) Append(event api.TimelineEvent) error {
	a.mu.Lock()
	closed := a.closed
	a.mu.Unlock()
	if closed {
		return ErrSessionClosed
	}
	if event == nil {
		return errors.New("timeline: appending a nil event")
	}
	return a.timeline.append(a.scope, event)
}

// Close ends the session. It does not close the timeline: a channel restarting
// opens a new session over the same log.
func (a *appender) Close() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.closed = true
	return nil
}
