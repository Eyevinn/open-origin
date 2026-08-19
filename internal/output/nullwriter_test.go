package output

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

var writerEpoch = time.Date(2026, time.August, 14, 14, 0, 0, 0, time.UTC)

const writerChannel = api.ChannelID("ch-a")

type writerFixture struct {
	writer   *NullWriter
	segments *store.Memory
	events   *timeline.InProcess
	clock    *timing.ScriptedClock
}

func newWriter(t *testing.T, term api.Term) writerFixture {
	t.Helper()

	fixture := writerFixture{
		segments: store.NewMemory(store.Options{}),
		events:   timeline.New(),
		clock:    timing.NewScriptedClock(writerEpoch),
	}
	writer, err := NewNullWriter(t.Context(), NullWriterOptions{
		Channel:  writerChannel,
		ConfigID: 1,
		Term:     term,
		Store:    fixture.segments,
		Timeline: fixture.events,
		Clock:    fixture.clock,
	})
	if err != nil {
		t.Fatalf("NewNullWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	fixture.writer = writer
	return fixture
}

func types(events []api.TimelineEvent) []api.EventType {
	kinds := make([]api.EventType, 0, len(events))
	for _, event := range events {
		kinds = append(kinds, event.Type())
	}
	return kinds
}

// TestOpeningAChannelRecordsItsConfigurationAndInterval: the writer is the
// component that knows a boundary happened, so it is the one that appends it.
func TestOpeningAChannelRecordsItsConfigurationAndInterval(t *testing.T) {
	fixture := newWriter(t, 0)

	got := types(fixture.events.All())
	want := []api.EventType{
		api.EventConfigurationOpened,
		api.EventIntervalOpened,
		api.EventStateChange,
	}
	if len(got) != len(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event %d = %s, want %s", i, got[i], want[i])
		}
	}
}

// TestClosingClosesTheSpanItOpened: the log must not be left with an
// unterminated Interval, and the close is an append rather than an edit.
func TestClosingClosesTheSpanItOpened(t *testing.T) {
	fixture := newWriter(t, 0)

	fixture.clock.Advance(30 * time.Second)
	if err := fixture.writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	all := fixture.events.All()
	got := types(all)
	if len(got) != 5 {
		t.Fatalf("events = %v, want the three opening events plus a close and a state change", got)
	}
	closed, isClose := all[3].(api.IntervalClosed)
	if !isClose {
		t.Fatalf("event 3 = %T, want api.IntervalClosed", all[3])
	}
	if closed.Reason != api.IntervalChannelStopped {
		t.Errorf("close reason = %q, want %q", closed.Reason, api.IntervalChannelStopped)
	}
	if want := writerEpoch.Add(30 * time.Second); !closed.Closed.Equal(want) {
		t.Errorf("closed at %s, want %s — the writer read a clock it was not given", closed.Closed, want)
	}
	if _, stillOpen := all[1].(api.IntervalOpened); !stillOpen {
		t.Error("the opening event was replaced rather than followed by a close")
	}

	if err := fixture.writer.Close(); err != nil {
		t.Errorf("closing twice returned %v, want nil", err)
	}
	if got := len(fixture.events.All()); got != 5 {
		t.Errorf("a second Close appended events: %d in the log, want 5", got)
	}
}

// TestStartPeriodEndsOneIntervalAndBeginsTheNext is ADR-0004's other boundary
// kind: the same grid and the same storage namespace, a rendering decision the
// writer owns.
func TestStartPeriodEndsOneIntervalAndBeginsTheNext(t *testing.T) {
	fixture := newWriter(t, 0)

	at := writerEpoch.Add(time.Minute)
	boundary := api.PeriodBoundary{
		IntervalID: 2,
		Anchor:     api.TimingAnchor{PTS: 5_400_000, At: at},
		Reason:     api.IntervalAnchorBroken,
		At:         at,
	}
	if err := fixture.writer.StartPeriod(boundary); err != nil {
		t.Fatalf("StartPeriod: %v", err)
	}

	all := fixture.events.All()
	closed, isClose := all[3].(api.IntervalClosed)
	if !isClose || closed.IntervalID != 1 || closed.Reason != api.IntervalAnchorBroken {
		t.Errorf("event 3 = %#v, want interval 1 closed as %q", all[3], api.IntervalAnchorBroken)
	}
	opened, isOpen := all[4].(api.IntervalOpened)
	if !isOpen || opened.IntervalID != 2 {
		t.Fatalf("event 4 = %#v, want interval 2 opened", all[4])
	}
	if opened.Anchor != boundary.Anchor {
		t.Errorf("anchor = %+v, want %+v", opened.Anchor, boundary.Anchor)
	}

	// Closing now ends the Interval the boundary opened, not the first one.
	if err := fixture.writer.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	final, isClose := fixture.events.All()[5].(api.IntervalClosed)
	if !isClose || final.IntervalID != 2 {
		t.Errorf("the closing event = %#v, want interval 2", fixture.events.All()[5])
	}
}

// TestTheWriterWritesThroughToTheStore walks the write path a packager takes:
// an init, a chunked segment, and a removal.
func TestTheWriterWritesThroughToTheStore(t *testing.T) {
	fixture := newWriter(t, 0)
	ref := api.TrackRef{Channel: writerChannel, ConfigID: 1, Track: "v0"}

	if err := fixture.writer.WriteInit("v0", 1, []byte("init")); err != nil {
		t.Fatalf("WriteInit: %v", err)
	}
	stored, err := fixture.segments.ReadInit(ref, 1)
	if err != nil {
		t.Fatalf("ReadInit: %v", err)
	}
	if got, want := string(stored), "init"; got != want {
		t.Errorf("init = %q, want %q", got, want)
	}

	segment, err := fixture.writer.BeginSegment("v0", 100)
	if err != nil {
		t.Fatalf("BeginSegment: %v", err)
	}
	for _, chunk := range []string{"chunk-a", "chunk-b"} {
		if appendErr := segment.Append([]byte(chunk)); appendErr != nil {
			t.Fatalf("Append: %v", appendErr)
		}
	}
	if completeErr := segment.Complete(); completeErr != nil {
		t.Fatalf("Complete: %v", completeErr)
	}

	reader, size, err := fixture.segments.Read(ref, 100)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	buffer := make([]byte, size)
	if _, readErr := reader.ReadAt(buffer, 0); readErr != nil && !errors.Is(readErr, io.EOF) {
		t.Fatalf("ReadAt: %v", readErr)
	}
	if got, want := string(buffer), "chunk-achunk-b"; got != want {
		t.Errorf("segment = %q, want %q", got, want)
	}

	if err := fixture.writer.RemoveSegment("v0", 100); err != nil {
		t.Fatalf("RemoveSegment: %v", err)
	}
	if _, _, err := fixture.segments.Read(ref, 100); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the removed segment is still readable: %v", err)
	}
}

