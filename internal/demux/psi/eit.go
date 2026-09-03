package psi

import (
	"errors"
	"fmt"
	"time"
)

// EITPID is the PID every Event Information Table rides on, by definition.
const EITPID = 0x12

// The two table identifiers an EIT present/following uses: 0x4E for this
// transport stream, 0x4F for another, the same split the SDT makes.
//
// Everything else on PID 0x12 is deliberately not one of these. The schedule
// tables — 0x50 to 0x6F — share the PID and share the syntax down to the byte,
// and they describe events days away. A parser that took "it is on 0x12 and it
// looks like an EIT" as sufficient would answer "what is on now" with a
// programme from next Tuesday, and would answer it confidently, because nothing
// about the section is malformed. That is why the table_id check comes first
// here rather than being an afterthought (DEMUX-6, MON-5).
const (
	tableIDEITPFActual = 0x4E
	tableIDEITPFOther  = 0x4F
)

// descriptorTagShortEvent is the short event descriptor (EN 300 468 6.2.37),
// where an event's name and its one-line description live.
const descriptorTagShortEvent = 0x4D

// eitFixedLen is the EIT's fixed part: the section header, service_id,
// version/current, section and last-section numbers, transport_stream_id,
// original_network_id, segment_last_section_number and last_table_id. The event
// loop follows it and the CRC ends it.
const eitFixedLen = 14

// eventEntryLen is one event's fixed part: event_id, the five-byte start time,
// the three-byte duration, and the two bytes holding running_status,
// free_CA_mode and the length of the descriptor loop that follows.
const eventEntryLen = 12

// mjdEpoch is Modified Julian Date zero: 17 November 1858, UTC.
//
// EN 300 468 Annex C gives the conversion as a chain of floating-point
// divisions by 365.25 and 30.6001, and that is not what this package does. The
// two agree — Annex C's own worked example is pinned in the tests — but a day
// count from a fixed epoch has no rounding in it at all, and the failure mode
// the Annex C form invites is a date that is right for years and wrong across
// one particular month boundary, which is exactly the kind of bug a table of
// four examples does not catch. Counting days cannot be wrong for some dates and
// right for others: it is wrong for all of them or for none, and one test
// settles which.
var mjdEpoch = time.Date(1858, time.November, 17, 0, 0, 0, 0, time.UTC)

// Event is one entry of an EIT: a programme on a service, and when it runs.
type Event struct {
	// ID is the event_id, unique within its service. It is what makes "the
	// programme changed" distinguishable from "the same programme, re-announced
	// with a corrected title".
	ID uint16

	// Start is the event's start time in UTC, and Duration how long it runs.
	//
	// Both are zero when the multiplex did not state them, and "did not state"
	// covers two cases on purpose: the all-ones encoding the specification
	// reserves for an undefined time, and an encoding whose digits are not a
	// time at all — a duration of 0x999999 is ninety-nine minutes and
	// ninety-nine seconds, which is not a duration however carefully it is
	// read. Neither is a reason to refuse the section: an event whose name is
	// good and whose clock is nonsense is still the answer to "what is on", and
	// a zero here is a fact a consumer can act on, where a dropped section is a
	// blank screen (MON-5).
	//
	// A zero Duration therefore means unknown rather than instantaneous. There
	// is no programme of zero length, so nothing is lost by the conflation.
	Start    time.Time
	Duration time.Duration

	// Name and Text are the short event descriptor's event_name and its
	// one-line description, decoded per EN 300 468 Annex A, and Language is the
	// ISO 639 code that descriptor declared them in.
	//
	// All three are empty when the event carries no short event descriptor. An
	// event with a name this package could not read carries replacement
	// characters instead, so the two stay distinguishable.
	Name     string
	Text     string
	Language string

	// RunningStatus is the event's running_status, on the same scale the SDT
	// uses: 0 undefined, 1 not running, 2 starts in a few seconds, 3 pausing,
	// 4 running, 5 service off-air.
	RunningStatus uint8
}

