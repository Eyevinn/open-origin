package psi

import (
	"bytes"
	"errors"
	"os"
	"testing"
	"time"
)

// eitSection assembles a well-formed EIT present/following around an event loop.
func eitSection(tableID, sectionNumber, lastSection byte, events ...[]byte) []byte {
	section := []byte{
		tableID,
		0xF0, 0x00, // section_syntax_indicator, section_length, stamped below
		0x00, 0x01, // service_id 1
		0xC1,                       // version 0, current
		sectionNumber, lastSection, // 0 is the present event, 1 the following
		0x00, 0x01, // transport_stream_id 1
		0xFF, 0x01, // original_network_id 0xFF01
		lastSection, // segment_last_section_number
		tableID,     // last_table_id
	}
	for _, event := range events {
		section = append(section, event...)
	}
	section = append(section, 0x00, 0x00, 0x00, 0x00) // CRC_32, stamped by withCRC
	return withCRC(withLength(section))
}

// eitEvent assembles one entry of the event loop around a descriptor loop. The
// start time and duration are taken as raw bytes so that a test can put an
// undefined encoding or an impossible one in them.
func eitEvent(id uint16, start, duration []byte, running uint8, descriptors []byte) []byte {
	event := []byte{byte(id >> 8), byte(id)}
	event = append(event, start...)
	event = append(event, duration...)
	return append(append(event,
		running<<5|byte(len(descriptors)>>8&0x0F), // running_status, free_CA_mode 0, loop length
		byte(len(descriptors)),
	), descriptors...)
}

// shortEventDescriptorBytes assembles a short event descriptor (0x4D) around
// two already-encoded text fields.
func shortEventDescriptorBytes(language string, name, text []byte) []byte {
	payload := append([]byte(language), byte(len(name)))
	payload = append(payload, name...)
	payload = append(payload, byte(len(text)))
	payload = append(payload, text...)
	return append([]byte{descriptorTagShortEvent, byte(len(payload))}, payload...)
}

// mjdBytes is the two-byte Modified Julian Date field.
func mjdBytes(mjd int) []byte { return []byte{byte(mjd >> 8), byte(mjd)} }

// startBytes is a whole five-byte start_time: MJD, then BCD hours, minutes and
// seconds. Written the long way round on purpose — the digits go in as the
// digits they are meant to be, so a fixture that says 23:30:00 cannot silently
// be 0x1730.
func startBytes(mjd, hours, minutes, seconds int) []byte {
	return append(mjdBytes(mjd), toBCD(hours), toBCD(minutes), toBCD(seconds))
}

func toBCD(n int) byte { return byte(n/10<<4 | n%10) }

// TestModifiedJulianDatesAgreeWithTheWorkedExamples checks the conversion
// against five known dates.
//
// 45218 is EN 300 468 Annex C's own worked example, and it is the only entry
// here that comes from the specification. The other four are independent facts
// about the MJD scale that Annex C's arithmetic never touches: the epoch itself,
// the Unix epoch's well-known MJD, a date thirty years past Annex C's, and the
// largest date a sixteen-bit field can hold. An epoch off by one day fails all
// five; an epoch off by one *year* would still pass a table that only ever asked
// about dates near each other.
func TestModifiedJulianDatesAgreeWithTheWorkedExamples(t *testing.T) {
	for name, example := range map[string]struct {
		mjd  int
		want time.Time
	}{
		"MJD zero is the epoch itself":   {0, date(1858, time.November, 17)},
		"MJD 40587 is the Unix epoch":    {40587, date(1970, time.January, 1)},
		"MJD 45218 is Annex C's example": {45218, date(1982, time.September, 6)},
		"MJD 49090 is a leap-year April": {49090, date(1993, time.April, 13)},
		"MJD 65535 is the field's last":  {65535, date(2038, time.April, 22)},
	} {
		got := decodeStartTime(append(mjdBytes(example.mjd), 0x00, 0x00, 0x00))
		if !got.Equal(example.want) {
			t.Errorf("%s: decoded %s, want %s", name, got.Format(time.RFC3339), example.want.Format(time.RFC3339))
		}
	}
}

