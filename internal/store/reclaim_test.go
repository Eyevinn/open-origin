package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the crash-recovery sweep itself: what a footer-less
// (SIGKILL-truncated) pack under a configured channel gets unlinked, what a
// committed pack — whether under a configured, unconfigured, or unmarked
// segdir — gets kept and re-credited against the quota, that a kept pack
// still ages out under the ordinary window/eviction policy rather than
// pinning bytes forever, and that a second sweep of the same volume refuses
// instead of double-counting. cmd/open-origin's reclaim_test.go (same
// basename) is the composition root's half: the startup log sentence each of
// these outcomes must produce, so an operator reading one line knows which
// of "reclaimed", "kept", or "left alone" actually happened.

// seedPreviousRun writes what a crash left on the volume: a marked segdir
// holding one channel's *footer-less* packs under one ConfigID — the file a
// SIGKILL mid-partition reliably produces, which is also the only kind of pack
// the sweep is still allowed to delete out of a configured channel.
//
// The paths are spelt out rather than asked of packPath, for the reason
// packPathIn already gives: the layout is what is under test, and a helper that
// asked the implementation where the files go would agree with any shape the
// sweep happens to match, including a wrong one.
func seedPreviousRun(t *testing.T, dir, channel, configID, track string, partitions ...int64) int64 {
	t.Helper()

	markSegDir(t, dir)
	var bytes int64
	for _, partition := range partitions {
		path := filepath.Join(dir, channel, configID, track, strconv.FormatInt(partition, 10)+packSuffix)
		if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
			t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
		}
		// Distinguishable lengths, so a reclamation that removed a different
		// file than it counted cannot add up to the same total.
		body := make([]byte, 64+partition)
		if err := os.WriteFile(path, body, spillFileMode); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
		bytes += int64(len(body))
	}
	return bytes
}

// seedCommittedPack writes what a previous process left on the volume when its
// partition *rolled*: media, index, footer and mfra, in the layout packPath
// produces, holding positions [partition*testPartition, +count).
//
// The bytes are laid out with encodePackTail rather than by hand, which is the
// opposite choice from the paths around it and is
// deliberate. The path is what the sweep matches, so spelling it out is what
// keeps the test from agreeing with a wrong layout; the footer is what a
// *reader* parses, and a hand-rolled copy of it here would test this file's
// idea of a commit record rather than the tier's.
func seedCommittedPack(t *testing.T, dir, channel, configID, track string, partition, count int64) int64 {
	t.Helper()

	markSegDir(t, dir)
	var media []byte
	var index []packEntry
	for i := int64(0); i < count; i++ {
		seg := partition*testPartition + i
		body := bytesFor(seg)
		index = append(index, packEntry{seg: seg, offset: int64(len(media)), length: int64(len(body))})
		media = append(media, body...)
	}
	encoded, commit := encodePackTail(index, int64(len(media)), nil)

	path := filepath.Join(dir, channel, configID, track, strconv.FormatInt(partition, 10)+packSuffix)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		t.Fatalf("MkdirAll(%s): %v", filepath.Dir(path), err)
	}
	whole := slices.Concat(media, encoded, commit)
	if err := os.WriteFile(path, whole, spillFileMode); err != nil {
		t.Fatalf("WriteFile(%s): %v", path, err)
	}
	return int64(len(whole))
}

// markSegDir writes the marker a previous open-origin run would have left.
func markSegDir(t *testing.T, dir string) {
	t.Helper()

	if err := os.MkdirAll(dir, spillDirMode); err != nil {
		t.Fatalf("MkdirAll(%s): %v", dir, err)
	}
	if err := os.WriteFile(filepath.Join(dir, segDirMarker), []byte(segDirMarkerText), spillFileMode); err != nil {
		t.Fatalf("writing the marker: %v", err)
	}
}

// volumeBytes is what the directory tree actually occupies, counted by walking
// it. The sweep's own Bytes figure is a claim; this is the measurement that
// makes it one worth believing.
func volumeBytes(t *testing.T, dir string) int64 {
	t.Helper()

	var total int64
	err := filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return infoErr
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", dir, err)
	}
	return total
}

func newSpillIn(t *testing.T, dir string) *Spill {
	t.Helper()

	return newSpillWith(t, dir, 40*time.Second, 0, nil)
}

// newSpillWith is a tier over a directory that already has content, which is
// what every restart is. The window and the quota are arguments because the two
// questions a kept pack raises — does it age out, and does it count — are
// answered by those two numbers and nothing else.
func newSpillWith(t *testing.T, dir string, window time.Duration, quota int64, reporter Reporter) *Spill {
	t.Helper()

	spill, err := NewSpill(SpillOptions{
		Dir:       dir,
		Quota:     quota,
		Retention: fixedRetention(Retention{Window: window, SegmentDuration: testD}),
		Reporter:  reporter,
	})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	return spill
}

// memoryOver puts a hot tier in front of a tier that has already swept, which a
// composition root does in that order and no test helper otherwise can: spilling
// builds both at once, so it can only ever start on an empty volume.
func memoryOver(spill *Spill, window time.Duration) *Memory {
	return NewMemory(Options{
		WriteThrough: spill,
		Retention:    fixedRetention(Retention{Window: window, SegmentDuration: testD}),
	})
}

// quotaTotal reads the number the quota is enforced against, under the lock
// that owns it. It is defined here rather than on the tier because nothing in
// the product asks the question — the quota is checked inside Put, where the
// number already is — and a getter shipped for a test's benefit is a getter the
// next reader has to work out the intended caller for.
func (s *Spill) quotaTotal() int64 {
	s.Settle()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

// onTheVolume is what segdir holds excluding the marker — the number the tier's
// own total is a claim about. Every assertion below that compares the two is
// asking the question the original defect answered wrongly: does this node's
// idea of how full the volume is match the volume.
func onTheVolume(t *testing.T, dir string) int64 {
	t.Helper()

	return volumeBytes(t, dir) - int64(len(segDirMarkerText))
}

func exists(t *testing.T, path string) bool {
	t.Helper()

	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Lstat(%s): %v", path, err)
	}
	return err == nil
}

