package timeline

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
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

	events, err := log.Query(epoch.Add(-time.Hour), epoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("Query: %v", err)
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

// TestQueryIsOrderedByEventTimeAndBounded: [from, to), ordered by instant, so a
// future-dated EPG entry appended early does not reorder the log.
func TestQueryIsOrderedByEventTimeAndBounded(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	mustAppend(t, appender,
		api.ProgramEntry{
			ProgramID: "prog-1", Title: "Later",
			From: epoch.Add(time.Hour), To: epoch.Add(2 * time.Hour),
		},
		api.ConfigurationOpened{ConfigID: 1, Opened: epoch},
		api.FillerOpened{ConfigID: 1, From: epoch.Add(time.Minute)},
	)

	events, err := log.Query(epoch, epoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("Query: %v", err)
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

	// The upper bound is exclusive, so the program at exactly epoch+1h is out.
	if all, allErr := log.Query(epoch, epoch.Add(2*time.Hour)); allErr != nil {
		t.Fatalf("Query: %v", allErr)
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
	streams := make([]<-chan api.TimelineEvent, watchers)
	for i := range watchers {
		events, err := log.Watch(ctx)
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		streams[i] = events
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
					if got.Type() != want.Type() {
						failures[i] = "watcher saw " + string(got.Type()) + ", want " + string(want.Type())
						return
					}
				case <-time.After(10 * time.Second):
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

	records := log.Records()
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
		case <-time.After(10 * time.Second):
			t.Fatalf("no record for %q reached the watcher", want)
		}
	}
}

// TestAWatcherIsReleasedWhenItsContextEnds: a monitor that goes away must not
// leave a channel behind for the writer to keep filling.
func TestAWatcherIsReleasedWhenItsContextEnds(t *testing.T) {
	log := New()

	ctx, cancel := context.WithCancel(t.Context())
	events, err := log.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	cancel()
	select {
	case _, open := <-events:
		if open {
			t.Error("a cancelled watcher still received an event")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a cancelled watcher's channel was never closed")
	}

	// The writer carries on regardless.
	appender := openAppender(t, log, 0)
	mustAppend(t, appender, api.ConfigurationOpened{ConfigID: 1, Opened: epoch})
}

// TestAWatcherThatFallsBehindIsDisconnected: the alternative — blocking — would
// put a stalled consumer on the packager's write path.
//
// Falling behind has to be forced rather than hoped for, and the count is the
// whole trick. Watch stacks two buffers — the Record channel WatchRecords hands
// out, and the event channel its forwarder fills — plus the one record the
// forwarder holds between the two. A watcher that keeps up keeps both of them
// short, and *stays connected*, which is correct behaviour and not what this
// test is about: with only watcherBuffer+10 appends the forwarder can absorb
// every one of them, nothing is ever dropped, nothing closes the channel, and a
// consumer ranging over it waits forever. So append past the whole chain's
// capacity, and read nothing until the writer is done, so a drop is arithmetic
// rather than a race.
func TestAWatcherThatFallsBehindIsDisconnected(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	events, err := log.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	// Two buffers and the record in flight is 2*watcherBuffer+1; ten past that
	// leaves no interleaving in which every append fits.
	const appended = 2*watcherBuffer + 10
	for i := range appended {
		mustAppend(t, appender, api.FillerOpened{
			ConfigID: 1,
			From:     epoch.Add(time.Duration(i) * time.Second),
		})
	}

	// A bounded receive, not a range: if a regression stops closing the channel,
	// this has to fail rather than hang the package for its whole timeout.
	received := 0
	for open := true; open; {
		select {
		case _, open = <-events:
			if open {
				received++
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the watcher was never disconnected after %d appends past its buffer;"+
				" it received %d events and the channel is still open", appended, received)
		}
	}
	// The bound is the whole chain's capacity, which is what the comment above
	// derives and what this assertion used to contradict: it read watcherBuffer,
	// so it passed only in the interleavings where the forwarder loses the race
	// and never gets a record into the event channel before the Record channel
	// fills. Measured over 300 runs, 293 delivered exactly watcherBuffer and
	// seven delivered between 102 and 127 — every one of them inside this bound
	// and every one of them a failure under the old number. A flaky assertion in
	// a backpressure test is worse than none: it trains a reader to re-run.
	//
	// The two numbers say different things and both are the point. The upper
	// bound is that a slow watcher cannot make the writer buffer without limit —
	// the property blocking would spend. The lower one is that a drop really
	// happened, because a bound alone is satisfied by a watcher that stayed
	// connected and got everything, which is the outcome this test exists to
	// rule out.
	if capacity := 2*watcherBuffer + 1; received > capacity {
		t.Errorf("the watcher received %d events; two %d-event buffers and the record"+
			" in flight bound it at %d", received, watcherBuffer, capacity)
	}
	if received >= appended {
		t.Errorf("the watcher received all %d events, so nothing was ever dropped"+
			" and the disconnect this test is about did not happen", appended)
	}

	// The log itself is complete: a disconnected watcher recovers with Query.
	all, err := log.Query(epoch, epoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	if got, want := len(all), appended; got != want {
		t.Errorf("the log holds %d events, want %d — a slow watcher lost the writer's rows", got, want)
	}
}

// TestARecordWatcherThatStopsReadingIsDisconnected covers the same policy one
// level down, where the writer is the one enforcing it. Watch's forwarder absorbs
// a buffer's worth on its consumer's behalf, so the test above exercises the
// forwarder's drop; this one overruns the single Record buffer the fan-out writes
// into (inproc.go's append path), which is what a WatchRecords consumer — the
// monitor, or a follower adopting a leader's log — actually sits behind. Nothing
// reads here until the appends are done, so the overrun is not a race.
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
		case <-time.After(10 * time.Second):
			t.Fatalf("the writer never disconnected a watcher %d rows past its %d-row buffer;"+
				" it received %d records and the channel is still open",
				appended-watcherBuffer, watcherBuffer, received)
		}
	}
	if received > watcherBuffer {
		t.Errorf("the watcher received %d records with a %d-record buffer", received, watcherBuffer)
	}

	// The writer was never held up by the consumer that stopped reading.
	if got, want := len(log.Records()), appended; got != want {
		t.Errorf("the log holds %d records, want %d — a stalled watcher reached the write path", got, want)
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
	events, err := log.Watch(ctx)
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}

	if closeErr := log.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if _, open := <-events; open {
		t.Error("a watcher on a closed timeline received an event")
	}
	if appendErr := appender.Append(api.FillerOpened{ConfigID: 1, From: epoch}); !errors.Is(appendErr, ErrClosed) {
		t.Errorf("appending to a closed timeline returned %v, want %v", appendErr, ErrClosed)
	}
	if _, watchErr := log.Watch(ctx); !errors.Is(watchErr, ErrClosed) {
		t.Errorf("watching a closed timeline returned %v, want %v", watchErr, ErrClosed)
	}
}

// TestAllReturnsTheLogInAppendOrder: the projection path takes the whole log,
// and taking a copy is what keeps a caller from mutating it.
func TestAllReturnsTheLogInAppendOrder(t *testing.T) {
	log := New()
	appender := openAppender(t, log, 0)
	mustAppend(t, appender,
		api.ConfigurationOpened{ConfigID: 1, Opened: epoch},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Opened: epoch},
	)

	all := log.All()
	if len(all) != 2 {
		t.Fatalf("All returned %d events, want 2", len(all))
	}
	all[0] = nil
	if again := log.All(); again[0] == nil {
		t.Error("All handed out the log itself; a caller mutated it")
	}
}