// TestAStartTimeAtTheEdgeOfItsDayStaysInIt is the day-boundary case. A start
// time is a date and a time of day carried in separate fields, and the way that
// goes wrong is at the ends: the last second of one MJD and the first of the
// next are one second apart and must not be a day apart, and midnight must not
// round the date forward or back.
func TestAStartTimeAtTheEdgeOfItsDayStaysInIt(t *testing.T) {
	midnight := decodeStartTime(startBytes(45218, 0, 0, 0))
	lastSecond := decodeStartTime(startBytes(45218, 23, 59, 59))
	nextMidnight := decodeStartTime(startBytes(45219, 0, 0, 0))

	if want := date(1982, time.September, 6); !midnight.Equal(want) {
		t.Errorf("midnight decoded to %s, want %s", midnight.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if want := date(1982, time.September, 6).Add(23*time.Hour + 59*time.Minute + 59*time.Second); !lastSecond.Equal(want) {
		t.Errorf("the day's last second decoded to %s, want %s",
			lastSecond.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if got := nextMidnight.Sub(lastSecond); got != time.Second {
		t.Errorf("the two sides of the day boundary are %v apart, want one second", got)
	}
}

// TestAnEventThatRunsPastMidnightEndsOnTheNextDay is the day boundary from the
// other side: a start and a duration are two independent fields, and the end of
// an event is the caller's arithmetic over them. It is pinned here because it is
// the answer a "now and next" readout actually shows, and because an event
// crossing midnight is the one a schedule gets wrong.
func TestAnEventThatRunsPastMidnightEndsOnTheNextDay(t *testing.T) {
	start := decodeStartTime(startBytes(45218, 23, 30, 0))
	end := start.Add(decodeDuration([]byte{0x01, 0x00, 0x00}))

	if want := date(1982, time.September, 7).Add(30 * time.Minute); !end.Equal(want) {
		t.Errorf("an event starting at 23:30 and running an hour ends %s, want %s",
			end.Format(time.RFC3339), want.Format(time.RFC3339))
	}
}

func TestBCDDurationsDecodeTheDigitsTheyHold(t *testing.T) {
	for name, example := range map[string]struct {
		raw  []byte
		want time.Duration
	}{
		"an hour and a half":                    {[]byte{0x01, 0x30, 0x00}, 90 * time.Minute},
		"a stated zero":                         {[]byte{0x00, 0x00, 0x00}, 0},
		"seconds are decimal, not hex":          {[]byte{0x00, 0x00, 0x15}, 15 * time.Second},
		"hours are not bounded at 24":           {[]byte{0x99, 0x59, 0x59}, 99*time.Hour + 59*time.Minute + 59*time.Second},
		"the undefined encoding":                {[]byte{0xFF, 0xFF, 0xFF}, 0},
		"ninety-nine minutes is not a duration": {[]byte{0x99, 0x99, 0x99}, 0},
		"a nibble above nine is not a digit":    {[]byte{0x0A, 0x00, 0x00}, 0},
		"sixty seconds is not a time":           {[]byte{0x00, 0x00, 0x60}, 0},
	} {
		if got := decodeDuration(example.raw); got != example.want {
			t.Errorf("%s: % x decoded to %v, want %v", name, example.raw, got, example.want)
		}
	}
}

func TestAnUndefinedStartTimeIsTheZeroTime(t *testing.T) {
	for name, raw := range map[string][]byte{
		"the all-ones encoding":  {0xFF, 0xFF, 0xFF, 0xFF, 0xFF},
		"an hour that cannot be": startBytes(45218, 30, 0, 0),
		"a minute that cannot be": append(mjdBytes(45218),
			0x00, 0x75, 0x00),
		"a nibble above nine": append(mjdBytes(45218), 0x0A, 0x00, 0x00),
	} {
		if got := decodeStartTime(raw); !got.IsZero() {
			t.Errorf("%s: % x decoded to %s, want the zero time", name, raw, got.Format(time.RFC3339))
		}
	}
}

// TestATSDucksPresentFollowingPairIsReadAsPresentAndFollowing is the EIT half of
// what testdata/README.md calls tier two: two sections this package did not
// write. TSDuck's EIT generator laid them out from an event list that names no
// section number, no last_section_number and no character table, so every one of
// those is another implementation's reading of EN 300 468 rather than this one's
// — which is the whole point. The synthesised EIT fixtures below agree with this
// parser by construction; these two do not have to.
//
// What they pin that nothing else can: that section 0 really is the event on now
// and section 1 the one after it, as a generator that sequences p/f for a head
// end orders them; that the Modified Julian Date and the binary-coded-decimal
// clock inside the five-byte start_time are read off the offsets TSDuck wrote
// them to; and that the character-table selector in front of each name is the
// one TSDuck chose, not one this repository assumed.
func TestATSDucksPresentFollowingPairIsReadAsPresentAndFollowing(t *testing.T) {
	for _, want := range []struct {
		file      string
		following bool
		id        uint16
		start     time.Time
		duration  time.Duration
		name      string
	}{
		{
			file: "testdata/eit-pf-present-tsduck.section", following: false, id: 20481,
			start:    date(2026, time.September, 12).Add(20*time.Hour + 15*time.Minute),
			duration: 90 * time.Minute,
			// Swedish fits ISO 8859-15, so TSDuck wrote the 0x0B selector.
			name: "Rapport från Öresund",
		},
		{
			file: "testdata/eit-pf-following-tsduck.section", following: true, id: 20482,
			start:    date(2026, time.September, 12).Add(21*time.Hour + 45*time.Minute),
			duration: 45 * time.Minute,
			// No ISO 8859 part holds Greek and Swedish at once, so TSDuck fell
			// through to UTF-8 and wrote the 0x15 selector.
			name: "Θέατρο på svenska",
		},
	} {
		section, err := os.ReadFile(want.file)
		if err != nil {
			t.Fatalf("reading the generated section: %v", err)
		}

		parsed, err := ParseEITPF(section, parsedAt)
		if err != nil {
			t.Fatalf("%s: parsing a section another implementation emitted: %v", want.file, err)
		}
		if !parsed.Actual || parsed.ServiceID != 1 {
			t.Errorf("%s: table 0x4e for service %d, want the actual stream's service 1",
				want.file, parsed.ServiceID)
		}
		if parsed.Following != want.following {
			t.Errorf("%s: following=%v, want %v", want.file, parsed.Following, want.following)
		}
		if len(parsed.Events) != 1 {
			t.Fatalf("%s: the section carries %d events, want 1", want.file, len(parsed.Events))
		}

		event := parsed.Events[0]
		if event.ID != want.id || event.Name != want.name {
			t.Errorf("%s: event %d is named %q, want %d %q",
				want.file, event.ID, event.Name, want.id, want.name)
		}
		if !event.Start.Equal(want.start) {
			t.Errorf("%s: the event starts %s, want %s",
				want.file, event.Start.Format(time.RFC3339), want.start.Format(time.RFC3339))
		}
		if event.Duration != want.duration {
			t.Errorf("%s: the event runs %v, want %v", want.file, event.Duration, want.duration)
		}
	}
}

// TestTheEITFixtureWriterInThisFileAgreesWithTSDucksGenerator is the assertion
// issue dev-42 was actually about, and it is the only one in this package that
// tests the fixtures rather than the parser.
//
// Every synthesised EIT below is laid out by eitSection and eitEvent, which were
// written from EN 300 468 by the same reading that eit.go implements. A field in
// the wrong place there is invisible: the parser and the fixture writer agree,
// the suite is green, and the stream is misread on air. Nothing inside this
// repository can catch that — the two halves of the mistake are both inside it.
//
// So this compares the whole of what this file builds, header, event, short
// event descriptor and CRC, against what TSDuck's EIT generator emitted for the
// same event. They are equal byte for byte, which is what "the synthesised
// layout is right" means, and it is a claim this repository could not make until
// a section it did not write existed to check it against. The name is passed as
// already-encoded bytes because the character table is TSDuck's choice, not
// this file's: 0x0B, then ISO 8859-15.
func TestTheEITFixtureWriterInThisFileAgreesWithTSDucksGenerator(t *testing.T) {
	name := []byte{0x0B, 'R', 'a', 'p', 'p', 'o', 'r', 't', ' ', 'f', 'r', 0xE5, 'n',
		' ', 0xD6, 'r', 'e', 's', 'u', 'n', 'd'}
	// 61295 is the Modified Julian Date of 12 September 2026.
	synthesised := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(20481, startBytes(61295, 20, 15, 0), []byte{0x01, 0x30, 0x00}, 4,
			shortEventDescriptorBytes("swe", name, []byte("Nyheter"))))

	generated, err := os.ReadFile("testdata/eit-pf-present-tsduck.section")
	if err != nil {
		t.Fatalf("reading the generated section: %v", err)
	}
	if !bytes.Equal(synthesised, generated) {
		t.Errorf("this file lays a present/following section out as\n% x\nand TSDuck as\n% x",
			synthesised, generated)
	}
}

func TestAPresentFollowingSectionNamesItsEvent(t *testing.T) {
	section := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(0x1234, startBytes(45218, 20, 0, 0), []byte{0x01, 0x30, 0x00}, 4,
			shortEventDescriptorBytes("swe", []byte("Rapport"), []byte("Nyheter"))))

	parsed, err := ParseEITPF(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing a present/following section: %v", err)
	}
	if !parsed.Actual || parsed.Following {
		t.Errorf("section 0 of table 0x4e is the present event of this transport stream, got actual=%v following=%v",
			parsed.Actual, parsed.Following)
	}
	if parsed.ServiceID != 1 {
		t.Errorf("the section names service %d, want 1", parsed.ServiceID)
	}
	if len(parsed.Events) != 1 {
		t.Fatalf("the section carries %d events, want 1", len(parsed.Events))
	}

	event := parsed.Events[0]
	if event.ID != 0x1234 || event.Name != "Rapport" {
		t.Errorf("event %d is named %q, want 0x1234 \"Rapport\"", event.ID, event.Name)
	}
	if want := date(1982, time.September, 6).Add(20 * time.Hour); !event.Start.Equal(want) {
		t.Errorf("the event starts %s, want %s", event.Start.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if event.Duration != 90*time.Minute {
		t.Errorf("the event runs %v, want an hour and a half", event.Duration)
	}
	if !parsed.At.Equal(parsedAt) {
		t.Errorf("the parse is stamped %v, want the instant it was handed", parsed.At)
	}
}

// TestTheFollowingEventIsTheOtherSection is what keeps "next" out of the "now"
// slot: the two events of a present/following table are identical in syntax and
// arrive separately, and section_number is the only thing that distinguishes
// them.
func TestTheFollowingEventIsTheOtherSection(t *testing.T) {
	section := eitSection(tableIDEITPFActual, 1, 1,
		eitEvent(0x1235, startBytes(45218, 21, 30, 0), []byte{0x00, 0x30, 0x00}, 1,
			shortEventDescriptorBytes("swe", []byte("Kulturnyheterna"), nil)))

	parsed, err := ParseEITPF(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing the following section: %v", err)
	}
	if !parsed.Following {
		t.Error("section 1 of a present/following table is the following event")
	}
	// The descriptor above carries no description, and its name still comes
	// through: the empty second length is walked past rather than refused.
	if got := parsed.Events[0].Name; got != "Kulturnyheterna" {
		t.Errorf("an event with no description is named %q, want \"Kulturnyheterna\"", got)
	}
}

// TestAnEventNameCarriesItsCharacterTableThroughTheParse is the EIT half of the
// join between the section parser and the text decoder.
func TestAnEventNameCarriesItsCharacterTableThroughTheParse(t *testing.T) {
	section := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(1, startBytes(45218, 20, 0, 0), []byte{0x01, 0x00, 0x00}, 4,
			// 0x01 selects ISO 8859-5, whose 0xB0 0xB1 0xB2 are А Б В.
			shortEventDescriptorBytes("rus", []byte{0x01, 0xB0, 0xB1, 0xB2}, nil)))

	parsed, err := ParseEITPF(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing an EIT with a character table selector: %v", err)
	}
	if got := parsed.Events[0].Name; got != "АБВ" {
		t.Errorf("the event name decoded to %q, want %q", got, "АБВ")
	}
}

// TestAScheduleSectionIsNotAPresentFollowingOne is the table_id check in the
// place it matters most. EIT schedule shares PID 0x12 and shares the syntax
// exactly, so a schedule section read as present/following parses cleanly and
// answers "what is on now" with a programme from next week.
func TestAScheduleSectionIsNotAPresentFollowingOne(t *testing.T) {
	for name, section := range map[string][]byte{
		"an EIT schedule for this stream": eitSection(0x50, 0, 0),
		"an EIT schedule for another":     eitSection(0x60, 0, 0),
		"an SDT":                          sdtSection(tableIDSDTActual, sdtService(1, 4, nil)),
		"a PMT":                           validPMT,
		"a section past the pair's last":  eitSection(tableIDEITPFActual, 2, 2),
		"a section past its table's last": eitSection(tableIDEITPFActual, 1, 0),
	} {
		if _, err := ParseEITPF(section, parsedAt); err == nil {
			t.Errorf("%s parsed as an EIT present/following section", name)
		}
	}
}

func TestACorruptEITIsRefusedRatherThanBelieved(t *testing.T) {
	section := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(1, startBytes(45218, 20, 0, 0), []byte{0x01, 0x00, 0x00}, 4,
			shortEventDescriptorBytes("eng", []byte("The News"), nil)))

	// One bit in the start time's hour digit: still a well-formed section, still
	// exactly as long as it claims, and now an hour out.
	corrupt := append([]byte(nil), section...)
	corrupt[16] ^= 0x01

	if _, err := ParseEITPF(corrupt, parsedAt); !errors.Is(err, ErrBadCRC) {
		t.Fatalf("a section with a flipped bit in its start time failed with %v, want ErrBadCRC", err)
	}
}

func TestAnEITLongerThanTheBytesThatArrivedIsShort(t *testing.T) {
	section := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(1, startBytes(45218, 20, 0, 0), []byte{0x01, 0x00, 0x00}, 4,
			shortEventDescriptorBytes("eng", []byte("The News"), nil)))

	if _, err := ParseEITPF(section[:len(section)-4], parsedAt); !errors.Is(err, ErrShortSection) {
		t.Fatalf("a truncated EIT failed with %v, want ErrShortSection", err)
	}
}

// TestALyingLengthInsideAnEITIsRefused is the same walk of inner claims the SDT
// gets, over this table's own three: the event loop length, a descriptor length,
// and the two name lengths inside the short event descriptor.
func TestALyingLengthInsideAnEITIsRefused(t *testing.T) {
	start, hour := startBytes(45218, 20, 0, 0), []byte{0x01, 0x00, 0x00}

	for name, section := range map[string][]byte{
		"the event loop length overruns the section": eitSection(tableIDEITPFActual, 0, 1,
			// An event header claiming 64 bytes of descriptors, with none there.
			append(append(append([]byte{0x00, 0x01}, start...), hour...), 0x80, 0x40)),

		"a descriptor length overruns its loop": eitSection(tableIDEITPFActual, 0, 1,
			eitEvent(1, start, hour, 4, []byte{descriptorTagShortEvent, 0x20, 'e'})),

		"the event name overruns the descriptor": eitSection(tableIDEITPFActual, 0, 1,
			eitEvent(1, start, hour, 4,
				[]byte{descriptorTagShortEvent, 0x06, 'e', 'n', 'g', 0x40, 'a', 'b'})),

		"the description overruns the descriptor": eitSection(tableIDEITPFActual, 0, 1,
			eitEvent(1, start, hour, 4,
				[]byte{descriptorTagShortEvent, 0x07, 'e', 'n', 'g', 0x01, 'a', 0x40, 'b'})),

		"the descriptor ends where its text length should be": eitSection(tableIDEITPFActual, 0, 1,
			eitEvent(1, start, hour, 4,
				[]byte{descriptorTagShortEvent, 0x05, 'e', 'n', 'g', 0x01, 'a'})),

		"the event loop ends inside an entry header": eitSection(tableIDEITPFActual, 0, 1,
			[]byte{0x00, 0x01, 0x00}),

		"the descriptor loop ends inside a descriptor header": eitSection(tableIDEITPFActual, 0, 1,
			eitEvent(1, start, hour, 4, []byte{descriptorTagShortEvent})),
	} {
		if _, err := ParseEITPF(section, parsedAt); err == nil {
			t.Errorf("%s: the section parsed", name)
		}
	}
}

// TestAnEventWithNoUsableClockKeepsItsName is the hostile-duration case as a
// product statement rather than a unit one: 0x999999 costs the duration and
// nothing else, because "Rapport, duration unknown" is a better answer for an
// operator than no answer at all (MON-5).
func TestAnEventWithNoUsableClockKeepsItsName(t *testing.T) {
	section := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(1, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0xFF}, []byte{0x99, 0x99, 0x99}, 4,
			shortEventDescriptorBytes("swe", []byte("Rapport"), nil)))

	parsed, err := ParseEITPF(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing an event with an undefined start and an impossible duration: %v", err)
	}
	event := parsed.Events[0]
	if event.Name != "Rapport" {
		t.Errorf("the event is named %q, want %q", event.Name, "Rapport")
	}
	if !event.Start.IsZero() || event.Duration != 0 {
		t.Errorf("the event claims to start %s and run %v", event.Start.Format(time.RFC3339), event.Duration)
	}
}

