//go:build unix

package store

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is #2262: two processes on one segdir, each played by its own Spill
// over the same directory. flock excludes two opens in one process as it does
// two processes, so the pack lock is the real one; the database both read the
// term from is sharedTerms.

// sharedTerms is the timeline's term table as both processes see it.
type sharedTerms struct {
	mu    sync.Mutex
	terms map[api.ChannelID]api.Term
}

func newSharedTerms() *sharedTerms { return &sharedTerms{terms: map[api.ChannelID]api.Term{}} }

func (d *sharedTerms) TakeTerm(channel api.ChannelID) (api.Term, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.terms[channel]++
	return d.terms[channel], nil
}

func (d *sharedTerms) TakeTermFrom(channel api.ChannelID, from api.Term) (api.Term, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.terms[channel] != from {
		return 0, api.ErrStaleTerm
	}
	d.terms[channel]++
	return d.terms[channel], nil
}

func (d *sharedTerms) WriterTerm(channel api.ChannelID) (api.Term, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.terms[channel], nil
}

var refA = api.TrackRef{Channel: channelA, ConfigID: 1, Track: trackV0}

func put(t *testing.T, spill *Spill, from, to int64) {
	t.Helper()
	for seg := from; seg < to; seg++ {
		if err := spill.Put(refA, seg, bytesFor(seg)); err != nil {
			t.Fatalf("Put(%d): %v", seg, err)
		}
	}
}

func fileSize(t *testing.T, file *os.File) int64 {
	t.Helper()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

// TestAWriteOrCommitUnderAStaleTermIsRefusedAndNothingReachesTheFile is #2262's
// first criterion: once another process takes the channel's term, the old
// writer's next Put returns api.ErrStaleTerm and its pack grows by no byte, and
// its commit writes no index or footer.
func TestAWriteOrCommitUnderAStaleTermIsRefusedAndNothingReachesTheFile(t *testing.T) {
	for _, refused := range []string{"write", "commit"} {
		t.Run(refused, func(t *testing.T) {
			dir := t.TempDir()
			terms := newSharedTerms()
			reporter := newRecordingReporter()
			old := newSpillWith(t, dir, 40*time.Second, 0, reporter)
			old.FenceWith(terms)
			put(t, old, 0, 3)
			pack, err := os.Open(packPathIn(dir, 0))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pack.Close() }()
			before := fileSize(t, pack)

			taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
			taker.FenceWith(terms)
			if err := taker.TakeTerm(channelA); err != nil {
				t.Fatal(err)
			}

			if refused == "write" {
				if err := old.Put(refA, 3, bytesFor(3)); !errors.Is(err, api.ErrStaleTerm) {
					t.Errorf("Put under a stale term = %v, want api.ErrStaleTerm", err)
				}
			}
			if n, _ := old.CommitOpenPacks(t.Context()); n != 0 {
				t.Errorf("CommitOpenPacks committed %d packs under a stale term", n)
			}
			if after := fileSize(t, pack); after != before {
				t.Errorf("the pack went from %d to %d bytes under a stale term", before, after)
			}
			if _, err := os.Stat(packPathIn(dir, 0)); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the stale writer's pack is still at its path (%v), where it holds the taker off", err)
			}
			if !slices.Contains(reporter.refused, 0) {
				t.Errorf("the stale writer's pack was not counted refused: %v", reporter.refused)
			}
		})
	}
}