// TestAFencedWriterCannotOpen is HA-3 at the writer: a demoted node fails to
// start the chain rather than starting one that quietly writes nothing.
func TestAFencedWriterCannotOpen(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()

	leader, err := segments.OpenWrite(t.Context(), api.WriteScope{Channel: writerChannel, ConfigID: 1, Term: 9})
	if err != nil {
		t.Fatalf("OpenWrite: %v", err)
	}
	t.Cleanup(func() { _ = leader.Close() })

	_, err = NewNullWriter(t.Context(), NullWriterOptions{
		Channel:  writerChannel,
		ConfigID: 1,
		Term:     8,
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(writerEpoch),
	})
	if !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("NewNullWriter at a stale term = %v, want %v", err, api.ErrStaleTerm)
	}
	if got := len(events.All()); got != 0 {
		t.Errorf("a writer that could not open still appended %d events", got)
	}
}

// TestManifestSaysThereIsNoRendererForARealProtocol: an empty body would look
// like a channel with an empty manifest, which is not the same as a milestone
// that has not landed. DASH is unregistered until internal/dash exists.
func TestManifestSaysThereIsNoRendererForARealProtocol(t *testing.T) {
	fixture := newWriter(t, 0)

	body, contentType, err := fixture.writer.Manifest(api.ProtocolDASH, 0)
	if !errors.Is(err, api.ErrNoRenderer) {
		t.Errorf("Manifest = %v, want %v", err, api.ErrNoRenderer)
	}
	if body != nil || contentType != "" {
		t.Errorf("Manifest returned %d bytes as %q alongside its error", len(body), contentType)
	}
}

func TestAWriterNeedsItsDependencies(t *testing.T) {
	if _, err := NewNullWriter(t.Context(), NullWriterOptions{Channel: writerChannel}); err == nil {
		t.Error("a writer with no store, timeline, or clock was constructed")
	}
}