func TestAnEmptyEventLoopIsEmptyRatherThanAnError(t *testing.T) {
	parsed, err := ParseEITPF(eitSection(tableIDEITPFActual, 0, 1), parsedAt)
	if err != nil {
		t.Fatalf("parsing an EIT with no events: %v", err)
	}
	if len(parsed.Events) != 0 {
		t.Errorf("an empty event loop produced %d events", len(parsed.Events))
	}
}

// TestAnEITSectionMayBeLongerThanAPMTEverIs is why this package reads
// section_length as the twelve bits it is rather than the ten a PAT or a PMT
// needs. EN 300 468 lets an EIT section reach 4093 bytes, and an event really
// can carry a kilobyte of descriptors — several languages of extended
// description is the ordinary way to get there. Read through a ten-bit mask,
// such a section is understood as a much shorter one and then refused for not
// being the length it claims, so the failure is a "short section" on a section
// that is not short: an EPG readout that goes quietly blank on exactly the
// services that describe themselves most fully.
func TestAnEITSectionMayBeLongerThanAPMTEverIs(t *testing.T) {
	// Four descriptors of 255 payload bytes each, then the one that names the
	// event: 1032 bytes of loop, and a section over 1050.
	descriptors := shortEventDescriptorBytes("swe", []byte("Rapport"), nil)
	for range 4 {
		descriptors = append(descriptors,
			append([]byte{0x54, 0xFF}, make([]byte, 255)...)...)
	}
	section := eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(1, startBytes(45218, 20, 0, 0), []byte{0x01, 0x00, 0x00}, 4, descriptors))
	if len(section) <= 1024 {
		t.Fatalf("the fixture is %d bytes, which a ten-bit section_length still reaches", len(section))
	}

	parsed, err := ParseEITPF(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing a %d-byte EIT section: %v", len(section), err)
	}
	if len(parsed.Events) != 1 || parsed.Events[0].Name != "Rapport" {
		t.Fatalf("the section carries %d events, want one named Rapport", len(parsed.Events))
	}

	// And the accumulator has to be able to hand it over in the first place.
	// Its bound is a parameter for this reason: 1021 is the ceiling for every
	// table except this one.
	accumulator := NewAccumulator(4093)
	sections, err := accumulator.Add(append([]byte{0x00}, section...), true)
	if err != nil {
		t.Fatalf("accumulating a %d-byte section: %v", len(section), err)
	}
	if len(sections) != 1 || len(sections[0]) != len(section) {
		t.Fatalf("the accumulator produced %d sections from one", len(sections))
	}
}

