package store

import (
	"io/fs"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A spill node restarts over packs a previous run committed for config 1 on a
// 2 s grid, and the channel then runs on config 2 at 4 s. Partition numbers
// count from the grids' shared origin, so at one instant config 1's number is
// about twice config 2's: a kept pack's partition, or the floor its unlink
// raises, said nothing about config 2 and was read as if it did (dev-602, dev-618).

// keptThenRegrid seeds three committed partitions of config 1 ending at start,
// reclaims them, and drives the channel from start until a window and two
// minutes past the grid change. With resume, config 1 is resumed at start and
// swapped for config 2 at 4 s thirty seconds later (dev-602's sequence); without,
// the restart mints config 2 at once and config 1 is never recorded. After
// every write it asks config 2's retention floor whether it keeps the whole
// window, and it returns the tier and the bytes the kept packs held.
func keptThenRegrid(t *testing.T, resume bool) (spill *Spill, dir string, keptBytes int64) {
	t.Helper()
	const oldD, newD = 2 * time.Second, 4 * time.Second
	start := time.Date(2026, time.September, 30, 12, 0, 0, 0, time.UTC)
	epoch := time.Unix(0, 0).UTC()
	positionAt := func(at time.Time, d time.Duration) int64 { return int64(at.Sub(epoch) / d) }

	dir = t.TempDir()
	p0 := partitionOf(positionAt(start, oldD), testPartition)
	for p := p0 - 3; p < p0; p++ {
		keptBytes += seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), p, testPartition)
	}

	var live atomic.Int64
	live.Store(int64(oldD))
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: liveRetention(&live)})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	if _, err = spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	memory := NewMemory(Options{WriteThrough: spill, Retention: liveRetention(&live)})

	write := func(session api.SegmentWriteSession, seg int64) {
		t.Helper()
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	var old, fresh api.SegmentWriteSession
	swapped := start
	if resume {
		_ = memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(oldD)})
		old = openScope(t, memory, 1)
		swapped = start.Add(30 * time.Second)
	}
	oldHighest, newFirst, newHighest := int64(-1), int64(-1), int64(-1)
	end := swapped.Add(window + 2*time.Minute)
	for now := start; now.Before(end); now = now.Add(250 * time.Millisecond) {
		if now.Equal(swapped) {
			if old != nil {
				_ = old.Close()
				old = nil
			}
			live.Store(int64(newD))
			_ = memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 2, Grid: gridOf(newD)})
			fresh = openScope(t, memory, 2)
		}
		if old != nil {
			if seg := positionAt(now, oldD); seg > oldHighest {
				write(old, seg)
				oldHighest = seg
			}
		}
		if fresh == nil {
			continue
		}
		seg := positionAt(now, newD)
		if seg <= newHighest {
			continue
		}
		write(fresh, seg)
		newHighest = seg
		if newFirst < 0 {
			newFirst = seg
		}
		// Every position of config 2 the window covers is advertised, so the
		// floor a manifest trims config 2's span with may not rise above the
		// oldest of them.
		want := max(newFirst, positionAt(now.Add(-window), newD))
		if floor, floored := memory.RetainedFrom(channelA, 2)[trackV0]; floored && floor > want {
			t.Fatalf("at %s, config 2's retention floor is %d, above position %d the %s window still "+
				"covers: %s of the window is listed instead of all of it",
				now.Format(time.TimeOnly), floor, want, window, time.Duration(seg-floor+1)*newD)
		}
	}
	_ = fresh.Close()
	return spill, dir, keptBytes
}

// TestAKeptConfigurationsFloorIsNotReadOnTheNextOnesGrid is dev-602's sequence:
// config 1 resumes over its kept packs, a segmentDuration change mints config
// 2, and config 1's first unlink comes from the sweep config 2's rolls run. The
// floor that unlink raises is a config 1 partition number, and config 2's
// window collapsed to the RAM tail for the life of the process when it was read
// as one of config 2's.
func TestAKeptConfigurationsFloorIsNotReadOnTheNextOnesGrid(t *testing.T) {
	spill, dir, _ := keptThenRegrid(t, true)
	// An eviction that reaches a pack still committing leaves its unlink and
	// its credit to the commit, so the volume and the quota say what the
	// sweep left only once the commits have landed (dev-2284).
	spill.Settle()
	if packs := packsUnder(t, spill.trackDir(refFor(trackV0, 1))); len(packs) > 0 {
		t.Errorf("config 1 still has %d packs on the volume after its window passed: %v", len(packs), packs)
	}
	if total, live := spill.quotaTotal(), packBytes(t, filepath.Join(dir, string(channelA), "2")); total != live {
		t.Errorf("the quota counts %d bytes after config 1's window passed, and config 2's packs hold %d",
			total, live)
	}
}

