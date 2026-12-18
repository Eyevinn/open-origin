package demux

import (
	"errors"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The service-information fixtures are built in Go for the reason craft_test.go
// builds its own: ffmpeg emits an SDT and emits no EIT at all
// (docs/internal/ffmpeg-references.md), so half of what this file asserts has no
// producer to capture it from and the other half would be a blob nobody could
// regenerate.

const (
	craftedServiceID = 1
	otherServiceID   = 2

	tableIDSDTActual = 0x42
	tableIDSDTOther  = 0x46
	tableIDEITActual = 0x4E
	tableIDEITOther  = 0x4F

	sdtPID = 0x11
	eitPID = 0x12
)

var observedAt = time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)

func TestTheSDTNamesTheServiceThisSessionIsFollowing(t *testing.T) {
	session := serviceSession(t)

	feed(t, session, patPacket(0), sdtPacket(0, tableIDSDTActual, true,
		sdtService(otherServiceID, "Neighbour", "Someone Else"),
		sdtService(craftedServiceID, "Kanal Ett", "Eyevinn"),
	))

	service, known := session.ServiceInfo()
	if !known {
		t.Fatal("the session reports no service after an SDT naming its program")
	}
	if service.ID != craftedServiceID || service.Name != "Kanal Ett" || service.Provider != "Eyevinn" {
		t.Errorf("the SDT read as %+v, want service %d named Kanal Ett from Eyevinn",
			service, craftedServiceID)
	}
	if !service.At.Equal(observedAt) {
		t.Errorf("the service was stamped %s, want the instant the packet arrived, %s",
			service.At, observedAt)
	}
}

// TestAServiceNameIsNotTakenBeforeThePATSaysWhichProgram: an SDT arriving first
// describes every service in the multiplex and this session has no way yet to
// know which row is its own. Taking the first would be a name that is real,
// plausible, and not this channel's.
func TestAServiceNameIsNotTakenBeforeThePATSaysWhichProgram(t *testing.T) {
	session := serviceSession(t)

	feed(t, session, sdtPacket(0, tableIDSDTActual, true,
		sdtService(otherServiceID, "Neighbour", "Someone Else")))

	if _, known := session.ServiceInfo(); known {
		t.Error("a service was adopted from an SDT that arrived before the PAT")
	}
}

// TestOnlyTheActualCurrentSDTRowForThisProgramIsRead walks the three ways a
// well-formed section on PID 0x11 is nonetheless not about this channel.
func TestOnlyTheActualCurrentSDTRowForThisProgramIsRead(t *testing.T) {
	cases := []struct {
		name    string
		packet  []byte
		adopted bool
	}{
		{"another transport stream", sdtPacket(0, tableIDSDTOther, true,
			sdtService(craftedServiceID, "Elsewhere", "Elsewhere")), false},
		{"the next section, not this one", sdtPacket(0, tableIDSDTActual, false,
			sdtService(craftedServiceID, "Tomorrow", "Tomorrow")), false},
		{"a neighbouring service", sdtPacket(0, tableIDSDTActual, true,
			sdtService(otherServiceID, "Neighbour", "Neighbour")), false},
		{"this service", sdtPacket(0, tableIDSDTActual, true,
			sdtService(craftedServiceID, "Ours", "Ours")), true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			session := serviceSession(t)
			feed(t, session, patPacket(0), c.packet)

			if _, known := session.ServiceInfo(); known != c.adopted {
				t.Errorf("the section was adopted = %v, want %v", known, c.adopted)
			}
		})
	}
}

func TestTheEITReadsWhatIsOnNowAndWhatIsNext(t *testing.T) {
	session := serviceSession(t)

	start := time.Date(2026, time.September, 3, 11, 30, 0, 0, time.UTC)
	feed(t, session,
		patPacket(0),
		eitPacket(0, tableIDEITActual, 0, craftedServiceID, eitEvent(7, start, 45*time.Minute, "Nyheterna")),
		eitPacket(1, tableIDEITActual, 1, craftedServiceID,
			eitEvent(8, start.Add(45*time.Minute), 15*time.Minute, "Vädret")),
	)

	programmes := session.Programmes()
	if len(programmes) != 2 {
		t.Fatalf("the session reports %d programmes, want the present and the following one", len(programmes))
	}
	if programmes[0].Following || programmes[0].Title != "Nyheterna" ||
		!programmes[0].Start.Equal(start) || programmes[0].Duration != 45*time.Minute {
		t.Errorf("the present event read as %+v, want Nyheterna at %s for 45m", programmes[0], start)
	}
	if !programmes[1].Following || programmes[1].Title != "Vädret" {
		t.Errorf("the following event read as %+v, want Vädret", programmes[1])
	}
}

