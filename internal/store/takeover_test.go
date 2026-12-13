//go:build unix

package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is #2264's hold, with two processes on one segdir as fence_test.go
// plays them: the running node packages and writes until it seals, and the
// taker packages beside it with its writes held.

func committed(t *testing.T, spill *Spill) []int64 {
	t.Helper()
	positions, err := spill.CommittedPositions(refA)
	if err != nil {
		t.Fatalf("CommittedPositions: %v", err)
	}
	return positions
}

// TestATakersHeldPacksAreWrittenPastWhatTheSealCommitted is the hold end to
// end: the taker's packs write nothing while held; the running node's seal
// commits its open pack, and what it packages after the seal is dropped once
// the taker answers; the taker's release writes only the positions past the
// newest the seal committed, so each position is on the volume once.
func TestATakersHeldPacksAreWrittenPastWhatTheSealCommitted(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	taker.Hold()

	put(t, running, 0, 8)
	put(t, taker, 3, 10)
	running.Settle()
	if got := committed(t, running); !slices.Equal(got, seq(0, testPartition)) {
		t.Fatalf("before the seal the volume holds %v, want the running node's one rolled pack", got)
	}
	if err := running.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	put(t, running, 8, 9) // rule b: it packages on until the answer
	if err := taker.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	if _, err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	running.Drop()
	put(t, running, 9, 10)
	if _, _, err := taker.commitOpenPacks(t.Context()); err != nil {
		t.Fatalf("committing the taker's packs: %v", err)
	}
	got := committed(t, taker)
	if !slices.Equal(got, seq(0, 10)) {
		t.Fatalf("the volume holds %v, want each of 0..9 once", got)
	}
}

// TestASealThatCannotCommitAnOpenPackFails is the user's decision of 2026-11-24:
// a running node whose open pack's commit fails at the seal (here its footer is
// fenced) is told so, and stays held for its caller to release and run on. A
// pack refused before the seal does not fail it (#2685, sealrefused_test.go).
func TestASealThatCannotCommitAnOpenPackFails(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	put(t, running, 0, 3)
	if _, err := terms.TakeTerm(channelA); err != nil { // another writer, so the commit is refused
		t.Fatal(err)
	}
	if err := running.Seal(t.Context()); err == nil {
		t.Fatal("Seal answered nil over a pack it could not commit")
	}
	if !running.holds() {
		t.Error("a failed seal left the tier unheld, so a write could land before its caller decides")
	}
}

// TestADroppedTierWritesNothingAndReleasesNothing is Drop: what was held and
// everything later is discarded, and a Release after it writes nothing.
func TestADroppedTierWritesNothingAndReleasesNothing(t *testing.T) {
	dir := t.TempDir()
	spill := newSpillWith(t, dir, 40*time.Second, 0, nil)
	spill.Hold()
	put(t, spill, 0, 7)
	spill.Drop()
	put(t, spill, 7, 12)
	if _, err := spill.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, _, err := spill.commitOpenPacks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := committed(t, spill); len(got) != 0 {
		t.Fatalf("a dropped tier wrote %v", got)
	}
}

// TestATakeoverSealCommitsEveryOpenPackOfAFiveChannelNode is #2359's shape on
// the takeover's seal: the same loop on the bound derived from the commits the
// run timed alone (no floor) commits all fifteen packs, so a taker is told 'S'.
func TestATakeoverSealCommitsEveryOpenPackOfAFiveChannelNode(t *testing.T) {
	spill := newSpillIn(t, t.TempDir())
	refs := trialShape(t, spill)
	rollTrialShape(t, spill, refs)

	bound, _, _ := spill.SealBound(0)
	ctx, cancel := context.WithTimeout(t.Context(), bound)
	defer cancel()
	if err := spill.Seal(ctx); err != nil {
		t.Fatalf("Seal within %v: %v", bound, err)
	}
	for _, ref := range refs {
		if got, err := spill.CommittedPositions(ref); err != nil || !slices.Equal(got, seq(0, testPartition+1)) {
			t.Errorf("after the seal %v holds %v, err=%v; want 0..%d committed", ref, got, err, testPartition)
		}
	}
}

