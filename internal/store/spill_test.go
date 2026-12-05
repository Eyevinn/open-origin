package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the runtime half of the spill tier: pack write/read round
// trips, the ring-to-durable handover once a spill tier is attached,
// partition eviction at the window boundary, footer-less truncated packs
// discarded on read, quota refusal that still keeps the channel packaging,
// and deep reads that skip the live edge. internal/config's spill_test.go
// (same basename) is the control-plane half, proving the quota scalar a
// document declares is the one this file's arithmetic actually enforces.

// The d these tests are written against: K = 5, so a partition is 10s wide and
// holds positions [5n, 5n+5). Every window below is expressed in partitions
// via this, because a window in seconds that had to be divided in the reader's
// head is a test whose arithmetic nobody checks.
const testD = 2 * time.Second

const testPartition = 5 // partitionSize(testD)

// recordingReporter is the store's Reporter, hand-written (no mocking
// framework) and recording only what an assertion reads. The eight methods are
// the janitor's three, the spill tier's four and the release; a test that cares
// about one of them still has to satisfy all eight, which is the compile-time
// drift check Decision 6 buys.
type recordingReporter struct {
	mu sync.Mutex

	evicted []int64
	// evictedSegments is how many segments each of those evictions actually
	// dropped, recorded beside the partition it came with. It is what a
	// per-segment delete path would show up in: a partition that evicts fewer
	// segments than were written into it lost some of them somewhere else
	// (filler_test.go, ARC-2).
	evictedSegments []int
	resident        []int
	heldByCommit    []int
	depth           []time.Duration
	spillResident   map[api.TrackID]int64
	written         []int64
	refused         []int64
	readFailures    int
	released        []api.TrackRef
}

func newRecordingReporter() *recordingReporter {
	return &recordingReporter{spillResident: map[api.TrackID]int64{}}
}

func (r *recordingReporter) PartitionEvicted(_ api.TrackRef, partition int64, segments int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evicted = append(r.evicted, partition)
	r.evictedSegments = append(r.evictedSegments, segments)
}

func (r *recordingReporter) Resident(_ api.TrackRef, segments int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.resident = append(r.resident, segments)
}

func (r *recordingReporter) HeldByCommit(_ api.TrackRef, partitions int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heldByCommit = append(r.heldByCommit, partitions)
}

func (r *recordingReporter) TimeShiftDepth(_ api.ChannelID, depth time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.depth = append(r.depth, depth)
}

func (r *recordingReporter) SpillResident(ref api.TrackRef, bytes int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.spillResident[ref.Track] = bytes
}

func (r *recordingReporter) PackWritten(_ api.TrackRef, partition int64, _ int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.written = append(r.written, partition)
}

func (r *recordingReporter) PackRefused(_ api.TrackRef, partition int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused = append(r.refused, partition)
}

func (r *recordingReporter) SpillReadFailed(api.TrackRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.readFailures++
}

func (r *recordingReporter) Released(ref api.TrackRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.released = append(r.released, ref)
}

func (r *recordingReporter) packsWritten() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.written...)
}

func (r *recordingReporter) packsRefused() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.refused...)
}

func (r *recordingReporter) residentBytes(track api.TrackID) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.spillResident[track]
}

// spilling builds a hot tier over a fresh spill directory, wired the way a
// composition root wires it: the *Spill goes into WriteThrough and the Durable
// half comes with it (Decision 12), so a test cannot accidentally exercise a
// store with read-back and no write-through, or the reverse.
func spilling(t *testing.T, window time.Duration, quota int64, reporter Reporter) (*Memory, *Spill, string) {
	t.Helper()

	dir := t.TempDir()
	retention := fixedRetention(Retention{Window: window, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: dir, Quota: quota, Retention: retention, Reporter: reporter})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	return NewMemory(Options{WriteThrough: spill, Retention: retention, Reporter: reporter}), spill, dir
}

// writeSegments writes [0, count) one-segment-per-call, each carrying bytes a
// reader can attribute to its own position — a single repeated byte would pass
// a round-trip test that returned the wrong segment.
func writeSegments(t *testing.T, session api.SegmentWriteSession, count int64) {
	t.Helper()

	writeSegmentsFrom(t, session, 0, count)
}

// writeSegmentsFrom is the same, over a range that does not start at zero —
// which is what a restart looks like, because a grid position is derived from
// wall clock and the second run of a node opens wherever the clock has reached.
// A test that could only write from 0 could not put a previous run's pack
// *below* this run's first partition, which is the only place one is ever
// found.
func writeSegmentsFrom(t *testing.T, session api.SegmentWriteSession, from, to int64) {
	t.Helper()

	writeTrackFrom(t, session, trackV0, from, to)
}

