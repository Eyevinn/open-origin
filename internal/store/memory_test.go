package store

import (
	"bytes"
	"errors"
	"io"
	"slices"
	"sync"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the ring tier's own contract, in four groups that correspond to
// four different ways a caller can be wrong to trust a segment.
//
// Session and segment lifecycle: numbers are strictly monotonic within a
// Configuration (ARC-1's idempotency rests on no two runs sharing a key), a
// replayed write is idempotent rather than a second segment, a growing segment
// is readable mid-write (OUT-7) and stays correct under many concurrent readers
// racing one writer, and completing a segment coalesces its chunks and writes
// through — itself idempotent, and retried by a second Completing call rather
// than lost when the tier below fails.
//
// Fencing (HA-3): a session opened at a stale term is refused at OpenWrite, and
// a session already open is fenced at its *next* AppendChunk rather than only at
// its next session — a leader that loses its lease mid-segment does not get to
// finish that segment. The standalone profile's term 0 takes the identical code
// path unfenced, which is what HA-1's "same binary" promise means at the call
// sites, and one channel's term never fences another's (HA-2).
//
// Live-reader release: a reader blocked at the live edge of a segment must fail
// rather than hang when its writer's session closes or the segment is removed
// out from under it — a stage panic must not become a stuck delivery request —
// and a session only holds the segments still actually in flight, not every
// segment it ever opened.
//
// The remaining cases — init versioning, a Configuration change opening a new
// namespace rather than colliding with the old one's numbers, range reads, and
// reads of positions never written — round out the tier's read side.

const (
	channelA = api.ChannelID("ch-a")
	trackV0  = api.TrackID("v0")
)

func refFor(track api.TrackID, configID api.ConfigID) api.TrackRef {
	return api.TrackRef{Channel: channelA, ConfigID: configID, Track: track}
}

func openSession(t *testing.T, store *Memory, term api.Term) api.SegmentWriteSession {
	t.Helper()

	session, err := store.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: term})
	if err != nil {
		t.Fatalf("OpenWrite(term %d): %v", term, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func readWhole(t *testing.T, store *Memory, seg int64) []byte {
	t.Helper()

	reader, size, err := store.Read(refFor(trackV0, 1), seg)
	if err != nil {
		t.Fatalf("Read(%d): %v", seg, err)
	}
	buffer := make([]byte, size)
	if _, readErr := reader.ReadAt(buffer, 0); readErr != nil && !errors.Is(readErr, io.EOF) {
		t.Fatalf("ReadAt: %v", readErr)
	}
	return buffer
}

// TestSegmentNumbersAreStrictlyMonotonic: a regressing number would let two runs
// of one Configuration share a key, which ARC-1's idempotency promise rests on
// not happening.
func TestSegmentNumbersAreStrictlyMonotonic(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	for _, seg := range []int64{100, 101, 102} {
		if err := session.AppendChunk(trackV0, seg, []byte("x")); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	err := session.AppendChunk(trackV0, 99, []byte("late"))
	if !errors.Is(err, ErrOutOfOrder) {
		t.Errorf("appending segment 99 after 102 returned %v, want %v", err, ErrOutOfOrder)
	}

	// Another track has its own monotonicity scope: the rule is per {configID,
	// track}, not per channel.
	if appendErr := session.AppendChunk("a0", 1, []byte("audio")); appendErr != nil {
		t.Errorf("a low number on a fresh track was refused: %v", appendErr)
	}
}

// TestReplayingAWriteIsIdempotent: the archive is idempotent by construction, so
// a writer that retries after a partial failure needs no repair path.
func TestReplayingAWriteIsIdempotent(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	write := func() error {
		if err := session.AppendChunk(trackV0, 42, []byte("chunk-one")); err != nil {
			return err
		}
		if err := session.AppendChunk(trackV0, 42, []byte("chunk-two")); err != nil {
			return err
		}
		return session.CompleteSegment(trackV0, 42)
	}

	if err := write(); err != nil {
		t.Fatalf("first write: %v", err)
	}
	if err := write(); err != nil {
		t.Fatalf("replaying the identical write: %v", err)
	}

	if got, want := string(readWhole(t, store, 42)), "chunk-onechunk-two"; got != want {
		t.Errorf("segment = %q, want %q — the replay was appended instead of verified", got, want)
	}

	if err := session.AppendChunk(trackV0, 42, []byte("chunk-different")); !errors.Is(err, ErrConflict) {
		t.Errorf("a divergent replay returned %v, want %v", err, ErrConflict)
	}
}

// TestAPartialSegmentIsReadableWhileItGrows is OUT-7: a reader that arrives
// before the writer has finished sees a growing byte range, blocks at the live
// edge, and is released by each append.
func TestAPartialSegmentIsReadableWhileItGrows(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	if err := session.AppendChunk(trackV0, 7, []byte("aaaa")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}

	reader, size, err := store.Read(refFor(trackV0, 1), 7)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if size != 4 {
		t.Errorf("size = %d, want 4 — the reader sees what has arrived", size)
	}

	// The reader asks for more than exists; it must block rather than come back
	// short, which is the whole of the LL long-poll behaviour.
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	buffer := make([]byte, 12)
	go func() {
		n, readErr := reader.ReadAt(buffer, 0)
		done <- result{n, readErr}
	}()

	if err := session.AppendChunk(trackV0, 7, []byte("bbbb")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}
	if err := session.AppendChunk(trackV0, 7, []byte("cccc")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}

	got := <-done
	if got.err != nil {
		t.Fatalf("ReadAt: %v", got.err)
	}
	if want := "aaaabbbbcccc"; string(buffer[:got.n]) != want {
		t.Errorf("read %q, want %q", buffer[:got.n], want)
	}

	if err := session.CompleteSegment(trackV0, 7); err != nil {
		t.Fatalf("CompleteSegment: %v", err)
	}
	if _, err := reader.ReadAt(make([]byte, 4), 12); !errors.Is(err, io.EOF) {
		t.Errorf("reading past a completed segment returned %v, want io.EOF", err)
	}
}

// TestManyReadersFollowOneWriter runs the OUT-7 concurrency model under -race:
// one writer, several readers, all on one segment.
func TestManyReadersFollowOneWriter(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	if err := session.AppendChunk(trackV0, 1, []byte("0123")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}

	const readers = 8
	const chunks = 16
	want := "0123"
	for i := range chunks {
		want += string(rune('a' + i%26))
	}

	var wg sync.WaitGroup
	failures := make([]error, readers)
	seen := make([]string, readers)
	for r := range readers {
		reader, _, err := store.Read(refFor(trackV0, 1), 1)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			buffer := make([]byte, len(want))
			n, readErr := reader.ReadAt(buffer, 0)
			failures[r] = readErr
			seen[r] = string(buffer[:n])
		}()
	}

	for i := range chunks {
		if err := session.AppendChunk(trackV0, 1, []byte{byte('a' + i%26)}); err != nil {
			t.Fatalf("AppendChunk: %v", err)
		}
	}
	wg.Wait()

	for r := range readers {
		if failures[r] != nil {
			t.Errorf("reader %d: %v", r, failures[r])
		}
		if seen[r] != want {
			t.Errorf("reader %d read %q, want %q", r, seen[r], want)
		}
	}
}

// TestCompletingCoalescesAndWritesThrough: the tier below is handed the whole
// segment once, not a chunk at a time — that is what "coalesce on complete"
// buys, and it is why the chunks are kept apart until then.
func TestCompletingCoalescesAndWritesThrough(t *testing.T) {
	through := &recordingTier{}
	store := NewMemory(Options{WriteThrough: through})
	session := openSession(t, store, 0)

	for _, chunk := range []string{"one", "two", "three"} {
		if err := session.AppendChunk(trackV0, 5, []byte(chunk)); err != nil {
			t.Fatalf("AppendChunk: %v", err)
		}
	}
	if through.calls() != 0 {
		t.Errorf("the tier below saw %d writes before the segment completed, want 0", through.calls())
	}

	if err := session.CompleteSegment(trackV0, 5); err != nil {
		t.Fatalf("CompleteSegment: %v", err)
	}
	if got, want := through.calls(), 1; got != want {
		t.Fatalf("write-through calls = %d, want %d", got, want)
	}
	if got, want := string(through.last()), "onetwothree"; got != want {
		t.Errorf("wrote through %q, want %q", got, want)
	}

	// Replaying the identical segment must not write through a second time: the
	// tier below is idempotent by key, but a duplicate upload is still waste an
	// operator would have to explain.
	for _, chunk := range []string{"one", "two", "three"} {
		if err := session.AppendChunk(trackV0, 5, []byte(chunk)); err != nil {
			t.Fatalf("replaying AppendChunk: %v", err)
		}
	}
	if err := session.CompleteSegment(trackV0, 5); err != nil {
		t.Fatalf("replaying CompleteSegment: %v", err)
	}
	if got, want := through.calls(), 1; got != want {
		t.Errorf("write-through calls after a replay = %d, want %d", got, want)
	}
}

// TestAReplayUnderADifferentChunkSplitIsTheSameWrite: a retried writer need not
// cut the segment where the first attempt did. pkg/api/store.go accepts an
// identical rewrite, and identical means the bytes, not the chunk boundaries.
func TestAReplayUnderADifferentChunkSplitIsTheSameWrite(t *testing.T) {
	appendAll := func(t *testing.T, session api.SegmentWriteSession, chunks ...string) {
		t.Helper()
		for _, chunk := range chunks {
			if err := session.AppendChunk(trackV0, 5, []byte(chunk)); err != nil {
				t.Fatalf("AppendChunk(%q): %v", chunk, err)
			}
		}
	}

	t.Run("same bytes", func(t *testing.T) {
		through := &recordingTier{}
		store := NewMemory(Options{WriteThrough: through})
		session := openSession(t, store, 0)

		appendAll(t, session, "one", "two", "three")
		if err := session.CompleteSegment(trackV0, 5); err != nil {
			t.Fatalf("CompleteSegment: %v", err)
		}

		appendAll(t, session, "on", "etwot", "hree")
		if err := session.CompleteSegment(trackV0, 5); err != nil {
			t.Fatalf("replaying CompleteSegment: %v", err)
		}
		if got, want := string(readWhole(t, store, 5)), "onetwothree"; got != want {
			t.Errorf("stored %q, want %q", got, want)
		}
		if got, want := through.calls(), 1; got != want {
			t.Errorf("write-through calls = %d, want %d", got, want)
		}
	})

	t.Run("one byte changed", func(t *testing.T) {
		store := NewMemory(Options{})
		session := openSession(t, store, 0)

		appendAll(t, session, "one", "two", "three")
		if err := session.CompleteSegment(trackV0, 5); err != nil {
			t.Fatalf("CompleteSegment: %v", err)
		}

		appendAll(t, session, "on")
		if err := session.AppendChunk(trackV0, 5, []byte("etwoX")); !errors.Is(err, ErrConflict) {
			t.Errorf("AppendChunk over a changed byte = %v, want ErrConflict", err)
		}
	})
}

// TestCompletingIsIdempotent: the frozen contract promises that "a retry after a
// partial failure must not need a repair path", and a caller retrying a call it
// is not sure landed is the ordinary shape of that. Completing twice used to be
// judged as a replay that covered nothing, so the promise held only for a
// zero-length segment.
func TestCompletingIsIdempotent(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	if err := session.AppendChunk(trackV0, 7, []byte("whole-segment")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}
	if err := session.CompleteSegment(trackV0, 7); err != nil {
		t.Fatalf("CompleteSegment: %v", err)
	}
	if err := session.CompleteSegment(trackV0, 7); err != nil {
		t.Errorf("completing an already-complete segment returned %v, want nil", err)
	}
	if got, want := string(readWhole(t, store, 7)), "whole-segment"; got != want {
		t.Errorf("segment = %q, want %q", got, want)
	}
}

// TestAFailedWriteThroughIsRetriedByCompletingAgain: the tier below can be
// briefly away, and the only bytes that could rebuild the segment are the chunks
// the caller has already handed over and is free to have reused. So the handover
// has to be retryable through the call that failed.
//
// This is the bare retry; the sibling below is the same recovery reached by
// replaying the bytes first. Each was wrong in its own direction before, and the
// replay one was the worse of the two.
func TestAFailedWriteThroughIsRetriedByCompletingAgain(t *testing.T) {
	through := &recordingTier{refuse: 1}
	store := NewMemory(Options{WriteThrough: through})
	session := openSession(t, store, 0)

	if err := session.AppendChunk(trackV0, 11, []byte("segment-bytes")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}

	err := session.CompleteSegment(trackV0, 11)
	if !errors.Is(err, errTierUnavailable) {
		t.Fatalf("the first CompleteSegment returned %v, want the tier's own error", err)
	}
	if got, want := through.calls(), 0; got != want {
		t.Fatalf("the tier holds %d segment(s), want %d", got, want)
	}

	if retryErr := session.CompleteSegment(trackV0, 11); retryErr != nil {
		t.Fatalf("retrying CompleteSegment returned %v, want nil", retryErr)
	}
	if got, want := through.calls(), 1; got != want {
		t.Fatalf("after the retry the tier holds %d segment(s), want %d", got, want)
	}
	if got, want := string(through.last()), "segment-bytes"; got != want {
		t.Errorf("wrote through %q, want %q", got, want)
	}

	// And the handover stays a once-only event: having landed, it does not land
	// again however many times the segment is completed.
	if err := session.CompleteSegment(trackV0, 11); err != nil {
		t.Fatalf("completing again after the retry returned %v, want nil", err)
	}
	if got, want := through.calls(), 1; got != want {
		t.Errorf("the tier holds %d segment(s), want %d — the handover repeated", got, want)
	}
}

// TestAReplayAfterAFailedWriteThroughStillReachesTheTier is the other recovery a
// writer might take, and the one that failed silently: a writer that re-writes
// the identical bytes and completes used to be answered with nil while the tier
// below was never asked a second time. The caller had every reason to call the
// segment durable, and it was held only in a ring that would evict it — so the
// assertion that matters here is not the error, it is that the bytes arrived.
func TestAReplayAfterAFailedWriteThroughStillReachesTheTier(t *testing.T) {
	through := &recordingTier{refuse: 1}
	store := NewMemory(Options{WriteThrough: through})
	session := openSession(t, store, 0)

	write := func() error {
		if err := session.AppendChunk(trackV0, 17, []byte("replayed-")); err != nil {
			return err
		}
		if err := session.AppendChunk(trackV0, 17, []byte("segment")); err != nil {
			return err
		}
		return session.CompleteSegment(trackV0, 17)
	}

	if err := write(); !errors.Is(err, errTierUnavailable) {
		t.Fatalf("the first write returned %v, want the tier's own error", err)
	}
	if err := write(); err != nil {
		t.Fatalf("replaying the identical segment returned %v, want nil", err)
	}

	if got, want := through.calls(), 1; got != want {
		t.Fatalf("the tier holds %d segment(s), want %d — a replay reported success "+
			"without handing the bytes down", got, want)
	}
	if got, want := string(through.last()), "replayed-segment"; got != want {
		t.Errorf("wrote through %q, want %q", got, want)
	}
	if got, want := through.refused, 1; got != want {
		t.Errorf("the tier refused %d handover(s), want %d", got, want)
	}
}

// TestAShortReplayIsStillAConflict guards the narrow part of the rule above. A
// bare retry has nothing to cover, but bytes actually re-written after
// completion do: a writer that replays less than the segment holds disagrees with
// the tier about what the segment is, and completing on that disagreement would
// leave the shorter version accepted and the longer one served.
func TestAShortReplayIsStillAConflict(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	for _, chunk := range []string{"first-half-", "second-half"} {
		if err := session.AppendChunk(trackV0, 13, []byte(chunk)); err != nil {
			t.Fatalf("AppendChunk: %v", err)
		}
	}
	if err := session.CompleteSegment(trackV0, 13); err != nil {
		t.Fatalf("CompleteSegment: %v", err)
	}

	// A replay that stops after the first chunk.
	if err := session.AppendChunk(trackV0, 13, []byte("first-half-")); err != nil {
		t.Fatalf("replaying the first chunk: %v", err)
	}
	if err := session.CompleteSegment(trackV0, 13); !errors.Is(err, ErrConflict) {
		t.Errorf("completing a short replay returned %v, want %v", err, ErrConflict)
	}

	// A replay whose first chunk already diverges leaves the segment in the same
	// state: the re-write was attempted, so a completion may not be taken for a
	// retry that never wrote anything.
	if err := session.AppendChunk(trackV0, 13, []byte("different!!")); !errors.Is(err, ErrConflict) {
		t.Fatalf("a divergent replay chunk returned %v, want %v", err, ErrConflict)
	}
	if err := session.CompleteSegment(trackV0, 13); !errors.Is(err, ErrConflict) {
		t.Errorf("completing after a divergent replay returned %v, want %v", err, ErrConflict)
	}
}

// TestAStaleTermIsRefusedAtOpenAndAtEveryWrite is HA-3. Both halves matter: a
// session opened by a superseded leader must not start, and a leader that loses
// its lease mid-segment must be fenced at its next chunk rather than at its next
// session.
func TestAStaleTermIsRefusedAtOpenAndAtEveryWrite(t *testing.T) {
	store := NewMemory(Options{})

	first, err := store.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: 4})
	if err != nil {
		t.Fatalf("OpenWrite(term 4): %v", err)
	}
	if appendErr := first.AppendChunk(trackV0, 1, []byte("mine")); appendErr != nil {
		t.Fatalf("the term-4 writer was refused: %v", appendErr)
	}

	if _, openErr := store.OpenWrite(t.Context(), api.WriteScope{
		Channel: channelA, ConfigID: 1, Term: 3,
	}); !errors.Is(openErr, api.ErrStaleTerm) {
		t.Errorf("opening at term 3 behind term 4 returned %v, want %v", openErr, api.ErrStaleTerm)
	}

	// A successor takes over.
	second, err := store.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: 5})
	if err != nil {
		t.Fatalf("OpenWrite(term 5): %v", err)
	}
	t.Cleanup(func() { _ = second.Close() })

	writeErr := first.AppendChunk(trackV0, 2, []byte("still here"))
	if !errors.Is(writeErr, api.ErrStaleTerm) {
		t.Errorf("the demoted writer's next chunk returned %v, want %v", writeErr, api.ErrStaleTerm)
	}
	if closeErr := first.Close(); closeErr != nil {
		t.Errorf("closing a fenced session: %v", closeErr)
	}

	// Another channel's leadership is its own (HA-2).
	if _, otherErr := store.OpenWrite(t.Context(), api.WriteScope{
		Channel: "ch-b", ConfigID: 1, Term: 1,
	}); otherErr != nil {
		t.Errorf("channel ch-b at term 1 was fenced by channel ch-a's term: %v", otherErr)
	}
}

