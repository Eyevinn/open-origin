package store

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// fixedRetention answers every channel with the same Retention, which is all
// most of these tests need: the janitor's arithmetic, not which channel it
// runs against.
func fixedRetention(ret Retention) func(api.ChannelID) Retention {
	return func(api.ChannelID) Retention { return ret }
}

// TestPartitionDurationAndK is the d table Decision 4 is pinned against: the
// 10s floor binds through d = 2s, 5·d takes over beyond it, and K is always
// an exact integer — the property that keeps partition = floor(N/K)
// grid-aligned by construction.
func TestPartitionDurationAndK(t *testing.T) {
	cases := []struct {
		name        string
		d           time.Duration
		wantNominal time.Duration
		wantK       int64
	}{
		{"500ms: the 10s floor binds", 500 * time.Millisecond, 10 * time.Second, 20},
		{"700ms: the floor binds and does not divide evenly", 700 * time.Millisecond, 10 * time.Second, 15},
		{"1s: the 10s floor binds", time.Second, 10 * time.Second, 10},
		{"2s default: 5d lands exactly on the floor", 2 * time.Second, 10 * time.Second, 5},
		{"3s: 5d exceeds the floor", 3 * time.Second, 15 * time.Second, 5},
		{"10s: 5d exceeds the floor", 10 * time.Second, 50 * time.Second, 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := partitionDuration(tc.d); got != tc.wantNominal {
				t.Errorf("partitionDuration(%s) = %s, want %s", tc.d, got, tc.wantNominal)
			}
			k := partitionSize(tc.d)
			if k != tc.wantK {
				t.Errorf("partitionSize(%s) = %d, want %d", tc.d, k, tc.wantK)
			}
			// K·d must never undershoot the nominal size: an undershoot would
			// mean a partition that is smaller than Decision 4's floor, not
			// merely rounded up to grid-align.
			if effective := time.Duration(k) * tc.d; effective < tc.wantNominal {
				t.Errorf("K·d = %s is smaller than the nominal %s", effective, tc.wantNominal)
			}
		})
	}
}

// TestPartitionSizeAtANonDividingDurationPinsTheEffectiveSize is the case the
// outline calls out by name: at d = 1.001s the 10s floor binds, and 10s does
// not divide 1.001s, so K rounds up to keep the partition grid-aligned — and
// the *effective* size, K·d, is 10.01s. Asserting 10s here instead would be
// pinning the nominal size, not the one the ring actually uses.
func TestPartitionSizeAtANonDividingDurationPinsTheEffectiveSize(t *testing.T) {
	d := 1001 * time.Millisecond

	if got, want := partitionDuration(d), 10*time.Second; got != want {
		t.Fatalf("partitionDuration(%s) = %s, want %s — the floor should still bind", d, got, want)
	}

	k := partitionSize(d)
	if k != 10 {
		t.Fatalf("partitionSize(%s) = %d, want 10", d, k)
	}

	effective := time.Duration(k) * d
	wantEffective := 10*time.Second + 10*time.Millisecond
	if effective != wantEffective {
		t.Errorf("K·d = %s, want %s — the effective size the ring actually keeps, not the nominal 10s",
			effective, wantEffective)
	}
}

// TestNilRetentionEvictsNothing: Options{} — every existing test's shape — must
// keep behaving exactly as before the janitor existed. The ring is unbounded
// and stays that way for as long as the channel writes to it.
func TestNilRetentionEvictsNothing(t *testing.T) {
	memStore := NewMemory(Options{})
	session := openSession(t, memStore, 0)

	const total = 200 // several partitions' worth at any plausible d
	for seg := int64(0); seg < total; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	for seg := int64(0); seg < total; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); err != nil {
			t.Errorf("segment %d: %v, want it still resident — Retention is nil", seg, err)
		}
	}
}