// writeTrackFrom names the track, for the tests whose subject is what one leg of
// a channel does to another: a partition is a channel-wide interval and the
// durable tier evicts one, so a second track is the only way to ask whether it
// evicted it for everybody.
func writeTrackFrom(t *testing.T, writer api.SegmentWriteSession, track api.TrackID, from, to int64) {
	t.Helper()

	// Each rolled pack lands before the next segment opens, as one does on a
	// disk that keeps up: the ring keeps a partition whose commit is still in
	// flight (#2307), and a test writing faster than its commits would see the
	// hot tail one partition deeper than a node does. A test about a lagging
	// commit holds one and writes without this helper.
	var spill *Spill
	if open, ok := writer.(*session); ok {
		spill = open.store.durable
	}
	for seg := from; seg < to; seg++ {
		if spill != nil {
			spill.Settle()
		}
		if err := writer.AppendChunk(track, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%s, %d): %v", track, seg, err)
		}
		if err := writer.CompleteSegment(track, seg); err != nil {
			t.Fatalf("CompleteSegment(%s, %d): %v", track, seg, err)
		}
	}
}

func bytesFor(seg int64) []byte {
	return []byte{byte(seg), byte(seg >> 8), 0xAB, byte(seg)}
}

// packPathIn is the pack path spelt out by hand rather than through
// Spill.packPath, because the layout is the thing under test: a helper that
// asked the implementation where it put the file would agree with any layout it
// chose, including a wrong one.
func packPathIn(dir string, partition int64) string {
	return filepath.Join(dir, string(channelA), "1", string(trackV0),
		strconv.FormatInt(partition, 10)+".pack")
}

// TestAPackRoundTripsThroughTheSameReadAPI is the property the whole tier
// exists for: a segment the ring has evicted is still served, by the same
// api.SegmentStore.Read the origin already calls, with no tier in the caller's
// vocabulary (ARC-1, OUT-8).
//
// The proof that the bytes came from disk rather than from RAM is the second
// half: the pack is unlinked out from under the store and the identical Read
// then misses. A round-trip assertion alone would pass just as happily if the
// ring had never evicted anything.
func TestAPackRoundTripsThroughTheSameReadAPI(t *testing.T) {
	// window = 4 partitions of depth, so nothing is unlinked; the ring keeps
	// the hot tail of 2 and partition 0 lives only on disk.
	memStore, _, dir := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0)

	writeSegments(t, session, 3*testPartition)

	for seg := int64(0); seg < testPartition; seg++ {
		got := readWhole(t, memStore, seg)
		if want := bytesFor(seg); string(got) != string(want) {
			t.Fatalf("segment %d read back %q from the spill tier, want %q", seg, got, want)
		}
	}

	pack := packPathIn(dir, 0)
	if err := os.Remove(pack); err != nil {
		t.Fatalf("removing %s: %v", pack, err)
	}
	for seg := int64(0); seg < testPartition; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); !errors.Is(err, ErrNotFound) {
			t.Fatalf("segment %d after its pack was unlinked = %v, want %v — the earlier read "+
				"was answered from RAM, not from disk", seg, err, ErrNotFound)
		}
	}
}

// TestTheRingKeepsOnlyTheHotTailOnceADurableTierIsAttached is Decision 11: the
// same window, the same writes, and the ring holds a different amount depending
// on whether the depth has somewhere else to live.
//
// It is asserted as a contrast rather than by reaching into trackState, because
// what an operator cares about is which tier answers — and the observable for
// that is "does this position survive the pack being unlinked".
func TestTheRingKeepsOnlyTheHotTailOnceADurableTierIsAttached(t *testing.T) {
	const window = 40 * time.Second // 4 partitions of depth: resident = 5

	ramOnly := NewMemory(Options{Retention: fixedRetention(Retention{Window: window, SegmentDuration: testD})})
	writeSegments(t, openSession(t, ramOnly, 0), 3*testPartition)
	for seg := int64(0); seg < 3*testPartition; seg++ {
		if _, _, err := ramOnly.Read(refFor(trackV0, 1), seg); err != nil {
			t.Fatalf("RAM-only: segment %d = %v, want it resident — window covers it", seg, err)
		}
	}

	spilled, _, dir := spilling(t, window, 0, nil)
	writeSegments(t, openSession(t, spilled, 0), 3*testPartition)

	if err := os.RemoveAll(filepath.Join(dir, string(channelA))); err != nil {
		t.Fatalf("removing the packs: %v", err)
	}
	// Partitions 1 and 2 are the hot tail and must survive with no disk at all.
	for seg := testPartition; seg < 3*testPartition; seg++ {
		if _, _, err := spilled.Read(refFor(trackV0, 1), int64(seg)); err != nil {
			t.Errorf("spilling: segment %d = %v, want it in the hot tail", seg, err)
		}
	}
	// Partition 0 is past the hot tail, so with the packs gone it is gone.
	for seg := int64(0); seg < testPartition; seg++ {
		if _, _, err := spilled.Read(refFor(trackV0, 1), seg); !errors.Is(err, ErrNotFound) {
			t.Errorf("spilling: segment %d = %v, want %v — the ring kept more than the hot tail",
				seg, err, ErrNotFound)
		}
	}
}

