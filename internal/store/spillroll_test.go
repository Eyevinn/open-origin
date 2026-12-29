package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: a spill pack's roll and commit off the write lock: one channel's
// roll does not stall another's Put, a commit is two syncs, and a Get or an
// eviction meets a commit still running (dev-2267, dev-2368).

// holdSync makes spill's commit of the pack at each path wait inside its first
// sync until release runs, and sends on entered once each is there: a slow
// disk's fsync, without a slow disk (dev-2267). Set before the roll, so the commit
// goroutine sees it.
func holdSync(t *testing.T, spill *Spill, paths ...string) (entered <-chan struct{}, release func()) {
	t.Helper()
	in, out := make(chan struct{}, len(paths)), make(chan struct{})
	held := make(map[string]*sync.Once, len(paths))
	for _, path := range paths {
		held[path] = new(sync.Once)
	}
	var released sync.Once
	spill.syncPack = func(file *os.File, data []byte) error {
		if once := held[file.Name()]; once != nil {
			once.Do(func() {
				in <- struct{}{}
				<-out
			})
		}
		return writeAndSync(file, data)
	}
	release = func() { released.Do(func() { close(out) }) }
	t.Cleanup(release)
	return in, release
}

// rollHeld writes partition 0 of a and rolls it, with the commit held inside
// its sync, and returns once the commit is there.
func rollHeld(t *testing.T, spill *Spill, a api.TrackRef) (release func()) {
	t.Helper()
	t.Cleanup(spill.Settle)
	entered, release := holdSync(t, spill, spill.packPath(a, 0))
	for seg := int64(0); seg <= testPartition; seg++ {
		if err := spill.Put(a, seg, bytesFor(seg)); err != nil {
			t.Fatalf("Put(%d): %v", seg, err)
		}
	}
	<-entered
	return release
}