// TestAPartitionRollDropsTheWholeUnitNeverASegment is ARC-2's own test: an
// evicted partition is gone in full, and a resident one is untouched in full —
// there is no third state where only some of a partition's segments survive.
func TestAPartitionRollDropsTheWholeUnitNeverASegment(t *testing.T) {
	const d = 2 * time.Second                                           // K = 5, effective partition = 10s
	retained := Retention{Window: 10 * time.Second, SegmentDuration: d} // resident = 2

	memStore := NewMemory(Options{Retention: fixedRetention(retained)})
	session := openSession(t, memStore, 0)

	// Three partitions: [0,5) [5,10) [10,15).
	for seg := int64(0); seg < 15; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	for seg := int64(0); seg < 5; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); !errors.Is(err, ErrNotFound) {
			t.Errorf("segment %d (evicted partition 0) = %v, want %v", seg, err, ErrNotFound)
		}
	}
	for seg := int64(5); seg < 15; seg++ {
		got := readWhole(t, memStore, seg)
		if len(got) != 1 || got[0] != byte(seg) {
			t.Errorf("segment %d in a resident partition = %q, want the single byte %d", seg, got, byte(seg))
		}
	}
}

// TestTheInFlightPartitionIsNeverDroppedHoweverSmallWindowIs is Decision 9's
// own test: window is driven down to a single segment's worth, the arithmetic
// minimum, and the partition holding the segment currently being written must
// still be there — because the janitor reads trackState.highest (advanced on
// open), never the packaged-through watermark (advanced on completion).
func TestTheInFlightPartitionIsNeverDroppedHoweverSmallWindowIs(t *testing.T) {
	const d = 2 * time.Second
	retained := Retention{Window: d, SegmentDuration: d} // the smallest positive window

	memStore := NewMemory(Options{Retention: fixedRetention(retained)})
	session := openSession(t, memStore, 0)

	for seg := int64(0); seg < 10; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	// Segment 10 opens the third partition and is deliberately left
	// incomplete — the segment "currently being written".
	if err := session.AppendChunk(trackV0, 10, []byte("partial")); err != nil {
		t.Fatalf("AppendChunk(10): %v", err)
	}

	// Partition 0 is now stale under any window this small and must be gone.
	for seg := int64(0); seg < 5; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); !errors.Is(err, ErrNotFound) {
			t.Errorf("segment %d = %v, want %v — a window this small must still evict what is not in flight",
				seg, err, ErrNotFound)
		}
	}
	// Partition 1, the resident margin's second slot, survives too.
	for seg := int64(5); seg < 10; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); err != nil {
			t.Errorf("segment %d: %v, want it still resident", seg, err)
		}
	}

	// Partition 2 — holding segment 10, still open — must not have been
	// dropped out from under its own writer.
	reader, size, err := memStore.Read(refFor(trackV0, 1), 10)
	if err != nil {
		t.Fatalf("the in-flight segment was evicted out from under its writer: %v", err)
	}
	buf := make([]byte, size)
	if _, err := reader.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt: %v", err)
	}
	if string(buf) != "partial" {
		t.Errorf("in-flight segment 10 = %q, want %q", buf, "partial")
	}

	if err := session.CompleteSegment(trackV0, 10); err != nil {
		t.Fatalf("CompleteSegment(10): %v", err)
	}
}