// TestATakersRingYieldsOnlyThePositionsItCutUnlikeTheVolume is #2489's read
// side of rule (c). The running node commits 0..5 and seals; the taker's ring
// holds 3..7, with its own cut of 3 and the volume's of 4 and 5. Yield gives up
// 3 alone, after which the taker reads the volume's bytes there; 4 and 5, whose
// bytes are the volume's, and 6 and 7, past the seal, stay in its ring and
// read as it cut them.
func TestATakersRingYieldsOnlyThePositionsItCutUnlikeTheVolume(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	taker.Hold()
	ring := memoryOver(taker, 40*time.Second)
	session := openSession(t, ring, 0)
	ours := func(seg int64) []byte { return append(bytesFor(seg), 0xEE) }
	cut := map[int64][]byte{3: ours(3), 4: bytesFor(4), 5: bytesFor(5), 6: ours(6), 7: ours(7)}
	for seg := int64(3); seg <= 7; seg++ {
		if err := session.AppendChunk(trackV0, seg, cut[seg]); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	put(t, running, 0, 6)
	if err := running.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	yielded, err := ring.Yield()
	if err != nil {
		t.Fatalf("Yield: %v", err)
	}
	if want := map[api.TrackRef][]int64{refA: {3}}; !maps.EqualFunc(dropped(yielded), want, slices.Equal) {
		t.Errorf("Yield gave up %v, want %v: only the position the taker cut unlike the volume", yielded, want)
	}
	if got := ring.SegmentNumbers(refA); !slices.Equal(got, []int64{4, 5, 6, 7}) {
		t.Errorf("the taker's ring holds %v after Yield, want 4..7", got)
	}
	cut[3] = bytesFor(3)
	for seg, want := range cut {
		if got := readWhole(t, ring, seg); !bytes.Equal(got, want) {
			t.Errorf("the taker reads %x at %d after Yield, want %x", got, seg, want)
		}
	}
}

// dropped is the positions Yield gave up, per track that gave any up.
func dropped(yielded Yielded) map[api.TrackRef][]int64 {
	positions := map[api.TrackRef][]int64{}
	for ref, track := range yielded {
		if len(track.Dropped) > 0 {
			positions[ref] = track.Dropped
		}
	}
	return positions
}

// takerOverTwoTracks is a taker whose ring holds its own cut of position 3 on
// tracks v0 and v1, beside a running node that committed 0..9 of each (two
// packs, 0..4 and 5..9) and sealed. The dir is the volume's.
func takerOverTwoTracks(t *testing.T) (*Memory, string) {
	t.Helper()
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	taker.Hold()
	ring := memoryOver(taker, 40*time.Second)
	session := openSession(t, ring, 0)
	for _, track := range []api.TrackID{trackV0, "v1"} {
		if err := session.AppendChunk(track, 3, append(bytesFor(3), 0xEE)); err != nil {
			t.Fatalf("AppendChunk: %v", err)
		}
		if err := session.CompleteSegment(track, 3); err != nil {
			t.Fatalf("CompleteSegment: %v", err)
		}
		for seg := int64(0); seg < 2*testPartition; seg++ {
			if err := running.Put(refFor(track, 1), seg, bytesFor(seg)); err != nil {
				t.Fatalf("Put(%s, %d): %v", track, seg, err)
			}
		}
	}
	if err := running.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	return ring, dir
}

// TestYieldSkipsANamespaceSweptWhileItReadsTheVolume is #2491's review F3:
// Yield reads the volume with the ring's lock released, and a sweep that
// releases a namespace then (partition.go's sweepStaleLocked and
// SweepRemoved) leaves a track Yield listed with no namespace. Yield skips it
// rather than panicking. Each track's pack of 0..4 is a FIFO here, so the read
// of 3 waits until the test opens it, which is the moment both namespaces go;
// the FIFO then closes empty, which reads as a pack still being written: a miss.
func TestYieldSkipsANamespaceSweptWhileItReadsTheVolume(t *testing.T) {
	ring, dir := takerOverTwoTracks(t)
	var fifos []string
	for _, track := range []api.TrackID{trackV0, "v1"} {
		path := filepath.Join(dir, string(channelA), "1", string(track), "0.pack")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}
		fifos = append(fifos, path)
	}

	yielded := make(chan error, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				yielded <- fmt.Errorf("Yield panicked: %v", r)
			}
		}()
		_, err := ring.Yield()
		yielded <- err
	}()
	opened := make(chan *os.File, len(fifos))
	for _, path := range fifos {
		go func() {
			if writer, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil { //nolint:gosec // a path this test built
				opened <- writer
			}
		}()
	}
	// A FIFO made where a regular file was just written can be opened for
	// reading by an outside process too, an on-access file scanner, 1-62 ms
	// after (#2491's review r2 N4). So a Yield that never reads can still free
	// a writer: the select below catches such a Yield because it answers in
	// microseconds, first, but that is a race in principle.
	var first *os.File
	select {
	case first = <-opened: // Yield is reading one track's pack, its lock released
	case err := <-yielded:
		for _, path := range fifos { // free both writers
			if reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // a path this test built
				defer reader.Close() //nolint:errcheck // a read end of a test's FIFO
			}
		}
		t.Fatalf("Yield answered %v without reading the volume, want it to read 0..4 of each track", err)
	}
	ring.mu.Lock()
	clear(ring.tracks)
	ring.mu.Unlock()
	_ = first.Close()

	if err := <-yielded; err != nil {
		t.Fatal(err)
	}
	// Free the other track's writer, which no read ever met.
	for _, path := range fifos {
		if reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0); err == nil { //nolint:gosec // a path this test built
			defer reader.Close() //nolint:errcheck // a read end of a test's FIFO
		}
	}
	_ = (<-opened).Close()
}