func FuzzParseEITPF(f *testing.F) {
	f.Add(eitSection(tableIDEITPFActual, 0, 1,
		eitEvent(0x1234, startBytes(45218, 20, 0, 0), []byte{0x01, 0x30, 0x00}, 4,
			shortEventDescriptorBytes("swe", []byte("Rapport"), []byte("Nyheter")))))
	f.Add(eitSection(tableIDEITPFOther, 1, 1))
	for _, file := range []string{
		"testdata/eit-pf-present-tsduck.section",
		"testdata/eit-pf-following-tsduck.section",
	} {
		section, err := os.ReadFile(file)
		if err != nil {
			f.Fatalf("reading the generated section: %v", err)
		}
		f.Add(section)
	}
	f.Add(eitSection(0x50, 0, 0))
	f.Add([]byte{0x4E, 0xF0, 0x01, 0x00})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, section []byte) {
		parsed, err := ParseEITPF(section, parsedAt)
		if err != nil {
			return
		}

		if len(parsed.Events)*eventEntryLen > len(section) {
			t.Fatalf("%d events came out of a %d-byte section", len(parsed.Events), len(section))
		}
		for _, event := range parsed.Events {
			if len([]rune(event.Name)) > len(section) {
				t.Fatalf("event %d's text is longer than the %d-byte section that carried it",
					event.ID, len(section))
			}
			// A duration is at most ninety-nine hours, fifty-nine minutes and
			// fifty-nine seconds, and it is never negative. Anything else means
			// a BCD nibble was read as a digit it is not.
			if event.Duration < 0 || event.Duration > 100*time.Hour {
				t.Fatalf("event %d runs for %v, which no three BCD bytes encode", event.ID, event.Duration)
			}
			// A start time is a day count from 1858 in sixteen bits plus a time
			// of day, so it can never fall outside the window those two span.
			if !event.Start.IsZero() && (event.Start.Before(mjdEpoch) || event.Start.After(mjdCeiling)) {
				t.Fatalf("event %d starts %s, outside the range a 16-bit MJD spans",
					event.ID, event.Start.Format(time.RFC3339))
			}
		}
	})
}

// mjdCeiling is the last instant a sixteen-bit MJD and a 24-hour clock can name.
var mjdCeiling = mjdEpoch.AddDate(0, 0, 0xFFFF).Add(24 * time.Hour)

func date(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}