// TestAPreviousRunsPacksAreReclaimedAndTheVolumeIsSmaller is the defect itself:
// a restart used to leave a whole window of media addressable by nothing and
// counted by no quota. The measurement is the volume, not the counter — a
// Reclamation reporting bytes it did not free would pass an assertion against
// its own arithmetic.
func TestAPreviousRunsPacksAreReclaimedAndTheVolumeIsSmaller(t *testing.T) {
	dir := t.TempDir()
	seeded := seedPreviousRun(t, dir, "ch-a", "1", "v0", 0, 1, 2)
	before := volumeBytes(t, dir)

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns(nil)
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Packs != 3 {
		t.Errorf("reclaimed %d packs, want 3", done.Packs)
	}
	if done.Bytes != seeded {
		t.Errorf("reclaimed %d bytes, want %d", done.Bytes, seeded)
	}
	if after := volumeBytes(t, dir); after != before-seeded {
		t.Errorf("the volume holds %d bytes, want %d — the sweep counted more than it unlinked",
			after, before-seeded)
	}
	// The namespace directories go with the packs. A tree of empty directories
	// per Configuration is not a quota problem, but it is a directory an
	// operator has to read past for every restart the node ever had.
	if exists(t, filepath.Join(dir, "ch-a")) {
		t.Error("the channel directory survived an emptied namespace")
	}
	if !exists(t, filepath.Join(dir, segDirMarker)) {
		t.Error("the marker was removed; the next start would adopt this directory instead of reclaiming it")
	}
}

// TestReclamationRefusesOnceTheTierHasWritten is the test that matters most,
// and it is about ordering rather than about matching: the sweep's whole safety
// argument is that nothing on the volume is claimed, and that is only true
// before the tier writes. Run it a moment later and it deletes the media the
// node is serving.
//
// The guard is checked here rather than trusted to the composition root's
// statement order, because an ordering that is only true at one call site is one
// refactor away from not being true at all.
func TestReclamationRefusesOnceTheTierHasWritten(t *testing.T) {
	memStore, spill, dir := spilling(t, 40*time.Second, 0, nil)
	markSegDir(t, dir)
	writeSegments(t, openSession(t, memStore, 0), 3*testPartition)

	pack := packPathIn(dir, 0)
	if !exists(t, pack) {
		t.Fatalf("the live channel wrote no pack at %s; this test proves nothing", pack)
	}

	done, err := spill.ReclaimPreviousRuns(nil)
	if err == nil {
		t.Fatal("reclaiming after the tier had written succeeded, want a refusal")
	}
	if done.Packs != 0 || done.Bytes != 0 {
		t.Errorf("a refused sweep reported %d packs and %d bytes removed, want none", done.Packs, done.Bytes)
	}
	if !exists(t, pack) {
		t.Fatal("the live channel's pack was unlinked by a startup sweep")
	}
	// The bytes, not only the file: a truncated pack would still exist.
	for seg := int64(0); seg < testPartition; seg++ {
		if got, want := readWhole(t, memStore, seg), bytesFor(seg); string(got) != string(want) {
			t.Fatalf("segment %d read back %q, want %q — the sweep damaged a live pack", seg, got, want)
		}
	}
}

// TestACommittedPackSurvivesTheSweepAndReadsBackByteIdentically is the defect
// the SIGKILL live test measured, in one hermetic pass.
//
// The first version of this sweep deleted every pack a previous run left,
// arguing that a pack is addressable only through the Configuration that wrote
// it. It is not: Get computes packPath, opens the file and parses the footer off
// the volume, with no cross-run index to lose — so a committed pack written by
// another process is media this one can serve, and deleting it is throwing away
// a window of DVR depth a client has already been told it can seek into.
//
// The assertion is the bytes and not the file. A pack that survived the sweep
// and read back as the wrong segment, or short, would pass an existence check
// and fail the only thing a viewer cares about.
func TestACommittedPackSurvivesTheSweepAndReadsBackByteIdentically(t *testing.T) {
	dir := t.TempDir()
	const count = 4
	size := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, count)

	spill := newSpillIn(t, dir)
	done, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Packs != 0 || done.Bytes != 0 {
		t.Errorf("the sweep unlinked %d packs (%d bytes) from a configured channel's committed media",
			done.Packs, done.Bytes)
	}
	if done.Kept != 1 || done.KeptBytes != size {
		t.Errorf("Kept = %d packs / %d bytes, want 1 / %d", done.Kept, done.KeptBytes, size)
	}
	for seg := int64(0); seg < count; seg++ {
		got, getErr := spill.Get(refFor(trackV0, 1), seg)
		if getErr != nil {
			t.Fatalf("segment %d after the sweep: %v — a committed pack was not readable by the next run", seg, getErr)
		}
		if want := bytesFor(seg); string(got) != string(want) {
			t.Fatalf("segment %d read back %q, want %q", seg, got, want)
		}
	}
}

