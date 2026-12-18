package channel

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A reader parked at the live edge is held by two deliberate decisions, and
// neither one bounds it.
//
// store.segment.ReadAt takes no context and no deadline: a read past the
// available bytes waits on the segment's condition variable until the writer
// appends, completes, or abandons, because that is what turns an in-progress
// segment into chunked transfer with no poll loop (OUT-3, OUT-7). And the public
// listener's writeTimeout defaults to 0s — unbounded, on purpose, because a
// low-latency segment response is written over the length of the segment. So
// nothing above the store will cut a stranded reader loose either.
//
// What releases it is api.SegmentWriteSession.Close, whose frozen contract is
// explicit: "Segments still open are abandoned, and readers waiting on them are
// released with an error rather than left hanging." Sink.Drain's own doc makes
// the matching promise — it "closes the generation on the way out".
//
// internal/store already proves the mechanism honours that from its own side
// (TestClosingASessionReleasesWaitingReaders). What was untested is the caller:
// that the channel actually reaches Close on the way out, on the exit paths
// nobody plans for. A panic below the sink is the one that matters, because
// internal/hub is built to survive it — runSink recovers a stage panic into
// ErrStagePanic and the supervisor restarts the channel — so the process lives,
// the channel comes back, and a session belonging to the dead generation is the
// only thing left holding readers that no restart will ever feed.
//
// The bracket is a deadline rather than a bare receive: the failure this guards
// is a reader that is never released, and a test that expresses it as a blocking
// receive reports it as a panicking test binary ten minutes later rather than as
// this assertion.

// stalledStore wraps a real store and panics inside one AppendChunk, after the
// bytes are in, so the generation dies with a segment genuinely open and
// readable — the live-edge state a client would be parked on.
//
// It wraps rather than replaces because the reader under test must be a real
// store.segment: a fake that returned a canned error would assert this test's
// own behaviour rather than the store's.
type stalledStore struct {
	api.SegmentStore

	mu        sync.Mutex
	countdown int
	configID  api.ConfigID
	track     api.TrackID
	seg       int64
	tripped   bool
}

func (s *stalledStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	inner, err := s.SegmentStore.OpenWrite(ctx, scope)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.configID = scope.ConfigID
	s.mu.Unlock()

	return &stalledSession{SegmentWriteSession: inner, store: s}, nil
}

type stalledSession struct {
	api.SegmentWriteSession
	store *stalledStore
}

func (s *stalledSession) AppendChunk(track api.TrackID, seg int64, chunk []byte) error {
	if err := s.SegmentWriteSession.AppendChunk(track, seg, chunk); err != nil {
		return err
	}

	s.store.mu.Lock()
	s.store.countdown--
	trip := s.store.countdown == 0
	if trip {
		s.store.track, s.store.seg, s.store.tripped = track, seg, true
	}
	s.store.mu.Unlock()

	if trip {
		panic("channel: a defect below the sink, with a segment open")
	}
	return nil
}

func (s *stalledStore) trippedAt(t *testing.T) api.TrackRef {
	t.Helper()

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.tripped {
		t.Fatal("the store never panicked, so this run proves nothing about teardown; " +
			"the countdown is past the number of chunks the fixture writes")
	}
	return api.TrackRef{Channel: "ch-a", ConfigID: s.configID, Track: s.track}
}

func TestAPanicBelowTheSinkReleasesAReaderAtTheLiveEdge(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	// Deep enough into the fixture that a segment is open with bytes in it, and
	// far short of the chunk count the whole fixture writes.
	stalled := &stalledStore{SegmentStore: segments, countdown: 8}

	options := sinkOptions(segments, events, sinkEpoch)
	options.Store = stalled
	sink := NewSink(options)

	source := syntheticSource(readFixture(t), sinkEpoch)
	media, sourceEvents, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()

	// Exactly what internal/hub does with a panicking stage: recover it, and
	// leave the process running. Recovering here rather than letting it reach
	// the test binary is the whole point — the question is what the channel left
	// behind, not whether Go can panic.
	func() {
		defer func() { _ = recover() }()
		_ = sink.Drain(t.Context(), media, nil)
	}()

	ref := stalled.trippedAt(t)

	reader, available, err := segments.Read(ref, stalled.seg)
	if err != nil {
		t.Fatalf("reading the segment that was open when the generation died: %v", err)
	}

	type outcome struct {
		read int
		err  error
	}
	released := make(chan outcome, 1)
	go func() {
		// One byte past what is there: the read a client following the live edge
		// is making when the writer stops, and the only one that can block.
		read, readErr := reader.ReadAt(make([]byte, available+1), 0)
		released <- outcome{read: read, err: readErr}
	}()

	select {
	case got := <-released:
		// Either terminal answer is correct for a client, and which one it is is
		// a property of how the generation died rather than of this contract.
		// Today it is io.EOF: closeGeneration runs the packager's Close before
		// the writer's, so the open segment is completed short rather than
		// abandoned, and a short well-formed segment is the better of the two
		// outcomes. store.ErrAbandoned is the answer when there is no packager
		// left to complete it — the path internal/store's own
		// TestClosingASessionReleasesWaitingReaders pins from the other side.
		// What this test is here for is the third answer, which is not an answer:
		// blocking forever.
		if !errors.Is(got.err, io.EOF) && !errors.Is(got.err, store.ErrAbandoned) {
			t.Errorf("the reader was released with %v, want %v (completed short) or %v (abandoned)",
				got.err, io.EOF, store.ErrAbandoned)
		}
		if int64(got.read) != available {
			t.Errorf("the released reader got %d bytes, want the %d that were written before the "+
				"generation died", got.read, available)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("a reader parked at the live edge of %s segment %d was never released after the "+
			"generation died: the write session outlived the sink, and nothing below the store "+
			"bounds that wait — ReadAt has no deadline and the public listener's writeTimeout is 0s",
			ref.Track, stalled.seg)
	}
}