// TestAnEITForAnotherServiceIsNotThisChannelsSchedule: PID 0x12 carries every
// service in the multiplex, so the service_id filter is the only thing standing
// between a neighbour's schedule and this channel's now/next readout.
func TestAnEITForAnotherServiceIsNotThisChannelsSchedule(t *testing.T) {
	session := serviceSession(t)

	feed(t, session, patPacket(0),
		eitPacket(0, tableIDEITActual, 0, otherServiceID,
			eitEvent(7, observedAt, time.Hour, "Someone Else's Show")),
		eitPacket(1, tableIDEITOther, 0, craftedServiceID,
			eitEvent(8, observedAt, time.Hour, "Another Transport Stream")))

	if got := session.Programmes(); len(got) != 0 {
		t.Errorf("the session reports %+v, want nothing: neither section is about this service", got)
	}
}

// TestAnEITScheduleSectionIsNotAnUnusablePacket (#953): a DVB multiplex
// carries EIT schedule (0x50 to 0x6F) on PID 0x12 beside present/following.
// It is a table nobody asked for, not a malformed one, so it is skipped without
// an error: an error here is counted as an ingest-demux drop and logged as a
// WARN for every schedule section the stream sends.
func TestAnEITScheduleSectionIsNotAnUnusablePacket(t *testing.T) {
	for _, tableID := range []byte{0x50, 0x5F, 0x60, 0x6F} {
		session := serviceSession(t)
		feed(t, session, patPacket(0),
			eitPacket(0, tableID, 0, craftedServiceID,
				eitEvent(7, observedAt.Add(72*time.Hour), time.Hour, "Next Tuesday")))
		if got := session.Programmes(); len(got) != 0 {
			t.Errorf("table 0x%02x: the session reports %+v, want nothing: a schedule is not now/next",
				tableID, got)
		}
	}
}

// TestALongEITSectionIsNotAnUnusablePacket (#1143): EN 300 468 allows an EIT
// section of up to 4093 bytes, so a section spanning many packets is legal, for
// a schedule table and for present/following alike. Refusing it at the PAT/PMT
// bound counted it as an ingest-demux drop and a WARN per section. 2003 is the
// section_length M-C5 measured, 4093 the ceiling itself, and 4094 the first
// value past it.
func TestALongEITSectionIsNotAnUnusablePacket(t *testing.T) {
	for _, length := range []int{2003, 4093} {
		for _, tableID := range []byte{tableIDEITActual, 0x50} {
			session := serviceSession(t)
			feed(t, session, patPacket(0))
			feed(t, session, longEITPackets(tableID, eitEvent(7, observedAt, time.Hour, "Nyheterna"), length)...)
			if tableID != tableIDEITActual {
				continue
			}
			if got := session.Programmes(); len(got) != 1 || got[0].Title != "Nyheterna" {
				t.Errorf("section_length %d: the session reports %+v, want Nyheterna", length, got)
			}
		}
	}

	session := serviceSession(t)
	feed(t, session, patPacket(0))
	var units []api.MediaUnit
	var err error
	for _, pkt := range longEITPackets(tableIDEITActual, eitEvent(7, observedAt, time.Hour, "Nyheterna"), 4094) {
		err = errors.Join(err, session.Feed(pkt, observedAt, &units))
	}
	if err == nil {
		t.Error("a section_length of 4094 was accepted, want it refused as past the EN 300 468 ceiling")
	}
}

