package timeline

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

var epoch = time.Date(2026, time.August, 14, 13, 0, 0, 0, time.UTC)

const channelA = api.ChannelID("ch-a")

func openAppender(t *testing.T, log *InProcess, term api.Term) api.TimelineAppender {
	t.Helper()

	appender, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: term})
	if err != nil {
		t.Fatalf("OpenAppend(term %d): %v", term, err)
	}
	t.Cleanup(func() { _ = appender.Close() })
	return appender
}

func mustAppend(t *testing.T, appender api.TimelineAppender, events ...api.TimelineEvent) {
	t.Helper()
	for _, event := range events {
		if err := appender.Append(event); err != nil {
			t.Fatalf("Append(%s): %v", event.Type(), err)
		}
	}
}

// TestASpanIsClosedByAppending is the append-only property. The row that opened
// the Interval is still there afterwards, unchanged, which is what makes a
// follower's adoption a replay rather than a merge.
func TestASpanIsClosedByAppending(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	opened := api.IntervalOpened{
		ConfigID: 1, IntervalID: 1,
		Anchor: api.TimingAnchor{PTS: 900, At: epoch},
		Opened: epoch,
	}
	closed := api.IntervalClosed{
		ConfigID: 1, IntervalID: 1,
		Reason: api.IntervalAnchorBroken,
		Closed: epoch.Add(30 * time.Second),
	}
	mustAppend(t, appender, opened, closed)

	events, err := log.QueryChannel(channelA, epoch.Add(-time.Hour), epoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("query returned %d events, want the open and the close", len(events))
	}
	if events[0] != api.TimelineEvent(opened) {
		t.Errorf("the opening event changed: %#v", events[0])
	}
	if events[1] != api.TimelineEvent(closed) {
		t.Errorf("the closing event = %#v, want %#v", events[1], closed)
	}
}

// TestQueryChannelIsOrderedByEventTimeAndBounded: [from, to), ordered by instant, so a
// future-dated EPG entry appended early does not reorder the log.
func TestQueryChannelIsOrderedByEventTimeAndBounded(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	mustAppend(t, appender,
		api.ProgrammeEntry{
			ProgrammeID: "prog-1", Title: "Later",
			From: epoch.Add(time.Hour), To: epoch.Add(2 * time.Hour),
		},
		api.ConfigurationOpened{ConfigID: 1, Opened: epoch},
		api.FillerOpened{ConfigID: 1, From: epoch.Add(time.Minute)},
	)

	events, err := log.QueryChannel(channelA, epoch, epoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("query returned %d events, want the two inside [epoch, epoch+1h)", len(events))
	}
	if got, want := events[0].Type(), api.EventConfigurationOpened; got != want {
		t.Errorf("first event = %s, want %s", got, want)
	}
	if got, want := events[1].Type(), api.EventFillerOpened; got != want {
		t.Errorf("second event = %s, want %s", got, want)
	}

	// The upper bound is exclusive, so the programme at exactly epoch+1h is out.
	if all, allErr := log.QueryChannel(channelA, epoch, epoch.Add(2*time.Hour)); allErr != nil {
		t.Fatalf("QueryChannel: %v", allErr)
	} else if len(all) != 3 {
		t.Errorf("a wider window returned %d events, want 3", len(all))
	}
}

// TestWatchFansOutToEveryWatcher: a follower and a view service both follow the
// same log, and neither sees the other's events go missing (ARC-4).
func TestWatchFansOutToEveryWatcher(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	const watchers = 3
	streams := make([]<-chan Record, watchers)
	for i := range watchers {
		records, err := log.WatchRecords(ctx)
		if err != nil {
			t.Fatalf("WatchRecords: %v", err)
		}
		streams[i] = records
	}

	sent := []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Opened: epoch},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Opened: epoch},
		api.StateChange{ChannelID: channelA, State: "running", Changed: epoch},
	}
	mustAppend(t, appender, sent...)

	var wg sync.WaitGroup
	failures := make([]string, watchers)
	for i, stream := range streams {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, want := range sent {
				select {
				case got, open := <-stream:
					if !open {
						failures[i] = "the watcher was disconnected mid-stream"
						return
					}
					if got.Event.Type() != want.Type() {
						failures[i] = "watcher saw " + string(got.Event.Type()) + ", want " + string(want.Type())
						return
					}
				case <-time.After(testsupport.WaitCap(t)):
					failures[i] = "the watcher never received " + string(want.Type())
					return
				}
			}
		}()
	}
	wg.Wait()

	for i, failure := range failures {
		if failure != "" {
			t.Errorf("watcher %d: %s", i, failure)
		}
	}
}

