package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// unwrittenSource is the session half output.Writer reads the runs from.
type unwrittenSource interface {
	Unwritten() []Unwritten
}

// unwrittenPositions drains a session's spans into the positions they cover,
// failing on a span that is empty or names another namespace.
func unwrittenPositions(t *testing.T, session api.SegmentWriteSession) []int64 {
	t.Helper()
	source, ok := session.(unwrittenSource)
	if !ok {
		t.Fatal("the write session hands over no positions the volume did not write")
	}
	var positions []int64
	for _, span := range source.Unwritten() {
		if span.Track != refFor(trackV0, 1) || span.To <= span.From {
			t.Fatalf("run %+v: want a non-empty run of configuration 1, track %s", span, trackV0)
		}
		for seg := span.From; seg < span.To; seg++ {
			positions = append(positions, seg)
		}
	}
	slices.Sort(positions)
	return positions
}

// positionsIn is [from, to).
func positionsIn(from, to int64) []int64 {
	var out []int64
	for seg := from; seg < to; seg++ {
		out = append(out, seg)
	}
	return out
}

// TestARefusedPositionIsMarkedMissingWhenTheRingLetsItGo is dev-2523: a position
// the volume refused is answered "written" to the ring, so once the ring lets
// it go nothing serves it. This process's floor stops listing it
// (TestARefusedPackRaisesTheFloorAboveThePacksBelowIt), but the floor is this
// process's memory: the next one, a restart or a takeover's taker, has none
// over the hole, serves the packs around it and nothing in it. The session
// hands the positions over as the ring lets them go, and not before, since
// until then the ring serves them (dev-2523), for its writer to log as a closed
// missing span.
func TestARefusedPositionIsMarkedMissingWhenTheRingLetsItGo(t *testing.T) {
	// Partitions 0 and 1 commit, the quota refuses 2 to 5, and the ring keeps
	// the hot tail, 4 and 5, so 2 and 3 have left it. The window keeps
	// everything on disk, so no unlink is what took them.
	memStore, spill, dir := spilling(t, 100*time.Second, packQuota, nil)
	session := openSession(t, memStore, 0)
	ref := refFor(trackV0, 1)
	writeSegments(t, session, 6*testPartition)
	spill.Settle()

	for seg := int64(2 * testPartition); seg < 4*testPartition; seg++ {
		if _, _, err := memStore.Read(ref, seg); !errors.Is(err, ErrNotFound) {
			t.Fatalf("position %d reads %v, want %v: the fixture needs it refused and out of the ring",
				seg, err, ErrNotFound)
		}
	}
	if got, want := unwrittenPositions(t, session), positionsIn(2*testPartition, 4*testPartition); !slices.Equal(got, want) {
		t.Errorf("the session marked %v missing, want %v: the refused positions the ring let go, "+
			"and none it still serves", got, want)
	}
	if got := unwrittenPositions(t, session); len(got) != 0 {
		t.Errorf("a second read marked %v again, want each position handed over once", got)
	}

	// The next process has no floor over the hole: it serves the packs below it
	// and answers nothing for the hole, so only the span says why.
	next := newSpillIn(t, dir)
	if floor := next.ContiguousFrom(ref); floor != 0 {
		t.Fatalf("the next process's floor is partition %d; this test's premise is that it has none", floor)
	}
	if _, err := next.Get(ref, 0); err != nil {
		t.Fatalf("the next process reads position 0 as %v, want it served from pack 0", err)
	}
	if _, err := next.Get(ref, 2*testPartition); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the next process reads refused position %d as %v, want %v", 2*testPartition, err, ErrNotFound)
	}

	// The two partitions still in the ring are marked once it lets them go.
	writeSegmentsFrom(t, session, 6*testPartition, 7*testPartition)
	if got, want := unwrittenPositions(t, session), positionsIn(4*testPartition, 5*testPartition); !slices.Equal(got, want) {
		t.Errorf("after one more roll the session marked %v missing, want %v", got, want)
	}
}

// TestATakersReleaseNamesThePositionsItCouldNotWrite is dev-2523 after 'E': a
// taker's held positions were answered "written" to its ring while held, and
// the ring let the oldest go before Release ran. Release names the ones the
// quota refused, for the taker's ERROR, and the ring marks each one once it
// has let it go: those it let go while held at its next roll.
func TestATakersReleaseNamesThePositionsItCouldNotWrite(t *testing.T) {
	memStore, spill, _ := spilling(t, 100*time.Second, packQuota, nil)
	session := openSession(t, memStore, 0)
	ref := refFor(trackV0, 1)
	spill.Hold()
	writeSegments(t, session, 6*testPartition)
	if got := unwrittenPositions(t, session); len(got) != 0 {
		t.Fatalf("the session marked %v missing while the tier held them, want none: Release may write them", got)
	}

	unwritten, err := spill.Release()
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	want := []Unwritten{{Track: ref, From: 2 * testPartition, To: 6 * testPartition}}
	if !slices.Equal(unwritten, want) {
		t.Errorf("Release named %v unwritten, want %v: the held positions the quota refused", unwritten, want)
	}

	writeSegmentsFrom(t, session, 6*testPartition, 7*testPartition)
	if got, want := unwrittenPositions(t, session), positionsIn(2*testPartition, 5*testPartition); !slices.Equal(got, want) {
		t.Errorf("after the next roll the session marked %v missing, want %v: the refused positions "+
			"below the ring's hot tail", got, want)
	}
}

