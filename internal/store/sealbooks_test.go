//go:build unix

package store

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is dev-2514's shape 2, a concern of reclaim.go and takeover.go: a
// taker's sweep after the seal keeps each track's committed positions, so
// Memory.Yield and Spill.Release answer from them rather than reading every
// pack's index again. Each guard that keeps those positions equal to the
// volume's has a test here: a track the sweep did not read whole reads the
// volume, the positions are in numeric order whatever the names' order, only a
// held tier's sweep keeps them, and Release drops them.

// sealedVolume is a running node that committed 0..last of each track and
// sealed, beside a held taker on the same volume, in a marked segdir.
func sealedVolume(t *testing.T, tracks []api.TrackID, last int64) (taker *Spill, dir string) {
	t.Helper()
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, segDirMarker), []byte(segDirMarkerText), spillFileMode); err != nil {
		t.Fatal(err)
	}
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	taker = newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	taker.Hold()
	for _, track := range tracks {
		for seg := int64(0); seg <= last; seg++ {
			if err := running.Put(refFor(track, 1), seg, bytesFor(seg)); err != nil {
				t.Fatalf("Put(%s, %d): %v", track, seg, err)
			}
		}
	}
	if err := running.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return taker, dir
}

// countIndexReads counts, from here to the test's end, each pack's index
// reads by track/name.
func countIndexReads(t *testing.T) map[string]int {
	t.Helper()
	reads := map[string]int{}
	indexRead = func(path string) {
		reads[filepath.Join(filepath.Base(filepath.Dir(path)), filepath.Base(path))]++
	}
	t.Cleanup(func() { indexRead = func(string) {} })
	return reads
}

func sweepAsTaker(t *testing.T, taker *Spill) {
	t.Helper()
	if _, err := taker.ReclaimPreviousRunsKeeping([]api.ChannelID{channelA}, nil); err != nil {
		t.Fatalf("the taker's sweep: %v", err)
	}
}

