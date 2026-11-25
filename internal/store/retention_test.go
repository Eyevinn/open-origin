package store

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The retention floor is asserted the way the window's other half is asserted in
// internal/output: by reading every position from the floor up and every
// position below it, rather than by comparing the number against arithmetic this
// file would have to restate. A floor that agreed with a formula and disagreed
// with the bytes would be exactly the defect it exists to close.
//
// internal/output's retention_test.go (same basename) proves the origin wires
// this floor through against a real disk tier; internal/dash's and
// internal/hls's prove the same field in the MPD and media playlist renderers.
// This file is the floor's own source of truth: what RetainedFrom actually
// reports against what the store actually evicted.

// packQuota is two committed packs and not a byte more. A segment here is 4
// bytes behind a 28-byte marker and a partition is 5 of them, so a committed
// pack is 160 bytes of media, the free box's 8-byte header, a 120-byte index, a
// 24-byte footer and a 24-byte mfra with no entries, since these segments are
// not MP4: 336. Two of those are 672, and 674 leaves no room for the first
// segment of the third partition.
const packQuota = 674

// retainedFrom is RetainedFrom for the one track these tests write, with the
// "no entry" case spelled out rather than folded into a zero — the distinction
// the map's absence carries is the one a renderer acts on.
func retainedFrom(t *testing.T, memStore *Memory) (int64, bool) {
	t.Helper()
	floors := memStore.RetainedFrom(channelA, 1)
	floor, claimed := floors[trackV0]
	return floor, claimed
}

// assertServesFrom reads every position in [floor, written) and asserts each one
// answers, then asserts the position just below the floor does not. The second
// half is what makes the first evidence: a floor of zero over a store that
// evicted nothing would satisfy the loop and say nothing at all.
func assertServesFrom(t *testing.T, memStore *Memory, floor, written int64) {
	t.Helper()

	for seg := floor; seg < written; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); err != nil {
			t.Errorf("segment %d is at or above the retention floor %d and reads %v, want it served",
				seg, floor, err)
		}
	}
	if floor == 0 {
		return
	}
	if _, _, err := memStore.Read(refFor(trackV0, 1), floor-1); err == nil {
		t.Errorf("segment %d is below the retention floor %d and still reads back: the floor is "+
			"lower than what this node holds, so it is costing depth rather than stating it",
			floor-1, floor)
	}
}

// TestTheRetentionFloorIsTheRingsOwnFloorWithNoDisk is the RAM-only node. It
// never bites in production — the janitor rounds a window up to a whole
// partition and banks a margin on top, so a ring holds more than window asks for
// and the floor lands below the window's own lower bound — but it is the case
// the whole arithmetic degenerates to, and a floor that was only correct with a
// disk tier attached would be a floor nobody could reason about.
func TestTheRetentionFloorIsTheRingsOwnFloorWithNoDisk(t *testing.T) {
	// window = one partition: resident = 2, and with no durable tier the ring
	// keeps all of it. Four partitions written, so the ring holds 2 and 3.
	const written = 4 * testPartition
	memStore := NewMemory(Options{
		Retention: fixedRetention(Retention{Window: 10 * time.Second, SegmentDuration: testD}),
	})
	writeSegments(t, openSession(t, memStore, 0), written)

	floor, claimed := retainedFrom(t, memStore)
	if !claimed {
		t.Fatal("a swept namespace claims no retention floor; a manifest would go on advertising window")
	}
	if want := int64(2 * testPartition); floor != want {
		t.Errorf("the retention floor is %d, want %d — the first position the ring still holds", floor, want)
	}
	assertServesFrom(t, memStore, floor, written)
}