// TestEachCauseOfAnUnwrittenPositionIsMarkedWhenTheRingLetsItGo is dev-2523's
// scope, one row per place a position is answered "written" and no pack keeps
// it. Four partitions are written with a window that unlinks nothing, so the
// ring's hot tail of two keeps 2 and 3, and every position of 0 and 1 that no
// pack holds is handed over, and nothing else.
func TestEachCauseOfAnUnwrittenPositionIsMarkedWhenTheRingLetsItGo(t *testing.T) {
	for _, row := range []struct {
		name string
		// before runs once the tier is built and before the first write; during
		// runs once [0, at) is written.
		before func(t *testing.T, spill *Spill)
		at     int64
		during func(t *testing.T, spill *Spill)
		want   []int64
	}{
		{
			// The track's directory cannot be made, so every pack's create fails.
			name: "a refused create",
			before: func(t *testing.T, spill *Spill) {
				dir := spill.trackDir(refFor(trackV0, 1))
				if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dir, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: positionsIn(0, 2*testPartition),
		},
		{
			// Partition 0's pack loses its file after two positions: the third
			// write fails, and the two already in the pack go with it.
			name: "a write error, and the positions already in the discarded pack",
			at:   2,
			during: func(t *testing.T, spill *Spill) {
				spill.mu.Lock()
				defer spill.mu.Unlock()
				if err := spill.open[keyOf(refFor(trackV0, 1))].file.Close(); err != nil {
					t.Fatal(err)
				}
			},
			want: positionsIn(0, testPartition),
		},
		{
			// Every pack's tail fails to reach the volume.
			name: "a failed commit",
			before: func(_ *testing.T, spill *Spill) {
				spill.syncPack = func(*os.File, []byte) error { return errors.New("the volume refused the sync") }
			},
			want: positionsIn(0, 2*testPartition),
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			memStore, spill, _ := spilling(t, 100*time.Second, 0, nil)
			session := openSession(t, memStore, 0)
			if row.before != nil {
				row.before(t, spill)
			}
			writeSegments(t, session, row.at)
			if row.during != nil {
				row.during(t, spill)
			}
			writeSegmentsFrom(t, session, row.at, 4*testPartition)
			spill.Settle()
			if got := unwrittenPositions(t, session); !slices.Equal(got, row.want) {
				t.Errorf("the session marked %v missing, want %v", got, row.want)
			}
		})
	}
}

// TestAHeldPutThatFailsInReleaseIsNamedAndMarked: Release writes what the tier
// held in the order it held it, so a position held after a later partition's
// arrives out of order, and Release names it as one it could not write.
func TestAHeldPutThatFailsInReleaseIsNamedAndMarked(t *testing.T) {
	spill := newSpillWith(t, t.TempDir(), 100*time.Second, 0, nil)
	ref := refFor(trackV0, 1)
	spill.Hold()
	for _, seg := range []int64{testPartition + 2, 2} {
		if err := spill.Put(ref, seg, bytesFor(seg)); err != nil {
			t.Fatalf("a held Put(%d): %v", seg, err)
		}
	}
	unwritten, err := spill.Release()
	if !errors.Is(err, ErrOutOfOrder) {
		t.Errorf("Release answered %v, want %v for the position held out of order", err, ErrOutOfOrder)
	}
	want := []Unwritten{{Track: ref, From: 2, To: 3}}
	if !slices.Equal(unwritten, want) {
		t.Errorf("Release named %v unwritten, want %v", unwritten, want)
	}
	if got := spill.takeUnwritten(ref, testPartition); !slices.Equal(got, want) {
		t.Errorf("the ring would mark %v once it lets partition 0 go, want %v", got, want)
	}
}