// TestAnUnresumedConfigurationsKeptPacksLeaveTheQuota is dev-618: a restart that
// mints config 2 at a longer d never resumes config 1, so nothing sweeps config
// 1's namespace, and config 2's evictions name partitions about half the
// numbers of config 1's kept packs. They never reached them, and the kept bytes
// stayed counted against the quota for the life of the process.
func TestAnUnresumedConfigurationsKeptPacksLeaveTheQuota(t *testing.T) {
	spill, dir, keptBytes := keptThenRegrid(t, false)
	if packs := packsUnder(t, spill.trackDir(refFor(trackV0, 1))); len(packs) > 0 {
		t.Errorf("config 1's %d kept packs (%d bytes) are still on the volume and counted against the "+
			"quota after its window passed: %v", len(packs), keptBytes, packs)
	}
	if total, live := spill.quotaTotal(), packBytes(t, filepath.Join(dir, string(channelA), "2")); total != live {
		t.Errorf("the quota counts %d bytes after config 1's window passed, and config 2's packs hold %d; "+
			"config 1's kept packs held %d", total, live, keptBytes)
	}
}

// TestAnotherConfigurationsKeptPackLeavesWhenTheEvictionPassesItsInstant is the
// rule for a pack of a Configuration this run recorded a grid for and is not
// sweeping: config 1 is recorded on a 2 s grid and nothing of it runs, so its
// own stale sweep never reaches its kept pack, and config 2's evictions on a
// 4 s grid are what place it. A pack goes once the evicted partition ends at or
// after the end of the pack's own partition, compared as instants, not as
// partition numbers.
func TestAnotherConfigurationsKeptPackLeavesWhenTheEvictionPassesItsInstant(t *testing.T) {
	// Config 1's partition 100 is [1000 s, 1010 s) on the 10 s partitions of a
	// 2 s grid. Config 2's partition 49 is [980 s, 1000 s) and 50 is
	// [1000 s, 1020 s) on the 20 s partitions of a 4 s grid.
	const kept, before, after = 100, 49, 50

	dir := t.TempDir()
	size := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), kept, testPartition)
	path := filepath.Join(dir, string(channelA), "1", string(trackV0), "100"+packSuffix)
	spill := newSpillWith(t, dir, window, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	for id, d := range map[api.ConfigID]time.Duration{1: 2 * time.Second, 2: 4 * time.Second} {
		if err := spill.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: id, Grid: gridOf(d)}); err != nil {
			t.Fatalf("RecordConfiguration(%d): %v", id, err)
		}
	}

	if err := spill.EvictPartition(refFor(trackV0, 2), before); err != nil {
		t.Fatalf("EvictPartition(config 2, %d): %v", before, err)
	}
	if !exists(t, path) || spill.quotaTotal() != size {
		t.Fatalf("config 2's partition %d ends at 1000 s and config 1's kept partition %d at 1010 s, and the "+
			"pack is gone (on the volume: %t, quota %d of its %d bytes); a partition number of one grid "+
			"was read as an instant of the other", before, kept, exists(t, path), spill.quotaTotal(), size)
	}

	if err := spill.EvictPartition(refFor(trackV0, 2), after); err != nil {
		t.Fatalf("EvictPartition(config 2, %d): %v", after, err)
	}
	if exists(t, path) || spill.quotaTotal() != 0 {
		t.Errorf("config 2's partition %d ends at 1020 s, past the end of config 1's kept partition %d at "+
			"1010 s, and the pack is still on the volume (%t) with %d bytes counted", after, kept,
			exists(t, path), spill.quotaTotal())
	}
	if floor := spill.ContiguousFrom(refFor(trackV0, 1)); floor != kept+1 {
		t.Errorf("config 1's floor is partition %d after its kept partition %d left, want %d", floor, kept, kept+1)
	}
}

// packBytes is what the pack files under one directory hold, measured by
// walking it: the number the quota is a claim about, without the marker and the
// record.
func packBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, packSuffix) {
			return err
		}
		info, infoErr := entry.Info()
		if infoErr == nil {
			total += info.Size()
		}
		return infoErr
	})
	if err != nil {
		t.Fatalf("walking %s: %v", dir, err)
	}
	return total
}