// TestARecordCarriesTheScopeItWasWrittenUnder: several channels share one log,
// so what the row is attributed to has to be stored, not inferred. It is the
// same column the Postgres backend will keep (ADR-0001).
func TestARecordCarriesTheScopeItWasWrittenUnder(t *testing.T) {
	log := New()

	first := openAppender(t, log, 0)
	second, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-b", ConfigID: 4, Term: 7})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := log.WatchRecords(ctx)
	if err != nil {
		t.Fatalf("WatchRecords: %v", err)
	}

	mustAppend(t, first, api.ConfigurationOpened{ConfigID: 1, Opened: epoch})
	if appendErr := second.Append(api.ConfigurationOpened{ConfigID: 4, Opened: epoch}); appendErr != nil {
		t.Fatalf("Append: %v", appendErr)
	}

	records := allRecords(log)
	if len(records) != 2 {
		t.Fatalf("the log holds %d records, want 2", len(records))
	}
	if got, want := records[0].Scope.Channel, channelA; got != want {
		t.Errorf("record 0 is attributed to %q, want %q", got, want)
	}
	if got, want := records[1].Scope, (api.WriteScope{Channel: "ch-b", ConfigID: 4, Term: 7}); got != want {
		t.Errorf("record 1 scope = %+v, want %+v", got, want)
	}

	for _, want := range []api.ChannelID{channelA, "ch-b"} {
		select {
		case got := <-stream:
			if got.Scope.Channel != want {
				t.Errorf("watched record from %q, want %q", got.Scope.Channel, want)
			}
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("no record for %q reached the watcher", want)
		}
	}
}