// TestAFooterlessPackIsUnlinkedEvenUnderAConfiguredChannel is the other half of
// the same pass, and the half the first version already had right. A pack with
// no footer is a crash mid-partition: Get finds no magic and answers
// ErrNotFound, so no client can ever be served a byte of it, and Decision 13
// says the answer is an unlink rather than a repair pass. Keeping the channel's
// committed media must not turn into keeping its debris.
func TestAFooterlessPackIsUnlinkedEvenUnderAConfiguredChannel(t *testing.T) {
	dir := t.TempDir()
	committed := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	seedPreviousRun(t, dir, string(channelA), "1", string(trackV0), 1)

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Packs != 1 {
		t.Errorf("reclaimed %d packs, want 1 — the footerless one", done.Packs)
	}
	if done.Kept != 1 || done.KeptBytes != committed {
		t.Errorf("Kept = %d packs / %d bytes, want 1 / %d", done.Kept, done.KeptBytes, committed)
	}
	if exists(t, filepath.Join(dir, string(channelA), "1", string(trackV0), "1"+packSuffix)) {
		t.Error("the footerless pack survived: it is a file no reader can address and no janitor would unlink")
	}
	if !exists(t, filepath.Join(dir, string(channelA), "1", string(trackV0), "0"+packSuffix)) {
		t.Error("the committed pack went with it")
	}
	if got := onTheVolume(t, dir); got != committed {
		t.Errorf("the volume holds %d bytes, want %d — only the committed pack", got, committed)
	}
}

// TestAnUnconfiguredChannelsCommittedPacksAreStillDeleted is the direction that
// frees a volume, and the one place a committed pack is still destroyed: an
// operator who removed a channel from the file has said its media is finished,
// and no session will ever open that namespace to claim it. Without this the
// sweep would have no way to release anything a clean shutdown left behind.
func TestAnUnconfiguredChannelsCommittedPacksAreStillDeleted(t *testing.T) {
	dir := t.TempDir()
	kept := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	gone := seedCommittedPack(t, dir, "ch-b", "7", string(trackV0), 3, 2)

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Packs != 1 || done.Bytes != gone {
		t.Errorf("reclaimed %d packs / %d bytes, want 1 / %d — only ch-b's", done.Packs, done.Bytes, gone)
	}
	if done.Kept != 1 || done.KeptBytes != kept {
		t.Errorf("Kept = %d packs / %d bytes, want 1 / %d — only ch-a's", done.Kept, done.KeptBytes, kept)
	}
	if exists(t, filepath.Join(dir, "ch-b")) {
		t.Error("ch-b's tree survived; nothing will ever run to claim it")
	}
}

// TestAChannelThisTierWillNotSpillForKeepsNothing. "Configured" is not the same
// gate as "this tier holds media for it", and the looser reading would leak. A
// channel with no window or no d is one gridFor declines: Put writes nothing for
// it and Get answers ErrNotFound for every position, so a kept pack would be
// bytes against the quota that no client can reach and no janitor sweep will
// ever name — the pinned-forever case, arriving through the config file rather
// than through a cursor.
func TestAChannelThisTierWillNotSpillForKeepsNothing(t *testing.T) {
	dir := t.TempDir()
	size := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)

	// Window zero is the "do not evict this channel" posture Retention states,
	// and the tier follows it all the way down.
	spill := newSpillWith(t, dir, 0, 0, nil)
	done, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Kept != 0 {
		t.Errorf("Kept = %d packs over a channel this tier neither writes nor reads", done.Kept)
	}
	if done.Packs != 1 || done.Bytes != size {
		t.Errorf("reclaimed %d packs / %d bytes, want 1 / %d", done.Packs, done.Bytes, size)
	}
	if got := spill.quotaTotal(); got != 0 {
		t.Errorf("the tier counts %d bytes over a volume it emptied", got)
	}
}

// TestKeptBytesCountAgainstTheQuota is the half that keeps this fix from
// reintroducing the defect it replaced. b35d61f and 455d1f7 exist because
// Spill.total starts at zero, so a previous run's packs were bytes the ceiling
// did not know about and a node could fill a volume while every series read
// green. Keeping those packs without counting them would be that defect again,
// wearing the fix's name.
//
// The observable is a refusal rather than the counter: the quota is set to
// exactly what the kept pack occupies, so a tier that had counted it has no room
// for a single segment and one that had not would happily write a whole
// partition.
func TestKeptBytesCountAgainstTheQuota(t *testing.T) {
	dir := t.TempDir()
	size := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)

	reporter := newRecordingReporter()
	spill := newSpillWith(t, dir, 40*time.Second, size, reporter)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	memStore := memoryOver(spill, 40*time.Second)
	writeSegmentsFrom(t, openSession(t, memStore, 0), 5*testPartition, 5*testPartition+2)

	if len(reporter.packsRefused()) == 0 {
		t.Fatalf("a quota of %d bytes admitted a new pack over a kept pack of exactly that size: "+
			"the kept bytes were never counted, which is the defect reclamation exists to prevent", size)
	}
}

// TestAKeptPartitionLeavesOnTheOrdinaryWindowPolicy is the second half of the
// same worry, from the other end. Keeping a pack and counting it, with nothing
// to unlink it, would turn a guillotine at startup into a slow leak: the
// janitor's unlink cursor starts at the first partition *this* process opened
// (partition.go's unlinkedTo), so it never names an older one, and the kept
// bytes would sit against the quota until the process died.
//
// The measurement is the volume and the tier's own total together. A test that
// only checked the file was gone would pass over a tier that had forgotten to
// credit the bytes back, which is the same ceiling being wrong in the other
// direction.
func TestAKeptPartitionLeavesOnTheOrdinaryWindowPolicy(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	pack := filepath.Join(dir, string(channelA), "1", string(trackV0), "0"+packSuffix)

	// window = one partition, so resident = 2: at partition 8 everything below
	// partition 7 has left the window, and the kept pack at partition 0 is a
	// long way below it.
	const window = 10 * time.Second
	spill := newSpillWith(t, dir, window, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	memStore := memoryOver(spill, window)
	session := openSession(t, memStore, 0)

	// This run opens at partition 5, which is where a restart lands: grid
	// positions come from wall clock, not from zero.
	writeSegmentsFrom(t, session, 5*testPartition, 6*testPartition)
	if !exists(t, pack) {
		t.Fatal("the kept pack was unlinked before the window had moved past it")
	}

	writeSegmentsFrom(t, session, 6*testPartition, 9*testPartition)
	if exists(t, pack) {
		t.Error("the kept pack outlived the window: no cursor reaches it, so its bytes are pinned " +
			"against the quota until the process exits")
	}
	if got, want := spill.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d — the kept bytes were not credited back",
			got, want)
	}
}

