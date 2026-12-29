package channel

import (
	"math"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A channel is stopped in one of two ways, and they are different requests.
//
// Cancelling the pipeline context stops the sink where it stands: consume
// returns at once and closeGeneration runs the packager's Close over every open
// position, so whatever position the stop landed in is concluded short of its
// boundary. That is the only stop there was until now, and NFR-13 asks for the
// other one — "complete in-flight LL chunks" — which no context can carry,
// because a context that also stops the source takes away the very media the
// position is waiting for.
//
// So the request below is raised on its own channel, ahead of the cancellation:
// finish the position, then stop. Everything else about the channel goes on
// exactly as it was — the ticks still run the starvation check, the fill and the
// deadline backstop, and the input is still placed — because a draining channel
// has to produce what a running one would have produced for the rest of that
// position. What changes is when the sink returns, and the drain deadline is
// still there behind it: a channel that cannot reach a boundary is cancelled on
// today's timing (internal/hub's Channel.Stop), and it abandons the position it
// had open rather than concluding it short, so that position is a gap (dev-2318,
// Sink.stopOverran).

// boundaryStop is a graceful stop in progress: the position the channel has to
// finish before the sink may return, and which tracks have crossed it.
type boundaryStop struct {
	// generation is the Configuration the boundary is a position on. A
	// reconfiguration mid-stop closes that Configuration itself and opens
	// another, and the position this stop was waiting for goes with it.
	generation *generation

	// position is the newest position any track had open when the request
	// arrived, and noBoundary when no track had one.
	position int64

	// crossed is the tracks that have had a unit for a position above the
	// boundary. It latches, and only this: a track that has crossed must not be
	// given the next position's media afterwards, whatever else arrives for it,
	// because the packager has closed the position and its numbering only goes
	// forward.
	//
	// Nothing else is latched. "This track has nothing open" is asked of the
	// packager every time it matters rather than remembered, because it is not a
	// permanent answer: the deadline backstop concludes a late track's position
	// and leaves it with nothing open, and the very next unit opens another.
	// Latching that would drop a recovering track's media for the rest of the
	// stop and end it a position below its siblings — the uneven ladder
	// stopAtBoundary exists to prevent.
	crossed map[api.TrackID]bool
}

// noBoundary is the position sentinel for "no track had anything open". It is
// the smallest int64 rather than zero or -1, because a grid position is signed
// (position 0 is the first two seconds of 1 January 1970, and a stream anchored
// before the epoch sits below it), and it is below every real position so that
// the comparisons below read the same for it as for any other.
const noBoundary = int64(math.MinInt64)

// stopAtBoundary records the position the channel has to finish before it stops,
// and reports whether it is already finished with everything.
//
// The boundary is the newest position *any* track has open rather than each
// track's own. The two differ only when the request lands in the instant between
// one track opening a position and its siblings following it, and in that
// instant per-track boundaries would leave the renditions of a ladder one
// position apart at the very edge a client is playing. Levelling them costs the
// stop the remainder of one more position, in a window a few milliseconds wide.
func (s *Sink) stopAtBoundary() bool {
	if s.current == nil {
		// Nothing has been opened, so there is no position to cut in half.
		// A channel still waiting for its stream to describe itself has
		// published nothing, and stopping it now takes nothing back.
		return true
	}

	stop := &boundaryStop{
		generation: s.current,
		position:   noBoundary,
		crossed:    make(map[api.TrackID]bool, len(s.options.Tracks)),
	}
	for _, track := range s.presentTracks() {
		// A track with nothing open contributes no boundary and is not recorded
		// as finished either: if it is late rather than gone, the unit that
		// reopens it is one this stop still owes a position to.
		if open, writing := s.current.packager.OpenPosition(track.id); writing && open > stop.position {
			stop.position = open
		}
	}
	s.stop = stop
	return s.boundaryReached()
}

// boundaryReached reports whether every track has finished the position the stop
// was declared at.
func (s *Sink) boundaryReached() bool {
	if s.stop == nil {
		return false
	}
	if s.current != s.stop.generation {
		// The Configuration the boundary was a position on has been closed.
		// Only a reconfiguration does that mid-stop, and it concludes the old
		// Configuration itself (closeForReconfigure) — so there is nothing left
		// of the position this stop was waiting for to finish.
		return true
	}

	for _, track := range s.presentTracks() {
		if !s.finishedBoundary(track.id) {
			return false
		}
	}
	return true
}

// finishedBoundary reports whether one track has nothing left to write for the
// position the stop was declared at.
func (s *Sink) finishedBoundary(track api.TrackID) bool {
	if s.stop.crossed[track] {
		return true
	}
	if at, generated := s.slate.generated[track]; generated && at >= s.stop.position {
		// The generator writes a position whole and in one go, so a filled
		// boundary is a finished one however long the packager holds it open
		// waiting for a unit of the next position that is never coming.
		return true
	}

	open, writing := s.current.packager.OpenPosition(track)
	// Nothing open is nothing in flight *now*: either this track completed the
	// boundary, or the deadline backstop has already concluded what it held
	// (PKG-5). It is asked again on the next tick and on every unit, so a track
	// that opens a position at or below the boundary is waited for again. That
	// is only ever a position nothing has resolved: a unit for one the backstop
	// or a completion already concluded is dropped by the packager and opens
	// nothing (dev-818). Open past the boundary is the ordinary case — the next position's first
	// unit closed this one.
	return !writing || open > s.stop.position
}

// beyondBoundary reports whether a placed unit belongs to a position the
// stopping channel is not going to publish, and records its track as having
// crossed the boundary when it does.
//
// The arrival of that unit is the proof the boundary position is complete: a
// packager closes a position when the next one's first unit arrives, so this is
// the same instant, read one step earlier. Placing it instead would open a
// position the stop is about to abandon half written — which is the concealed
// segment this whole mechanism exists to stop producing, moved one position
// along. The media is dropped rather than held: the channel is stopping, and the
// position after its last is the next node's or nobody's.
//
// A unit at or below the boundary is placed, whatever this track has done
// before. Where it lands on a position nothing has resolved, the packager opens
// it, and the stop goes back to waiting for that track. Where it lands on one the
// backstop or a completion already concluded, the packager drops it on its own
// edge and opens nothing (dev-818), so the track stays finished.
func (s *Sink) beyondBoundary(placed timing.GridUnit) bool {
	if s.stop == nil || s.current != s.stop.generation {
		return false
	}
	track := placed.Unit.TrackID
	if s.stop.crossed[track] {
		return true
	}
	if placed.Segment <= s.stop.position {
		return false
	}
	s.stop.crossed[track] = true
	return true
}

// stillArriving records that a track this stop is finished with is nevertheless
// still producing.
//
// It is the half of push a dropped unit must not lose. A stop can be long — a
// track that needs the deadline backstop is three positions — and every
// threshold the tick arm evaluates is measured from when a track was last seen:
// presence.checkStarvation, and the loss detector behind fillLost. Without this
// the rendition that crossed the boundary first would be declared starved on its
// way out, which is a DEGRADED state change published during a *planned* stop
// and a generator writing filler positions above the boundary the stop declared.
//
// It is deliberately not deliver's rule, which tells presence only after the
// packager has accepted a unit because a unit the packager refused was never
// produced. This one was not refused, it was withheld, and the input that sent
// it is demonstrably alive.
func (s *Sink) stillArriving(placed timing.GridUnit) {
	if s.presence == nil {
		return
	}
	seenAt := s.arrival(placed.Unit)
	if s.detector != nil {
		s.detector.saw(placed.Unit.TrackID, s.stampAt(placed.Unit.TrackID, seenAt))
	}
	s.presence.saw(placed.Unit.TrackID, placed.Segment, s.stampAt(placed.Unit.TrackID, seenAt))
}
