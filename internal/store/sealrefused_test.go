//go:build unix

package store

import (
	"maps"
	"slices"
	"testing"
	"time"
)

// TestASealPassesOverAPackTheQuotaRefused is the user's decision of 2026-12-10
// (#2685): a refused open pack does not fail the seal, so a full volume does
// not refuse a takeover. Its positions were booked unwritten at the refusal and
// are still handed over for the running node's last commit to mark.
func TestASealPassesOverAPackTheQuotaRefused(t *testing.T) {
	spill := newSpillWith(t, t.TempDir(), 40*time.Second, 1500, nil) // a quota a partition or so wide
	ring := memoryOver(spill, 40*time.Second)
	writeSegmentsFrom(t, openSession(t, ring, 0), 0, 4*testPartition+2)
	spill.Settle()

	key := keyOf(refFor(trackV0, 1))
	spill.mu.Lock()
	open := spill.open[key]
	refused := open != nil && open.refused
	booked := slices.Collect(maps.Keys(spill.unwritten[key]))
	spill.mu.Unlock()
	if !refused || len(booked) == 0 {
		t.Fatalf("open pack refused=%v with %d positions booked unwritten; the test proves nothing", refused, len(booked))
	}

	if err := spill.Seal(t.Context()); err != nil {
		t.Fatalf("Seal over a refused open pack: %v", err)
	}
	marked := map[int64]bool{}
	for _, run := range spill.Unwritten() {
		for seg := run.From; seg < run.To; seg++ {
			marked[seg] = true
		}
	}
	for _, seg := range booked {
		if !marked[seg] {
			t.Errorf("the refused pack's position %d is not handed over unwritten after the seal", seg)
		}
	}
}