// EIT is a parsed Event Information Table present/following section.
type EIT struct {
	// Actual reports whether this section describes the transport stream it
	// arrived on (table_id 0x4E) rather than another one (0x4F).
	Actual bool

	// Following reports which half of the present/following pair this is.
	//
	// A present/following table is two sections, not one: section 0 carries the
	// event that is on now and section 1 the one that is next, and they arrive
	// separately. This type is one section, so it says which — assembling the
	// pair, and deciding what to show when only one of them has arrived, is the
	// caller's (task #33). Folding them together here would mean this function
	// holding state between calls, and a parser that remembers is a parser that
	// can be stale.
	Following bool

	// ServiceID names the service these events belong to; with
	// TransportStreamID and OriginalNetworkID it is the same globally unique
	// service name the SDT carries, so an EIT and an SDT can be matched to each
	// other rather than merely both being about "the stream".
	ServiceID         uint16
	TransportStreamID uint16
	OriginalNetworkID uint16

	Version uint8
	Current bool

	// Events is what the section's event loop held. The specification puts one
	// event in a present/following section and that is what real streams send,
	// but the loop is a loop and this reports what was in it rather than the
	// first thing in it — dropping a second event would be a silent loss, and
	// refusing the section over one would cost the first event too.
	Events []Event

	// At is when this section was parsed, for the reason SDT.At carries it.
	At time.Time
}

// ParseEITPF reads a complete EIT present/following section — table_id first,
// no pointer field.
//
// The result is a value, not a stream, for the reason ParseSDT's is: these
// sections carry facts about a service's schedule rather than media units, and
// they ride whatever state the reporter already publishes (AD-7, task #33).
func ParseEITPF(section []byte, at time.Time) (EIT, error) {
	if err := validate(section, tableIDEITPFActual, tableIDEITPFOther); err != nil {
		return EIT{}, err
	}

	// A present/following table has exactly two sections, and their numbers are
	// 0 and 1. A section numbered higher has passed every check above — its
	// length is right, its CRC closes, and it does not claim to be past its own
	// table's last section — and is still not a present/following section. It
	// is the shape a schedule section takes, and the whole value of a "now and
	// next" readout is that it is now and next.
	if section[6] > 1 {
		return EIT{}, fmt.Errorf("psi: section %d of a present/following table, which has only 0 and 1",
			section[6])
	}

	end := len(section) - 4 // the CRC is not loop bytes
	if eitFixedLen > end {
		return EIT{}, fmt.Errorf("psi: a %d-byte EIT has no room for its fixed part", len(section))
	}

	out := EIT{
		Actual:            section[0] == tableIDEITPFActual,
		Following:         section[6] == 1,
		ServiceID:         uint16(section[3])<<8 | uint16(section[4]),
		Version:           section[5] >> 1 & 0x1F,
		Current:           section[5]&0x01 == 1,
		TransportStreamID: uint16(section[8])<<8 | uint16(section[9]),
		OriginalNetworkID: uint16(section[10])<<8 | uint16(section[11]),
		Events:            nil,
		At:                at,
	}

	for cursor := eitFixedLen; cursor < end; {
		if cursor+eventEntryLen > end {
			return EIT{}, fmt.Errorf("psi: the EIT's event loop ends %d bytes into an entry header",
				end-cursor)
		}
		event := Event{
			ID:            uint16(section[cursor])<<8 | uint16(section[cursor+1]),
			Start:         decodeStartTime(section[cursor+2 : cursor+7]),
			Duration:      decodeDuration(section[cursor+7 : cursor+10]),
			Name:          "",
			Text:          "",
			Language:      "",
			RunningStatus: section[cursor+10] >> 5,
		}
		loopLen := int(section[cursor+10]&0x0F)<<8 | int(section[cursor+11])
		cursor += eventEntryLen
		if cursor+loopLen > end {
			return EIT{}, fmt.Errorf("psi: event %d declares %d descriptor bytes with %d left in the section",
				event.ID, loopLen, end-cursor)
		}

		descriptors, err := parseDescriptors(section[cursor:cursor+loopLen],
			fmt.Sprintf("event %d", event.ID))
		if err != nil {
			return EIT{}, err
		}
		if event.Language, event.Name, event.Text, err = shortEvent(descriptors); err != nil {
			return EIT{}, fmt.Errorf("psi: event %d: %w", event.ID, err)
		}

		out.Events = append(out.Events, event)
		cursor += loopLen
	}
	return out, nil
}

