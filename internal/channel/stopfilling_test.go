package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// TestAGracefulStopOfAChannelAlreadyOnFillerStopsAtItsFilledBoundary is the
// stop that lands on a channel the generator is already carrying, which the two
// dead-input stop tests beside it do not reach: in both of them the stop is asked
// for before the fill has begun, so the boundary is closed by the fill taking
// the next position over, and finishedBoundary's generated-position rule is never
// the rule that ends the stop. No live lane drains a filling channel either (the
// M3 close-out audit's probe N3, which survived every test).
//
// The fill writes a position whole and in one go, and the packager then holds it
// open waiting for a unit of the next position that is never coming. So the
// position open when the request arrives is already finished, and the channel
// stops there, at once. A stop that asked the packager instead would wait for
// the fill to write the position after it — which closes the held one — and would
// publish a filled position past the boundary it was asked to stop at.
func TestAGracefulStopOfAChannelAlreadyOnFillerStopsAtItsFilledBoundary(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run, graceful := startStoppableLadder(t, filled)

	before, _ := splitAtArrival(units, midPosition)
	run.feed(before)
	// Well past the loss timeout, so the generator has taken every rendition
	// over and written several positions before the stop — and half a position
	// more, so the request lands inside a filled position rather than on its
	// edge.
	run.starve(5*sinkSegment + pollStep)

	// Nothing moves the clock from here. The position being filled is already
	// finished, so the request alone ends the run; a tick delivered beside it
	// would be a coin flip in the sink's select, and a tick taken first is a
	// request that arrived a poll later and is honoured a position later.
	requested := run.clock.Now()
	close(graceful)
	select {
	case err := <-run.drained:
		if err != nil {
			t.Fatalf("a graceful stop of a filling channel returned %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a channel on filler asked to stop inside a position it had already filled was still " +
			"running at the test's deadline with its clock stopped; it was waiting for the fill to write " +
			"the position after")
	}

	written := run.written()
	grid := written.grid(t)
	boundary := grid.Segment(grid.TicksSince(requested, grid.Config().Timescale))

	for _, track := range ladderTracks() {
		filledPositions := run.states.filled[track.id]
		if len(filledPositions) < 2 || filledPositions[0] >= boundary {
			t.Fatalf("%s filled %v and the stop landed in position %d; the channel was not on filler "+
				"when it was asked to stop, so this is not the case under test", track.id, filledPositions, boundary)
		}
		if last := filledPositions[len(filledPositions)-1]; last != boundary {
			t.Errorf("%s: the generator's last position is %d and the stop landed in %d; a filling channel "+
				"asked to stop fills nothing past the position it was filling", track.id, last, boundary)
		}

		positions := storedPositions(written, track.id)
		if len(positions) == 0 {
			t.Fatalf("%s published nothing", track.id)
		}
		final := positions[len(positions)-1]
		if final != boundary {
			t.Errorf("%s ends at position %d and the stop landed in position %d, which the generator "+
				"had already written whole: %v", track.id, final, boundary, positions)
		}
		assertPositionIsWhole(t, written, grid, track.id, final)
	}
}