// TestOneChannelsRollDoesNotStallAnothersPut is dev-2267's cause at unit level:
// while channel a's pack commit waits in its sync, channel b, whose pack is
// not rolling, appends a segment. Put runs on the sink goroutine (memory.go's
// CompleteSegment), so a b that waits here is b's packager waiting on a's disk.
func TestOneChannelsRollDoesNotStallAnothersPut(t *testing.T) {
	retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	a := api.TrackRef{Channel: "a", ConfigID: 1, Track: "v"}
	b := api.TrackRef{Channel: "b", ConfigID: 1, Track: "v"}
	if err := spill.Put(b, 0, bytesFor(0)); err != nil {
		t.Fatalf("Put(b, 0): %v", err)
	}
	release := rollHeld(t, spill, a)

	// Every Put has returned, so only a's commit, held in its sync, can hold
	// the lock: a roll that held it there fails here at once, not at WaitCap.
	if !spill.mu.TryLock() {
		t.Fatal("the spill lock is held while channel a's pack commit waits in its sync: " +
			"every channel's Put waits on one channel's disk")
	}
	spill.mu.Unlock()

	appended := make(chan error, 1)
	go func() { appended <- spill.Put(b, 1, bytesFor(1)) }()
	select {
	case err := <-appended:
		if err != nil {
			t.Fatalf("Put(b, 1): %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		release()
		<-appended
		t.Fatalf("channel b's Put of a segment mid-partition waited on channel a's pack sync: " +
			"one write lock for the whole node holds every channel's packager behind every roll")
	}
}

// TestAPackCommitIsTwoSyncsAndAPutNone: a pack commit puts its index and its
// footer on the volume, two syncs, and a Put that does not roll syncs nothing
// (dev-2368). A sync per Put, or a third per commit, costs throughput on a slow
// disk, the case dev-2370 is about. Settle after each Put lets the roll's commit,
// which runs on its own goroutine, land before the count.
func TestAPackCommitIsTwoSyncsAndAPutNone(t *testing.T) {
	retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	var syncs atomic.Int64
	spill.syncPack = func(file *os.File, data []byte) error {
		syncs.Add(1)
		return writeAndSync(file, data)
	}
	a := api.TrackRef{Channel: "a", ConfigID: 1, Track: "v"}
	const rolls = 3
	for seg := int64(0); seg <= rolls*testPartition; seg++ {
		before := syncs.Load()
		if err := spill.Put(a, seg, bytesFor(seg)); err != nil {
			t.Fatalf("Put(%d): %v", seg, err)
		}
		spill.Settle()
		want := int64(0)
		if seg > 0 && seg%testPartition == 0 {
			want = 2
		}
		if got := syncs.Load() - before; got != want {
			t.Fatalf("Put(%d) made %d syncs; want %d (two per pack commit, none per segment)", seg, got, want)
		}
	}
	if got := syncs.Load(); got != 2*rolls {
		t.Fatalf("%d rolls made %d syncs; want %d", rolls, got, 2*rolls)
	}
}

// TestAGetWaitsForThePackItsPartitionIsStillCommitting: a position whose pack
// has rolled but not committed reads back once the commit lands, rather than as
// absent. On a direct Spill.Get, which this is, the ring may already have
// dropped it, since the commit no longer finishes inside the roll (dev-2267), so
// an absent here would be a 404 for a position inside the window. Memory's ring
// keeps the partition until the commit settles (dev-2307).
func TestAGetWaitsForThePackItsPartitionIsStillCommitting(t *testing.T) {
	retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	a := api.TrackRef{Channel: "a", ConfigID: 1, Track: "v"}
	release := rollHeld(t, spill, a)

	type answer struct {
		data []byte
		err  error
	}
	got := make(chan answer, 1)
	go func() {
		data, err := spill.Get(a, 0)
		got <- answer{data, err}
	}()
	// An absence window: the read must still be waiting when it runs out.
	select {
	case r := <-got:
		t.Fatalf("Get(0) answered (%v) while its pack was still in its sync; want it to wait for the commit", r.err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case r := <-got:
		if r.err != nil || !bytes.Equal(r.data, bytesFor(0)) {
			t.Fatalf("Get(0) after the commit landed = %d bytes, %v; want segment 0", len(r.data), r.err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("Get(0) never answered after the commit landed")
	}
}

// TestAPartitionEvictedWhileItsPackCommitsIsUnlinkedWhenTheCommitLands: the
// floor rises at the eviction, and the pack the commit was still writing goes
// when the commit lands, its bytes off the books and never reported written.
func TestAPartitionEvictedWhileItsPackCommitsIsUnlinkedWhenTheCommitLands(t *testing.T) {
	reporter := newRecordingReporter()
	retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
	dir := t.TempDir()
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: retention, Reporter: reporter})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	a := api.TrackRef{Channel: "a", ConfigID: 1, Track: "v"}
	release := rollHeld(t, spill, a)
	path := spill.packPath(a, 0)

	if err := spill.EvictPartition(a, 0); err != nil {
		t.Fatalf("EvictPartition(0): %v", err)
	}
	if floor := spill.ContiguousFrom(a); floor < 1 {
		t.Fatalf("ContiguousFrom = %d right after the eviction; want at least 1", floor)
	}
	if !exists(t, path) {
		t.Fatal("the pack was unlinked under the commit still writing it")
	}

	release()
	spill.Settle()
	if exists(t, path) {
		t.Fatal("the evicted pack is still on the volume after its commit landed")
	}
	if written, refused := reporter.packsWritten(), reporter.packsRefused(); len(written)+len(refused) != 0 {
		t.Fatalf("an evicted pack was reported: written %v, refused %v; want neither", written, refused)
	}
	if total, volume := spill.quotaTotal(), volumeBytes(t, dir); total != volume {
		t.Fatalf("the books say %d bytes and the volume holds %d", total, volume)
	}
	if _, err := spill.Get(a, 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(0) of the evicted partition = %v; want ErrNotFound", err)
	}
}

// TestRollingAcrossNamespacesAtOnceNoPutWaitsOnACommit: n namespaces each hold
// an open pack of testPartition segments, then all roll at once, one goroutine
// each, as n sinks do at a grid instant, with every commit held in its sync.
// Every Put returns, and then the spill lock is free: the roll-stall guard's
// bound (TestOneChannelsRollDoesNotStallAnothersPut) across n rolls (dev-2386).
// While the commit ran under the tier's one write lock, the slowest of the n
// waited about n rolls (dev-2267); each Put's wait is logged against a roll alone.
func TestRollingAcrossNamespacesAtOnceNoPutWaitsOnACommit(t *testing.T) {
	segment := make([]byte, 256<<10)
	for _, n := range []int{1, 20} {
		retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
		spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: retention})
		if err != nil {
			t.Fatalf("NewSpill: %v", err)
		}
		t.Cleanup(spill.Settle)
		refs, paths := make([]api.TrackRef, n), make([]string, n)
		for i := range refs {
			refs[i] = api.TrackRef{Channel: api.ChannelID(fmt.Sprintf("c%02d", i)), ConfigID: 1, Track: "v"}
			for seg := int64(0); seg < testPartition; seg++ {
				if err := spill.Put(refs[i], seg, segment); err != nil {
					t.Fatalf("Put: %v", err)
				}
			}
			paths[i] = spill.packPath(refs[i], 0)
		}
		entered, release := holdSync(t, spill, paths...)
		waits := make([]time.Duration, n)
		returned := make(chan error, n)
		start := make(chan struct{})
		for i, ref := range refs {
			go func() {
				<-start
				began := time.Now()
				err := spill.Put(ref, testPartition, segment)
				waits[i] = time.Since(began)
				returned <- err
			}()
		}
		close(start)
		deadline := time.After(testsupport.WaitCap(t))
		for range n {
			select {
			case err := <-returned:
				if err != nil {
					t.Fatalf("Put: %v", err)
				}
			case <-deadline:
				t.Fatalf("n=%d: a Put that rolls waited on another namespace's pack commit, held in its sync: "+
					"one write lock for the whole node holds every channel's packager behind every roll", n)
			}
		}
		for range n {
			select {
			case <-entered:
			case <-deadline:
				t.Fatalf("n=%d: a rolled pack's commit never reached its sync", n)
			}
		}
		// Every Put has returned, so only the n commits, held in their syncs,
		// can hold the lock.
		if !spill.mu.TryLock() {
			t.Fatalf("n=%d: the spill lock is held while the rolled packs' commits wait in their syncs", n)
		}
		spill.mu.Unlock()
		release()
		spill.Settle()
		sort.Slice(waits, func(i, j int) bool { return waits[i] < waits[j] })
		t.Logf("n=%d namespaces rolling at once: fastest Put %v, median %v, slowest %v",
			n, waits[0], waits[n/2], waits[n-1])
	}
}

// TestACommitThatLandsAfterItsNamespaceIsReleasedReportsNothing: the release's
// Reporter.Released is the last word on a namespace (finishSweeps), so a commit
// still in its sync when the release came reports neither the pack nor the
// namespace's resident bytes when it lands.
func TestACommitThatLandsAfterItsNamespaceIsReleasedReportsNothing(t *testing.T) {
	reporter := newRecordingReporter()
	retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: retention, Reporter: reporter})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	a := api.TrackRef{Channel: "a", ConfigID: 1, Track: "v"}
	release := rollHeld(t, spill, a)
	spill.release(a)
	gauge := reporter.residentBytes(a.Track)

	release()
	spill.Settle()
	if written, refused := reporter.packsWritten(), reporter.packsRefused(); len(written)+len(refused) != 0 {
		t.Fatalf("a commit that landed after its namespace was released was reported: written %v, refused %v; want neither",
			written, refused)
	}
	if after := reporter.residentBytes(a.Track); after != gauge {
		t.Fatalf("the released namespace's resident gauge moved from %d to %d when the commit landed", gauge, after)
	}
}

