package slate

import (
	"fmt"
	"testing"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestTheFrameCacheHoldsAtMostEightConfigurations is the bound m3-codecs-hdr
// NFR-4 keeps "as today": the generator's cache of prepared backends holds at
// most eight, and past that it is dropped whole rather than walked. Nothing else
// in the tree opens more than eight fingerprints on one generator — no lane does
// either — so an unbounded cache passed every test (the M3 close-out audit's
// probe C1). A channel's generator lives as long as the channel, and every
// reconfiguration is a new fingerprint, so unbounded is a slow leak over a
// channel that reconfigures for weeks.
//
// Eight is written as a literal rather than read off maxBackends, so the number
// the requirement states is the number asserted.
func TestTheFrameCacheHoldsAtMostEightConfigurations(t *testing.T) {
	const bound = 8

	generator := New(Options{})
	for i := range 3 * bound {
		// A track name is part of the fingerprint, so each of these is a
		// Configuration the cache has not seen. AAC is the cheapest backend to
		// prepare: a parse and no encode.
		target := audioTarget(t, 2)
		target.Track = api.TrackID(fmt.Sprintf("a-%02d", i))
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
		// Dropping the cache must not drop the answer just prepared: the
		// Supports call a Configuration makes when it opens is also the work its
		// first outage would otherwise redo.
		if !current {
			t.Fatalf("after %d distinct Configurations the one just prepared is not cached", i+1)
		}
	}
}
