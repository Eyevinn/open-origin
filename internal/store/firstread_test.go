package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the two first-read rows of docs/contracts/assumptions.md
// (dev-1710), as the store holds them.
//
// FR1: an hls-pull channel anchored on hls-program-date-time with no
// segmentDuration has no d until its first playlist read, so its live Retention
// carries a window and a d of 0, and 0 reads as unbounded until a grid is
// recorded. FR2: that is safe because a Configuration's grid is recorded before
// its first segment is written (internal/channel holds the order:
// TestAConfigurationsGridIsRecordedBeforeItsFirstSegmentIsWritten); here are
// the two things a namespace with no recorded grid would cost, and the record
// that has to land even when the volume refuses it.

// awaitingFirstRead is that channel's live Retention before the read.
var awaitingFirstRead = fixedRetention(Retention{Window: window})

// TestADOfZeroIsUnboundedUntilTheGridIsRecorded is FR1 at every Retention
// reader a write reaches: the ring sweep (segmentForWrite), the spill tier's
// gridFor and RetainedFrom take 0 as "nothing leaves" while no grid is recorded,
// and take the recorded grid's d once one is, on the same namespace.
func TestADOfZeroIsUnboundedUntilTheGridIsRecorded(t *testing.T) {
	spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: awaitingFirstRead})
	if err != nil {
		t.Fatal(err)
	}
	memory := NewMemory(Options{WriteThrough: spill, Retention: awaitingFirstRead})
	session := openScope(t, memory, 1)
	ref := refFor(trackV0, 1)
	span := int64(3 * window / testD)

	writeSegmentsFrom(t, session, 0, span)
	if held := memory.SegmentNumbers(ref); int64(len(held)) != span {
		t.Errorf("with d unknown the ring holds %d of the %d segments written over three windows; "+
			"a d of 0 must evict nothing", len(held), span)
	}
	if packs := packsUnder(t, spill.trackDir(ref)); len(packs) > 0 {
		t.Errorf("with d unknown the spill tier cut %d packs: %v; a d of 0 must spill nothing", len(packs), packs)
	}
	if floor := memory.RetainedFrom(channelA, 1); floor != nil {
		t.Errorf("with d unknown RetainedFrom claims %v; a d of 0 has lost nothing", floor)
	}

	if err := memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)}); err != nil {
		t.Fatal(err)
	}
	writeSegmentsFrom(t, session, span, 2*span)
	if held := memory.SegmentNumbers(ref); len(held) == 0 || held[0] < span {
		first := int64(-1)
		if len(held) > 0 {
			first = held[0]
		}
		t.Errorf("after the grid was recorded the ring still holds from segment %d, three windows behind its "+
			"edge %d; the recorded d must sweep it", first, 2*span-1)
	}
	if len(packsUnder(t, spill.trackDir(ref))) == 0 {
		t.Error("after the grid was recorded the spill tier cut no pack; the recorded d must spill")
	}
	if _, floored := memory.RetainedFrom(channelA, 1)[trackV0]; !floored {
		t.Error("after the grid was recorded and the window passed, RetainedFrom claims no floor")
	}
}

// TestKeptPacksOfAChannelAwaitingItsFirstReadLeaveOneWindowAfterStartup is the
// one FR1 path that needs no d: the startup sweep keeps such a channel's packs
// (dev-1660), and if no read comes they leave one window after the first sweep
// found the channel idle (dropIdleKept, dev-661).
func TestKeptPacksOfAChannelAwaitingItsFirstReadLeaveOneWindowAfterStartup(t *testing.T) {
	dir := t.TempDir()
	for p := int64(0); p < 3; p++ {
		seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), p, testPartition)
	}
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: awaitingFirstRead})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatal(err)
	}
	kept := spill.quotaTotal()
	if kept == 0 || onTheVolume(t, dir) != kept {
		t.Fatalf("the startup sweep kept %d bytes of the %d on the volume; it must keep them all (dev-1660)",
			kept, onTheVolume(t, dir))
	}
	memory := NewMemory(Options{WriteThrough: spill, Retention: awaitingFirstRead})

	start := time.Date(2026, time.November, 13, 12, 0, 0, 0, time.UTC)
	memory.SweepRemoved(start)
	memory.SweepRemoved(start.Add(window - time.Nanosecond))
	if total := spill.quotaTotal(); total != kept {
		t.Fatalf("inside the first window the quota counts %d, want the kept %d", total, kept)
	}
	memory.SweepRemoved(start.Add(window))
	if total, volume := spill.quotaTotal(), onTheVolume(t, dir); total != 0 || volume != 0 {
		t.Errorf("one window after startup with no read the quota counts %d and the volume holds %d, want 0 and 0",
			total, volume)
	}
}