// TestACreateStepsPastAPackStillCommittingAtItsPath: a create at a partition
// path whose pack is still in its commit's sync, footerless, steps past it to
// the next free name rather than taking the path, so the pack in flight commits
// whole (SM10.G1). Without the guard the create takes the path: the commit's
// lock refuses the partition where flock holds, and the create truncates the
// pack in flight where it does not. Only a namespace re-admitted or resumed
// inside the commit window creates the path again, so the create is asked for
// directly.
func TestACreateStepsPastAPackStillCommittingAtItsPath(t *testing.T) {
	retention := fixedRetention(Retention{Window: time.Hour, SegmentDuration: testD})
	spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: retention})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	a := api.TrackRef{Channel: "a", ConfigID: 1, Track: "v"}
	release := rollHeld(t, spill, a)
	committing := spill.packPath(a, 0)

	spill.mu.Lock()
	created, err := spill.createLocked(a, 0)
	spill.mu.Unlock()
	if err != nil {
		t.Fatalf("creating partition 0 again while its pack commits: %v", err)
	}
	_ = created.file.Close()
	if created.path == committing {
		t.Fatalf("the create took %s, the path of the pack still committing", committing)
	}
	release()
	spill.Settle()
	if _, committed, err := packCommitted(committing); err != nil || !committed {
		t.Fatalf("the pack that was committing reads committed=%v, %v; want it committed whole", committed, err)
	}
}