// TestAPartitionThatLeavesTheWindowIsUnlinked is the disk half of ARC-2. The
// unit is the pack: one unlink drops fifteen positions, and the file itself is
// the assertion, because "the manifest stopped listing it" would pass over a
// volume that never freed a byte.
func TestAPartitionThatLeavesTheWindowIsUnlinked(t *testing.T) {
	// window = one partition: resident = 2, so at partition 3 everything below
	// partition 2 has left the window.
	memStore, spill, dir := spilling(t, 10*time.Second, 0, nil)
	session := openSession(t, memStore, 0)

	writeSegments(t, session, 4*testPartition)
	spill.Settle()

	for _, partition := range []int64{0, 1} {
		if _, err := os.Stat(packPathIn(dir, partition)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("pack %d = %v, want it unlinked — it has left the window", partition, err)
		}
	}
	if _, err := os.Stat(packPathIn(dir, 2)); err != nil {
		t.Errorf("pack 2 = %v, want it still on disk — it is inside the window", err)
	}
	for seg := int64(0); seg < 2*testPartition; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); !errors.Is(err, ErrNotFound) {
			t.Errorf("segment %d = %v, want %v — its pack is unlinked and the ring evicted it",
				seg, err, ErrNotFound)
		}
	}
}

// TestATruncatedPackWithNoFooterIsDiscarded is the crash case the footer exists
// for (Decision 13). A pack whose footer never reached the volume reads as an
// absent segment — not as an error an operator has to triage — because that is
// what it is: bytes nothing ever committed to.
//
// The footer and the mfra are one write, and a crash can cut it anywhere. Cut
// at the mfra, the footer is last in the file, where a FLXPACK1 pack's is; the
// magic is what keeps that from reading as an older pack that committed.
func TestATruncatedPackWithNoFooterIsDiscarded(t *testing.T) {
	for name, cut := range map[string]int64{
		"the footer and the mfra":  packFooterSize + mfraSize(nil),
		"the mfra, footer is last": mfraSize(nil),
		"the mfro's last byte":     1,
	} {
		t.Run(name, func(t *testing.T) {
			memStore, spill, dir := spilling(t, 40*time.Second, 0, nil)
			// Three partitions, not two: with the hot tail two deep, partition 0 has to
			// have left the ring or Read never reaches the pack at all.
			writeSegments(t, openSession(t, memStore, 0), 3*testPartition)
			// The cut is measured back from the committed tail, so the commit has to
			// have landed: one still in flight writes its footer after the cut (#2284).
			spill.Settle()

			pack := packPathIn(dir, 0)
			info, err := os.Stat(pack)
			if err != nil {
				t.Fatalf("Stat(%s): %v", pack, err)
			}
			if err = os.Truncate(pack, info.Size()-cut); err != nil {
				t.Fatalf("Truncate: %v", err)
			}

			_, _, err = memStore.Read(refFor(trackV0, 1), 0)
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("a pack with no footer = %v, want %v", err, ErrNotFound)
			}
			if errors.Is(err, ErrPackCorrupt) {
				t.Error("a pack with no footer reported corruption; an uncommitted pack is absent, not broken")
			}
		})
	}
}

// TestACommittedPackThatDoesNotReadBackIsNotAMiss is the other half of
// Decision 13, and the half that is easy to get wrong: once the footer is
// there, the pack claimed to be complete, so a disagreement inside it is a
// broken volume. Reporting it as ErrNotFound would let a failing disk read as a
// working eviction policy.
func TestACommittedPackThatDoesNotReadBackIsNotAMiss(t *testing.T) {
	memStore, spill, dir := spilling(t, 40*time.Second, 0, nil)
	writeSegments(t, openSession(t, memStore, 0), 3*testPartition)
	// The index is found from the end of a committed pack, so the commit has to
	// have landed: read before it, the offset falls in the media (#2284).
	spill.Settle()

	// Corrupt one byte of the index, leaving the footer — and therefore the
	// pack's claim to be committed — intact.
	pack := packPathIn(dir, 0)
	raw, err := os.ReadFile(pack) //nolint:gosec // a path this test just built
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	indexStart := len(raw) - int(mfraSize(nil)) - packFooterSize - testPartition*packEntrySize
	raw[indexStart] ^= 0xFF
	if err = os.WriteFile(pack, raw, spillFileMode); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	_, _, err = memStore.Read(refFor(trackV0, 1), 0)
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("a corrupt committed pack = %v, want a corruption error rather than a miss", err)
	}
	if !errors.Is(err, ErrPackCorrupt) {
		t.Fatalf("a corrupt committed pack = %v, want it to answer to ErrPackCorrupt", err)
	}
}