// TestAVolumeThatDoesNotReadLeavesTheRingAsItWas is #2491's review F5: a read
// of the volume that fails other than as a miss ends the takeover
// (cmd/open-origin/takeover.go), and Yield answers it before it drops anything,
// so the ring is the taker's as it cut it. v0's pack of 0..4 is a directory
// here, which does not read; v1's 3, which the taker cut unlike the volume and
// would otherwise give up, stays.
func TestAVolumeThatDoesNotReadLeavesTheRingAsItWas(t *testing.T) {
	ring, dir := takerOverTwoTracks(t)
	path := filepath.Join(dir, string(channelA), "1", string(trackV0), "0.pack")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}

	yielded, err := ring.Yield()
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Yield answered %v over a pack that does not read, want an error that is not a miss", err)
	}
	if len(yielded) != 0 {
		t.Errorf("Yield gave up %v with its error, want nothing", yielded)
	}
	for _, track := range []api.TrackID{trackV0, "v1"} {
		if got := ring.SegmentNumbers(refFor(track, 1)); !slices.Equal(got, []int64{3}) {
			t.Errorf("the ring holds %v of %s after a failed Yield, want 3 as the taker cut it", got, track)
		}
	}
}

// TestAPositionTheVolumeListsButDoesNotReadStaysTheTakers is #2491's review
// r2 N1: a committed position whose read misses, as one a sweep at the
// window's tail removes between CommittedPositions and Get, stays in the ring,
// so the taker serves its own cut and FromVolume does not name it: its
// concealment row stays with the bytes it describes. v0's pack of 0..4 is
// renamed to a partition whose name does not hold them, so CommittedPositions,
// which reads every pack's index, lists 0..4 and Get, which opens by name,
// misses. v1's 3 is given up as before.
func TestAPositionTheVolumeListsButDoesNotReadStaysTheTakers(t *testing.T) {
	ring, dir := takerOverTwoTracks(t)
	track := filepath.Join(dir, string(channelA), "1", string(trackV0))
	if err := os.Rename(filepath.Join(track, "0.pack"), filepath.Join(track, "2.pack")); err != nil {
		t.Fatal(err)
	}

	yielded, err := ring.Yield()
	if err != nil {
		t.Fatalf("Yield: %v", err)
	}
	if yielded.FromVolume(refA, 3) {
		t.Error("FromVolume names v0's 3, a position the volume lists but does not read: the taker serves its own cut there")
	}
	if !yielded.FromVolume(refFor("v1", 1), 3) {
		t.Error("FromVolume does not name v1's 3, which the taker gave up")
	}
	if got := readWhole(t, ring, 3); !bytes.Equal(got, append(bytesFor(3), 0xEE)) {
		t.Errorf("the taker reads %x at v0's 3 after Yield, want its own cut", got)
	}
}