// TestAKeptPackPastTheWindowLeavesOnARollBeforeTheRunIsAWindowOld is #2500: a
// node replaced more often than once per window never lives to its own first
// eviction, so kept packs that left only there stayed on the volume, a run's
// worth more at every replacement, until the quota refused every pack. They
// leave on each roll by the same edge as the run's own packs, and only below
// it: a kept pack still inside the window stays, and so does the floor the
// manifests list from.
//
// window = 3 partitions, so resident = 4 and diskKeepFrom = current - 3. The
// run opens at partition 2; its own first eviction is at partition 6.
func TestAKeptPackPastTheWindowLeavesOnARollBeforeTheRunIsAWindowOld(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 1, 4)
	track := filepath.Join(dir, string(channelA), "1", string(trackV0))
	first, second := filepath.Join(track, "0"+packSuffix), filepath.Join(track, "1"+packSuffix)

	const window = 3 * testPartition * testD
	spill := newSpillWith(t, dir, window, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	session := openSession(t, memoryOver(spill, window), 0)

	// Partition 4: diskKeepFrom 1, so partition 0 is past the window and 1 is not.
	writeSegmentsFrom(t, session, 2*testPartition, 5*testPartition)
	spill.Settle()
	if exists(t, first) {
		t.Error("the kept pack at partition 0 is still on the volume at partition 4, past a " +
			"3-partition window (diskKeepFrom 1): it waited for this run's first eviction")
	}
	if !exists(t, second) {
		t.Error("the kept pack at partition 1, still inside the window, was unlinked")
	}
	if got := spill.ContiguousFrom(refFor(trackV0, 1)); got > 1 {
		t.Errorf("the floor is %d over a window that still holds the kept partition 1", got)
	}

	// Partition 5: diskKeepFrom 2, and still before this run's first eviction.
	writeSegmentsFrom(t, session, 5*testPartition, 6*testPartition)
	spill.Settle()
	if exists(t, second) {
		t.Error("the kept pack at partition 1 is still on the volume at partition 5 (diskKeepFrom 2)")
	}
	if got, want := spill.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d", got, want)
	}
}

// TestTwoRunsEachYoungerThanTheWindowHoldOneWindow is #2500 across two
// replacements: after the second, the volume and the quota hold one window
// (partitions 6 to 9), not everything written since partition 0.
func TestTwoRunsEachYoungerThanTheWindowHoldOneWindow(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)

	const window = 3 * testPartition * testD
	first := newSpillWith(t, dir, window, 0, nil)
	if _, err := first.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("the first run's ReclaimPreviousRuns: %v", err)
	}
	writeSegmentsFrom(t, openSession(t, memoryOver(first, window), 0), 2*testPartition, 6*testPartition)
	sealedSpill(t, first)

	second := newSpillWith(t, dir, window, 0, nil)
	if _, err := second.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("the second run's ReclaimPreviousRuns: %v", err)
	}
	writeSegmentsFrom(t, openSession(t, memoryOver(second, window), 0), 6*testPartition, 10*testPartition)
	second.Settle()

	// current = 9, diskKeepFrom = 6: every pack below partition 6 is past the window.
	const keepFrom = 6
	var stale []string
	var inWindow int64
	track := filepath.Join(dir, string(channelA), "1", string(trackV0))
	entries, err := os.ReadDir(track)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name, isPack := strings.CutSuffix(entry.Name(), packSuffix)
		if !isPack {
			continue
		}
		partition, parseErr := strconv.ParseInt(strings.SplitN(name, ".", 2)[0], 10, 64)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		if partition < keepFrom {
			stale = append(stale, entry.Name())
			continue
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			t.Fatal(infoErr)
		}
		inWindow += info.Size()
	}
	if len(stale) > 0 {
		t.Errorf("packs past the window are still on the volume after two runs each younger than "+
			"the window: %v", stale)
	}
	if total := second.quotaTotal(); total != inWindow {
		t.Errorf("the quota total is %d, want one window's %d", total, inWindow)
	}
}

// TestAKeptPackOfAConfigurationWithNoRecordedGridWaitsForTheFirstEviction is
// #2500's exception: such a pack has no instant to place it by, so a roll leaves
// it, and it goes at this run's first eviction as before, one window after the
// run opened.
func TestAKeptPackOfAConfigurationWithNoRecordedGridWaitsForTheFirstEviction(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "2", string(trackV0), 0, 4)
	pack := filepath.Join(dir, string(channelA), "2", string(trackV0), "0"+packSuffix)

	const window = 3 * testPartition * testD
	spill := newSpillWith(t, dir, window, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	session := openSession(t, memoryOver(spill, window), 0)

	writeSegmentsFrom(t, session, 2*testPartition, 6*testPartition)
	spill.Settle()
	if !exists(t, pack) {
		t.Error("a kept pack of a Configuration with no recorded grid left on a roll, before " +
			"this run's first eviction")
	}

	writeSegmentsFrom(t, session, 6*testPartition, 7*testPartition)
	spill.Settle()
	if exists(t, pack) {
		t.Error("a kept pack of a Configuration with no recorded grid outlived this run's first eviction")
	}
}