// TestAFullQuotaRefusesThePackAndKeepsTheChannelPackaging is Decision 14. The
// quota is set below one pack's worth, so every roll is refused, and the two
// things that must not happen are a failed CompleteSegment and a silent one.
func TestAFullQuotaRefusesThePackAndKeepsTheChannelPackaging(t *testing.T) {
	reporter := newRecordingReporter()
	// One segment is 4 bytes; a partition is 5 of them. A 12-byte quota fills
	// partway through the first partition, which is the mid-partition refusal
	// PackRefused's own doc comment describes.
	memStore, _, dir := spilling(t, 40*time.Second, 12, reporter)
	session := openSession(t, memStore, 0)

	// Deliberately not writeSegments: a completion failing here is the failure
	// this test is about, so it is asserted rather than t.Fatalf'd by a helper.
	for seg := int64(0); seg < 2*testPartition; seg++ {
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d) = %v, want nil — a full volume must not "+
				"stop a channel packaging", seg, err)
		}
	}

	refused := reporter.packsRefused()
	if len(refused) == 0 {
		t.Fatal("the quota filled and nothing was reported; a refusal that is not reported is a silent one")
	}
	// One report per refused partition, not one per segment that hit the
	// ceiling: the refusal is a property of the partition, and a counter that
	// ticked per segment would read as five failures where there was one.
	if len(refused) > 2 {
		t.Errorf("PackRefused fired %d times over two partitions: %v", len(refused), refused)
	}
	if written := reporter.packsWritten(); len(written) != 0 {
		t.Errorf("packs committed = %v, want none — the quota was full for all of them", written)
	}
	if resident := reporter.residentBytes(trackV0); resident != 0 {
		t.Errorf("SpillResident = %d, want 0 — no pack committed", resident)
	}

	// The abandoned pack must not be left occupying the volume it was refused
	// for, and the hot tail must still serve the live edge.
	if _, err := os.Stat(packPathIn(dir, 0)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the refused pack = %v, want it unlinked", err)
	}
	for seg := testPartition; seg < 2*testPartition; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), int64(seg)); err != nil {
			t.Errorf("segment %d = %v, want the ring still serving its hot tail", seg, err)
		}
	}
}

// TestARollNeverCommitsPastTheQuota (#666): a pack's commit writes an index
// entry per segment, a footer and an mfra entry per sync sample, and the quota
// was once asked only about the segment bytes, so a pack filled to exactly the
// quota committed past it by its tail. Put now charges each segment with the
// tail it adds: a quota that holds the whole committed pack takes every
// segment, and one byte less refuses the Put that would have pushed the commit
// over. The whole pack is measured from a run with no quota rather than
// computed with packTail, the arithmetic under test.
func TestARollNeverCommitsPastTheQuota(t *testing.T) {
	ref := api.TrackRef{Channel: channelA, ConfigID: 1, Track: trackV0}
	roll := func(quota int64) (*Spill, *recordingReporter) {
		reporter := newRecordingReporter()
		spill := newSpillWith(t, t.TempDir(), time.Minute, quota, reporter)
		for seg := range int64(testPartition) {
			data := fmp4Segment(t, uint64(seg)*4*testDur,
				[]testSample{{sync: true}, {sync: true}}, []testSample{{sync: true}, {sync: true}})
			if err := spill.Put(ref, seg, data); err != nil {
				t.Fatal(err)
			}
		}
		// The next partition's first segment rolls the first pack.
		if err := spill.Put(ref, testPartition, nil); err != nil {
			t.Fatal(err)
		}
		spill.Settle()
		return spill, reporter
	}

	_, measured := roll(0)
	whole := measured.residentBytes(trackV0)
	for _, quota := range []int64{whole, whole - 1} {
		spill, reporter := roll(quota)
		if total := spill.quotaTotal(); total > quota {
			t.Errorf("quota %d: the roll committed %d bytes, past the quota", quota, total)
		}
		// Partition 1 is refused either way: the quota is full by then.
		refused := slices.Contains(reporter.packsRefused(), 0)
		if quota == whole && refused {
			t.Errorf("quota %d holds the committed pack, and partition 0 was refused", quota)
		}
		if quota < whole && !refused {
			t.Errorf("quota %d is one byte short of the committed pack, and partition 0 was not refused", quota)
		}
	}
}

// TestAPackIsSegmentsConcatenatedInGridOrder pins the layout, which is the part
// an operator debugs with dd and the part a future archive adapter has to
// reproduce. The media region is exactly the segments, in order, with nothing
// between them — no per-segment header, because the index is the header.
func TestAPackIsSegmentsConcatenatedInGridOrder(t *testing.T) {
	reporter := newRecordingReporter()
	memStore, spill, dir := spilling(t, 40*time.Second, 0, reporter)
	writeSegments(t, openSession(t, memStore, 0), 2*testPartition)
	spill.Settle()

	pack := packPathIn(dir, 0)
	raw, err := os.ReadFile(pack) //nolint:gosec // a path this test just built
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", pack, err)
	}

	var want []byte
	for seg := int64(0); seg < testPartition; seg++ {
		want = append(want, encodePackMarker(seg, bytesFor(seg))...)
	}
	if got := raw[:len(want)]; string(got) != string(want) {
		t.Errorf("the pack's media region = %q, want the segments concatenated behind their markers: %q", got, want)
	}
	wantSize := len(want) + packFreeHeaderSize + testPartition*packEntrySize + packFooterSize + int(mfraSize(nil))
	if got := len(raw); got != wantSize {
		t.Errorf("pack size = %d bytes, want %d — media, a free box holding a fixed-width index and the "+
			"footer, and an mfra with no entries (these segments are not MP4), nothing else", got, wantSize)
	}
	if written := reporter.packsWritten(); len(written) != 1 || written[0] != 0 {
		t.Errorf("PackWritten = %v, want exactly partition 0 — one report per roll, not per segment", written)
	}
	if got, wantBytes := reporter.residentBytes(trackV0), int64(len(raw)); got != wantBytes {
		t.Errorf("SpillResident = %d, want %d — the whole pack, index and footer included", got, wantBytes)
	}
}