func release(t *testing.T, taker *Spill) {
	t.Helper()
	if err := taker.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	if _, err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, _, err := taker.commitOpenPacks(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// TestATakerReadsEachPacksIndexOnceAfterTheSeal: after the running node's seal
// the taker's sweep reads each pack's index, and Yield and Release answer from
// what it read instead of reading every index again, so the time from the seal
// to the answer grows with the volume once rather than three times. The
// answers are the volume's: Yield gives up the position the taker cut unlike
// it, and Release writes only the one past its top.
func TestATakerReadsEachPacksIndexOnceAfterTheSeal(t *testing.T) {
	tracks := []api.TrackID{trackV0, "v1"}
	taker, _ := sealedVolume(t, tracks, 2*testPartition-1)
	ring := memoryOver(taker, 40*time.Second)
	session := openSession(t, ring, 0)
	for _, track := range tracks {
		if err := session.AppendChunk(track, 3, append(bytesFor(3), 0xEE)); err != nil {
			t.Fatalf("AppendChunk: %v", err)
		}
		if err := session.CompleteSegment(track, 3); err != nil {
			t.Fatalf("CompleteSegment: %v", err)
		}
		if err := taker.Put(refFor(track, 1), 2*testPartition, bytesFor(2*testPartition)); err != nil {
			t.Fatalf("the taker's held Put: %v", err)
		}
	}

	reads := countIndexReads(t)
	sweepAsTaker(t, taker)
	yielded, err := ring.Yield()
	if err != nil {
		t.Fatalf("Yield: %v", err)
	}
	release(t, taker)

	want := map[string]int{"v0/0.pack": 1, "v0/1.pack": 1, "v1/0.pack": 1, "v1/1.pack": 1}
	if !maps.Equal(reads, want) {
		t.Errorf("after the seal the taker read the indexes %v, want each pack's once: %v", reads, want)
	}
	wantDropped := map[api.TrackRef][]int64{refFor(trackV0, 1): {3}, refFor("v1", 1): {3}}
	if got := dropped(yielded); !maps.EqualFunc(got, wantDropped, slices.Equal) {
		t.Errorf("Yield gave up %v, want %v", got, wantDropped)
	}
	for _, track := range tracks {
		got, err := taker.CommittedPositions(refFor(track, 1))
		if err != nil || !slices.Equal(got, seq(0, 2*testPartition+1)) {
			t.Errorf("track %s holds %v (%v) after Release, want 0..%d once", track, got, err, 2*testPartition)
		}
	}
}

// TestATrackTheSweepDidNotReadWholeIsAnsweredFromTheVolume: a pack another
// process holds locked is one the sweep leaves unread (rule (a)), so what it
// read of that track is not all the track holds. Yield and Release read that
// track's indexes again, and the other track's not.
func TestATrackTheSweepDidNotReadWholeIsAnsweredFromTheVolume(t *testing.T) {
	tracks := []api.TrackID{trackV0, "v1"}
	taker, dir := sealedVolume(t, tracks, 2*testPartition-1)
	writing := newSpillWith(t, dir, 40*time.Second, 0, nil) // holds v1/2.pack open, locked
	if err := writing.Put(refFor("v1", 1), 2*testPartition, bytesFor(2*testPartition)); err != nil {
		t.Fatal(err)
	}
	ring := memoryOver(taker, 40*time.Second)
	session := openSession(t, ring, 0)
	for _, track := range tracks {
		if err := session.AppendChunk(track, 3, bytesFor(3)); err != nil {
			t.Fatalf("AppendChunk: %v", err)
		}
		if err := session.CompleteSegment(track, 3); err != nil {
			t.Fatalf("CompleteSegment: %v", err)
		}
		if err := taker.Put(refFor(track, 1), 3*testPartition, bytesFor(3*testPartition)); err != nil {
			t.Fatalf("the taker's held Put: %v", err)
		}
	}

	// writing holds v1/2.pack's lock only while it is reachable: a collection
	// closes the pack's descriptor and with it the flock, and the sweep rightly
	// reads a pack nobody holds (dev-2659, as dev-2329). One is forced here so that the
	// KeepAlive below, and not the scheduler, decides it.
	runtime.GC()
	reads := countIndexReads(t)
	sweepAsTaker(t, taker)
	if _, err := ring.Yield(); err != nil {
		t.Fatalf("Yield: %v", err)
	}
	if err := taker.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	if _, err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	want := map[string]int{"v0/0.pack": 1, "v0/1.pack": 1, "v1/0.pack": 3, "v1/1.pack": 3, "v1/2.pack": 2}
	if !maps.Equal(reads, want) {
		t.Errorf("after the seal the taker read the indexes %v, want %v: the track with a pack the sweep "+
			"left unread from the volume, the other once", reads, want)
	}
	runtime.KeepAlive(writing)
}

// TestReleaseWritesPastTheTopOfATrackOfElevenPartitions: a pack's name orders
// 10.pack before 2.pack, so a track of eleven partitions or more lists its
// newest positions mid-way. Release's top is still the newest committed: a held
// position below it is not written again, and the one above it is.
func TestReleaseWritesPastTheTopOfATrackOfElevenPartitions(t *testing.T) {
	last := int64(11*testPartition + 2)
	taker, _ := sealedVolume(t, []api.TrackID{trackV0}, last)
	put(t, taker, last-1, last+2) // held: two the volume has, one past it
	sweepAsTaker(t, taker)
	release(t, taker)

	if got := committed(t, taker); !slices.Equal(got, seq(0, last+2)) {
		t.Errorf("the volume holds %v after Release, want each of 0..%d once", got, last+1)
	}
}

// TestOnlyAHeldSweepKeepsPositionsAndReleaseDropsThem: a plain start's sweep
// keeps none, since its tier writes from the start; a taker's go at its
// Release, so a later seal and Release of the same process, once it is the
// running node, reads the volume.
func TestOnlyAHeldSweepKeepsPositionsAndReleaseDropsThem(t *testing.T) {
	taker, dir := sealedVolume(t, []api.TrackID{trackV0}, testPartition-1)
	plain := newSpillWith(t, dir, 40*time.Second, 0, nil)
	if _, err := plain.ReclaimPreviousRunsKeeping([]api.ChannelID{channelA}, nil); err != nil {
		t.Fatal(err)
	}
	if plain.swept != nil {
		t.Errorf("a plain start's sweep kept positions %v, want none", plain.swept)
	}
	sweepAsTaker(t, taker)
	if len(taker.swept) == 0 {
		t.Fatal("the taker's sweep kept no positions")
	}
	release(t, taker)
	if taker.swept != nil {
		t.Errorf("the taker still answers from its sweep after Release: %v", taker.swept)
	}
}