// TestStandaloneWritesAreUnfenced: the standalone profile passes term 0 and
// takes the same code path, which is what HA-1's "same binary" means at the call
// sites.
func TestStandaloneWritesAreUnfenced(t *testing.T) {
	store := NewMemory(Options{})
	first := openSession(t, store, 0)
	second := openSession(t, store, 0)

	if err := first.AppendChunk(trackV0, 1, []byte("a")); err != nil {
		t.Errorf("the first standalone writer was refused: %v", err)
	}
	if err := second.AppendChunk("a0", 1, []byte("b")); err != nil {
		t.Errorf("the second standalone writer was refused: %v", err)
	}
}

// TestClosingASessionReleasesWaitingReaders: a reader blocked at the live edge
// of a segment whose writer went away must fail rather than hang, or a stage
// panic becomes a stuck delivery request.
func TestClosingASessionReleasesWaitingReaders(t *testing.T) {
	store := NewMemory(Options{})
	session, err := store.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenWrite: %v", err)
	}
	if appendErr := session.AppendChunk(trackV0, 3, []byte("half")); appendErr != nil {
		t.Fatalf("AppendChunk: %v", appendErr)
	}

	reader, _, err := store.Read(refFor(trackV0, 1), 3)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	waiting := make(chan error, 1)
	go func() {
		_, readErr := reader.ReadAt(make([]byte, 8), 0)
		waiting <- readErr
	}()

	if closeErr := session.Close(); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if got := <-waiting; !errors.Is(got, ErrAbandoned) {
		t.Errorf("the waiting reader got %v, want %v", got, ErrAbandoned)
	}
	if writeErr := session.AppendChunk(trackV0, 4, []byte("after")); !errors.Is(writeErr, ErrSessionClosed) {
		t.Errorf("writing through a closed session returned %v, want %v", writeErr, ErrSessionClosed)
	}
}