// TestYieldNamesThePositionsTheTakerServesFromTheVolume is #2491's review
// blocking 2 and F4: a taker's log withdraws its held concealed row for each
// position FromVolume names (cmd/open-origin/takeover.go), so it names exactly
// those whose served bytes are the running node's cut. The running node
// committed 0..8 but 5, and sealed; the taker cut 2 alike, 3 unlike, its own 5,
// and 8, still growing at Yield, and never held the rest.
func TestYieldNamesThePositionsTheTakerServesFromTheVolume(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	taker.Hold()
	ring := memoryOver(taker, 40*time.Second)
	session := openSession(t, ring, 0)
	ours := func(seg int64) []byte { return append(bytesFor(seg), 0xEE) }
	for _, seg := range []int64{2, 3, 5} {
		data := ours(seg)
		if seg == 2 {
			data = bytesFor(seg)
		}
		if err := session.AppendChunk(trackV0, seg, data); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	if err := session.AppendChunk(trackV0, 8, ours(8)); err != nil {
		t.Fatalf("AppendChunk(8): %v", err)
	}
	put(t, running, 0, 5)
	put(t, running, 6, 9)
	if err := running.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	yielded, err := ring.Yield()
	if err != nil {
		t.Fatalf("Yield: %v", err)
	}
	if got := ring.SegmentNumbers(refA); !slices.Equal(got, []int64{2, 5, 8}) {
		t.Errorf("the taker's ring holds %v after Yield, want 2, 5 and 8: only 3 given up", got)
	}
	for seg, want := range map[int64]bool{
		0: true, 1: true, 4: true, 6: true, 7: true, // (c) held by the volume, never in the ring
		2: false, // alike: the ring's copy is the volume's (#2490's review B2)
		3: true,  // given up
		5: false, // (a) the volume lacks it: the taker serves its own
		8: false, // (b) growing at Yield: the ring keeps the taker's cut (F4)
		9: false, // past the volume's top
	} {
		if got := yielded.FromVolume(refA, seg); got != want {
			t.Errorf("FromVolume(%d) = %v, want %v", seg, got, want)
		}
	}
	if yielded.FromVolume(refFor("v1", 1), 3) {
		t.Error("FromVolume names a position on a track Yield never saw")
	}
}

// TestYieldWithNoVolumeKeepsTheRing is #2491's review nit: a ring with no
// durable tier under it has no committed bytes to yield to, so Yield gives up
// nothing and names nothing served from a volume.
func TestYieldWithNoVolumeKeepsTheRing(t *testing.T) {
	ring := NewMemory(Options{Retention: fixedRetention(Retention{Window: 40 * time.Second, SegmentDuration: testD})})
	session := openSession(t, ring, 0)
	if err := session.AppendChunk(trackV0, 3, bytesFor(3)); err != nil {
		t.Fatalf("AppendChunk: %v", err)
	}
	if err := session.CompleteSegment(trackV0, 3); err != nil {
		t.Fatalf("CompleteSegment: %v", err)
	}
	yielded, err := ring.Yield()
	if err != nil || len(yielded) != 0 {
		t.Errorf("Yield with no volume = %v, %v, want nothing", yielded, err)
	}
	if yielded.FromVolume(refA, 3) {
		t.Error("FromVolume names a position with no volume under the ring")
	}
	if got := ring.SegmentNumbers(refA); !slices.Equal(got, []int64{3}) {
		t.Errorf("the ring holds %v after Yield, want 3", got)
	}
}

// packSpan is how many partitions channelA's v0 packs on the volume span, from
// the lowest partition to the highest, read by name with the tier's own parse:
// the reading check 7 of the field trial takes of a live segdir (#2506).
func packSpan(t *testing.T, dir string) int64 {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, string(channelA), "1", string(trackV0)))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	var lo, hi int64 = 1 << 62, -1
	for _, entry := range entries {
		if partition, _, ok := packFileName(entry); ok {
			lo, hi = min(lo, partition), max(hi, partition)
		}
	}
	return max(0, hi-lo+1)
}