// TestAPackWrittenBesideAKeptOneIsCountedOnce is the collision the crash makes
// likely rather than rare. A node killed mid-partition is restarted seconds
// later into the same partition, and the sweep has already kept and counted the
// pack that is there. Since #119 this run writes beside it rather than over it,
// so the volume holds two files where the quota used to see one path — and a
// ceiling that counted the kept bytes and then forgot to count the new ones, or
// counted either twice, is the untracked-bytes defect in one direction or a node
// refusing packs over a volume with room in the other.
func TestAPackWrittenBesideAKeptOneIsCountedOnce(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)

	spill := newSpillWith(t, dir, 40*time.Second, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	// Straight back into partition 0, the partition the previous run had open.
	memStore := memoryOver(spill, 40*time.Second)
	writeSegmentsFrom(t, openSession(t, memStore, 0), 0, 2*testPartition)

	if got, want := spill.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d — the kept pack's bytes are "+
			"counted twice, or the pack written beside it not at all", got, want)
	}
}

// TestASecondSweepIsRefusedRatherThanCountingTwice. The ordering guard used to
// be only about deletion; keeping packs gives it a second job, because a sweep
// that ran twice would credit the same bytes twice and there is no later event
// that would ever take them off again.
func TestASecondSweepIsRefusedRatherThanCountingTwice(t *testing.T) {
	dir := t.TempDir()
	size := seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)

	spill := newSpillIn(t, dir)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("the first ReclaimPreviousRuns: %v", err)
	}
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err == nil {
		t.Fatal("a second sweep on a tier that had already kept packs succeeded, want a refusal")
	}
	if got := spill.quotaTotal(); got != size {
		t.Errorf("the tier counts %d bytes over one kept pack of %d", got, size)
	}
}

// TestReclamationLeavesWhatItDidNotWriteStrictlyAlone. Deleting a tree this node
// did not create is the failure with no recovery, so every entry here is a way
// the layout can be nearly matched, and none of them may be touched: an
// operator's own file in segdir, a directory at the wrong depth, a name a
// ConfigID is never rendered as, a file that is not a pack, and a symlink
// pointing out of the volume entirely.
func TestReclamationLeavesWhatItDidNotWriteStrictlyAlone(t *testing.T) {
	dir := t.TempDir()
	markSegDir(t, dir)
	outside := filepath.Join(t.TempDir(), "somebody-elses-media")
	if err := os.WriteFile(outside, []byte("not ours"), spillFileMode); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	strangers := []string{
		"README",                    // a file at the root
		"ch-a/notes.txt",            // a file where a ConfigID directory belongs
		"ch-a/01/v0/0.pack",         // a ConfigID this tier never renders
		"ch-a/1/v0/latest.pack",     // a partition this tier never renders
		"ch-a/1/v0/0.pack.tmp",      // not a pack
		"ch-a/1/v0/deeper/0.pack",   // a pack one level too deep
		"other project/1/v0/0.pack", // a channel name pathComponent would have rewritten
	}
	for _, relative := range strangers {
		path := filepath.Join(dir, relative)
		if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.WriteFile(path, []byte(relative), spillFileMode); err != nil {
			t.Fatalf("WriteFile(%s): %v", path, err)
		}
	}
	link := filepath.Join(dir, "ch-a", "1", "v0", "9.pack")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	before := volumeBytes(t, dir)
	done, err := newSpillIn(t, dir).ReclaimPreviousRuns(nil)
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Packs != 0 || done.Bytes != 0 {
		t.Errorf("the sweep removed %d packs (%d bytes) from a directory holding none of its own",
			done.Packs, done.Bytes)
	}
	if done.Foreign == 0 {
		t.Error("Foreign = 0 over seven entries that do not match the layout; nothing was left alone on purpose")
	}
	for _, relative := range strangers {
		if !exists(t, filepath.Join(dir, relative)) {
			t.Errorf("%s was deleted; it is not a file this tier writes", relative)
		}
	}
	if !exists(t, link) {
		t.Error("the symlink was unlinked; a sweep that follows one is not bounded by segdir")
	}
	if !exists(t, outside) {
		t.Fatal("a file outside segdir was deleted through a symlink")
	}
	if after := volumeBytes(t, dir); after != before {
		t.Errorf("the volume went from %d to %d bytes with nothing of ours on it", before, after)
	}
}

// TestASegDirWithNoMarkerIsAdoptedRatherThanEmptied is the conservative half,
// and the cost is in the test: one run's orphans survive the first start on a
// directory open-origin has used but not marked. What it buys is that the first
// act on an unfamiliar directory — a shared volume, a wrong path in a config —
// is never a delete.
func TestASegDirWithNoMarkerIsAdoptedRatherThanEmptied(t *testing.T) {
	dir := t.TempDir()
	seedPreviousRun(t, dir, "ch-a", "1", "v0", 0, 1)
	if err := os.Remove(filepath.Join(dir, segDirMarker)); err != nil {
		t.Fatalf("removing the marker: %v", err)
	}
	before := volumeBytes(t, dir)

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns(nil)
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if !done.Adopted {
		t.Error("Adopted = false over a directory with no marker; the caller cannot tell it said nothing")
	}
	if done.Packs != 0 {
		t.Errorf("reclaimed %d packs from an unmarked directory, want none", done.Packs)
	}
	if got := volumeBytes(t, dir); got != before+int64(len(segDirMarkerText)) {
		t.Errorf("the volume is %d bytes, want %d — the marker and nothing else", got, before+int64(len(segDirMarkerText)))
	}

	// And the next start does reclaim, which is what makes adoption a delay
	// rather than a permanent refusal.
	next, err := newSpillIn(t, dir).ReclaimPreviousRuns(nil)
	if err != nil {
		t.Fatalf("the second ReclaimPreviousRuns: %v", err)
	}
	if next.Adopted || next.Packs != 2 {
		t.Errorf("the second sweep reclaimed %d packs (adopted=%v), want 2 and false", next.Packs, next.Adopted)
	}
}