// TestSpillHoldsNothingForAChannelThatEvictsNothing: a channel with no window
// has an unbounded ring, so a pack would be a second copy of bytes nothing will
// ever unlink. The tier declines for exactly the same Retention the janitor
// declines for, which is what keeps "which channels spill" from being a second
// question with a second answer.
func TestSpillHoldsNothingForAChannelThatEvictsNothing(t *testing.T) {
	dir := t.TempDir()
	retention := fixedRetention(Retention{SegmentDuration: testD}) // no window
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	memStore := NewMemory(Options{WriteThrough: spill, Retention: retention})
	writeSegments(t, openSession(t, memStore, 0), 2*testPartition)

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("the spill directory holds %d entries, want none for a channel that never evicts", len(entries))
	}
	for seg := int64(0); seg < 2*testPartition; seg++ {
		if _, _, readErr := memStore.Read(refFor(trackV0, 1), seg); readErr != nil {
			t.Errorf("segment %d = %v, want it resident — the ring is unbounded", seg, readErr)
		}
	}
}

// TestNewSpillRefusesToStartWithoutWhatAPackBoundaryNeeds: both fields are
// required rather than defaulted, for WriterOptions.Produced's reason — a
// defaulted d would draw pack boundaries the janitor does not evict on, and the
// disagreement would only show up as a segment in no pack at all.
func TestNewSpillRefusesToStartWithoutWhatAPackBoundaryNeeds(t *testing.T) {
	if _, err := NewSpill(SpillOptions{Retention: fixedRetention(Retention{})}); err == nil {
		t.Error("NewSpill with no directory succeeded, want an error")
	}
	if _, err := NewSpill(SpillOptions{Dir: t.TempDir()}); err == nil {
		t.Error("NewSpill with no Retention succeeded, want an error")
	}
}