// takeoverChain is #2500's short runs as takeovers: four runs, each two
// partitions long and so younger than the window, each handing over to a taker
// that packaged the last three positions beside it, held. crossed is how many
// partition boundaries the taker's ring crosses between the running node's seal
// and the taker's reclaim, the one stretch ageKept cannot age: the taker's kept
// list is empty until its reclaim. The running node packages nothing after its
// seal here, the wider case: a post-seal roll of its own ages its kept packs
// further. It answers the widest span read after every position either process
// wrote, every roll included.
func takeoverChain(t *testing.T, window time.Duration, crossed int64) (worst int64) {
	t.Helper()
	dir := t.TempDir()
	terms := newSharedTerms()
	start := func() (*Spill, *Memory, api.SegmentWriteSession) {
		spill := newSpillWith(t, dir, window, 0, nil)
		spill.FenceWith(terms)
		ring := memoryOver(spill, window)
		return spill, ring, openSession(t, ring, 0)
	}
	write := func(session api.SegmentWriteSession, from, to int64) {
		for seg := from; seg < to; seg++ {
			writeSegmentsFrom(t, session, seg, seg+1)
			worst = max(worst, packSpan(t, dir))
		}
	}

	running, _, session := start()
	if _, err := running.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	at := int64(2)
	for range 4 {
		handover := at + 2*testPartition
		write(session, at, handover)
		taker, ring, next := start()
		taker.Hold()
		write(next, handover-3, handover)
		if err := running.Seal(t.Context()); err != nil {
			t.Fatalf("Seal: %v", err)
		}
		at = handover
		if crossed > 0 {
			at = (partitionOf(handover, testPartition)+crossed)*testPartition + 1
		}
		write(next, handover, at)
		if _, err := taker.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
			t.Fatalf("the taker's ReclaimPreviousRuns: %v", err)
		}
		if err := taker.TakeTerm(channelA); err != nil {
			t.Fatal(err)
		}
		if _, err := ring.Yield(); err != nil {
			t.Fatalf("Yield: %v", err)
		}
		if _, err := taker.Release(); err != nil {
			t.Fatalf("Release: %v", err)
		}
		running.Drop()
		worst = max(worst, packSpan(t, dir))
		running, session = taker, next
	}
	write(session, at, at+6*testPartition)
	return worst
}

// TestThePackSpanAcrossTakeoversIsResidentPlusTheRollsBeforeTheReclaim is the
// bound check 7 of the field trial grades a segdir against (#2506, D-2506-C7).
// Read after every position, rolls included, a track's packs span resident
// partitions, since a roll unlinks before the new partition's first pack is
// written, and across a takeover one more for each partition boundary the
// taker's ring crosses between the seal and its reclaim, until its next roll:
// resident + crossed, reached, so the case is an equality.
func TestThePackSpanAcrossTakeoversIsResidentPlusTheRollsBeforeTheReclaim(t *testing.T) {
	const window = 3 * testPartition * testD
	resident := residentPartitions(window, testD, testPartition)
	for crossed := range int64(3) {
		t.Run(fmt.Sprintf("%d rolls between the seal and the reclaim", crossed), func(t *testing.T) {
			if got, want := takeoverChain(t, window, crossed), resident+crossed; got != want {
				t.Errorf("the packs spanned up to %d partitions, want %d (resident %d)", got, want, resident)
			}
		})
	}
}