// TestTwoStoresOnOneSegdirNeverWriteOnePack is #2262's second criterion: while
// one process's pack is uncommitted, a second on the same segdir refuses the
// partition rather than truncate the pack and write into it.
func TestTwoStoresOnOneSegdirNeverWriteOnePack(t *testing.T) {
	dir := t.TempDir()
	first := newSpillWith(t, dir, 40*time.Second, 0, nil)
	reporter := newRecordingReporter()
	second := newSpillWith(t, dir, 40*time.Second, 0, reporter)

	put(t, first, 0, 2)
	pack, err := os.Open(packPathIn(dir, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pack.Close() }()
	before := fileSize(t, pack)

	put(t, second, 2, 3)
	if after := fileSize(t, pack); after != before {
		t.Errorf("the first process's pack went from %d to %d bytes when a second wrote its partition",
			before, after)
	}
	if !slices.Equal(reporter.refused, []int64{0}) {
		t.Errorf("the second process refused partitions %v, want [0]", reporter.refused)
	}

	put(t, first, 3, 4)
	if n, err := first.CommitOpenPacks(t.Context()); n != 1 || err != nil {
		t.Fatalf("CommitOpenPacks = %d, %v", n, err)
	}
	for _, seg := range []int64{0, 1, 3} {
		if _, err := first.Get(refA, seg); err != nil {
			t.Errorf("the first process's pack lost segment %d: %v", seg, err)
		}
	}
}

// TestTheSweepLeavesAPackAnotherProcessIsWriting is ADR-0017 rule (a)'s sweep half
// (#2262): a start-up sweep neither recovers nor unlinks a footerless pack a
// running process holds, since that process is still writing it.
func TestTheSweepLeavesAPackAnotherProcessIsWriting(t *testing.T) {
	dir := t.TempDir()
	markSegDir(t, dir)
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	put(t, running, 0, 2)
	pack, err := os.Open(packPathIn(dir, 0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pack.Close() }()
	before := fileSize(t, pack)
	// The running process holds its pack's lock for as long as it lives, which
	// here is only as long as running is reachable: once it is not, a collection
	// closes the pack's descriptor and with it the flock, and the sweep rightly
	// takes a pack nobody holds (#2329). A collection is forced here so that the
	// KeepAlive below, and not the scheduler, decides it.
	runtime.GC()

	result, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if result.Unfinished != 0 || result.Recovered != 0 || result.Packs != 0 {
		t.Errorf("the sweep took the running process's pack as a previous run's: %+v", result)
	}
	if after := fileSize(t, pack); after != before {
		t.Errorf("the running process's pack went from %d to %d bytes under the sweep", before, after)
	}
	if _, err := os.Stat(packPathIn(dir, 0)); err != nil {
		t.Errorf("the sweep unlinked the running process's pack: %v", err)
	}
	runtime.KeepAlive(running)
}

// TestATakerStartsAfterTheLastCommittedPack is #2262's third criterion:
// the committed packs a process finds after taking the term end where the old
// writer's last commit before the fence did, so its first position is the one
// after them, and the old writer's later positions are nowhere on the volume.
func TestATakerStartsAfterTheLastCommittedPack(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	old := newSpillWith(t, dir, 40*time.Second, 0, nil)
	old.FenceWith(terms)
	put(t, old, 0, 7) // partition 0 rolls and commits; 5 and 6 are open in partition 1
	old.Settle()

	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	if err := taker.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	_ = old.Put(refA, 7, bytesFor(7))
	_, _ = old.CommitOpenPacks(t.Context())

	committed, err := taker.CommittedPositions(refA)
	if err != nil {
		t.Fatal(err)
	}
	if want := []int64{0, 1, 2, 3, 4}; !slices.Equal(committed, want) {
		t.Fatalf("after the fence the volume holds %v committed, want %v", committed, want)
	}
	first := slices.Max(committed) + 1
	put(t, taker, first, first+2)
	if n, err := taker.CommitOpenPacks(t.Context()); n != 1 || err != nil {
		t.Fatalf("the taker's CommitOpenPacks = %d, %v", n, err)
	}
	if _, err := taker.Get(refA, first); err != nil {
		t.Errorf("the taker's first position %d does not read back: %v", first, err)
	}
}

// TestTheSweepLeavesAPackAWriterReplacedUnderIt is review r1's N2 on #2262: a
// writer that unlinks a pack between the sweep's open and its lock, and creates
// the path again as its own locked pack, is not swept: the sweep acts by path,
// so it checks that the file it locked is still the one there.
func TestTheSweepLeavesAPackAWriterReplacedUnderIt(t *testing.T) {
	dir := t.TempDir()
	markSegDir(t, dir)
	path := packPathIn(dir, 0)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytesFor(0), spillFileMode); err != nil { // a previous run's footerless pack
		t.Fatal(err)
	}
	writer := newSpillWith(t, dir, 40*time.Second, 0, nil)
	sweepOpened = func(string) {
		sweepOpened = func(string) {}
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		put(t, writer, 0, 2)
	}
	t.Cleanup(func() { sweepOpened = func(string) {} })

	result, err := newSpillIn(t, dir).ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	if result.Unfinished != 0 || result.Recovered != 0 {
		t.Errorf("the sweep took the writer's new pack for the old one: %+v", result)
	}
	put(t, writer, 2, 3)
	if n, err := writer.CommitOpenPacks(t.Context()); n != 1 || err != nil {
		t.Fatalf("the writer's CommitOpenPacks = %d, %v", n, err)
	}
	for seg := range int64(3) {
		if _, err := writer.Get(refA, seg); err != nil {
			t.Errorf("the writer's pack lost segment %d under the sweep: %v", seg, err)
		}
	}
}

// TestTheSegdirLockIsAFileOpenForWritingAndNoSweepCountsIt is review r1's N3 on
// #2262: HoldSegDir locks a regular file opened for writing, which an
// exclusive lock needs where flock is a whole-file fcntl lock (Linux NFS), and
// neither the adopting sweep of a fresh volume nor a later one counts that file
// as content, so a start logs what it logged before.
func TestTheSegdirLockIsAFileOpenForWritingAndNoSweepCountsIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "segdir")
	release, err := HoldSegDir(dir, false)
	if err != nil {
		t.Fatalf("HoldSegDir: %v", err)
	}
	defer release()
	lock, err := os.OpenFile(filepath.Join(dir, segDirLock), os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("the segdir lock is not a file under the segdir: %v", err)
	}
	defer func() { _ = lock.Close() }()
	if err := lockFile(lock, false); !errors.Is(err, errHeld) {
		t.Errorf("an exclusive lock on %s beside HoldSegDir = %v, want it held", segDirLock, err)
	}
	for _, pass := range []string{"adopting", "marked"} {
		result, err := newSpillIn(t, dir).ReclaimPreviousRuns(nil)
		if err != nil || result.Foreign != 0 {
			t.Errorf("the %s sweep counted %d foreign entries (%v); the lock is the node's", pass, result.Foreign, err)
		}
	}
}

// TestATakerResumedAfterATakeBackTakesNothingFromTheSealedTerm is #2331 at the
// spill: once the running node has taken its term back, a taker resuming from
// the term the seal carried is refused with api.ErrStaleTerm, and one taking
// from the channel's term as it stands takes it.
func TestATakerResumedAfterATakeBackTakesNothingFromTheSealedTerm(t *testing.T) {
	dir := t.TempDir()
	terms := newSharedTerms()
	running := newSpillWith(t, dir, 40*time.Second, 0, nil)
	running.FenceWith(terms)
	if err := running.TakeTerm(channelA); err != nil { // the term the seal carries: 1
		t.Fatal(err)
	}
	if err := running.TakeTerm(channelA); err != nil { // the take-back: 2
		t.Fatal(err)
	}

	taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
	taker.FenceWith(terms)
	if err := taker.TakeTermFrom(channelA, 1); !errors.Is(err, api.ErrStaleTerm) {
		t.Errorf("TakeTermFrom(1) after a take-back = %v, want api.ErrStaleTerm", err)
	}
	if err := taker.TakeTermFrom(channelA, 2); err != nil {
		t.Errorf("TakeTermFrom(2) = %v, want nil", err)
	}
}
