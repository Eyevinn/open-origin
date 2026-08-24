package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// seedPreviousRun writes what a previous process left on the volume: a marked
// segdir holding one channel's packs under one ConfigID.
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

// markSegDir writes the marker a previous fluxpackr run would have left.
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

	spill, err := NewSpill(SpillOptions{
		Dir:       dir,
		Retention: fixedRetention(Retention{Window: 120 * time.Second, SegmentDuration: testD}),
	})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	return spill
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
	memStore, spill, dir := spilling(t, 120*time.Second, 0, nil)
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

// TestAChannelThatMayResumeKeepsItsPacks is the other half of "no live channel's
// media", and it is the half that is not about ordering. A ConfigID is *not*
// per-run in this codebase — nextConfigID reuses the prior one when the stream
// matches the log — so the day a node's event log outlives the process, a
// restart resumes a Configuration and its packs on disk are live DVR media.
// Excluding those channels is what keeps this sweep correct in that future
// rather than merely correct today.
func TestAChannelThatMayResumeKeepsItsPacks(t *testing.T) {
	dir := t.TempDir()
	seedPreviousRun(t, dir, "ch-a", "1", "v0", 0, 1)
	seedPreviousRun(t, dir, "ch-b", "7", "v0", 0)

	done, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{"ch-a"})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}

	if done.Kept != 1 {
		t.Errorf("Kept = %d, want 1 — the resumable channel's tree was not recorded as kept", done.Kept)
	}
	for _, partition := range []int64{0, 1} {
		path := filepath.Join(dir, "ch-a", "1", "v0", strconv.FormatInt(partition, 10)+packSuffix)
		if !exists(t, path) {
			t.Errorf("%s was reclaimed; a channel that may resume owns its media", path)
		}
	}
	if exists(t, filepath.Join(dir, "ch-b")) {
		t.Error("ch-b survived; no channel can resume it, so its packs are addressable by nothing")
	}
	if done.Packs != 1 {
		t.Errorf("reclaimed %d packs, want 1 — only ch-b's", done.Packs)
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
// directory fluxpackr has used but not marked. What it buys is that the first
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