// TestAHeldTiersRollUnlinksNoKeptPackAndTheFirstRollAfterTheReleaseDoes is
// #2568: a held tier unlinks nothing, a roll's age-out of the kept packs
// (ageKept, #2500) included, since the process it is held for may still serve
// them. The age-out is not lost: the first roll after the release unlinks every
// kept pack below its edge, the ones a held roll passed over with them.
//
// window = 3 partitions, so resident = 4 and diskKeepFrom = current - 3.
func TestAHeldTiersRollUnlinksNoKeptPackAndTheFirstRollAfterTheReleaseDoes(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 1, 4)
	track := filepath.Join(dir, string(channelA), "1", string(trackV0))
	first, second := filepath.Join(track, "0"+packSuffix), filepath.Join(track, "1"+packSuffix)

	const window = 3 * testPartition * testD
	taker := newSpillWith(t, dir, window, 0, nil)
	taker.Hold()
	if _, err := taker.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	session := openSession(t, memoryOver(taker, window), 0)

	// Partition 4, held: diskKeepFrom 1 puts the kept partition 0 past the window.
	writeSegmentsFrom(t, session, 2*testPartition, 5*testPartition)
	taker.Settle()
	if !exists(t, first) {
		t.Fatal("a held tier's roll unlinked the kept pack at partition 0, which the process the " +
			"tier is held for may still serve")
	}

	if _, err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	// Partition 5, released: diskKeepFrom 2, so the roll's age-out takes partition 0,
	// which the held roll passed over, and partition 1.
	writeSegmentsFrom(t, session, 5*testPartition, 6*testPartition)
	taker.Settle()
	for _, pack := range []string{first, second} {
		if exists(t, pack) {
			t.Errorf("the kept pack %s is still on the volume at the first roll after the release "+
				"(diskKeepFrom 2): the age-out a held roll skipped was lost", filepath.Base(pack))
		}
	}
	if got, want := taker.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d", got, want)
	}
}

// TestAHeldTiersIdleChannelKeepsItsPacksAndTheyLeaveOneWindowAfterTheRelease is
// #2575: a held tier unlinks nothing, the idle sweep (dropIdleKept, #661)
// included. A channel that holds no namespace keeps its kept packs however long
// the hold lasts, since the process the tier is held for may still serve them,
// and its idle clock starts after the release, so they leave one window after it.
func TestAHeldTiersIdleChannelKeepsItsPacksAndTheyLeaveOneWindowAfterTheRelease(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, testPartition)
	const window = 3 * testPartition * testD
	taker := newSpillWith(t, dir, window, 0, nil)
	taker.Hold()
	if _, err := taker.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	kept := taker.quotaTotal()
	if kept == 0 {
		t.Fatal("the taker's sweep kept nothing; the case needs a kept pack")
	}
	memory := memoryOver(taker, window)

	start := time.Date(2026, time.December, 7, 12, 0, 0, 0, time.UTC)
	memory.SweepRemoved(start)
	memory.SweepRemoved(start.Add(10 * window))
	if total, volume := taker.quotaTotal(), onTheVolume(t, dir); total != kept || volume != kept {
		t.Fatalf("ten windows into the hold the quota counts %d and the volume holds %d, want the kept %d: "+
			"a held tier unlinked an idle channel's packs, which the process it is held for may still serve",
			total, volume, kept)
	}

	if _, err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	released := start.Add(11 * window)
	memory.SweepRemoved(released)
	memory.SweepRemoved(released.Add(window - time.Nanosecond))
	if total := taker.quotaTotal(); total != kept {
		t.Fatalf("inside the first window after the release the quota counts %d, want the kept %d: "+
			"the idle clock ran while the tier was held", total, kept)
	}
	memory.SweepRemoved(released.Add(window))
	if total, volume := taker.quotaTotal(), onTheVolume(t, dir); total != 0 || volume != 0 {
		t.Errorf("one window after the release the quota counts %d and the volume holds %d, want 0 and 0",
			total, volume)
	}
}