// TestAWindowChangeBetweenTwoRollsTakesEffectOnTheNextRoll is the janitor's
// half of "window as a live knob": Retention is read fresh on every sweep, so
// an operator turning window down between two rolls is picked up by the very
// next one — no new store, no new session, no namespace rebuilt.
func TestAWindowChangeBetweenTwoRollsTakesEffectOnTheNextRoll(t *testing.T) {
	const d = 2 * time.Second
	window := 10 * time.Minute // generous: resident = 61, nothing evicted yet

	memStore := NewMemory(Options{Retention: func(api.ChannelID) Retention {
		return Retention{Window: window, SegmentDuration: d}
	}})
	session := openSession(t, memStore, 0)

	// Three partitions, none of them stale under the generous window.
	for seg := int64(0); seg < 15; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	if _, _, err := memStore.Read(refFor(trackV0, 1), 0); err != nil {
		t.Fatalf("segment 0 was evicted before the window changed: %v", err)
	}

	// The operator turns window down. Nothing about the store is touched —
	// the next sweep reads this closure again, live.
	window = 10 * time.Second // resident = 2

	for seg := int64(15); seg < 20; seg++ { // partition 3
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg % 256)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	// The roll into partition 3 swept under the smaller window: only
	// partitions 2 and 3 are resident now.
	for seg := int64(0); seg < 10; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); !errors.Is(err, ErrNotFound) {
			t.Errorf("segment %d = %v, want %v after the window shrank", seg, err, ErrNotFound)
		}
	}
	for seg := int64(10); seg < 20; seg++ {
		if _, _, err := memStore.Read(refFor(trackV0, 1), seg); err != nil {
			t.Errorf("segment %d: %v, want it still resident", seg, err)
		}
	}
}

// TestAReaderBlockedOnAnIncompleteSegmentInAnEvictedPartitionIsReleased: a
// segment that never completed still has to release its readers when its
// partition is evicted, or a stalled delivery request hangs rather than
// failing. Bracketed with a timeout so a regression here hangs this test
// rather than the suite.
func TestAReaderBlockedOnAnIncompleteSegmentInAnEvictedPartitionIsReleased(t *testing.T) {
	const d = 2 * time.Second
	retained := Retention{Window: 10 * time.Second, SegmentDuration: d} // resident = 2

	memStore := NewMemory(Options{Retention: fixedRetention(retained)})
	session := openSession(t, memStore, 0)

	// Segment 0 opens partition 0 and is left incomplete.
	if err := session.AppendChunk(trackV0, 0, []byte("partial")); err != nil {
		t.Fatalf("AppendChunk(0): %v", err)
	}

	reader, _, err := memStore.Read(refFor(trackV0, 1), 0)
	if err != nil {
		t.Fatalf("Read(0): %v", err)
	}

	waiting := make(chan error, 1)
	go func() {
		_, readErr := reader.ReadAt(make([]byte, 64), 0)
		waiting <- readErr
	}()

	// Roll forward through partitions 1 and 2, which pushes partition 0 out
	// of the resident window and evicts it.
	for seg := int64(1); seg < 11; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	select {
	case got := <-waiting:
		if !errors.Is(got, ErrAbandoned) {
			t.Errorf("the blocked reader got %v, want %v", got, ErrAbandoned)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a reader blocked on an evicted partition's incomplete segment was never released")
	}

	if _, _, err := memStore.Read(refFor(trackV0, 1), 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("segment 0 = %v, want %v", err, ErrNotFound)
	}
}

// TestEvictionDoesNotCrossTracks: the janitor's bookkeeping is per namespace,
// so a roll on one track must not touch a sibling track that has not rolled,
// even under the same session and Configuration.
func TestEvictionDoesNotCrossTracks(t *testing.T) {
	const d = 2 * time.Second
	retained := Retention{Window: 10 * time.Second, SegmentDuration: d} // resident = 2

	memStore := NewMemory(Options{Retention: fixedRetention(retained)})
	session := openSession(t, memStore, 0)

	for seg := int64(0); seg < 11; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(v0, %d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(v0, %d): %v", seg, err)
		}
	}
	if _, _, err := memStore.Read(refFor(trackV0, 1), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setup: v0 segment 0 = %v, want it evicted by its own roll", err)
	}

	// A sibling track that has never rolled: its own partition 0 must be
	// untouched by v0's roll.
	if err := session.AppendChunk("a0", 0, []byte("sibling-track")); err != nil {
		t.Fatalf("AppendChunk(a0, 0): %v", err)
	}
	if err := session.CompleteSegment("a0", 0); err != nil {
		t.Fatalf("CompleteSegment(a0, 0): %v", err)
	}

	reader, size, err := memStore.Read(refFor("a0", 1), 0)
	if err != nil {
		t.Fatalf("a sibling track's segment was evicted by another track's roll: %v", err)
	}
	buf := make([]byte, size)
	if _, err := reader.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt: %v", err)
	}
	if string(buf) != "sibling-track" {
		t.Errorf("a0 segment 0 = %q, want %q", buf, "sibling-track")
	}
}

