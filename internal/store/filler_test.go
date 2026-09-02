package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// This file is AD-6's write edge: what a marked position does and, more to the
// point, what it does not do. The tier arithmetic it runs on is spill_test.go's
// — testD, testPartition, spilling, packPathIn — because a second set of
// numbers for one set of boundaries is how two tiers start disagreeing about
// where a segment lives.

// writeSpan writes [from, to) the way writeSegments does, marking each position
// as filler or not before its first chunk — which is the ordering the mark
// depends on and therefore the ordering a test must actually exercise.
func writeSpan(t *testing.T, session *session, from, to int64, filler bool) {
	t.Helper()

	for seg := from; seg < to; seg++ {
		if filler {
			session.MarkFiller(trackV0, seg)
		}
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
}

// TestNoFilledPositionIsOnDiskAfterASpilledFillerSpan is the acceptance
// criterion read literally: run a filler span through a store that is spilling,
// and then look at the volume.
//
// It looks at the volume rather than at Spill.Get, and the difference matters.
// Get answers from the pack's index, so a tier that wrote the bytes and left
// them out of the index would pass a Get assertion while the archive held every
// frame of slate it was supposed to refuse. The assertion here is over the pack
// files themselves: the payload of a filled position appears nowhere under
// segdir, whatever any index says about it.
func TestNoFilledPositionIsOnDiskAfterASpilledFillerSpan(t *testing.T) {
	// Four partitions of depth, so nothing is unlinked and every pack the run
	// wrote is still on the volume when the assertion runs.
	memStore, _, dir := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0).(*session)

	// Live across partition 0, filler across partition 1, live again across 2
	// and 3 — so the span is bounded on both sides and the pack that holds it
	// rolls, which is the only way a pack is ever committed.
	writeSpan(t, session, 0, testPartition, false)
	writeSpan(t, session, testPartition, 2*testPartition, true)
	writeSpan(t, session, 2*testPartition, 4*testPartition, false)

	onDisk := readVolume(t, dir)
	for seg := int64(testPartition); seg < 2*testPartition; seg++ {
		if bytes.Contains(onDisk, bytesFor(seg)) {
			t.Errorf("filled position %d's bytes are on the volume; the archive holds real content only (AD-6)", seg)
		}
	}
	// The other half of the same assertion, and the reason it is here: a
	// refusal that refused everything would pass the loop above and be the
	// wrong fix.
	for seg := int64(0); seg < testPartition; seg++ {
		if !bytes.Contains(onDisk, bytesFor(seg)) {
			t.Errorf("live position %d's bytes are not on the volume; only filler is refused", seg)
		}
	}
	for seg := int64(2 * testPartition); seg < 3*testPartition; seg++ {
		if !bytes.Contains(onDisk, bytesFor(seg)) {
			t.Errorf("live position %d after the span is not on the volume; the refusal outlived the span", seg)
		}
	}
}

// readVolume concatenates every byte under segdir, which is what "no filler
// segment exists on disk" means when it is not paraphrased.
func readVolume(t *testing.T, dir string) []byte {
	t.Helper()

	var all []byte
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, readErr := os.ReadFile(path) //nolint:gosec // the path came from walking a t.TempDir
		if readErr != nil {
			return readErr
		}
		all = append(all, data...)
		return nil
	})
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	return all
}

// TestTheLiveTierStillHoldsAFilledPosition is the other half of AD-6, and the
// half a refusal placed one call earlier would have broken: the live window has
// to serve slate, because materialising it on the grid is the whole reason the
// span is not a hole.
func TestTheLiveTierStillHoldsAFilledPosition(t *testing.T) {
	memStore, _, _ := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0).(*session)

	writeSpan(t, session, 0, 2*testPartition, true)

	// Partitions 0 and 1 are the hot tail at this point, so every position is
	// in RAM and every one of them is a position a client can fetch.
	for seg := int64(0); seg < 2*testPartition; seg++ {
		if got := readWhole(t, memStore, seg); !bytes.Equal(got, bytesFor(seg)) {
			t.Errorf("filled position %d read back %q, want %q — the live tier must serve slate", seg, got, bytesFor(seg))
		}
	}
}