// shortEvent pulls the language, name and description out of an event's
// descriptor loop, or returns three empty strings if it carries no short event
// descriptor.
//
// The first such descriptor wins. An event may carry one per language, and this
// package has no basis for preferring one — the operator's language is a
// configuration fact and this is a parser — so it takes what the multiplex put
// first and says which language that was, which is enough for a consumer to
// choose differently later without this function guessing now.
//
// The two name lengths inside it are refused rather than clamped when they
// overrun, for the reason serviceNames refuses its own: a clamped name is still
// a name, and it would be displayed (ING-12).
func shortEvent(descriptors []Descriptor) (language, name, text string, err error) {
	for _, descriptor := range descriptors {
		if descriptor.Tag != descriptorTagShortEvent {
			continue
		}

		// A three-byte ISO 639 language code, then a length-prefixed event
		// name, then a length-prefixed description.
		payload := descriptor.Payload
		if len(payload) < 4 {
			return "", "", "", errors.New("the short event descriptor is too short to hold a name length")
		}
		nameLen := int(payload[3])
		if 4+nameLen > len(payload) {
			return "", "", "", fmt.Errorf("the short event descriptor claims a %d-byte name with %d bytes left",
				nameLen, len(payload)-4)
		}
		rest := payload[4+nameLen:]
		if len(rest) < 1 {
			return "", "", "", errors.New("the short event descriptor ends where its text length should be")
		}
		textLen := int(rest[0])
		if 1+textLen > len(rest) {
			return "", "", "", fmt.Errorf("the short event descriptor claims %d bytes of text with %d left",
				textLen, len(rest)-1)
		}
		// The language code is three ISO 639 letters, not DVB text: it carries
		// no character-table selector and never has, so decoding it as text
		// would read its first letter as a selector on any code beginning below
		// 0x20 — and would be wrong about what the field is regardless.
		return string(payload[:3]), DecodeText(payload[4 : 4+nameLen]), DecodeText(rest[1 : 1+textLen]), nil
	}
	return "", "", "", nil
}

// decodeStartTime reads the five-byte start_time: a sixteen-bit Modified Julian
// Date followed by hours, minutes and seconds in BCD, all UTC.
//
// A zero time means the multiplex did not state one. Five bytes of 0xFF is the
// encoding the specification reserves for that — a near-video-on-demand
// reference service announces events with no start — and a time whose BCD digits
// are not a time (hour 30, minute 75, a nibble above 9) is treated the same way,
// because there is nothing else honest to do with it and refusing the section
// would throw away an event name that is perfectly good.
func decodeStartTime(raw []byte) time.Time {
	undefined := true
	for _, b := range raw {
		undefined = undefined && b == 0xFF
	}
	if undefined {
		return time.Time{}
	}

	hours, hoursOK := unBCD(raw[2])
	minutes, minutesOK := unBCD(raw[3])
	seconds, secondsOK := unBCD(raw[4])
	if !hoursOK || !minutesOK || !secondsOK || hours > 23 || minutes > 59 || seconds > 59 {
		return time.Time{}
	}

	mjd := int(raw[0])<<8 | int(raw[1])
	return mjdEpoch.AddDate(0, 0, mjd).
		Add(time.Duration(hours)*time.Hour +
			time.Duration(minutes)*time.Minute +
			time.Duration(seconds)*time.Second)
}

// decodeDuration reads the three-byte duration: hours, minutes and seconds in
// BCD.
//
// Zero means the multiplex did not state one, and the same two cases reach it:
// three bytes of 0xFF, and digits that are not a time. Hours are not bounded —
// a two-digit BCD hour count tops out at ninety-nine and an event really can run
// longer than a day — but minutes and seconds are, which is what refuses the
// 0x999999 an encoder emits when it has nothing to say and does not know the
// undefined encoding.
func decodeDuration(raw []byte) time.Duration {
	hours, hoursOK := unBCD(raw[0])
	minutes, minutesOK := unBCD(raw[1])
	seconds, secondsOK := unBCD(raw[2])
	if !hoursOK || !minutesOK || !secondsOK || minutes > 59 || seconds > 59 {
		return 0
	}
	return time.Duration(hours)*time.Hour +
		time.Duration(minutes)*time.Minute +
		time.Duration(seconds)*time.Second
}

// unBCD reads one byte of binary-coded decimal as the two-digit number it
// stands for, and reports whether it stood for one at all.
//
// The second return is the whole point. Every nibble from 0xA to 0xF is a digit
// that does not exist, and the arithmetic that ignores that — high*10+low — is
// perfectly happy to turn 0xFF into 165. A duration of 165 minutes read out of a
// field that meant "I do not know" is a wrong answer with no trace of the error
// left in it.
func unBCD(b byte) (int, bool) {
	high, low := int(b>>4), int(b&0x0F)
	if high > 9 || low > 9 {
		return 0, false
	}
	return high*10 + low, true
}
