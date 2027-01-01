package ads

import (
	"fmt"
	"reflect"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Break is one thing the channel's cues say at an instant: an out point with its
// in point once that is announced, an in point whose out point nobody announced,
// or a cue that is neither.
type Break struct {
	// ID names the break and is the same in every manifest that states it. An
	// encoder reuses its event IDs, so it carries the start as well.
	ID string

	// First is the ID the break was first announced under: ID, unless its splice
	// point moved. A protocol whose events may be updated but not withdrawn
	// (ISO/IEC 23009-1 clause 5.10.2.4) names it by this one.
	First string

	// Cancelled is the section that withdrew the break, or nil. HLS states no
	// cancelled splice (RFC 8216 clause 4.3.2.7.1).
	Cancelled []byte

	// Start is the out point, or the splice point of a cue that is neither end.
	// An in point without an out point has its own instant here and in End.
	Start time.Time

	// End is the in point once announced. Without one it is where the next out
	// point of the same type took over, since a feed that is out of the network
	// cannot leave it again. It is zero before either.
	End time.Time

	// Planned is the duration the out point stated, or 0.
	Planned time.Duration

	// Out, In and Command are the sections that said so, each whole: Out and In
	// for the two ends, Command for a cue that is neither. A section with several
	// segmentation descriptors is in several breaks.
	Out, In, Command []byte

	// InMoved is whether the in point was announced at another instant first, and
	// Withdrawn an in point that was cancelled and not announced again. They are
	// for the protocol First is for.
	InMoved   bool
	Withdrawn *Withdrawn
}

// Withdrawn is a cancelled in point: where it was, and the section that said so.
type Withdrawn struct {
	At      time.Time
	Section []byte
}

// Until is when the break is over: its in point, or its planned end while no in
// point is announced. It is zero for a break that has neither, which runs until
// something ends it, and Start for a cue that is no break.
func (b Break) Until() time.Time {
	switch {
	case !b.End.IsZero():
		return b.End
	case b.Command != nil:
		return b.Start.Add(b.Planned)
	case b.Planned > 0:
		return b.Start.Add(b.Planned)
	default:
		return time.Time{}
	}
}

// Stated is the breaks a document whose first segment starts at from states: those
// with some of them in [from, in.Window.To), or ahead of from where To is zero, the
// live edge. A break is announced before it starts, and stating it then is what
// the pre-roll is for.
func Stated(in api.ManifestInput, from time.Time) []Break {
	now := time.UnixMilli(in.NowMS)
	var recent []api.TimelineEvent
	for _, logged := range in.Events {
		if cue, ok := logged.(api.SpliceCue); ok && !cue.Splice.Before(from.Add(-longest)) {
			recent = append(recent, logged)
		}
	}
	return slices.DeleteFunc(Breaks(recent, now), func(b Break) bool { return !b.within(from, in.Window.To) })
}

// longest is how far before a document's start a break can have begun and still
// run into it. SCTE-35 counts splice times and break durations in 33 bits, so past
// one wrap of that clock an out point's in point cannot be told from an earlier
// one. A month's cues are then not read for each manifest request.
const longest = PTSWrap / ticksPerSecond * time.Second

// within is whether some of the break is in [from, to). A break that returned early
// counts to its planned end: an MPD update may not remove an event before the end
// it stated has left the window (ISO/IEC 23009-1 clause 5.10.2.4), and the out
// point's event states the plan.
func (b Break) within(from, to time.Time) bool {
	if !to.IsZero() && !b.Start.Before(to) {
		return false
	}
	until := b.Until()
	if until.IsZero() {
		return true
	}
	if planned := b.Start.Add(b.Planned); planned.After(until) {
		until = planned
	}
	return !until.Before(from)
}

// event is what pairs two ends of a break, and a repeat with what it repeats. A
// segmentation type is the Start's for both ends of a pair.
type event struct {
	id     uint32
	insert bool
	typeID uint8
}

func eventOf(cue Cue) event {
	of := event{id: cue.EventID, insert: cue.Insert, typeID: cue.TypeID}
	if cue.Kind == In && !cue.Insert {
		of.typeID &^= 1
	}
	return of
}

// name is the break's ID. Milliseconds tell two uses of an event ID apart, since
// one event cannot start twice inside one frame.
func (e event) name(start time.Time) string {
	kind := "insert"
	if !e.insert {
		kind = fmt.Sprintf("%02X", e.typeID)
	}
	return fmt.Sprintf("splice-%08X-%s-%d", e.id, kind, start.UnixMilli())
}

// entry is a Break while the log is being read.
type entry struct {
	Break
	event event

	// moved is whether a later entry states this break's new splice point.
	moved bool
}

// ahead is whether the splice point can still be moved or withdrawn at now.
func (e *entry) ahead(now time.Time) bool {
	return !e.moved && e.Cancelled == nil && e.Start.After(now)
}

// Breaks projects events onto the breaks announced at or before now, in the order
// their first cue was logged. Its rules, in terms of one event:
//
//   - A cue repeating an announced splice point says nothing new, and the first
//     one stands: an HLS date range may gain attributes but not change them
//     (draft-pantos-hls-rfc8216bis clause 4.4.5.1.1).
//   - One that states no time repeats a break that is still running.
//   - One that moves a splice point still ahead replaces it. After the splice
//     point it is the event ID used again, and a new break.
//   - An out point ends a break of its type that states no end of its own, so one
//     whose in point was lost is not stated for ever.
//   - A cancellation withdraws the latest splice point still ahead, the in point
//     before the out point, and does nothing to one that has passed.
//
// A section that does not parse is passed over: the sink logs none, and a later
// build that reads less than this one must still render.
func Breaks(events []api.TimelineEvent, now time.Time) []Break {
	var entries []*entry
	latest := map[event]*entry{}
	running := map[event]*entry{} // by type alone: the newest out point

	for _, logged := range events {
		cue, ok := logged.(api.SpliceCue)
		if !ok || cue.Announced.After(now) {
			continue
		}
		section, err := Parse(cue.Section)
		if err != nil {
			continue
		}
		for _, said := range section.Cues {
			if said.Cancel {
				cancel(entries, said, cue)
				continue
			}
			of := eventOf(said)
			held := latest[of]
			if held != nil && held.Cancelled != nil {
				held = nil
			}
			id := of.name(cue.Splice)
			if said.Kind == In {
				if held == nil {
					held = &entry{event: of, Break: Break{ID: id, First: id, Start: cue.Splice}}
					entries, latest[of] = append(entries, held), held
				}
				returns(held, cue, section.Timed)
				continue
			}
			next := &entry{event: of, Break: Break{ID: id, First: id, Start: cue.Splice, Planned: said.Duration}}
			if held != nil {
				if repeats(held.Break, cue, section.Timed) {
					continue
				}
				if held.ahead(cue.Announced) {
					held.moved = true
					next.Break = held.Break
					next.ID, next.Start, next.Planned = id, cue.Splice, said.Duration
					if !next.End.IsZero() && !next.End.After(next.Start) {
						// The return was announced for the old start.
						next.In, next.End = nil, time.Time{}
					}
				}
			}
			if said.Kind == Out {
				next.Out = cue.Section
				ofType := event{insert: of.insert, typeID: of.typeID}
				if left := running[ofType]; left != nil && left.Until().IsZero() && left.Start.Before(cue.Splice) {
					left.End = cue.Splice
				}
				running[ofType] = next
			} else {
				next.Command = cue.Section
			}
			entries, latest[of] = append(entries, next), next
		}
	}

	breaks := make([]Break, 0, len(entries))
	for _, e := range entries {
		if !e.moved {
			breaks = append(breaks, e.Break)
		}
	}
	return breaks
}

// samePoint is how close two splice points name one picture: half a frame at 50
// fps. Every leg of a ladder may carry the cue, and two legs' maps can put one
// picture a rounding step apart, or more where each has an encoder of its own.
const samePoint = 10 * time.Millisecond

func atOnce(a, b time.Time) bool { return a.Sub(b).Abs() < samePoint }

// repeats is whether a cue that is no in point says again what held already does.
func repeats(held Break, cue api.SpliceCue, timed bool) bool {
	if timed {
		return atOnce(held.Start, cue.Splice)
	}
	until := held.Until()
	return !cue.Splice.Before(held.Start) && (until.IsZero() || cue.Splice.Before(until))
}

// returns puts an in point on held, unless it already has one that has passed or
// that this repeats.
func returns(held *entry, cue api.SpliceCue, timed bool) {
	if cue.Splice.Before(held.Start) || held.Command != nil {
		return
	}
	if held.In != nil && (!timed || atOnce(held.End, cue.Splice) || !held.End.After(cue.Announced)) {
		return
	}
	held.InMoved = held.InMoved || held.In != nil || held.Withdrawn != nil
	held.In, held.End, held.Withdrawn = cue.Section, cue.Splice, nil
}

// cancel withdraws the newest splice point of said's event that is still ahead at
// the instant the cancellation was announced. A segmentation cancellation states
// no type, so it finds its event whatever type that was.
func cancel(entries []*entry, said Cue, cue api.SpliceCue) {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.event.id != said.EventID || e.event.insert != said.Insert || e.moved || e.Cancelled != nil {
			continue
		}
		if e.In != nil && e.Out != nil && e.End.After(cue.Announced) {
			e.Withdrawn = &Withdrawn{At: e.End, Section: cue.Section}
			e.In, e.End = nil, time.Time{}
			return
		}
		if e.ahead(cue.Announced) {
			e.Cancelled = cue.Section
			return
		}
	}
}

// Adds reports whether cue changes what a manifest states, given the cues already
// logged. It is how a repeated cue, a heartbeat and a cancellation of nothing cost
// the log no row: the rule that would ignore them on read decides here too.
func Adds(logged []api.SpliceCue, cue api.SpliceCue) bool {
	events := make([]api.TimelineEvent, 0, len(logged)+1)
	for _, l := range logged {
		events = append(events, l)
	}
	before := Breaks(events, cue.Announced)
	return !reflect.DeepEqual(before, Breaks(append(events, cue), cue.Announced))
}