func TestRemovingASegmentIsIdempotentAndReleasesReaders(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	if err := session.AppendChunk(trackV0, 9, []byte("evictable")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}
	if err := session.RemoveSegment(trackV0, 9); err != nil {
		t.Fatalf("RemoveSegment: %v", err)
	}
	if err := session.RemoveSegment(trackV0, 9); err != nil {
		t.Errorf("removing an already-evicted segment returned %v, want nil", err)
	}
	if _, _, err := store.Read(refFor(trackV0, 1), 9); !errors.Is(err, ErrNotFound) {
		t.Errorf("reading an evicted segment returned %v, want %v", err, ErrNotFound)
	}
}

// TestASessionOnlyHoldsTheSegmentsStillInFlight: the session tracks open
// segments so Close can release readers waiting on them, and a hot tier whose
// whole design is eviction cannot have a writer that pins every segment it has
// ever written — the bytes would stay reachable after the tier let them go, for
// as long as the channel runs.
func TestASessionOnlyHoldsTheSegmentsStillInFlight(t *testing.T) {
	store := NewMemory(Options{})
	writer := openSession(t, store, 0)

	for seg := int64(0); seg < 200; seg++ {
		if err := writer.AppendChunk(trackV0, seg, []byte("bytes")); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := writer.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
		if err := writer.RemoveSegment(trackV0, seg); err != nil {
			t.Fatalf("RemoveSegment(%d): %v", seg, err)
		}
	}

	held := writer.(*session)
	held.mu.Lock()
	after := len(held.open)
	held.mu.Unlock()
	if after != 0 {
		t.Errorf("the session holds %d completed-and-evicted segments, want 0", after)
	}

	// A segment that is genuinely still in flight is still held, which is what
	// makes Close able to release the readers waiting on it.
	if err := writer.AppendChunk(trackV0, 200, []byte("open")); err != nil {
		t.Fatalf("AppendChunk(200): %v", err)
	}
	held.mu.Lock()
	inFlight := len(held.open)
	held.mu.Unlock()
	if inFlight != 1 {
		t.Errorf("the session holds %d open segments, want 1", inFlight)
	}
}

