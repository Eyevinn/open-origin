package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Pacing, at the seam where a node decides a channel is live: the composition
// root's flag, carried through Stages into the anchoring stage, measured by what
// the store ends up holding.
//
// internal/timing's pace_test.go (same basename) is the rule itself — a placed
// unit waits for the wall clock to reach the grid position it landed on, and the
// media still waiting when an anchor breaks is dropped with the Interval that
// closed. This file proves only the wiring and the decision: that a channel a
// live node built is paced, that one a replay built is not, and that the two
// differ in nothing else.
//
// reanchor_test.go is where the consequence is asserted — a restart that
// re-anchors behind what was published, refusing no segment.

// TestOnlyALiveNodesChannelsArePaced is the live-versus-replay decision itself,
// asserted at the seam where it is made.
//
// Nothing in the code can tell the two apart on its own, and the two candidates
// that look as though they could were both checked and both fail. *The input
// kind* — a live channel binds a UDP socket — is what TestACapturedStreamOverASocket
// BecomesSegmentsAndAManifest already does with a committed capture blasted
// through loopback as fast as the kernel will take it, on a scripted clock that
// never moves: a real socket, and the most extreme replay in the tree. *A
// tolerance wide enough that no replay trips it* does not exist either, because a
// hundred-times replay is ahead by design and by minutes
// (TestABurstDeliveredFeedIsNotADiscontinuity).
//
// So it is stated by whatever constructs the ingest, which is the composition
// root: cmd/open-origin binds sockets to a live encoder's output and says so, and
// every harness that replays a fixture through these same stages says nothing and
// gets the behaviour it has always had. The trade accepted is that the flag can
// be wrong — a node configured to read a file-driven feed still calls itself live
// — and the cost of it being wrong is bounded by MaxLead. Under the bound it is
// publication latency; past it, since dev-196, it is loss: a position more than
// MaxLead ahead of the clock is refused and counted rather than published early
// (internal/timing's
// TestAFeedFurtherAheadThanTheBoundIsRefusedRatherThanPublishedEarly). A
// mislabelled replay therefore loses the tail of a fast burst, which is the
// price of never publishing into the future on a node that really is live.
//
// The two arms run the same burst-then-restart feed through the same stages, so
// the only difference between them is the flag.
func TestOnlyALiveNodesChannelsArePaced(t *testing.T) {
	t.Parallel()
	units := burstThenRestart(sinkEpoch, burstRestart, burstFactor)
	clock := units[len(units)-1].ArrivalTS

	// The position the wall clock had reached when the feed stopped. The grid's
	// origin is the Unix epoch and d is two seconds, so a position and an instant
	// are the same number (TIME-1).
	reached := clock.Unix() / int64(2*time.Second/time.Second)

	for _, live := range []bool{false, true} {
		name := "replayed"
		if live {
			name = "live"
		}
		t.Run(name, func(t *testing.T) {
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			stages := Stages(Options{Store: segments, Timeline: events, Live: live})
			_, sink := stages(hub.StageOptions{
				ID:     "ch-a",
				Config: socketConfig(freePort(t)),
				Clock:  timing.NewScriptedClock(sinkEpoch),
			})

			in := make(chan api.MediaUnit)
			go func() {
				defer close(in)
				for _, unit := range units {
					in <- unit
				}
			}()
			if err := sink(t.Context(), in, nil); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			for _, track := range []api.TrackID{"v720", "a-main"} {
				stored := storedSegmentsUnderConfig(t, segments, 1, track)
				if len(stored) == 0 {
					t.Fatalf("%s produced nothing, so this arm measures nothing", track)
				}
				highest := stored[len(stored)-1]

				if live && highest > reached {
					t.Errorf("a live channel published %s segment %d, past position %d where the "+
						"wall clock was when the feed stopped — the grid ran ahead of it",
						track, highest, reached)
				}
				if !live && highest <= reached {
					t.Errorf("a replayed channel published %s only through segment %d, at or below "+
						"position %d — a replay is ahead of the clock by design and this arm is "+
						"no longer the control it exists to be",
						track, highest, reached)
				}
			}
		})
	}
}