// TestAReclamationThatCannotUnlinkIsLoudAndKeepsTheNodeStarting: a disk problem
// costs depth, never liveness (Decision 14), so the sweep returns what it did
// alongside the error rather than only the error — but it must never be silent,
// because a silent failure here is the quota understating the volume for the
// life of the process.
func TestAReclamationThatCannotUnlinkIsLoudAndKeepsTheNodeStarting(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: a directory mode cannot make an unlink fail")
	}

	dir := t.TempDir()
	seedPreviousRun(t, dir, "ch-a", "1", "v0", 0)
	seedPreviousRun(t, dir, "ch-b", "1", "v0", 0)

	locked := filepath.Join(dir, "ch-a", "1", "v0")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, spillDirMode) })

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns(nil)
	if err == nil {
		t.Fatal("an unlink that could not happen was reported as a clean sweep")
	}
	if got := filepath.Join(dir, "ch-a", "1", "v0", "0"+packSuffix); !exists(t, got) {
		t.Errorf("%s is gone; the test did not exercise a failing unlink", got)
	}
	// The half that could be reclaimed was, because a node that gave up on the
	// first unreadable corner would leave a volume it could have freed.
	if done.Packs != 1 {
		t.Errorf("reclaimed %d packs, want 1 — the sweep stopped at the first failure", done.Packs)
	}
	if exists(t, filepath.Join(dir, "ch-b")) {
		t.Error("ch-b's tree survived a failure in ch-a's")
	}
}

