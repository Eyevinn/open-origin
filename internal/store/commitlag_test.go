package store

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"
)

// A concern file: a pack commit that lags: what it refuses, and the held-by-commit
// gauge that names it.

// TestACommitThatLagsPastTheHotTailAndFailsListedNothingItThenRefuses is dev-2307.
// Partition 0's pack rolls and its commit stalls in its sync while the writer
// goes on into partition 2, past the ring's two-partition hot tail (Decision
// 11). The floor a manifest renders in that interval is the one asserted: then
// the commit fails, and every position that floor listed must still be served
// (OUT-8). The ring keeps a partition whose pack is still committing until the
// commit settles, as it keeps a refused one until its roll (spill.go's
// commitLocked), so the failure raises the disk floor while the ring still
// covers the partition, and the floor passes it only when the ring lets it go.
func TestACommitThatLagsPastTheHotTailAndFailsListedNothingItThenRefuses(t *testing.T) {
	// window = 100s: resident is 11 partitions, so nothing is unlinked and the
	// only things that move the floor are the ring and the failed commit.
	memStore, spill, _ := spilling(t, 100*time.Second, 0, nil)
	t.Cleanup(spill.Settle)
	path := spill.packPath(refFor(trackV0, 1), 0)
	in, out := make(chan struct{}), make(chan struct{})
	spill.syncPack = func(file *os.File, data []byte) error {
		if file.Name() == path {
			close(in)
			<-out
			return errors.New("EIO after a stall longer than a partition")
		}
		return writeAndSync(file, data)
	}
	t.Cleanup(func() {
		select {
		case <-out:
		default:
			close(out)
		}
	})

	// Written by hand: writeSegments lets each commit land before the next
	// segment opens, and this one must not.
	session := openSession(t, memStore, 0)
	for seg := int64(0); seg < 3*testPartition; seg++ {
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	<-in

	listed, claimed := retainedFrom(t, memStore)
	if !claimed {
		t.Fatal("a swept namespace claims no retention floor")
	}
	close(out)
	spill.Settle()

	for seg := listed; seg < 3*testPartition; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); err != nil {
			t.Errorf("segment %d was listed (floor %d while its pack was committing) and, once the commit "+
				"failed, reads %v: a manifest promised a position the node refuses", seg, listed, err)
		}
	}

	// The next roll lets the partition go, and the floor rises past it rather
	// than listing the hole.
	writeSegmentsFrom(t, session, 3*testPartition, 4*testPartition)
	floor, _ := retainedFrom(t, memStore)
	if floor < testPartition {
		t.Errorf("after the ring let the failed partition go, the floor is %d, still below %d: it lists "+
			"positions the volume never held", floor, testPartition)
	}
	assertServesFrom(t, memStore, floor, 4*testPartition)
}

// TestAStalledCommitIsNamedByTheHeldByCommitGauge is dev-2322. Partition 0's pack
// rolls and its commit stalls in its sync while the writer goes on two
// partitions past the hot tail. Each sweep reports how many partitions the ring
// keeps past its hot tail for that commit: none before the stall, one more for
// each roll it outlasts, and none again at the first roll after it settles.
func TestAStalledCommitIsNamedByTheHeldByCommitGauge(t *testing.T) {
	reporter := newRecordingReporter()
	memStore, spill, _ := spilling(t, 100*time.Second, 0, reporter)
	t.Cleanup(spill.Settle)
	entered, release := holdSync(t, spill, spill.packPath(refFor(trackV0, 1), 0))
	held := func() []int {
		reporter.mu.Lock()
		defer reporter.mu.Unlock()
		return slices.Clone(reporter.heldByCommit)
	}

	// Written by hand: writeSegments lets each commit land before the next
	// segment opens, and this one must not.
	session := openSession(t, memStore, 0)
	for seg := int64(0); seg < 4*testPartition; seg++ {
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	<-entered
	if got, want := held(), []int{0, 1, 2}; !slices.Equal(got, want) {
		t.Fatalf("held by commit at the rolls into partitions 1 to 3 = %v; want %v: a stalled commit "+
			"keeps partitions past the hot tail and the gauge does not say so", got, want)
	}

	release()
	spill.Settle()
	writeSegmentsFrom(t, session, 4*testPartition, 5*testPartition)
	if got := held(); got[len(got)-1] != 0 {
		t.Errorf("held by commit at the first roll after the commit settled = %d; want 0 (all: %v)",
			got[len(got)-1], got)
	}
}