// TestPathComponentKeepsANameAName is the traversal guard. These ids are
// validated config rather than request input, so this is not the boundary that
// stops an attack — it is the boundary that makes one unreachable through this
// tier if config validation ever loosens.
func TestPathComponentKeepsANameAName(t *testing.T) {
	cases := map[string]string{
		"demo":       "demo",
		"demo-1_v.2": "demo-1_v.2",
		"..":         "__",
		".":          "_",
		// Only an exact "." or ".." means something other than a name to the
		// filesystem, so a dot inside a longer component keeps its own byte.
		"../../etc": ".._.._etc",
		"a/b":       "a_b",
		"":          "_",
	}
	for in, want := range cases {
		if got := pathComponent(in); got != want {
			t.Errorf("pathComponent(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestADeepReadDoesNotWaitForTheLiveEdge pins the claim Spill.mu's own doc
// comment makes: Get takes no lock, so a viewer seeking into a pack cannot
// stall the packager writing the live edge, and a roll or an unlink underneath
// the reader comes out as an answer it already has to handle.
//
// It is a -race test rather than a timing one. Measuring "did not stall" from
// wall clock would be a flake; what is actually being asserted is that the read
// path touches no state the write path mutates, and the race detector is what
// says so.
func TestADeepReadDoesNotWaitForTheLiveEdge(t *testing.T) {
	memStore, spill, _ := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0)
	ref := refFor(trackV0, 1)

	// One partition on disk before the readers start, so they have something to
	// hit rather than only missing.
	writeSegments(t, session, 2*testPartition)

	const rounds = 200
	var readers sync.WaitGroup
	for reader := 0; reader < 4; reader++ {
		readers.Add(1)
		go func() {
			defer readers.Done()
			for i := 0; i < rounds; i++ {
				seg := int64(i % (2 * testPartition))
				if _, err := spill.Get(ref, seg); err != nil && !errors.Is(err, ErrNotFound) {
					t.Errorf("Get(%d) while the live edge advanced: %v", seg, err)
					return
				}
			}
		}()
	}

	for seg := int64(2 * testPartition); seg < 5*testPartition; seg++ {
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	readers.Wait()
}

// TestSealingAnOpenPackKeepsAPartlyFilledPartitionAcrossARestart is #57 in the
// unit lane: the defect is not that a footerless pack is discarded — it is that
// a process which stopped on purpose left one at all.
//
// A pack rolls when a segment arrives for the *next* partition, so the last
// partition a run writes is never rolled and never footered. The three
// assertions below are the three states that partition passes through, and the
// middle one is the defect: before the seal a fresh tier over the same volume —
// which is what the next process is — cannot read a position that is plainly on
// the disk, because the format's answer to "no footer" is "not there"
// (Decision 13). After the seal it can.
//
// The read is done through a *second* Spill rather than through the one that
// wrote the pack, and that is the whole point rather than tidiness: the writing
// tier holds the index in memory, so asking it would prove nothing about what
// survives the process.
func TestSealingAnOpenPackKeepsAPartlyFilledPartitionAcrossARestart(t *testing.T) {
	memStore, spill, dir := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0)
	ref := refFor(trackV0, 1)

	// Two whole partitions and three positions into a third, so the open pack
	// holds a partition that is not full — which is the case the footer has to
	// be able to represent at all.
	const partial = 3
	writeSegments(t, session, 2*testPartition+partial)

	open := packPathIn(dir, 2)
	if !exists(t, open) {
		t.Fatalf("%s does not exist; the third partition was never opened", open)
	}

	next := newSpillIn(t, dir)
	if _, err := next.Get(ref, 2*testPartition); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the next process read position %d out of an unsealed pack = %v, want %v; "+
			"this test's premise is that it cannot", 2*testPartition, err, ErrNotFound)
	}

	sealed, err := spill.CommitOpenPacks(t.Context())
	if err != nil || sealed != 1 {
		t.Fatalf("CommitOpenPacks sealed %d packs, err=%v; want 1 and no error", sealed, err)
	}

	after := newSpillIn(t, dir)
	for i := int64(0); i < partial; i++ {
		seg := 2*testPartition + i
		got, getErr := after.Get(ref, seg)
		if want := bytesFor(seg); getErr != nil || string(got) != string(want) {
			t.Fatalf("the next process read position %d = %q, %v; want %q and no error — "+
				"a drained run's last partition is media, not debris", seg, got, getErr, want)
		}
	}
	// And only what was written: an early footer is a commit record over the
	// entries that are there, so the rest of the partition is absent rather than
	// zero-filled.
	if _, err = after.Get(ref, 2*testPartition+partial); !errors.Is(err, ErrNotFound) {
		t.Fatalf("position %d, which the run never wrote, reads back as %v; want %v",
			2*testPartition+partial, err, ErrNotFound)
	}

	// The startup sweep is the caller that decides the pack's fate, so the claim
	// is finished there rather than at Get: a sealed pack is one the next run
	// keeps and counts, not one it reclaims.
	markSegDir(t, dir)
	done, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if done.Packs != 0 || done.Unfinished != 0 || done.Kept != 3 {
		t.Fatalf("after a seal the next start reclaimed %d packs (%d unfinished) and kept %d; "+
			"want 0, 0 and all three partitions", done.Packs, done.Unfinished, done.Kept)
	}
}

// TestSealingIsIdempotentAndSaysNothingAboutARefusedPartition covers the two
// open-map entries that are not media: a tier with nothing open, and a
// partition the quota already refused.
//
// The refused one matters because its file is gone before the signal arrives —
// refuseLocked closed and unlinked it — so counting it as sealed would report
// depth kept that was already lost, in the one line an operator reads a drain's
// spill outcome from.
func TestSealingIsIdempotentAndSaysNothingAboutARefusedPartition(t *testing.T) {
	// A quota that admits the first partition and refuses inside the second.
	const segmentBytes = 4
	quota := int64(testPartition*segmentBytes) + 2*segmentBytes
	reporter := newRecordingReporter()
	memStore, spill, dir := spilling(t, 40*time.Second, quota, reporter)
	session := openSession(t, memStore, 0)

	writeSegments(t, session, 2*testPartition-1)
	if len(reporter.packsRefused()) == 0 {
		t.Fatalf("the quota never refused a partition, so this test is not measuring what it says")
	}
	if exists(t, packPathIn(dir, 1)) {
		t.Fatalf("%s is still on the volume; a refused partition is unlinked at the refusal",
			packPathIn(dir, 1))
	}
	// Nor does the seal's bound count it (#2462 item 6): it has nothing to
	// commit, so the seal does not wait for it. Partition 0's roll has landed.
	spill.Settle()
	if bound, _, packs := spill.SealBound(time.Second); packs != 0 || bound != time.Second {
		t.Fatalf("SealBound over a refused open partition = %v, %d packs; want the floor and 0 packs", bound, packs)
	}

	sealed, err := spill.CommitOpenPacks(t.Context())
	if err != nil || sealed != 0 {
		t.Fatalf("CommitOpenPacks over a refused partition sealed %d, err=%v; want 0 and no error",
			sealed, err)
	}
	// Twice, because a drain that ran out of deadline and a reconcile that
	// stopped everything are both ways to reach this call with nothing left to do.
	if sealed, err = spill.CommitOpenPacks(t.Context()); err != nil || sealed != 0 {
		t.Fatalf("a second CommitOpenPacks sealed %d, err=%v; want 0 and no error", sealed, err)
	}
}

// TestSealingStopsWaitingWhenTheDeadlineIsGone is the bound the drain relies on.
// The footer is a small write, but the volume it goes to is not this process's
// to promise anything about, and a drain that could be held open by one stalled
// fsync would be NFR-13's deadline defeated by a disk.
func TestSealingStopsWaitingWhenTheDeadlineIsGone(t *testing.T) {
	memStore, spill, _ := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0)
	writeSegments(t, session, testPartition+1)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sealed, err := spill.CommitOpenPacks(ctx)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("CommitOpenPacks under a dead deadline sealed %d, err=%v; want a context error",
			sealed, err)
	}
}