// TestAChannelThatEvictsNothingClaimsNoFloor: nil Retention and a Retention with
// no window are the store's two ways of saying "nothing leaves", and neither can
// produce a floor — there is no loss to state. Absence rather than zero, because
// a renderer reads absence as "nobody is claiming" and would read a zero as a
// claim it then has to compare against.
func TestAChannelThatEvictsNothingClaimsNoFloor(t *testing.T) {
	unbounded := NewMemory(Options{})
	writeSegments(t, openSession(t, unbounded, 0), 3*testPartition)
	if floors := unbounded.RetainedFrom(channelA, 1); floors != nil {
		t.Errorf("a store with no Retention claims floors %v, want none", floors)
	}

	noWindow := NewMemory(Options{Retention: fixedRetention(Retention{SegmentDuration: testD})})
	writeSegments(t, openSession(t, noWindow, 0), 3*testPartition)
	if floors := noWindow.RetainedFrom(channelA, 1); floors != nil {
		t.Errorf("a channel with no window claims floors %v, want none", floors)
	}
}

// TestTheFloorIsTheNodesDepthAndNotTheRings is the direction the floor must not
// get wrong, and it is the opposite one from the defect that motivated it.
// Attaching a disk tier makes the ring keep the hot tail and nothing more
// (Decision 11), so a floor that read the ring alone would advertise sixty
// seconds on a node serving a window of minutes — turning a fix for a manifest
// that promises too much into a manifest that promises far too little.
//
// The half that catches it is the position just below the floor: it has to miss.
// A floor that only ever overstates satisfies every "is what I listed there"
// assertion in this package and quietly throws the whole disk tier away.
func TestTheFloorIsTheNodesDepthAndNotTheRings(t *testing.T) {
	// window = 50s: resident is 6 partitions, the ring keeps 2, and ten
	// partitions written puts four of them behind the unlink cursor. So the
	// node's depth is partitions 4..9 and the ring's is 8..9.
	const written = 10 * testPartition
	memStore, spill, _ := spilling(t, 50*time.Second, 0, nil)
	writeSegments(t, openSession(t, memStore, 0), written)
	// An evicted pack still committing is served by a read that lands between
	// its footer and its settle, so the position below the floor misses only
	// once the commits have landed (#2284).
	spill.Settle()

	floor, claimed := retainedFrom(t, memStore)
	if !claimed {
		t.Fatal("a swept namespace claims no retention floor")
	}
	if want := int64(4 * testPartition); floor != want {
		t.Errorf("the retention floor is %d, want %d — the first partition the disk tier still holds. "+
			"%d would be the ring's own floor, which is the hot tail and not this node's depth",
			floor, want, 8*testPartition)
	}
	assertServesFrom(t, memStore, floor, written)
}

// TestARefusedPackRaisesTheFloorAboveThePacksBelowIt is the measured defect at
// its own tier. Partitions 0 and 1 commit, the quota then fills, and partition 2
// onwards is refused — so the volume genuinely holds partitions 0 and 1 and this
// node genuinely cannot serve a contiguous window that reaches them.
//
// The assertion that makes it a difference rather than a round-trip is the last
// one: the packs below the hole are read straight out of the tier and are
// perfectly good bytes, and the floor is still above them. A floor built from
// "the lowest pack I have" would pass every other assertion here and advertise a
// window with a ten-second crater in the middle of it.
func TestARefusedPackRaisesTheFloorAboveThePacksBelowIt(t *testing.T) {
	// window = 100s: resident is 11 partitions, so nothing is unlinked and the
	// only thing that moves the floor is the refusal.
	const written = 6 * testPartition
	reporter := newRecordingReporter()
	memStore, spill, _ := spilling(t, 100*time.Second, packQuota, reporter)
	writeSegments(t, openSession(t, memStore, 0), written)
	spill.Settle()

	if refused := reporter.packsRefused(); len(refused) == 0 {
		t.Fatal("nothing was refused: the quota is not below the window, so this test asserts nothing")
	}
	if committed := reporter.packsWritten(); len(committed) != 2 {
		t.Fatalf("packs committed = %v, want partitions 0 and 1 — the fixture needs packs below the hole (refused %v)",
			committed, reporter.packsRefused())
	}

	floor, claimed := retainedFrom(t, memStore)
	if !claimed {
		t.Fatal("a swept namespace claims no retention floor")
	}
	if want := int64(4 * testPartition); floor != want {
		t.Errorf("the retention floor is %d, want %d — the first position above the refused run", floor, want)
	}
	assertServesFrom(t, memStore, floor, written)

	// The tier still has the bytes below the hole, and the floor still says no.
	for seg := int64(0); seg < testPartition; seg++ {
		if _, err := spill.Get(refFor(trackV0, 1), seg); err != nil {
			t.Fatalf("pack 0 no longer holds segment %d (%v); this assertion needs it to", seg, err)
		}
	}
	if floor <= 2*testPartition {
		t.Errorf("the floor is %d, at or below the packs the refusal orphaned: a window reaching them "+
			"would have a %s crater in it", floor, time.Duration(testPartition)*testD)
	}
}