// longEITPackets splits one EIT section whose section_length is exactly length
// over several transport packets: the first event is the real one and the rest
// is one filler event, of private descriptors, that the reader never takes.
func longEITPackets(tableID byte, first []byte, length int) [][]byte {
	body := []byte{
		byte(craftedServiceID >> 8), byte(craftedServiceID),
		0xC1, 0x00, 0x01, 0x00, 0x01, 0x00, 0x02, 0x01, 0x4E,
	}
	body = append(body, first...)

	loop := length - len(body) - 4 - 12 // CRC_32 and the filler event's own header
	filler := eitEvent(100, observedAt, time.Hour, "")[:12]
	filler[10], filler[11] = 0x80|byte(loop>>8), byte(loop)
	for left := loop; left > 0; {
		chunk := min(left, 257)
		if left-chunk == 1 {
			chunk--
		}
		filler = append(filler, 0x80, byte(chunk-2))
		filler = append(filler, make([]byte, chunk-2)...)
		left -= chunk
	}
	body = append(body, filler...)
	body = append(body, 0x00, 0x00, 0x00, 0x00) // CRC_32
	payload := append([]byte{0x00}, section(tableID, body)...)

	var packets [][]byte
	for cc := 0; len(payload) > 0; cc++ {
		n := min(len(payload), payloadRoom)
		pkt := transportHeader(eitPID, cc, cc == 0)
		copy(pkt[headerLen:], payload[:n])
		for i := headerLen + n; i < PacketSize; i++ {
			pkt[i] = 0xFF
		}
		packets = append(packets, pkt)
		payload = payload[n:]
	}
	return packets
}

// TestAnEmptyPresentFollowingSectionRetiresTheEventItReplaces. A multiplex says
// "nothing is scheduled" with an empty event loop, and a readout that kept the
// last event through it would claim a programme the stream has withdrawn.
func TestAnEmptyPresentFollowingSectionRetiresTheEventItReplaces(t *testing.T) {
	session := serviceSession(t)

	feed(t, session, patPacket(0),
		eitPacket(0, tableIDEITActual, 0, craftedServiceID,
			eitEvent(7, observedAt, time.Hour, "Nyheterna")))
	if len(session.Programmes()) != 1 {
		t.Fatal("the present event was not adopted")
	}

	feed(t, session, eitPacket(1, tableIDEITActual, 0, craftedServiceID))
	got := session.Programmes()
	if len(got) != 1 || got[0].Title != "" {
		t.Errorf("the session reports %+v after the multiplex withdrew the event, "+
			"want the slot present and empty — a withdrawal is a fact with an instant, "+
			"and a slot that merely vanished would look like a stream with no EIT", got)
	}
}

// TestAPATThatMovesToAnotherProgramDropsTheOldServicesInformation. A remap is a
// stream event the demux tolerates; leaving the previous service's name behind
// would be the one failure DEMUX-6 is about, arrived at from the other side.
func TestAPATThatMovesToAnotherProgramDropsTheOldServicesInformation(t *testing.T) {
	session := serviceSession(t)

	feed(t, session, patPacket(0),
		sdtPacket(0, tableIDSDTActual, true, sdtService(craftedServiceID, "Ours", "Ours")),
		eitPacket(0, tableIDEITActual, 0, craftedServiceID,
			eitEvent(7, observedAt, time.Hour, "Nyheterna")))
	if _, known := session.ServiceInfo(); !known {
		t.Fatal("the service was not adopted")
	}

	feed(t, session, patPacketFor(1, otherServiceID))

	if service, known := session.ServiceInfo(); known {
		t.Errorf("the session still names %+v after the PAT moved to another program", service)
	}
	if got := session.Programmes(); len(got) != 0 {
		t.Errorf("the session still reports %+v after the PAT moved to another program", got)
	}
}

// TestServiceInformationIsAbsentUntilAStreamCarriesIt is the absent-versus-empty
// distinction at its source: a stream with no SDT and no EIT must produce no
// answer at all, not an answer that happens to be blank.
func TestServiceInformationIsAbsentUntilAStreamCarriesIt(t *testing.T) {
	session := serviceSession(t)
	feed(t, session, patPacket(0))

	if _, known := session.ServiceInfo(); known {
		t.Error("a stream carrying no SDT reports a service")
	}
	if got := session.Programmes(); len(got) != 0 {
		t.Errorf("a stream carrying no EIT reports %+v", got)
	}
}

// --- fixtures -------------------------------------------------------------

