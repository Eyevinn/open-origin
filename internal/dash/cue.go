package dash

import (
	"cmp"
	"encoding/base64"
	"hash/fnv"
	"slices"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/ads"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// stateBreaks puts the channel's SCTE-35 cues on the document's Periods as one
// EventStream each, in the <Signal><Binary> form of SCTE 214-1 (AD-3). No Period
// is opened for a break (PKG-14).
//
// periods are the ones the document lists, which is why this runs after they are
// chosen: an event of a Period held back until it has a segment (listing) is
// stated on the Period before it. An event belongs to the Period its splice point
// falls in, and one from before the document to the first, where its
// @presentationTime is below @presentationTimeOffset and so before the Period.
func stateBreaks(periods []*mpd.Period, in api.ManifestInput, spans []periodSpan) {
	var listed []periodSpan
	for _, span := range spans {
		if slices.ContainsFunc(periods, func(p *mpd.Period) bool { return p.Id == span.id() }) {
			listed = append(listed, span)
		}
	}
	if len(listed) != len(periods) || len(listed) == 0 {
		return
	}
	from := timing.InstantOfSegment(listed[0].Grid, listed[0].start)
	if from.Before(in.Window.From) {
		from = in.Window.From
	}

	events := spliceEvents(ads.Stated(in, from))
	for i, span := range listed {
		timescale := span.Grid.Timescale
		stream := &mpd.EventStreamType{
			SchemeIdUri: mpd.SCTE35SchemeIdXMLBin,
			Timescale:   mpd.Ptr(uint32(timescale)),
			// The media's own offset, so an event's time is the tfdt of the
			// picture it names.
			PresentationTimeOffset: uint64(span.start * span.Grid.SegmentDuration),
		}
		for len(events) > 0 {
			next := events[0]
			if i+1 < len(listed) &&
				!next.at.Before(timing.InstantOfSegment(listed[i+1].Grid, listed[i+1].start)) {
				break
			}
			events = events[1:]
			stream.Events = append(stream.Events, next.element(span.Grid.AvailabilityStart, timescale))
		}
		if len(stream.Events) > 0 {
			periods[i].EventStreams = append(periods[i].EventStreams, stream)
		}
	}
}

// spliceEvent is one cue as an Event: a section at its splice point.
type spliceEvent struct {
	at       time.Time
	id       uint64
	duration *time.Duration
	section  []byte
	updated  bool
}

// spliceEvents is the breaks' events in the order of their splice points, which an
// EventStream has to be in (ISO/IEC 23009-1 table 43).
//
// The two ends of a break are an event each, and so is a section, once, however
// many descriptors it has: the outermost break it starts, whose duration it then
// states, before one it ends. An out point states its planned duration, or none
// where it has none, which DASH reads as unknown; an in point lasts nothing.
//
// A cancelled or moved cue is not withdrawn, because an MPD update may not remove
// an event that has an @id (clause 5.10.2.4). It is the same event updated: to the
// cancellation, or to the new splice point.
func spliceEvents(breaks []ads.Break) []spliceEvent {
	var events []spliceEvent
	add := func(e spliceEvent, of, end string) {
		if slices.ContainsFunc(events, func(held spliceEvent) bool {
			return held.at.Equal(e.at) && slices.Equal(held.section, e.section)
		}) {
			return
		}
		e.id = eventID(of, end)
		events = append(events, e)
	}
	nothing := time.Duration(0)
	for _, b := range breaks {
		if opens := cmp.Or(string(b.Out), string(b.Command)); opens != "" {
			e := spliceEvent{at: b.Start, section: []byte(opens), updated: b.First != b.ID}
			switch {
			case b.Cancelled != nil:
				e.section, e.updated, e.duration = b.Cancelled, true, &nothing
			case b.Planned > 0:
				e.duration = &b.Planned
			}
			add(e, b.First, "out")
		}
	}
	for _, b := range breaks {
		switch {
		case b.In != nil:
			add(spliceEvent{at: b.End, section: b.In, duration: &nothing, updated: b.InMoved}, b.First, "in")
		case b.Withdrawn != nil:
			add(spliceEvent{at: b.Withdrawn.At, section: b.Withdrawn.Section, duration: &nothing, updated: true}, b.First, "in")
		}
	}
	slices.SortStableFunc(events, func(a, b spliceEvent) int { return a.at.Compare(b.at) })
	return events
}

// eventID is an Event@id: the same for one event in every MPD of every node, and
// 32 bits, so that an emsg could carry the same event.
func eventID(of, end string) uint64 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(of + "/" + end))
	return uint64(h.Sum32())
}

func (e spliceEvent) element(origin time.Time, timescale int64) *mpd.EventType {
	event := &mpd.EventType{
		PresentationTime: uint64(nearestTick(e.at.Sub(origin), timescale)),
		Id:               mpd.Ptr(e.id),
		Signal:           mpd.NewSignal(),
	}
	if e.duration != nil {
		event.Duration = mpd.Ptr(uint64(nearestTick(*e.duration, timescale)))
	}
	if e.updated {
		event.Status = "update"
	}
	event.Signal.Binary = mpd.NewBinary(base64.StdEncoding.EncodeToString(e.section))
	return event
}

// nearestTick is a duration in ticks, rounded. An instant on the timeline is a tick
// cut to a nanosecond, so cutting it again would land one tick early.
func nearestTick(d time.Duration, timescale int64) int64 {
	return timing.TicksIn(d+time.Second/time.Duration(2*timescale), timescale)
}