// TestARetiredConfigurationsRefusedPositionsAreMarkedAsTheLiveOneRolls: a
// Configuration a newer one took over from is swept only on the live one's
// rolls (dev-498), so its refused positions are handed over there, to the live
// session, under their own Configuration.
func TestARetiredConfigurationsRefusedPositionsAreMarkedAsTheLiveOneRolls(t *testing.T) {
	memStore, spill, _ := spilling(t, 100*time.Second, packQuota, nil)
	opened := api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)}
	if err := memStore.RecordConfiguration(channelA, opened); err != nil {
		t.Fatal(err)
	}
	writeSegments(t, openSession(t, memStore, 0), 4*testPartition)
	spill.Settle()

	opened.ConfigID = 2
	if err := memStore.RecordConfiguration(channelA, opened); err != nil {
		t.Fatal(err)
	}
	live := openScope(t, memStore, 2)
	t.Cleanup(func() { _ = live.Close() })
	writeSegmentsFrom(t, live, 4*testPartition, 4*testPartition+1)
	if got, want := unwrittenPositions(t, live), positionsIn(2*testPartition, 3*testPartition); !slices.Equal(got, want) {
		t.Errorf("the live session marked %v of configuration 1 missing, want %v: the refused partition "+
			"the live roll took out of the ring", got, want)
	}
}

// TestEveryUnwrittenPositionLeftIsHandedOverAtTheLastCommit is dev-2576's first
// case (dev-2576): a process ends with the ring's hot tail in RAM, so a refused
// position it holds is never let go and never marked, and the next process
// lists it with no gap mark. Once the last commit has run, the drain's or a
// takeover's seal, the tier hands over every position still unwritten, the
// ring's included, once.
func TestEveryUnwrittenPositionLeftIsHandedOverAtTheLastCommit(t *testing.T) {
	// As TestARefusedPositionIsMarkedMissingWhenTheRingLetsItGo: the quota
	// refuses 2 to 5, and the ring let 2 and 3 go, which the session marked.
	memStore, spill, _ := spilling(t, 100*time.Second, packQuota, nil)
	session := openSession(t, memStore, 0)
	ref := refFor(trackV0, 1)
	writeSegments(t, session, 6*testPartition)
	spill.Settle()
	if got, want := unwrittenPositions(t, session), positionsIn(2*testPartition, 4*testPartition); !slices.Equal(got, want) {
		t.Fatalf("the session marked %v missing, want %v: the fixture needs 4 and 5 still in the ring", got, want)
	}
	if _, err := spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}

	want := []Unwritten{{Track: ref, From: 4 * testPartition, To: 6 * testPartition}}
	if got := spill.Unwritten(); !slices.Equal(got, want) {
		t.Errorf("at the last commit the tier handed over %v, want %v: the refused positions the ring "+
			"still holds", got, want)
	}
	if got := spill.Unwritten(); len(got) != 0 {
		t.Errorf("a second hand-over gave %v again, want each position handed over once", got)
	}
}

// TestATakersReleaseRecordsAHeldPositionTheVolumeLacksBelowTheSeal is dev-2576's
// second case (dev-2523): Release skips a held position at or below the volume's
// newest committed one, which the running node wrote (dev-2264). One the volume
// lacks, which the running node's quota refused or it never wrote, is recorded
// unwritten, and the taker's ring, which keeps its copy, marks it as it lets
// it go. It is not one Release names: Release wrote nothing for it.
func TestATakersReleaseRecordsAHeldPositionTheVolumeLacksBelowTheSeal(t *testing.T) {
	// The running node committed partitions 0 and 2, and not 1.
	dir := t.TempDir()
	ref := refFor(trackV0, 1)
	running := newSpillWith(t, dir, 100*time.Second, 0, nil)
	for _, seg := range append(positionsIn(0, testPartition), positionsIn(2*testPartition, 3*testPartition)...) {
		if err := running.Put(ref, seg, bytesFor(seg)); err != nil {
			t.Fatalf("the running node's Put(%d): %v", seg, err)
		}
	}
	if _, err := running.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}

	// The taker cut 0 to 3 held; its ring keeps 2 and 3 as its hot tail.
	retention := fixedRetention(Retention{Window: 100 * time.Second, SegmentDuration: testD})
	taker := newSpillWith(t, dir, 100*time.Second, 0, nil)
	memStore := NewMemory(Options{WriteThrough: taker, Retention: retention})
	session := openSession(t, memStore, 0)
	taker.Hold()
	writeSegments(t, session, 4*testPartition)
	unwritten, err := taker.Release()
	if err != nil || len(unwritten) != 0 {
		t.Errorf("Release named %v unwritten (error %v), want none and nil: it wrote every position past the seal",
			unwritten, err)
	}
	if _, err := taker.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}
	for _, seg := range []int64{0, 2 * testPartition, 3 * testPartition} {
		if _, err := taker.Get(ref, seg); err != nil {
			t.Fatalf("the volume reads position %d as %v: the fixture needs 0, 2 and 3 on it", seg, err)
		}
	}

	// The ring lets 0 and 1 go at the taker's next roll, and marks 1.
	writeSegmentsFrom(t, session, 4*testPartition, 4*testPartition+1)
	if got, want := unwrittenPositions(t, session), positionsIn(testPartition, 2*testPartition); !slices.Equal(got, want) {
		t.Errorf("the taker's ring marked %v missing as it let 0 and 1 go, want %v: the held positions "+
			"below the seal the volume lacks", got, want)
	}
}