func TestInitsAreVersionedAndIdempotent(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	if err := session.PutInit(trackV0, 1, []byte("init-v1")); err != nil {
		t.Fatalf("PutInit: %v", err)
	}
	if err := session.PutInit(trackV0, 1, []byte("init-v1")); err != nil {
		t.Errorf("re-putting identical init bytes returned %v, want nil", err)
	}
	if err := session.PutInit(trackV0, 1, []byte("init-changed")); !errors.Is(err, ErrConflict) {
		t.Errorf("changing an init under one version returned %v, want %v", err, ErrConflict)
	}
	if err := session.PutInit(trackV0, 2, []byte("init-changed")); err != nil {
		t.Errorf("a changed init under a new version returned %v, want nil", err)
	}

	stored, err := store.ReadInit(refFor(trackV0, 1), 2)
	if err != nil {
		t.Fatalf("ReadInit: %v", err)
	}
	if got, want := string(stored), "init-changed"; got != want {
		t.Errorf("init v2 = %q, want %q", got, want)
	}
}

// TestAConfigurationChangeIsANewNamespace: the same segment number under a new
// configID is a different key, which is what makes ADR-0004's no-overlap rule
// structural rather than a convention.
func TestAConfigurationChangeIsANewNamespace(t *testing.T) {
	store := NewMemory(Options{})

	firstConfig := openSession(t, store, 0)
	if err := firstConfig.AppendChunk(trackV0, 500, []byte("old-configuration")); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}
	if err := firstConfig.CompleteSegment(trackV0, 500); err != nil {
		t.Fatalf("CompleteSegment: %v", err)
	}

	secondConfig, err := store.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 2})
	if err != nil {
		t.Fatalf("OpenWrite: %v", err)
	}
	t.Cleanup(func() { _ = secondConfig.Close() })

	// The same number, and even a lower one, is fine: the namespace is new.
	if appendErr := secondConfig.AppendChunk(trackV0, 1, []byte("new-configuration")); appendErr != nil {
		t.Fatalf("the new configuration's first segment was refused: %v", appendErr)
	}
	if completeErr := secondConfig.CompleteSegment(trackV0, 1); completeErr != nil {
		t.Fatalf("CompleteSegment: %v", completeErr)
	}

	if got, want := string(readWhole(t, store, 500)), "old-configuration"; got != want {
		t.Errorf("configuration 1 segment 500 = %q, want %q", got, want)
	}
	reader, size, err := store.Read(refFor(trackV0, 2), 1)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	buffer := make([]byte, size)
	if _, readErr := reader.ReadAt(buffer, 0); readErr != nil && !errors.Is(readErr, io.EOF) {
		t.Fatalf("ReadAt: %v", readErr)
	}
	if got, want := string(buffer), "new-configuration"; got != want {
		t.Errorf("configuration 2 segment 1 = %q, want %q", got, want)
	}
}