// TestAHeldTakersSweepUnlinksNothingAndATakeBackFindsEveryPack is #2683's
// criterion 1, the self-review's M1: a taker's start-up sweep runs on a held
// tier, after the running node's seal and before the answer, and its config
// lacks channel A. The takeover is taken back: the taker drops and the running
// node releases and runs on, over every pack and record it had (user,
// 2026-12-10: book only until release).
func TestAHeldTakersSweepUnlinksNothingAndATakeBackFindsEveryPack(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	if _, err := running.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatal(err)
	}
	session := openSession(t, memoryOver(running, 40*time.Second), 0)
	if err := running.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1,
		Grid: api.GridConfig{SegmentDuration: 2, Timescale: 1}}); err != nil {
		t.Fatal(err)
	}
	writeSegmentsFrom(t, session, 0, 3*testPartition+2) // partitions 0..2 rolled and committed
	running.Settle()
	if err := running.Seal(t.Context()); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	taker.Hold()
	done, err := taker.ReclaimPreviousRuns([]api.ChannelID{channelB}) // the taker's config: A is gone
	if err != nil {
		t.Fatalf("the held sweep: %v", err)
	}
	if done.Packs != 0 || done.Bytes != 0 {
		t.Errorf("the held sweep says it unlinked %d packs of %d bytes, want none until the release",
			done.Packs, done.Bytes)
	}

	// The take-back: the taker drops what it booked, the running node runs on.
	taker.Drop()
	if _, err = taker.Release(); err != nil {
		t.Fatalf("the taker's Release after its Drop: %v", err)
	}
	if _, err = running.Release(); err != nil {
		t.Fatalf("the running node's Release: %v", err)
	}
	ref := refFor(trackV0, 1)
	for _, seg := range []int64{1, 6, 11} {
		if _, err = running.Get(ref, seg); err != nil {
			t.Errorf("after the take-back the running node's Get(%d) = %v, want its committed segment: "+
				"the held taker's sweep unlinked a pack the running node serves", seg, err)
		}
	}
	if _, found, recErr := running.ConfigurationRecord(channelA); !found || recErr != nil {
		t.Errorf("after the take-back channel A's record found=%v err=%v, want it there", found, recErr)
	}
}