// TestIsDecimalNameAcceptsOnlyWhatThisTierWrites pins the narrow half of the
// shape rule. Every rejected spelling below parses as an integer; none of them
// is a name %d produces, and matching one would widen the sweep past what this
// tier can prove it wrote.
func TestIsDecimalNameAcceptsOnlyWhatThisTierWrites(t *testing.T) {
	cases := map[string]bool{
		"0": true, "1": true, "9007199254740993": true,
		"01": false, "+1": false, "-1": false, "-0": false,
		"": false, " 1": false, "1 ": false, "0x1": false, "1e3": false,
	}
	for name, want := range cases {
		if got := isDecimalName(name); got != want {
			t.Errorf("isDecimalName(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestTheHighestSpilledConfigIDIsReadBackFromTheDirectoryNames is the durable
// half of ADR-0004's numbering: what a restarted node can still learn about the
// ConfigIDs a previous run of this channel spent, when the log that recorded
// them died with the process.
//
// Four claims, and each of them is a way the wrong answer would still look
// plausible:
//
//   - The comparison is numeric. "3" sorts above "12" as text and below it as a
//     number, so a floor built on a string compare would answer 3 over a volume
//     holding a namespace 12 and hand the next Configuration a number that is
//     already occupied.
//   - The floor is per channel. Another channel's numbering says nothing about
//     this one's, and a walk over the whole of segdir would answer 40 here.
//   - A name that is not a decimal integer is left alone, exactly as the sweep
//     leaves a foreign entry — including "099", which parses as a number larger
//     than every real namespace here but is not a name this tier ever wrote.
//   - A channel with no directory answers zero and no error, because a fresh
//     volume is not a failure and is what every node that has never spilled for
//     this channel is looking at.
func TestTheHighestSpilledConfigIDIsReadBackFromTheDirectoryNames(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, "ladder", "1", "v720", 0, 2)
	seedCommittedPack(t, dir, "ladder", "12", "v720", 0, 2)
	seedCommittedPack(t, dir, "ladder", "3", "v720", 0, 2)
	seedCommittedPack(t, dir, "other", "40", "v720", 0, 2)
	for _, foreign := range []string{"cfg-9", "099", "+7"} {
		if err := os.MkdirAll(filepath.Join(dir, "ladder", foreign, "v720"), spillDirMode); err != nil {
			t.Fatalf("MkdirAll(%s): %v", foreign, err)
		}
	}

	spill := newSpillIn(t, dir)

	highest, err := spill.HighestConfigID("ladder")
	if err != nil {
		t.Fatalf("HighestConfigID(ladder): %v", err)
	}
	if highest != 12 {
		t.Errorf("segdir holds ladder namespaces 1, 3 and 12 and the floor is %d, want 12; a "+
			"Configuration minted at or below it writes a second format into a namespace the "+
			"previous run's packs are already addressed under (ADR-0004)", highest)
	}

	other, err := spill.HighestConfigID("other")
	if err != nil {
		t.Fatalf("HighestConfigID(other): %v", err)
	}
	if other != 40 {
		t.Errorf("the floor for the channel `other` is %d, want 40; the floor is per channel, "+
			"which is the same reason the projection queries one channel's rows", other)
	}

	fresh, err := spill.HighestConfigID("never-spilled")
	if err != nil {
		t.Errorf("HighestConfigID over a channel with no directory: %v; a fresh volume is not a "+
			"failure", err)
	}
	if fresh != 0 {
		t.Errorf("the floor for a channel with no directory is %d, want 0", fresh)
	}
}

// TestASegDirThatWillNotBeReadIsNotAFloor is the other posture: a floor this
// tier could not establish is reported rather than defaulted to zero.
//
// It is the opposite of the sweep's own answer to a broken volume — where a disk
// problem costs depth and never liveness — and the difference is what the two
// failures cost. A sweep that cannot read a corner of segdir leaves some bytes
// uncounted. A floor that reads zero over a directory it could not open says
// "this channel has never spilled" about a channel that has, and the next
// Configuration mints straight into an occupied namespace.
func TestASegDirThatWillNotBeReadIsNotAFloor(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, "ladder", "4", "v720", 0, 2)
	spill := newSpillIn(t, dir)

	// A file where the channel's directory should be: ReadDir on it fails with
	// something that is not ErrNotExist, which is the shape any unreadable
	// segdir presents.
	blocked := filepath.Join(dir, "blocked")
	if err := os.WriteFile(blocked, []byte("not a directory"), spillFileMode); err != nil {
		t.Fatalf("WriteFile(%s): %v", blocked, err)
	}

	highest, err := spill.HighestConfigID("blocked")
	if err == nil {
		t.Fatalf("HighestConfigID over an unreadable channel directory answered %d and no error; "+
			"a floor nobody could read must not read as zero", highest)
	}
	if highest != 0 {
		t.Errorf("HighestConfigID answered %d alongside its error, want 0", highest)
	}
}

// TestOnlyAConfiguredChannelsFooterlessPackIsCountedAsUnfinished is the
// crash-parity half of #57 (cmd/open-origin's reclaimSegDir is where it is said
// out loud).
//
// Since a draining process seals its own open packs, a footerless pack under a
// channel this node still runs means the previous run did not finish draining —
// which is worth a warning at the next start. A footerless pack under a channel
// that has left the configuration means nothing of the sort: every pack there is
// unlinked whatever its footer says, so its state says nothing about how the
// previous process ended. The two are both Packs and only one is Unfinished,
// which is what keeps the warning from firing on an operator doing exactly what
// they meant to.
func TestOnlyAConfiguredChannelsFooterlessPackIsCountedAsUnfinished(t *testing.T) {
	dir := t.TempDir()
	live := seedPreviousRun(t, dir, string(channelA), "1", string(trackV0), 1)
	seedPreviousRun(t, dir, "ch-b", "1", string(trackV0), 1)
	seedCommittedPack(t, dir, "ch-b", "1", string(trackV0), 2, 3)

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Packs != 3 {
		t.Errorf("reclaimed %d packs, want 3 — ch-a's unfinished one and both of ch-b's", done.Packs)
	}
	if done.Unfinished != 1 || done.UnfinishedBytes != live {
		t.Errorf("Unfinished = %d packs / %d bytes, want 1 / %d — only the configured channel's, "+
			"because only that one is evidence of a run that did not drain",
			done.Unfinished, done.UnfinishedBytes, live)
	}
}

// TestTheSweepSaysWhichTrackItFoundAFooterlessPackUnder is the sign a restart
// with no surviving timeline log has of a SIGKILL (#2296). Recovery commits the
// pack, so once the sweep is done the volume reads as a clean stop's; the tier
// keeps, per track, that the pack it recovered had no footer. A committed pack
// beside it, and the same track under another Configuration, say nothing.
func TestTheSweepSaysWhichTrackItFoundAFooterlessPackUnder(t *testing.T) {
	segments := map[int64][]byte{0: gridSegment(t, 0, 64), 1: gridSegment(t, 1, 64)}
	raw, _ := footerlessPack(t, segments, []int64{0, 1})

	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", "a0", 0, 2)
	path := packPathIn(dir, 0)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, spillFileMode); err != nil {
		t.Fatal(err)
	}
	spill := newSpillWith(t, dir, time.Minute, 0, nil)
	done, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if done.Unfinished != 1 || done.Recovered != 2 {
		t.Fatalf("Unfinished = %d, Recovered = %d; want the one footerless pack and its 2 segments",
			done.Unfinished, done.Recovered)
	}
	for _, c := range []struct {
		ref  api.TrackRef
		want bool
	}{
		{refFor(trackV0, 1), true},
		{refFor("a0", 1), false},
		{refFor(trackV0, 2), false},
	} {
		if got := spill.Unfinished(c.ref); got != c.want {
			t.Errorf("Unfinished(%s/%d) = %t, want %t", c.ref.Track, c.ref.ConfigID, got, c.want)
		}
	}
}

// TestTheCommittedPositionsOfANamespaceComeOffThePacksOwnIndexes is the reader
// #119 rests on: a restarted node asking the volume which grid positions the
// previous run actually committed under the namespace it has just resumed.
//
// The answer comes from each pack's own index and from nothing else, which is
// the whole of why #39's objection no longer holds — a depth *number* could not
// say "this much, but only for the positions the sweep found", and a list of
// positions says exactly that. So the three things a namespace can hold are all
// present here: two committed packs, a footer-less one between them (the file a
// crash reliably leaves), and packs of a neighbouring namespace and a
// neighbouring track that this answer must not borrow positions from.
func TestTheCommittedPositionsOfANamespaceComeOffThePacksOwnIndexes(t *testing.T) {
	const otherTrack = "a0"

	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 4)
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 2, testPartition)
	seedPreviousRun(t, dir, string(channelA), "1", string(trackV0), 1)
	seedCommittedPack(t, dir, string(channelA), "2", string(trackV0), 0, 3)
	seedCommittedPack(t, dir, string(channelA), "1", otherTrack, 4, 2)

	got, err := newSpillIn(t, dir).CommittedPositions(refFor(trackV0, 1))
	if err != nil {
		t.Fatalf("CommittedPositions: %v", err)
	}

	var want []int64
	for seg := int64(0); seg < 4; seg++ {
		want = append(want, seg)
	}
	for seg := int64(2 * testPartition); seg < 3*testPartition; seg++ {
		want = append(want, seg)
	}
	if !slices.Equal(got, want) {
		t.Errorf("the committed positions of ch-a/1/v0 are %v, want %v; a footer-less pack is a "+
			"pack that never committed, and another namespace's or another track's positions are "+
			"not this one's to advertise", got, want)
	}
}