func TestSegmentNumbersListWhatIsThere(t *testing.T) {
	store := NewMemory(Options{})
	session := openSession(t, store, 0)

	for _, seg := range []int64{10, 11, 12, 13} {
		if err := session.AppendChunk(trackV0, seg, []byte{byte('0' + seg - 10)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	if err := session.RemoveSegment(trackV0, 12); err != nil {
		t.Fatalf("RemoveSegment: %v", err)
	}

	held := store.SegmentNumbers(refFor(trackV0, 1))
	if want := []int64{10, 11, 13}; !slices.Equal(held, want) {
		t.Fatalf("SegmentNumbers = %v, want %v — 12 was evicted", held, want)
	}

	var content bytes.Buffer
	for _, number := range []int64{10, 11} {
		reader, size, err := store.Read(refFor(trackV0, 1), number)
		if err != nil {
			t.Fatalf("Read(%d): %v", number, err)
		}
		buffer := make([]byte, size)
		if _, readErr := reader.ReadAt(buffer, 0); readErr != nil && !errors.Is(readErr, io.EOF) {
			t.Fatalf("ReadAt(%d): %v", number, readErr)
		}
		content.Write(buffer)
	}
	if got, want := content.String(), "01"; got != want {
		t.Errorf("segment content = %q, want %q", got, want)
	}
}

func TestReadingWhatWasNeverWritten(t *testing.T) {
	store := NewMemory(Options{})

	if _, _, err := store.Read(refFor(trackV0, 1), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("Read returned %v, want %v", err, ErrNotFound)
	}
	if _, err := store.ReadInit(refFor(trackV0, 1), 1); !errors.Is(err, ErrNotFound) {
		t.Errorf("ReadInit returned %v, want %v", err, ErrNotFound)
	}

	if held := store.SegmentNumbers(refFor(trackV0, 1)); len(held) != 0 {
		t.Errorf("SegmentNumbers over an unwritten track = %v, want none", held)
	}
}

// recordingTier is the write-through double: it remembers what it was handed, so
// a test can assert on coalescing without a filesystem.
type recordingTier struct {
	mu      sync.Mutex
	written [][]byte
	// refuse is how many of the first handovers fail, standing in for a spill
	// directory that is full or an archive endpoint that is briefly away. Zero
	// never fails, so a tier that is only being observed needs no setup.
	refuse int
	// refused counts the handovers turned away, which is how a test tells a tier
	// that never saw the bytes from one that saw them and said no.
	refused int
}

// errTierUnavailable is a refused handover. A test matches on it to prove the
// tier's own error identity survives the store's wrapping.
var errTierUnavailable = errors.New("the tier below is unavailable")

func (r *recordingTier) Put(_ api.TrackRef, _ int64, data []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.refused < r.refuse {
		r.refused++
		return errTierUnavailable
	}
	r.written = append(r.written, bytes.Clone(data))
	return nil
}

func (r *recordingTier) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.written)
}

func (r *recordingTier) last() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.written) == 0 {
		return nil
	}
	return r.written[len(r.written)-1]
}