// TestAHeldTakersBookedRemovalsHappenAtItsRelease is #2683's criterion 2: what
// a held sweep booked, a removed channel's pack, record and directories and a
// configured channel's footerless pack, is unlinked and recovered by the
// release, and Reclaimed and the recovery series say so then, not before.
func TestAHeldTakersBookedRemovalsHappenAtItsRelease(t *testing.T) {
	order := []int64{5, 6, 7}
	segments := map[int64][]byte{}
	for _, seg := range order {
		segments[seg] = gridSegment(t, seg, 8)
	}
	raw, _ := footerlessPack(t, segments, order)

	dir := t.TempDir()
	markSegDir(t, dir)
	footerless := packPathIn(dir, order[0]/testPartition)
	if err := os.MkdirAll(filepath.Dir(footerless), spillDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(footerless, raw, spillFileMode); err != nil {
		t.Fatal(err)
	}
	removedBytes := seedCommittedPack(t, dir, string(channelB), "1", string(trackV0), 0, 4)
	removed := filepath.Join(dir, string(channelB))
	record := filepath.Join(removed, configurationRecordName)
	if err := os.WriteFile(record, []byte("{}"), spillFileMode); err != nil {
		t.Fatal(err)
	}

	counter := &recoveryCounter{recordingReporter: newRecordingReporter()}
	taker := newSpillWith(t, dir, time.Minute, 0, counter)
	taker.Hold()
	if _, err := taker.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("the held sweep: %v", err)
	}
	if !exists(t, record) || !exists(t, filepath.Join(removed, "1", string(trackV0), "0"+packSuffix)) {
		t.Fatal("the held sweep unlinked the removed channel's pack or record before the release")
	}
	if now, err := os.ReadFile(footerless); err != nil || !bytes.Equal(now, raw) {
		t.Fatalf("the held sweep changed the footerless pack before the release (err %v)", err)
	}
	if counter.recovered != 0 {
		t.Fatalf("the recovery series counted %d segments before the release recovered any", counter.recovered)
	}

	if _, err := taker.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	done, err := taker.Reclaimed()
	if err != nil {
		t.Fatalf("Reclaimed: %v", err)
	}
	if done.Packs != 1 || done.Bytes != removedBytes || done.Unfinished != 1 || done.Recovered != len(order) {
		t.Errorf("Reclaimed = %+v, want 1 pack of %d bytes unlinked and 1 unfinished pack of %d segments recovered",
			done, removedBytes, len(order))
	}
	if counter.recovered != len(order) {
		t.Errorf("after the release the recovery series counted %d segments, want %d", counter.recovered, len(order))
	}
	if exists(t, removed) {
		t.Error("after the release the removed channel's directory is still on the volume")
	}
	assertRecovered(t, taker, footerless, segments, order)
	// Its own channel's, ch-a's, not the last one the walk entered (#2697 review B1).
	if !taker.Unfinished(refFor(trackV0, 1)) {
		t.Error("after the release Unfinished(ch-a/1/v0) = false: the recovered pack is kept under another channel")
	}
	if got, want := taker.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d", got, want)
	}
	if again, _ := taker.Reclaimed(); again != (Reclamation{}) {
		t.Errorf("a second Reclaimed = %+v, want it handed over once", again)
	}
}

// TestAnEvictionAHeldTierPassedOverIsMadeAtTheRelease is #2688: the janitor
// hands each partition that left the window to EvictPartition once, so one a
// held tier passes over, a running node's ring rolling between its seal and a
// take-back, must be unlinked at the release, or it stays on the volume and
// the quota for the rest of the process's life.
func TestAnEvictionAHeldTierPassedOverIsMadeAtTheRelease(t *testing.T) {
	const window = 4 * testPartition * testD
	run := func(takenBack bool) (*Spill, string) {
		dir := t.TempDir()
		running := newSpillWith(t, dir, window, 0, nil)
		if _, err := running.ReclaimPreviousRuns(nil); err != nil {
			t.Fatalf("ReclaimPreviousRuns: %v", err)
		}
		session := openSession(t, memoryOver(running, window), 0)
		writeSegmentsFrom(t, session, 0, 4*testPartition)
		if takenBack {
			if err := running.Seal(t.Context()); err != nil {
				t.Fatalf("Seal: %v", err)
			}
		}
		// Two rolls, held in the taken-back run.
		writeSegmentsFrom(t, session, 4*testPartition, 6*testPartition)
		running.Settle()
		if takenBack {
			if _, err := running.Release(); err != nil {
				t.Fatalf("Release: %v", err)
			}
		}
		writeSegmentsFrom(t, session, 6*testPartition, 14*testPartition)
		running.Settle()
		return running, dir
	}

	_, neverHeld := run(false)
	running, dir := run(true)
	want := packsUnder(t, filepath.Dir(packPathIn(neverHeld, 0)))
	if got := packsUnder(t, filepath.Dir(packPathIn(dir, 0))); !slices.Equal(got, want) {
		t.Errorf("after a take-back the volume holds packs %v, want %v as a run never held does: "+
			"an eviction the held tier passed over was never made", got, want)
	}
	if got, want := running.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d", got, want)
	}
}
