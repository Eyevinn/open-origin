package slate

import (
	"fmt"
	"testing"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestTheFrameCacheIsBounded is the bound m3-codecs-hdr CX NFR-3 keeps: the
// generator's cache of prepared backends is bounded per channel. Nothing else in
// the tree opens more fingerprints than the bound on one generator — no lane does
// either — so an unbounded cache passed every test (the M3 close-out audit's
// probe C1). A channel's generator lives as long as the channel, and every
// reconfiguration is a new fingerprint, so unbounded is a slow leak over a
// channel that reconfigures for weeks.
//
// The bound is twice the channel's fill targets (#667), written out here
// rather than read off the generator, so the number its comment derives is the
// number asserted. It was eight until #569 and a fixed 64 until #667.
func TestTheFrameCacheIsBounded(t *testing.T) {
	const targets = 12
	const bound = 2 * targets

	generator := New(Options{Targets: targets})
	for i := range 3 * bound {
		// A track name is part of the fingerprint, so each of these is a
		// Configuration the cache has not seen. AAC is the cheapest backend to
		// prepare: a parse and no encode.
		target := audioTarget(t, 2)
		target.Track = api.TrackID(fmt.Sprintf("a-%03d", i))
		if !generator.Supports(target) {
			t.Fatalf("a stereo AAC target %d is not supported", i)
		}

		generator.mu.Lock()
		held, current := len(generator.backends), generator.backends[fingerprint(target)] != nil
		generator.mu.Unlock()
		if held > bound {
			t.Fatalf("after %d distinct Configurations the cache holds %d prepared backends, want at most %d",
				i+1, held, bound)
		}
		// Evicting must not drop the answer just prepared: the Supports call a
		// Configuration makes when it opens is also the work its first outage
		// would otherwise redo.
		if !current {
			t.Fatalf("after %d distinct Configurations the one just prepared is not cached", i+1)
		}
	}
}

// TestAChannelPreparesEachOfItsFillTargetsOnce is #569 and #667: a channel's
// fill targets asked for in turn, the way an outage's fill does every segment.
// The cache once cleared itself whole on overflow, so every call of a cycling
// nine missed and re-prepared; then it held a fixed 64, so a ladder with more
// targets than that missed on every call the same way. Sized from the
// channel's targets, a second pass prepares nothing whatever the ladder.
//
// And a target set that changes, a reconfiguration, leaves the cache bounded
// with the new set still cached once the old one has aged out.
func TestAChannelPreparesEachOfItsFillTargetsOnce(t *testing.T) {
	targets := func(prefix string, n int) []api.SlateTarget {
		out := make([]api.SlateTarget, n)
		for i := range out {
			out[i] = audioTarget(t, 2)
			out[i].Track = api.TrackID(fmt.Sprintf("%s-%02d", prefix, i))
		}
		return out
	}
	span := api.SlateSpan{Segments: 1}

	for _, n := range []int{9, 12, 65, 130} {
		generator := New(Options{Targets: n})
		set := targets("t", n)
		for round := range 3 {
			for _, target := range set {
				if _, err := generator.Generate(target, span); err != nil {
					t.Fatalf("%d targets, round %d, %s: %v", n, round, target.Track, err)
				}
			}
		}
		if generator.prepares != n {
			t.Errorf("%d targets asked for in turn 3 times prepared %d backends, want %d: the cache "+
				"thrashes on a working set of %d", n, generator.prepares, n, n)
		}
	}

	generator := New(Options{Targets: 12})
	for config := range 10 {
		for _, target := range targets(fmt.Sprintf("c%d", config), 12) {
			if _, err := generator.Generate(target, span); err != nil {
				t.Fatal(err)
			}
		}
	}
	if held := len(generator.backends); held > 2*12 {
		t.Errorf("after ten reconfigurations of twelve targets the cache holds %d, want at most %d", held, 2*12)
	}
	before := generator.prepares
	for _, target := range targets("c9", 12) {
		if _, err := generator.Generate(target, span); err != nil {
			t.Fatal(err)
		}
	}
	if generator.prepares != before {
		t.Errorf("the live Configuration's twelve targets prepared %d more after ten reconfigurations, want 0",
			generator.prepares-before)
	}
}