// TestAFilledPositionLeavesTheRingWithItsPartition is ARC-2's invariant under
// the one change most likely to break it: filler's absence from the durable
// tier must not become a per-segment delete.
//
// The observable is the janitor's own report. PartitionEvicted names one
// partition and the segment count it actually held, so a filled position that
// had been dropped early — refused at the append, deleted on completion,
// removed when the pack rolled without it — would show up here as a partition
// that evicted fewer segments than it was written. It evicts all of them,
// because nothing between the write and the roll ever singles one out.
func TestAFilledPositionLeavesTheRingWithItsPartition(t *testing.T) {
	reporter := newRecordingReporter()
	// Two partitions of depth: resident = 2 and the ring keeps the hot tail of
	// 2, so partitions roll out one at a time as the writes walk forward.
	memStore, _, _ := spilling(t, 20*time.Second, 0, reporter)
	session := openSession(t, memStore, 0).(*session)

	writeSpan(t, session, 0, testPartition, true)
	writeSpan(t, session, testPartition, 4*testPartition, false)

	reporter.mu.Lock()
	evicted := append([]int64(nil), reporter.evicted...)
	reporter.mu.Unlock()

	if len(evicted) == 0 {
		t.Fatal("nothing was evicted; the window is two partitions and four were written")
	}
	if evicted[0] != 0 {
		t.Fatalf("the first partition evicted was %d, want 0 — the filled span's own partition", evicted[0])
	}

	// Every eviction reported the whole partition, the filled one included.
	// This is read off the reporter rather than off trackState because the
	// count is what would move if a per-segment path existed.
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if got := len(reporter.evictedSegments); got != len(evicted) {
		t.Fatalf("%d evictions reported %d segment counts", len(evicted), got)
	}
	if reporter.evictedSegments[0] != testPartition {
		t.Errorf("evicting the filled partition dropped %d segments, want %d — a filled position "+
			"left the ring somewhere other than with its partition (ARC-2)",
			reporter.evictedSegments[0], testPartition)
	}
}

// TestAMarkForAPositionThatNeverOpensIsDropped is the bound on the pending set.
// A fill the packager never turned into an append — a reconfiguration mid-span,
// or the ingest winning the position back before its bytes were flushed —
// leaves a mark behind, and numbering is monotonic per track, so the next
// position that does open is proof the earlier one never will.
func TestAMarkForAPositionThatNeverOpensIsDropped(t *testing.T) {
	memStore := NewMemory(Options{})
	session := openSession(t, memStore, 0).(*session)

	session.MarkFiller(trackV0, 7)
	session.MarkFiller(trackV0, 8)
	writeSpan(t, session, 9, 10, true)

	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.filler) != 0 {
		t.Errorf("%d marks are still pending after position 9 opened, want none — "+
			"7 and 8 can never open again", len(session.filler))
	}
}

// TestAMarkedPositionIsNotHandedDownOnARetriedCompletion is the idempotence
// clause the frozen contract states, read against the refusal: completing a
// segment twice must not hand it down the second time either.
//
// It is worth its own test because the obvious implementation — clearing the
// mark as the segment completes — passes every other test in this file and
// fails this one, handing the tier below a whole filler span the moment
// anything retries.
func TestAMarkedPositionIsNotHandedDownOnARetriedCompletion(t *testing.T) {
	memStore, spill, dir := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0).(*session)

	session.MarkFiller(trackV0, 0)
	if err := session.AppendChunk(trackV0, 0, bytesFor(0)); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}
	for attempt := range 3 {
		if err := session.CompleteSegment(trackV0, 0); err != nil {
			t.Fatalf("CompleteSegment attempt %d: %v", attempt, err)
		}
	}
	// Roll the pack so that anything the tier took is committed and readable.
	writeSpan(t, session, 1, 2*testPartition, false)

	if _, err := spill.Get(refFor(trackV0, 1), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the durable tier answers for filled position 0 with %v, want %v", err, ErrNotFound)
	}
	if bytes.Contains(readVolume(t, dir), bytesFor(0)) {
		t.Error("a retried completion put a filled position on the volume")
	}
}