// TestARefusalCostsDepthWhenTheRingLetsGoAndNotBefore is the timing half of
// Decision 14's "a refusal costs seekable depth, never liveness", and it is the
// property commitLocked raises the cursor on the roll for rather than in
// refuseLocked.
//
// A pack is always refused while its own partition is the one being written, so
// at that instant every position in it is in the hot tail and a client can fetch
// all of them. A floor that moved then would withdraw positions that are there.
func TestARefusalCostsDepthWhenTheRingLetsGoAndNotBefore(t *testing.T) {
	memStore, _, _ := spilling(t, 100*time.Second, packQuota, nil)
	session := openSession(t, memStore, 0)

	// Three partitions: 0 and 1 committed, 2 refused and still the open one.
	writeSegments(t, session, 3*testPartition)
	floor, claimed := retainedFrom(t, memStore)
	if !claimed {
		t.Fatal("a swept namespace claims no retention floor")
	}
	if floor != 0 {
		t.Errorf("the retention floor moved to %d while the refused partition is still in the ring; "+
			"every position it holds is fetchable right now", floor)
	}
	assertServesFrom(t, memStore, 0, 3*testPartition)

	// One more partition, so the refused one has rolled. Now the hole is real.
	for seg := int64(3 * testPartition); seg < 4*testPartition; seg++ {
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	rolled, _ := retainedFrom(t, memStore)
	if rolled <= floor {
		t.Errorf("the retention floor is still %d after the refused partition rolled; the positions it "+
			"held are on their way out of the ring and nothing is on disk behind them", rolled)
	}
}

// TestAnUnlinkedPartitionRaisesTheFloorToo: the janitor's own unlinks end the
// tier's contiguous run exactly as a refusal does, and the cursor has to follow
// both or a node that has simply aged past its window would advertise packs it
// deleted. Asserted against a quota that never fills, so a refusal cannot be
// what moved it.
func TestAnUnlinkedPartitionRaisesTheFloorToo(t *testing.T) {
	// window = one partition: resident = 2, so at partition 5 everything below
	// partition 4 has been unlinked from disk as well as dropped from the ring.
	const written = 6 * testPartition
	memStore, spill, _ := spilling(t, 10*time.Second, 0, nil)
	writeSegments(t, openSession(t, memStore, 0), written)
	spill.Settle()

	if got, want := spill.ContiguousFrom(refFor(trackV0, 1)), int64(4); got != want {
		t.Errorf("the tier holds every partition from %d, want %d — the first not unlinked", got, want)
	}
	floor, claimed := retainedFrom(t, memStore)
	if !claimed {
		t.Fatal("a swept namespace claims no retention floor")
	}
	if want := int64(4 * testPartition); floor != want {
		t.Errorf("the retention floor is %d, want %d", floor, want)
	}
	assertServesFrom(t, memStore, floor, written)
}

// TestTheFloorIsPerTrackAndPerConfiguration: a quota refuses whichever pack was
// open when it filled, which is one track's partition and not the channel's — so
// the floor is keyed exactly as the packaged-through watermark is. A map keyed
// per channel would hand every rendition the worst one's floor and cost a
// healthy track depth it still has.
func TestTheFloorIsPerTrackAndPerConfiguration(t *testing.T) {
	const other = api.TrackID("a-main")
	// window = one partition, so both namespaces really do unlink and neither
	// floor is the "nothing has been lost yet" zero.
	memStore, _, _ := spilling(t, 10*time.Second, 0, nil)
	session := openSession(t, memStore, 0)

	writeSegments(t, session, 4*testPartition)
	// The second track's run begins where the first's ended, so the two
	// namespaces sweep four partitions apart and neither floor can coincide
	// with the other by accident.
	writeTrackFrom(t, session, other, 4*testPartition, 8*testPartition)

	floors := memStore.RetainedFrom(channelA, 1)
	if len(floors) != 2 {
		t.Fatalf("RetainedFrom = %v, want one entry per track", floors)
	}
	if want := int64(2 * testPartition); floors[trackV0] != want {
		t.Errorf("%s claims floor %d, want %d", trackV0, floors[trackV0], want)
	}
	if want := int64(6 * testPartition); floors[other] != want {
		t.Errorf("%s claims floor %d, want %d", other, floors[other], want)
	}
	if other := memStore.RetainedFrom(channelA, 2); other != nil {
		t.Errorf("configuration 2 claims floors %v, want none — segment numbers live in a "+
			"{configID, track} namespace", other)
	}
}

// TestOneTracksEvictionRaisesEveryTracksFloorOverTheKeptPacksItDropped is the
// edge #119 put teeth into, and it was harmless until then.
//
// EvictPartition raises the retention cursor for the *one* track it was called
// for, and calls dropKeptLocked, which unlinks the previous run's packs of
// **every** track of the channel at or below that partition — deliberately, and
// for a reason the kept field states: a partition is a channel-wide interval, so
// one leg's eviction of it is the whole channel's statement that it has left the
// window. What did not follow the packs out was the floor. A second leg's
// ContiguousFrom stayed where it was, RetainedFrom went on reporting a depth
// reaching down into media that had just been removed, and before #119 nothing
// listed those positions so nobody could tell. They are advertised now: a floor
// that lags there is a playlist listing bytes the volume no longer has, which is
// the one failure this whole change exists to prevent.
//
// The exposure is one segment write per healthy leg — the next write runs that
// leg's own janitor — and unbounded on a leg that has stopped producing, because
// sweepLocked only runs on a write.
func TestOneTracksEvictionRaisesEveryTracksFloorOverTheKeptPacksItDropped(t *testing.T) {
	const stalled = api.TrackID("a0")

	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	seedCommittedPack(t, dir, string(channelA), "1", string(stalled), 0, 4)

	const window = 40 * time.Second
	spill := newSpillWith(t, dir, window, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	memStore := memoryOver(spill, window)
	session := openSession(t, memStore, 0)

	// Both legs open at partition 5, which is where a restart lands: grid
	// positions come from wall clock, not from zero.
	writeTrackFrom(t, session, trackV0, 5*testPartition, 5*testPartition+2)
	writeTrackFrom(t, session, stalled, 5*testPartition, 5*testPartition+2)

	// Then one leg stops and the other runs on, far enough for its own janitor
	// to unlink partition 5 — which takes both legs' kept packs with it.
	writeTrackFrom(t, session, trackV0, 5*testPartition+2, 11*testPartition)

	if _, _, err := memStore.Read(refFor(stalled, 1), 0); err == nil {
		t.Fatalf("position 0 of %s still reads back; this test's premise is that one leg's "+
			"eviction took the other leg's kept pack off the volume with it", stalled)
	}

	floors := memStore.RetainedFrom(channelA, 1)
	floor, claimed := floors[stalled]
	if !claimed {
		t.Fatalf("%s claims no retention floor at all; it wrote into this namespace, so the "+
			"renderers read one for it and this test has nothing to measure", stalled)
	}
	// The dropped packs held positions 0 to 3. A floor at or below the last of
	// them is a window advertised over bytes that are gone.
	if floor <= 3 {
		t.Errorf("%s reports a retention floor of %d over a volume whose packs for positions 0-3 "+
			"were unlinked by %s's eviction; both manifests list from that floor, so every "+
			"position under it is advertised and 404s (#119)", stalled, floor, trackV0)
	}
	for seg := int64(0); seg < floor; seg++ {
		if _, _, err := memStore.Read(refFor(stalled, 1), seg); err == nil {
			t.Errorf("position %d of %s is below the reported floor %d and still reads back; the "+
				"floor is costing depth rather than stating it", seg, stalled, floor)
		}
	}
}