// deadContext reports a dead deadline through Err only: its Done channel never
// fires, so CommitOpenPacks's select can reach nothing but the goroutine's own
// answer. It is the window #779 names, made certain: the seal goroutine returned
// early on ctx.Err() before the select was reached.
type deadContext struct{ context.Context }

func (deadContext) Done() <-chan struct{} { return nil }
func (deadContext) Err() error            { return context.DeadlineExceeded }

// TestCancelledSealNeverAnswersNil pins that a seal that stopped on the context
// answers with the context's error, whichever select case reports it (#779).
func TestCancelledSealNeverAnswersNil(t *testing.T) {
	memStore, spill, _ := spilling(t, 40*time.Second, 0, nil)
	session := openSession(t, memStore, 0)
	writeSegments(t, session, testPartition+1)

	sealed, err := spill.CommitOpenPacks(deadContext{t.Context()})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CommitOpenPacks stopped by the deadline sealed %d, err=%v; want DeadlineExceeded", sealed, err)
	}
}

// trialShape opens one pack on each track of the #2359 trial's node, five
// channels of three tracks, each partway into its first partition, and answers
// the fifteen tracks.
func trialShape(t *testing.T, spill *Spill) []api.TrackRef {
	t.Helper()
	var refs []api.TrackRef
	for c := range 5 {
		for _, track := range []api.TrackID{"v720", "v360", "a"} {
			refs = append(refs, api.TrackRef{Channel: api.ChannelID("ch" + strconv.Itoa(c)), ConfigID: 1, Track: track})
		}
	}
	for _, ref := range refs {
		for seg := range int64(3) {
			if err := spill.Put(ref, seg, bytesFor(seg)); err != nil {
				t.Fatalf("Put(%v, %d): %v", ref, seg, err)
			}
		}
	}
	return refs
}

// seq answers the positions from to to, to excluded.
func seq(from, to int64) []int64 {
	var out []int64
	for seg := from; seg < to; seg++ {
		out = append(out, seg)
	}
	return out
}

// rollTrialShape rolls each of trialShape's tracks once, so the run has timed
// fifteen pack commits, and leaves the next partition's pack open on each
// track holding segment testPartition.
func rollTrialShape(t *testing.T, spill *Spill, refs []api.TrackRef) {
	t.Helper()
	for _, ref := range refs {
		for seg := int64(3); seg <= testPartition; seg++ {
			if err := spill.Put(ref, seg, bytesFor(seg)); err != nil {
				t.Fatalf("Put(%v, %d): %v", ref, seg, err)
			}
		}
	}
	spill.Settle()
}

// TestSealBoundIsTheSlowestCommitTimesThePacksNeverBelowTheFloor is the user's
// decision of 2026-11-25 (#2359): the seal's bound is the cost per pack this
// run measured times the packs a seal waits for, never below drainTimeout.
func TestSealBoundIsTheSlowestCommitTimesThePacksNeverBelowTheFloor(t *testing.T) {
	spill := newSpillIn(t, t.TempDir())
	refs := trialShape(t, spill)
	const floor = 30 * time.Second // the schema's drainTimeout

	bound, perPack, packs := spill.SealBound(floor)
	if bound != floor || perPack != 0 || packs != len(refs) {
		t.Fatalf("before any commit SealBound = %v, %v, %d; want the floor %v, no cost and %d packs",
			bound, perPack, packs, floor, len(refs))
	}

	rollTrialShape(t, spill, refs)
	bound, perPack, packs = spill.SealBound(0)
	if perPack <= 0 || packs != len(refs) || bound != perPack*time.Duration(packs) {
		t.Fatalf("after %d commits SealBound(0) = %v, %v, %d; want the slowest commit timed, %d packs, "+
			"and their product", len(refs), bound, perPack, packs, len(refs))
	}
	if bound, _, _ = spill.SealBound(floor); bound != max(floor, perPack*time.Duration(packs)) {
		t.Fatalf("SealBound(%v) = %v; never below the floor", floor, bound)
	}
}