func serviceSession(t *testing.T) *Session {
	t.Helper()
	session, err := New(Options{
		Input:  "crafted",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	return session
}

func feed(t *testing.T, session *Session, packets ...[]byte) {
	t.Helper()
	var units []api.MediaUnit
	for i, pkt := range packets {
		if err := session.Feed(pkt, observedAt, &units); err != nil {
			t.Fatalf("feeding packet %d: %v", i, err)
		}
	}
}

func patPacket(cc int) []byte { return patPacketFor(cc, craftedServiceID) }

func patPacketFor(cc, program int) []byte {
	return psiPacket(0, cc, patSection(program, craftedPMTPID))
}

// dvbText encodes one DVB text field with the UTF-8 selector EN 300 468 Annex A
// gives it. The selector is not decoration: without it the default table is ISO
// 6937, where the first byte of a UTF-8 "ä" is a combining diaeresis that
// modifies the character after it — so a fixture that wrote raw UTF-8 would be
// asserting against a decoder bug rather than against a stream.
func dvbText(s string) []byte { return append([]byte{0x15}, s...) }

// sdtService builds one entry of an SDT's service loop, carrying the one
// descriptor DEMUX-6 reads.
func sdtService(id int, name, provider string) []byte {
	encodedName, encodedProvider := dvbText(name), dvbText(provider)

	descriptor := []byte{0x48, 0x00, 0x01, byte(len(encodedProvider))}
	descriptor = append(descriptor, encodedProvider...)
	descriptor = append(descriptor, byte(len(encodedName)))
	descriptor = append(descriptor, encodedName...)
	descriptor[1] = byte(len(descriptor) - 2)

	entry := []byte{
		byte(id >> 8), byte(id),
		0x00,                                                   // EIT flags
		0x80 | byte(len(descriptor)>>8), byte(len(descriptor)), // running_status 4, loop length
	}
	return append(entry, descriptor...)
}

func sdtPacket(cc int, tableID byte, current bool, services ...[]byte) []byte {
	version := byte(0xC1)
	if !current {
		version = 0xC0
	}
	body := []byte{
		0x00, 0x01, // transport_stream_id
		version,
		0x00, 0x00, // section_number, last_section_number
		0x00, 0x02, // original_network_id
		0xFF, // reserved
	}
	for _, service := range services {
		body = append(body, service...)
	}
	body = append(body, 0x00, 0x00, 0x00, 0x00) // CRC_32
	return psiPacket(sdtPID, cc, section(tableID, body))
}

// eitEvent builds one entry of an EIT's event loop. The start time is encoded as
// the specification does it — a Modified Julian Date and BCD wall-clock — so the
// fixture exercises the decoder rather than agreeing with it.
func eitEvent(id int, start time.Time, duration time.Duration, title string) []byte {
	encodedTitle := dvbText(title)

	descriptor := []byte{0x4D, 0x00, 'e', 'n', 'g', byte(len(encodedTitle))}
	descriptor = append(descriptor, encodedTitle...)
	descriptor = append(descriptor, 0x00) // an empty text length
	descriptor[1] = byte(len(descriptor) - 2)

	start = start.UTC()
	mjd := int(start.Truncate(24*time.Hour).Sub(
		time.Date(1858, time.November, 17, 0, 0, 0, 0, time.UTC)) / (24 * time.Hour))

	entry := []byte{
		byte(id >> 8), byte(id),
		byte(mjd >> 8), byte(mjd),
		bcd(start.Hour()), bcd(start.Minute()), bcd(start.Second()),
		bcd(int(duration.Hours())), bcd(int(duration.Minutes()) % 60), bcd(int(duration.Seconds()) % 60),
		0x80 | byte(len(descriptor)>>8), byte(len(descriptor)),
	}
	return append(entry, descriptor...)
}

func eitPacket(cc int, tableID byte, sectionNumber, serviceID int, events ...[]byte) []byte {
	body := []byte{
		byte(serviceID >> 8), byte(serviceID),
		0xC1, // version 0, current
		byte(sectionNumber), 0x01,
		0x00, 0x01, // transport_stream_id
		0x00, 0x02, // original_network_id
		0x01, 0x4E, // segment_last_section_number, last_table_id
	}
	for _, event := range events {
		body = append(body, event...)
	}
	body = append(body, 0x00, 0x00, 0x00, 0x00) // CRC_32
	return psiPacket(eitPID, cc, section(tableID, body))
}

func bcd(n int) byte { return byte(n/10<<4 | n%10) }