// TestAWatcherIsReleasedWhenItsContextEnds: a monitor that goes away must not
// leave a channel behind for the writer to keep filling.
func TestAWatcherIsReleasedWhenItsContextEnds(t *testing.T) {
	log := New()

	ctx, cancel := context.WithCancel(t.Context())
	records, err := log.WatchRecords(ctx)
	if err != nil {
		t.Fatalf("WatchRecords: %v", err)
	}

	cancel()
	select {
	case _, open := <-records:
		if open {
			t.Error("a cancelled watcher still received an event")
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a cancelled watcher's channel was never closed")
	}

	// The writer carries on regardless.
	appender := openAppender(t, log, 0)
	mustAppend(t, appender, api.ConfigurationOpened{ConfigID: 1, Opened: epoch})
}

// TestARecordWatcherThatStopsReadingIsDisconnected: the alternative — blocking —
// would put a stalled consumer on the packager's write path. This overruns the
// single Record buffer the fan-out writes into (inproc.go's append path), which
// is what a WatchRecords consumer — the monitor, or a follower adopting a
// leader's log — actually sits behind. Nothing reads here until the appends are
// done, so the overrun is not a race; a disconnected watcher recovers by
// querying for what it missed, then watching again.
func TestARecordWatcherThatStopsReadingIsDisconnected(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	records, err := log.WatchRecords(ctx)
	if err != nil {
		t.Fatalf("WatchRecords: %v", err)
	}

	const appended = watcherBuffer + 10
	for i := range appended {
		mustAppend(t, appender, api.FillerOpened{
			ConfigID: 1,
			From:     epoch.Add(time.Duration(i) * time.Second),
		})
	}

	received := 0
	for open := true; open; {
		select {
		case _, open = <-records:
			if open {
				received++
			}
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("the writer never disconnected a watcher %d rows past its %d-row buffer;"+
				" it received %d records and the channel is still open",
				appended-watcherBuffer, watcherBuffer, received)
		}
	}
	if received > watcherBuffer {
		t.Errorf("the watcher received %d records with a %d-record buffer", received, watcherBuffer)
	}

	// The writer was never held up by the consumer that stopped reading.
	if got, want := len(allRecords(log)), appended; got != want {
		t.Errorf("the log holds %d records, want %d — a stalled watcher reached the write path", got, want)
	}
}

// TestAWatcherThatRecoversFromItsCountMissesNoRecordAndSeesNoneTwice is
// WatchRecordsFrom's one property (dev-1686): a slow reader disconnected again and
// again by several concurrent appenders, which watches again from the count it
// has read, ends up with the log itself, in append order. The records it
// missed and the fresh watch are taken under one lock, so a row appended
// between the two cannot be lost or delivered twice.
func TestAWatcherThatRecoversFromItsCountMissesNoRecordAndSeesNoneTwice(t *testing.T) {
	const appenders, rows = 4, 500
	log := New()

	read := make(chan []Record, 1)
	rewatched := 0
	// The appenders start only once the first watch is registered: a reader
	// that registered after the last append would take every record as missed
	// and never be disconnected (dev-1774).
	registered := make(chan struct{})
	go func() {
		var got []Record
		missed, stream, err := log.WatchRecordsFrom(t.Context(), 0)
		close(registered)
		for err == nil && len(got) < appenders*rows {
			got = append(got, missed...)
			for len(got) < appenders*rows {
				record, open := <-stream
				if !open {
					break
				}
				got = append(got, record)
				time.Sleep(20 * time.Microsecond) // a reader slower than the appenders
			}
			if len(got) < appenders*rows {
				rewatched++
				missed, stream, err = log.WatchRecordsFrom(t.Context(), len(got))
			}
		}
		read <- got
	}()

	<-registered
	var wg sync.WaitGroup
	for a := range appenders {
		appender, err := log.OpenAppend(t.Context(),
			api.WriteScope{Channel: api.ChannelID(string(rune('a' + a))), ConfigID: 1, Term: 1})
		if err != nil {
			t.Fatalf("OpenAppend: %v", err)
		}
		t.Cleanup(func() { _ = appender.Close() })
		wg.Go(func() {
			for i := range rows {
				if err := appender.Append(api.FillerOpened{ConfigID: 1, From: epoch.Add(time.Duration(i) * time.Second)}); err != nil {
					t.Errorf("Append: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()

	select {
	case got := <-read:
		if rewatched == 0 {
			t.Fatalf("the reader was never disconnected, so the recovery was not exercised")
		}
		if want := allRecords(log); !reflect.DeepEqual(got, want) {
			t.Errorf("after %d recoveries the reader holds %d records, want the log's %d in append order",
				rewatched, len(got), len(want))
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the reader never read the %d records appended", appenders*rows)
	}
}

// TestAStaleTermCannotAppend is HA-3 on the timeline: the event log is as
// durability-critical as the media (DRM-13), so a demoted leader must not
// interleave rows with its successor's.
func TestAStaleTermCannotAppend(t *testing.T) {
	log := New()

	first, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: 2})
	if err != nil {
		t.Fatalf("OpenAppend(term 2): %v", err)
	}
	mustAppend(t, first, api.ConfigurationOpened{ConfigID: 1, Opened: epoch})

	if _, openErr := log.OpenAppend(t.Context(), api.WriteScope{
		Channel: channelA, ConfigID: 1, Term: 1,
	}); !errors.Is(openErr, api.ErrStaleTerm) {
		t.Errorf("opening at term 1 behind term 2 returned %v, want %v", openErr, api.ErrStaleTerm)
	}

	second, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: 3})
	if err != nil {
		t.Fatalf("OpenAppend(term 3): %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	appendErr := first.Append(api.IntervalOpened{ConfigID: 1, IntervalID: 1, Opened: epoch})
	if !errors.Is(appendErr, api.ErrStaleTerm) {
		t.Errorf("the demoted writer's append returned %v, want %v", appendErr, api.ErrStaleTerm)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Errorf("closing a fenced session: %v", closeErr)
	}
}

func TestAClosedSessionRefusesAppends(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	if err := appender.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := appender.Append(api.ConfigurationOpened{ConfigID: 1, Opened: epoch})
	if !errors.Is(err, ErrSessionClosed) {
		t.Errorf("appending through a closed session returned %v, want %v", err, ErrSessionClosed)
	}
	if nilErr := openAppender(t, log, 0).Append(nil); nilErr == nil {
		t.Error("appending a nil event was accepted")
	}
}

func TestClosingTheTimelineReleasesEverything(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	records, err := log.WatchRecords(ctx)
	if err != nil {
		t.Fatalf("WatchRecords: %v", err)
	}

	if closeErr := log.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if _, open := <-records; open {
		t.Error("a watcher on a closed timeline received an event")
	}
	if appendErr := appender.Append(api.FillerOpened{ConfigID: 1, From: epoch}); !errors.Is(appendErr, ErrClosed) {
		t.Errorf("appending to a closed timeline returned %v, want %v", appendErr, ErrClosed)
	}
	if _, watchErr := log.WatchRecords(ctx); !errors.Is(watchErr, ErrClosed) {
		t.Errorf("watching a closed timeline returned %v, want %v", watchErr, ErrClosed)
	}
}

// TestAnIntervalRowIsFlooredAtItsConfiguration is dev-1093: the sink, not only the
// writer, keeps an Interval row from sorting ahead of its Configuration, which
// api.TimingLockAt refuses. A filler row keeps its stamp, a row whose
// Configuration is unseen passes through, and the latest Configuration is the floor.
func TestAnIntervalRowIsFlooredAtItsConfiguration(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 1)
	early := epoch.Add(-10 * time.Second)

	mustAppend(t, appender,
		api.IntervalOpened{ConfigID: 9, IntervalID: 1, Opened: early},
		api.ConfigurationOpened{ConfigID: 1, Opened: epoch},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Closed: early},
		api.IntervalOpened{ConfigID: 1, IntervalID: 2, Opened: early},
		api.FillerOpened{From: early},
		api.ConfigurationOpened{ConfigID: 1, Opened: epoch.Add(time.Minute)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 3, Opened: epoch},
	)

	var got []time.Time
	for _, record := range allRecords(log) {
		got = append(got, record.Event.At())
	}
	want := []time.Time{early, epoch, epoch, epoch, early, epoch.Add(time.Minute), epoch.Add(time.Minute)}
	if !slices.Equal(got, want) {
		t.Errorf("stamps = %v, want %v", got, want)
	}

	// The projection reads the queried log, minus the unseen-configuration row
	// that passes through by design (and TimingLockAt rightly refuses).
	events, err := log.QueryChannel(channelA, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	events = slices.DeleteFunc(events, func(e api.TimelineEvent) bool {
		opened, ok := e.(api.IntervalOpened)
		return ok && opened.ConfigID == 9
	})
	lock, err := api.TimingLockAt(events, epoch.Add(2*time.Minute))
	if err != nil {
		t.Fatalf("TimingLockAt over the floored log: %v", err)
	}
	if lock.ConfigID != 1 || lock.IntervalID != 3 {
		t.Errorf("TimingLockAt = configuration %d interval %d, want 1 and 3", lock.ConfigID, lock.IntervalID)
	}
}

// allRecords is the whole log with each event's scope, in append order.
//
// It lives here because that read is a test's question and no longer a type's
// method: production follows the log with WatchRecordsFrom and queries it by
// channel, and the one caller that took it whole was this file.
func allRecords(log *InProcess) []Record {
	log.mu.Lock()
	defer log.mu.Unlock()
	return slices.Clone(log.records)
}