// TestTheSealBoundForgetsAStallAtTheTracksNextCommit is the user's decision of
// 2026-11-25 (#2409): each track remembers only its latest commit's cost, so a
// stall is gone once that track rolls again; a commit the fence refused writes
// nothing and leaves the cost alone; a released track takes its cost with it.
func TestTheSealBoundForgetsAStallAtTheTracksNextCommit(t *testing.T) {
	const stall = 300 * time.Millisecond // per sync; a commit is two
	terms := newSharedTerms()
	spill := newSpillWith(t, t.TempDir(), 40*time.Second, 0, nil)
	spill.FenceWith(terms)
	var slow atomic.Bool
	spill.syncPack = func(file *os.File, data []byte) error {
		if slow.Load() {
			time.Sleep(stall)
		}
		return writeAndSync(file, data)
	}
	var next int64
	rollTo := func(to int64) time.Duration {
		t.Helper()
		put(t, spill, next, to)
		next = to
		spill.Settle()
		_, perPack, _ := spill.SealBound(0)
		return perPack
	}

	slow.Store(true)
	if cost := rollTo(testPartition + 1); cost < 2*stall {
		t.Fatalf("a stalled commit cost %v; want at least %v", cost, 2*stall)
	}
	slow.Store(false)
	if cost := rollTo(2*testPartition + 1); cost >= stall {
		t.Fatalf("after the track's next, quick commit the cost is %v; want the stall (%v) forgotten", cost, 2*stall)
	}

	slow.Store(true)
	stalled := rollTo(3*testPartition + 1)
	taker := newSpillWith(t, t.TempDir(), 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	if err := taker.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	if n, _ := spill.CommitOpenPacks(t.Context()); n != 0 {
		t.Fatalf("CommitOpenPacks committed %d packs under a stale term", n)
	}
	if _, cost, _ := spill.SealBound(0); cost != stalled {
		t.Fatalf("a fenced-off commit moved the cost from %v to %v; it writes nothing", stalled, cost)
	}

	spill.release(refA)
	if bound, cost, _ := spill.SealBound(time.Second); cost != 0 || bound != time.Second {
		t.Fatalf("after release SealBound = %v, %v; want the floor and no cost", bound, cost)
	}

	// A commit still in flight when its track is released lands after the
	// release, and must not put the entry back: the track never commits again,
	// so its cost would stay in every later bound.
	inFlight := newSpillWith(t, t.TempDir(), 40*time.Second, 0, nil)
	letGo := rollHeld(t, inFlight, refA)
	inFlight.release(refA)
	letGo()
	inFlight.Settle()
	if _, cost, _ := inFlight.SealBound(0); cost != 0 {
		t.Fatalf("a commit that landed after its track's release left a cost of %v; want none", cost)
	}
}

// TestTheSealBoundTakesTheSlowestTrackAndCountsARollStillCommitting pins the
// two halves of #2359's bound that a self-consistent product cannot see: the
// cost is the slowest track's commit, not whichever the map yields last, and a
// roll still committing is a pack the seal waits for (#2442).
func TestTheSealBoundTakesTheSlowestTrackAndCountsARollStillCommitting(t *testing.T) {
	const stall = 300 * time.Millisecond // per sync; a commit is two
	spill := newSpillIn(t, t.TempDir())
	refB := api.TrackRef{Channel: "ch-b", ConfigID: 1, Track: trackV0}
	putTo := func(ref api.TrackRef, from, to int64) {
		t.Helper()
		for seg := from; seg < to; seg++ {
			if err := spill.Put(ref, seg, bytesFor(seg)); err != nil {
				t.Fatalf("Put(%v, %d): %v", ref, seg, err)
			}
		}
	}

	putTo(refB, 0, testPartition+1)
	spill.Settle()
	if _, quick, _ := spill.SealBound(0); quick <= 0 || quick >= 2*stall {
		t.Fatalf("track b's quick commit cost %v; the test needs one under %v", quick, 2*stall)
	}
	spill.syncPack = func(file *os.File, data []byte) error {
		time.Sleep(stall)
		return writeAndSync(file, data)
	}
	putTo(refA, 0, testPartition+1)
	spill.Settle()

	// b's second roll is held in its sync: b's cost stays the quick one, and
	// the seal waits for that roll beside a's and b's open packs.
	entered, release := holdSync(t, spill, spill.packPath(refB, 1))
	t.Cleanup(spill.Settle)
	putTo(refB, testPartition+1, 2*testPartition+1)
	<-entered
	defer release()

	bound, perPack, packs := spill.SealBound(0)
	if packs != 3 {
		t.Errorf("SealBound counts %d packs; want 3: a's and b's open packs and b's roll still committing", packs)
	}
	if bound != perPack*time.Duration(packs) {
		t.Errorf("SealBound(0) = %v; want %v × %d", bound, perPack, packs)
	}
	// Map order is random, so the slowest-of is asked many times over.
	for range 64 {
		if _, perPack, _ := spill.SealBound(0); perPack < 2*stall {
			t.Fatalf("SealBound's cost is %v with track a's commit stalled %v: not the slowest track's", perPack, 2*stall)
		}
	}
}

// TestADrainSealsEveryOpenPackOfAFiveChannelNodeWithinItsBound is #2359's
// shape: fifteen open packs, sealed on the bound derived from the commits the
// run timed alone (no floor), all commit and read back through the next process.
func TestADrainSealsEveryOpenPackOfAFiveChannelNodeWithinItsBound(t *testing.T) {
	dir := t.TempDir()
	spill := newSpillIn(t, dir)
	refs := trialShape(t, spill)
	rollTrialShape(t, spill, refs)

	bound, _, _ := spill.SealBound(0)
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	sealed, err := spill.CommitOpenPacks(ctx)
	if err != nil || sealed != len(refs) {
		t.Fatalf("CommitOpenPacks within %v sealed %d of %d, err=%v", bound, sealed, len(refs), err)
	}
	next := newSpillIn(t, dir)
	for _, ref := range refs {
		if got, err := next.CommittedPositions(ref); err != nil || !slices.Equal(got, seq(0, testPartition+1)) {
			t.Errorf("the next process reads %v of %v, err=%v; want 0..%d committed", got, ref, err, testPartition)
		}
	}
}