// TestEvictionDoesNotCrossConfigurations: configID is part of the janitor's
// namespace key exactly as it is the store's (ADR-0004), so a roll under one
// Configuration must not evict a sibling Configuration's segment 0.
func TestEvictionDoesNotCrossConfigurations(t *testing.T) {
	const d = 2 * time.Second
	retained := Retention{Window: 10 * time.Second, SegmentDuration: d} // resident = 2

	memStore := NewMemory(Options{Retention: fixedRetention(retained)})
	session := openSession(t, memStore, 0)

	for seg := int64(0); seg < 11; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	if _, _, err := memStore.Read(refFor(trackV0, 1), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setup: configID 1 segment 0 = %v, want it evicted by its own roll", err)
	}

	otherConfig, err := memStore.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 2, Term: 0})
	if err != nil {
		t.Fatalf("OpenWrite(configID 2): %v", err)
	}
	t.Cleanup(func() { _ = otherConfig.Close() })

	if err := otherConfig.AppendChunk(trackV0, 0, []byte("other-config")); err != nil {
		t.Fatalf("AppendChunk(configID 2, 0): %v", err)
	}
	if err := otherConfig.CompleteSegment(trackV0, 0); err != nil {
		t.Fatalf("CompleteSegment(configID 2, 0): %v", err)
	}

	reader, size, err := memStore.Read(refFor(trackV0, 2), 0)
	if err != nil {
		t.Fatalf("a sibling Configuration's segment was evicted by another Configuration's roll: %v", err)
	}
	buf := make([]byte, size)
	if _, err := reader.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt: %v", err)
	}
	if string(buf) != "other-config" {
		t.Errorf("configID 2 segment 0 = %q, want %q", buf, "other-config")
	}
}

// TestEvictionDoesNotCrossChannels: the janitor's namespace is
// {channel, configID, track}, so a roll on one channel must not evict another
// channel's segment 0 (HA-2's per-channel scoping, applied to eviction).
func TestEvictionDoesNotCrossChannels(t *testing.T) {
	const d = 2 * time.Second
	retained := Retention{Window: 10 * time.Second, SegmentDuration: d} // resident = 2

	memStore := NewMemory(Options{Retention: fixedRetention(retained)})
	session := openSession(t, memStore, 0)

	for seg := int64(0); seg < 11; seg++ {
		if err := session.AppendChunk(trackV0, seg, []byte{byte(seg)}); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}
	if _, _, err := memStore.Read(refFor(trackV0, 1), 0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("setup: ch-a segment 0 = %v, want it evicted by its own roll", err)
	}

	otherChannel, err := memStore.OpenWrite(t.Context(), api.WriteScope{Channel: "ch-b", ConfigID: 1, Term: 0})
	if err != nil {
		t.Fatalf("OpenWrite(ch-b): %v", err)
	}
	t.Cleanup(func() { _ = otherChannel.Close() })

	if err := otherChannel.AppendChunk(trackV0, 0, []byte("other-channel")); err != nil {
		t.Fatalf("AppendChunk(ch-b, 0): %v", err)
	}
	if err := otherChannel.CompleteSegment(trackV0, 0); err != nil {
		t.Fatalf("CompleteSegment(ch-b, 0): %v", err)
	}

	ref := api.TrackRef{Channel: "ch-b", ConfigID: 1, Track: trackV0}
	reader, size, err := memStore.Read(ref, 0)
	if err != nil {
		t.Fatalf("a sibling channel's segment was evicted by another channel's roll: %v", err)
	}
	buf := make([]byte, size)
	if _, err := reader.ReadAt(buf, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt: %v", err)
	}
	if string(buf) != "other-channel" {
		t.Errorf("ch-b segment 0 = %q, want %q", buf, "other-channel")
	}
}