// TestARunResumingIntoAKeptPartitionWritesABesidePackAndLeavesTheKeptOneWhole
// is #119's Decision 2, and it is the one the truncate made impossible.
//
// A node killed mid-partition is restarted seconds later into the same
// partition. createLocked used to open the very path the sweep had just kept,
// with O_TRUNC — measured at 5,220,398 bytes down to 1,613,607 in #116, and
// accepted then because nothing published referenced those positions. #119
// advertises them, so destroying them is destroying listed media. The resumed
// run therefore opens a pack *beside* the kept one.
//
// The claim is four readings, because a second file per partition is only right
// if every other part of the tier agrees it is there: the kept pack's bytes are
// untouched (digest), both packs' positions are served by Get, EvictPartition
// unlinks both, and the quota's total is what the volume actually holds at
// every step.
func TestARunResumingIntoAKeptPartitionWritesABesidePackAndLeavesTheKeptOneWhole(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 2)
	kept := filepath.Join(dir, string(channelA), "1", string(trackV0), "0"+packSuffix)
	before := digestOf(t, kept)

	spill := newSpillWith(t, dir, 40*time.Second, 0, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	// Back into partition 0 at the position after the two the previous run
	// committed, which is where a quick restart lands: positions do not overlap
	// because a resumed run begins above the previous run's high.
	memStore := memoryOver(spill, 40*time.Second)
	session := openSession(t, memStore, 0)
	writeSegmentsFrom(t, session, 2, 2*testPartition)
	spill.Settle()

	if got := digestOf(t, kept); got != before {
		t.Errorf("the pack the sweep kept is no longer the bytes the previous run committed; a " +
			"resumed run must write beside it, because the positions in it are now advertised and " +
			"a listed position that 404s is worse than one that was never listed")
	}
	ref := refFor(trackV0, 1)
	for seg := int64(0); seg < 4; seg++ {
		got, err := spill.Get(ref, seg)
		if want := bytesFor(seg); err != nil || string(got) != string(want) {
			t.Errorf("position %d reads back as %q, %v; want %q and no error — both packs of a "+
				"partition are the partition", seg, got, err, want)
		}
	}
	if got, want := spill.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("the tier counts %d bytes over a volume holding %d; a pack beside a kept one is "+
			"two files the quota has to know about", got, want)
	}

	// The next start has to see both packs as packs. A sweep that read
	// `0.1.pack` as a stranger would count it Foreign at every start for the
	// life of the volume, never unlink it, and never credit it — which is the
	// untracked-bytes defect arriving through the one file name this change
	// introduced.
	sealedSpill(t, spill)
	next, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("the next start's ReclaimPreviousRuns: %v", err)
	}
	// Three: the pack the first run left in partition 0, the one this run wrote
	// beside it, and the one this run rolled into for partition 1.
	if next.Kept != 3 || next.Foreign != 0 || next.Packs != 0 {
		t.Errorf("the next start kept %d packs, reclaimed %d and left %d foreign; want both packs "+
			"of partition 0 and the one of partition 1 kept, and nothing strange on the volume",
			next.Kept, next.Packs, next.Foreign)
	}

	if err := spill.EvictPartition(ref, 0); err != nil {
		t.Fatalf("EvictPartition(0): %v", err)
	}
	if exists(t, kept) {
		t.Error("the kept pack outlived the eviction of its own partition; ARC-2 evicts whole " +
			"partitions, and a partition is every pack that holds it")
	}
	if got, want := spill.quotaTotal(), onTheVolume(t, dir); got != want {
		t.Errorf("after evicting partition 0 the tier counts %d bytes over a volume holding %d; "+
			"both packs' bytes have to be credited back", got, want)
	}
}

// TestAResumedRunWritesBesideACommittedPackTheSweepDidNotKeep is the same claim
// one step further out: the file's own footer decides, not this tier's books.
//
// A segdir with no marker is *adopted* rather than swept — nothing is kept,
// nothing is counted (adoptUnmarkedLocked) — and that is the first start of this
// build on a volume open-origin has used before. But the two readers that decide
// what a resumed run advertises do not consult the kept books at all:
// CommittedPositions reads the track directory, and the resumption record is
// matched off `.configuration`. So on exactly that volume the run advertises the
// previous window and used to O_TRUNC the pack holding it — 404s inside the
// window it had just listed, which is the failure #119 exists to remove.
func TestAResumedRunWritesBesideACommittedPackTheSweepDidNotKeep(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", string(trackV0), 0, 2)
	committed := filepath.Join(dir, string(channelA), "1", string(trackV0), "0"+packSuffix)
	before := digestOf(t, committed)
	// The marker goes away *after* the pack is seeded, because seedCommittedPack
	// writes one: what is being staged is a volume a previous build left, which
	// is a volume with packs and no marker.
	if err := os.Remove(filepath.Join(dir, segDirMarker)); err != nil {
		t.Fatalf("removing the marker: %v", err)
	}

	spill := newSpillIn(t, dir)
	adopted, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if !adopted.Adopted || adopted.Kept != 0 {
		t.Fatalf("the unmarked volume was swept rather than adopted (adopted=%v kept=%d); the whole "+
			"point of this case is a committed pack the kept books do not know about",
			adopted.Adopted, adopted.Kept)
	}

	memStore := memoryOver(spill, 40*time.Second)
	session := openSession(t, memStore, 0)
	writeSegmentsFrom(t, session, 2, 2*testPartition)
	spill.Settle()

	if got := digestOf(t, committed); got != before {
		t.Errorf("the committed pack was truncated by the run that resumed into its partition; a "+
			"file with a footer is media somebody may already hold a URL for, whether or not this "+
			"tier's books remember keeping it (digest %s, was %s)", got, before)
	}
	ref := refFor(trackV0, 1)
	for seg := int64(0); seg < 4; seg++ {
		got, getErr := spill.Get(ref, seg)
		if want := bytesFor(seg); getErr != nil || string(got) != string(want) {
			t.Errorf("position %d reads back as %q, %v; want %q and no error — both packs of a "+
				"partition are the partition, however the second one came to be written",
				seg, got, getErr, want)
		}
	}
}

// sealedSpill footers whatever this tier still has open, which is what a process
// stopping on purpose does (#57) and what makes its last partition readable by
// the next one.
func sealedSpill(t *testing.T, spill *Spill) {
	t.Helper()

	if _, err := spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}
}

// digestOf is one file's content hash: what a test compares across a restart to
// ask whether bytes a client may still be holding a URL for survived it.
func digestOf(t *testing.T, path string) string {
	t.Helper()

	body, err := os.ReadFile(path) //nolint:gosec // a path the test built under its own t.TempDir
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(body))
}
