//go:build unix

package store

import (
	"context"
	"slices"
	"testing"
	"time"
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
	if err := taker.Release(); err != nil {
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
// a running node whose open pack is refused at the seal is told so, and stays
// held for its caller to release and run on.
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
	if err := spill.Release(); err != nil {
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
