package api

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// Because the TimelineEvent taxonomy is sealed, this package can own the wire
// codec instead of asking every backend to write a discriminated unmarshaler.
// That is the whole point of sealing it: the Postgres backend ADR-0001 budgets
// as a real second Timeline implementation stores three columns —
//
//	event_type TEXT, payload JSONB, at TIMESTAMPTZ
//
// — and calls the two functions below. It never learns what a filler span is.
//
// The table is the single place a variant is registered. A test walks this
// package's AST for types implementing the sealed marker and fails if any of
// them is missing from it, so a new event cannot be added without a codec entry.

// eventSpec is one variant's codec entry: its coarse kind, how to decode its
// payload, and how to normalize it for the wire.
type eventSpec struct {
	kind   EventKind
	decode func(payload []byte) (TimelineEvent, error)
	utc    func(TimelineEvent) (TimelineEvent, error)
}

// spec builds the entry for one concrete event type. The normalizer is written
// per variant because each names its instant for what it is — Opened, Closed,
// From, To — and a wire format that depended on a reflective field search would
// break silently the first time a variant named one differently.
func spec[E TimelineEvent](kind EventKind, utc func(E) E) eventSpec {
	return eventSpec{
		kind: kind,
		decode: func(payload []byte) (TimelineEvent, error) {
			var event E
			if err := json.Unmarshal(payload, &event); err != nil {
				return nil, err
			}
			return event, nil
		},
		utc: func(event TimelineEvent) (TimelineEvent, error) {
			typed, ok := event.(E)
			if !ok {
				return nil, fmt.Errorf("api: %T reports event type %q, which belongs to another variant",
					event, event.Type())
			}
			return utc(typed), nil
		},
	}
}

// eventTable is the complete taxonomy. Times are normalized to UTC on the way
// out: two nodes writing the same occurrence must produce the same bytes (HA-4),
// and a location-carrying timestamp would make that depend on where the process
// happened to be running.
var eventTable = map[EventType]eventSpec{
	EventConfigurationOpened: spec(KindConfiguration, func(e ConfigurationOpened) ConfigurationOpened {
		e.Grid.AvailabilityStart = e.Grid.AvailabilityStart.UTC()
		e.Opened = e.Opened.UTC()
		return e
	}),
	EventIntervalOpened: spec(KindInterval, func(e IntervalOpened) IntervalOpened {
		e.Anchor.At = e.Anchor.At.UTC()
		e.Opened = e.Opened.UTC()
		return e
	}),
	EventIntervalClosed: spec(KindInterval, func(e IntervalClosed) IntervalClosed {
		e.Closed = e.Closed.UTC()
		return e
	}),
	EventIntervalDriftMeasured: spec(KindInterval, func(e IntervalDriftMeasured) IntervalDriftMeasured {
		e.Measured = e.Measured.UTC()
		return e
	}),
	EventFillerOpened: spec(KindFiller, func(e FillerOpened) FillerOpened {
		e.From = e.From.UTC()
		return e
	}),
	EventFillerClosed: spec(KindFiller, func(e FillerClosed) FillerClosed {
		e.To = e.To.UTC()
		return e
	}),
	EventProgrammeEntry: spec(KindProgramme, func(e ProgrammeEntry) ProgrammeEntry {
		e.From = e.From.UTC()
		e.To = e.To.UTC()
		return e
	}),
	EventStateChange: spec(KindState, func(e StateChange) StateChange {
		e.Changed = e.Changed.UTC()
		return e
	}),
	EventSegmentsMissing: spec(KindMissing, func(e SegmentsMissing) SegmentsMissing {
		e.Detected = e.Detected.UTC()
		return e
	}),
	EventSegmentConcealed: spec(KindConcealed, func(e SegmentConcealed) SegmentConcealed {
		e.Concealed = e.Concealed.UTC()
		return e
	}),
	EventPDTOffsetChanged: spec(KindPDT, func(e PDTOffsetChanged) PDTOffsetChanged {
		e.Changed = e.Changed.UTC()
		return e
	}),
	EventPDTMissing: spec(KindPDT, func(e PDTMissing) PDTMissing {
		e.Detected = e.Detected.UTC()
		return e
	}),
	EventSpliceCue: spec(KindCue, func(e SpliceCue) SpliceCue {
		e.Splice = e.Splice.UTC()
		e.Announced = e.Announced.UTC()
		return e
	}),
}