// TestARemovedChannelsNamespaceIsReleasedOnlyThroughItsRecordedGrid is FR2's
// first cost: SweepRemoved places a removed channel's namespace on its own
// recorded grid, so one written with no record is skipped for good, even with a
// d the live snapshot knew.
func TestARemovedChannelsNamespaceIsReleasedOnlyThroughItsRecordedGrid(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		name := "recorded"
		if !recorded {
			name = "never recorded"
		}
		t.Run(name, func(t *testing.T) {
			memory := NewMemory(Options{Retention: fixedRetention(Retention{Window: window, SegmentDuration: testD})})
			if recorded {
				if err := memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)}); err != nil {
					t.Fatal(err)
				}
			}
			start := time.Date(2026, time.November, 13, 12, 0, 0, 0, time.UTC)
			first := int64(start.Sub(time.Unix(0, 0)) / testD)
			writeSegmentsFrom(t, openScope(t, memory, 1), first, first+10)
			memory.Forget(channelA)

			memory.SweepRemoved(start.Add(10 * window))
			if held := holdsNamespace(memory, channelA); held == recorded {
				t.Errorf("ten windows after a removed channel stopped, its namespace is held: %t; want %t "+
					"for a namespace whose grid was %s", held, !recorded, name)
			}
		})
	}
}

// TestAKeptPackOfAConfigurationWithNoRecordedGridLeavesAtTheFirstEviction is
// FR2's second cost: a previous run's kept pack is placed on its own
// Configuration's recorded grid, and with none recorded it has no instant to
// compare, so the live Configuration's first eviction unlinks it at once, even
// one whose instant is far ahead of the evicted partition.
func TestAKeptPackOfAConfigurationWithNoRecordedGridLeavesAtTheFirstEviction(t *testing.T) {
	for _, recorded := range []bool{true, false} {
		name := "recorded"
		if !recorded {
			name = "never recorded"
		}
		t.Run(name, func(t *testing.T) {
			const kept = 100 // config 1's [1000 s, 1010 s) on a 2 s grid
			dir := t.TempDir()
			seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), kept, testPartition)
			path := filepath.Join(dir, string(channelA), "1", string(trackV0), "100"+packSuffix)
			spill := newSpillWith(t, dir, window, 0, nil)
			if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
				t.Fatal(err)
			}
			if recorded {
				if err := spill.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)}); err != nil {
					t.Fatal(err)
				}
			}
			if err := spill.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 2, Grid: gridOf(4 * time.Second)}); err != nil {
				t.Fatal(err)
			}

			// Config 2's partition 0 ends at 20 s, long before config 1's kept one.
			if err := spill.EvictPartition(refFor(trackV0, 2), 0); err != nil {
				t.Fatal(err)
			}
			if gone := !exists(t, path); gone == recorded {
				t.Errorf("config 2's partition 0 was evicted and config 1's kept partition %d is gone: %t; "+
					"want %t for a Configuration whose grid was %s", kept, gone, !recorded, name)
			}
		})
	}
}

// TestTheGridIsRecordedWhenTheVolumeRefusesTheRecord is FR2's last clause: the
// record reaches the in-memory grid of both tiers first and the volume second,
// so a volume that cannot take it costs the next restart its resumption and
// never this run's d.
func TestTheGridIsRecordedWhenTheVolumeRefusesTheRecord(t *testing.T) {
	dir := t.TempDir()
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: awaitingFirstRead})
	if err != nil {
		t.Fatal(err)
	}
	// A file where the channel's directory goes: the record cannot be written.
	if err := os.WriteFile(filepath.Join(dir, string(channelA)), nil, spillFileMode); err != nil {
		t.Fatal(err)
	}
	memory := NewMemory(Options{WriteThrough: spill, Retention: awaitingFirstRead})
	if err := memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)}); err == nil {
		t.Fatal("the record was written over a file in the channel directory's place; the fixture refuses nothing")
	}

	if _, known := memory.grids.lookup(channelA, 1); !known {
		t.Error("the ring has no grid after the volume refused the record; the ring must not wait on the volume")
	}
	if _, spilling := spill.gridFor(refFor(trackV0, 1)); !spilling {
		t.Error("the spill tier has no grid after the volume refused the record; it must not wait on the volume")
	}
}