// TestTheBytesRefusalsAnswerToTheSeamsSentinel pins the distinction the packager
// depends on: a refusal about the bytes is api.ErrUnwritable and a refusal about
// the writer is api.ErrStaleTerm, and neither answers to the other.
//
// Without it a corrupt timestamp on a hostile input restarts the channel, because
// the only way to read a store refusal is "the stage is broken" (ING-12).
func TestTheBytesRefusalsAnswerToTheSeamsSentinel(t *testing.T) {
	t.Parallel()

	for _, refusal := range []error{ErrOutOfOrder, ErrConflict} {
		if !errors.Is(refusal, api.ErrUnwritable) {
			t.Errorf("%v is not api.ErrUnwritable, so the packager reads it as a stage failure", refusal)
		}
		if errors.Is(refusal, api.ErrStaleTerm) {
			t.Errorf("%v is api.ErrStaleTerm, which would make a wrong unit look like a demotion", refusal)
		}
	}

	if errors.Is(api.ErrStaleTerm, api.ErrUnwritable) {
		t.Error("a demotion is api.ErrUnwritable, so a fenced-out writer would keep running")
	}

	// The messages are the ones an operator reads out of the supervisor's reason,
	// so they are part of the contract rather than incidental.
	if got, want := ErrOutOfOrder.Error(),
		"store: segment numbers are strictly monotonic per configuration and track"; got != want {
		t.Errorf("ErrOutOfOrder reads %q, want %q", got, want)
	}
	if got, want := ErrConflict.Error(), "store: this key already holds different bytes"; got != want {
		t.Errorf("ErrConflict reads %q, want %q", got, want)
	}
}