// MarshalEvent renders an event as its wire discriminator and a stable JSON
// payload. Stable means: UTC instants, and a field set that only grows — a
// backend that stored a payload written by an older binary can still decode it.
func MarshalEvent(event TimelineEvent) (EventType, []byte, error) {
	if event == nil {
		return "", nil, fmt.Errorf("api: marshaling a nil timeline event")
	}
	eventType := event.Type()
	entry, known := eventTable[eventType]
	if !known {
		return "", nil, unknownEventType(eventType)
	}

	normalized, err := entry.utc(event)
	if err != nil {
		return "", nil, err
	}
	payload, err := json.Marshal(normalized)
	if err != nil {
		return "", nil, fmt.Errorf("api: marshaling %s: %w", eventType, err)
	}
	return eventType, payload, nil
}

// UnmarshalEvent rebuilds an event from what MarshalEvent produced. An
// unrecognized type is an error rather than a skipped row: a consumer replaying
// a log written by a newer binary must know it is missing something, because
// silently ignoring an event is how a manifest quietly omits a period.
func UnmarshalEvent(eventType EventType, payload []byte) (TimelineEvent, error) {
	entry, known := eventTable[eventType]
	if !known {
		return nil, unknownEventType(eventType)
	}
	event, err := entry.decode(payload)
	if err != nil {
		return nil, fmt.Errorf("api: decoding %s: %w", eventType, err)
	}
	return event, nil
}

// KindOf reports the coarse family an event type belongs to, so a consumer can
// filter for "every key event" without enumerating the taxonomy. An unknown type
// reports the empty kind rather than failing: filtering is a read-side
// convenience, and a caller that needs to know a type is unknown is calling
// UnmarshalEvent.
func KindOf(eventType EventType) EventKind {
	return eventTable[eventType].kind
}

// EventTypes lists the taxonomy in wire order. It exists so a backend can build
// a check constraint, a dashboard can build a filter, and a test can assert
// completeness — all without restating the list.
func EventTypes() []EventType {
	return []EventType{
		EventConfigurationOpened,
		EventIntervalOpened,
		EventIntervalClosed,
		EventFillerOpened,
		EventFillerClosed,
		EventProgrammeEntry,
		EventStateChange,
		EventSegmentsMissing,
		EventSegmentConcealed,
		EventPDTOffsetChanged,
		EventPDTMissing,
		EventIntervalDriftMeasured,
		EventSpliceCue,
	}
}

func unknownEventType(eventType EventType) error {
	return fmt.Errorf("api: %q is not a timeline event type; the taxonomy is sealed and every "+
		"variant is registered in this package's codec table", eventType)
}

// eventsBefore returns the events at or before at, ordered by their instant. It
// is the shared first step of every projection over the log — TimingLockAt is
// the first one — and it sorts rather than trusting the caller because a
// timeline legitimately carries future-dated rows: an EPG entry is appended when
// it is learned and belongs where the programme is.
//
// The sort is stable, so two events at the same instant keep the order they were
// appended in — which is what makes "the Interval opened after the Configuration
// it runs under" hold for a Configuration change that opens both at once.
func eventsBefore(events []TimelineEvent, at time.Time) []TimelineEvent {
	ordered := make([]TimelineEvent, 0, len(events))
	for _, event := range events {
		if !event.At().After(at) {
			ordered = append(ordered, event)
		}
	}
	slices.SortStableFunc(ordered, func(a, b TimelineEvent) int {
		return a.At().Compare(b.At())
	})
	return ordered
}
