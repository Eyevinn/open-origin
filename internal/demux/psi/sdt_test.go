package psi

import (
	"errors"
	"os"
	"testing"
	"time"
)

// parsedAt is the instant every parse in these tests is stamped with. A constant
// rather than time.Now(): the stamp is a parameter precisely so that a test can
// pin it, and a test that could not would be testing the clock.
var parsedAt = time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)

// withLength stamps section_length over the two bytes after the table_id, so a
// fixture can be written as the bytes it is about instead of as an arithmetic
// exercise. A miscounted length is the single easiest way to write a test that
// passes for the wrong reason — it fails validate rather than reaching the parse
// — so the fixtures that are *meant* to lie about their length do it explicitly
// and everything else goes through here.
func withLength(section []byte) []byte {
	declared := len(section) - sectionHeaderLen
	section[1] = section[1]&0xF0 | byte(declared>>8)
	section[2] = byte(declared)
	return section
}

// sdtSection assembles a well-formed SDT around a service loop.
func sdtSection(tableID byte, services ...[]byte) []byte {
	section := []byte{
		tableID,
		0xF0, 0x00, // section_syntax_indicator, section_length, stamped below
		0x00, 0x01, // transport_stream_id 1
		0xC1,       // version 0, current
		0x00, 0x00, // section_number, last_section_number
		0xFF, 0x01, // original_network_id 0xFF01
		0xFF, // reserved_future_use
	}
	for _, service := range services {
		section = append(section, service...)
	}
	section = append(section, 0x00, 0x00, 0x00, 0x00) // CRC_32, stamped by withCRC
	return withCRC(withLength(section))
}

// sdtService assembles one entry of the service loop around a descriptor loop.
func sdtService(id uint16, running uint8, descriptors []byte) []byte {
	return append([]byte{
		byte(id >> 8), byte(id),
		// reserved and both EIT flags clear, then running_status,
		// free_CA_mode 0, and the twelve-bit descriptor loop length.
		0xFC,
		running<<5 | byte(len(descriptors)>>8&0x0F),
		byte(len(descriptors)),
	}, descriptors...)
}

// serviceDescriptorBytes assembles a service descriptor (0x48) around two
// already-encoded name fields — encoded, so that a test can put a character
// table selector or a run of 0xFF in one.
func serviceDescriptorBytes(provider, name []byte) []byte {
	payload := []byte{0x01, byte(len(provider))} // service_type: digital television
	payload = append(payload, provider...)
	payload = append(payload, byte(len(name)))
	payload = append(payload, name...)
	return append([]byte{descriptorTagService, byte(len(payload))}, payload...)
}

// TestACapturedSDTSectionNamesItsService is the one test in this file whose
// bytes this package did not write. They come off a transport stream ffmpeg's
// mpegts muxer produced (testdata/README.md says which capture and where in it),
// so a shared misreading of where service_id, running_status or the descriptor
// loop begin shows up here and nowhere else — every other fixture below agrees
// with the parser by construction, which is exactly what a section from another
// program is here to break.
func TestACapturedSDTSectionNamesItsService(t *testing.T) {
	section, err := os.ReadFile("testdata/sdt-actual-ffmpeg.section")
	if err != nil {
		t.Fatalf("reading the captured section: %v", err)
	}

	parsed, err := ParseSDT(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing a section a real muxer emitted: %v", err)
	}
	if !parsed.Actual {
		t.Error("table_id 0x42 describes the transport stream it arrived on")
	}
	if len(parsed.Services) != 1 {
		t.Fatalf("the SDT names %d services, want 1", len(parsed.Services))
	}
	if got := parsed.Services[0]; got.ID != 1 || got.Provider != "FFmpeg" || got.Name != "Service01" {
		t.Errorf("the SDT names service %d as %q from %q, want service 1 as \"Service01\" from \"FFmpeg\"",
			got.ID, got.Name, got.Provider)
	}
	if !parsed.At.Equal(parsedAt) {
		t.Errorf("the parse is stamped %v, want the instant it was handed", parsed.At)
	}
}

// TestATSDuckSDTNamesEveryServiceAcrossFourCharacterTables is the SDT half of
// tier two, and it is the one fixture in this repository that exercises
// dvbtext.go against bytes it did not write.
//
// The XML beside it (testdata/sdt-charsets-tsduck.xml) names five services and
// five names and no character table at all: TSDuck picked the shortest table
// that held each name and wrote the selector itself. So the four selectors below
// are another implementation's answer to "which table is this name in", and a
// selector this package reads one byte off, or an ISO 6937 high half it has
// confused with Latin-1, shows up here.
//
// "Kanal ♪ €" is the load-bearing one. It carries no selector, so it is the
// default table — and 0xD5 there is a musical note where ISO 8859-1 puts Õ, and
// 0xA4 is the Euro, which is the single edit EN 300 468 Annex A.1 makes to ISO
// 6937. A decoder that treated the default table as Latin-1 reads "Kanal Õ ¤"
// and never errors.
func TestATSDuckSDTNamesEveryServiceAcrossFourCharacterTables(t *testing.T) {
	section, err := os.ReadFile("testdata/sdt-charsets-tsduck.section")
	if err != nil {
		t.Fatalf("reading the generated section: %v", err)
	}

	parsed, err := ParseSDT(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing a section another implementation emitted: %v", err)
	}
	if !parsed.Actual || parsed.Version != 3 || !parsed.Current {
		t.Errorf("table 0x42 version %d current=%v, want the actual stream at version 3, current",
			parsed.Version, parsed.Current)
	}

	want := []Service{
		// No selector: the default table, ISO 6937 with the Euro at 0xA4.
		{ID: 1, Name: "Kanal ♪ €", Provider: "Eyevinn"},
		// 0x0B: ISO 8859-15.
		{ID: 2, Name: "Kanal Ä", Provider: "Eyevinn"},
		// 0x03: ISO 8859-7, which is the selector plus four.
		{ID: 3, Name: "Κανάλι", Provider: "Eyevinn"},
		// 0x15: UTF-8, because no ISO 8859 part holds Cyrillic and Ä at once.
		{ID: 4, Name: "Канал Ä", Provider: "Eyevinn"},
		// Plain ASCII, so no selector and no high half at all.
		{ID: 5, Name: "Kanal 5", Provider: "Eyevinn"},
	}
	if len(parsed.Services) != len(want) {
		t.Fatalf("the SDT names %d services, want %d", len(parsed.Services), len(want))
	}
	for i, got := range parsed.Services {
		if got != want[i] {
			t.Errorf("service %d of the loop is %d %q from %q, want %d %q from %q",
				i, got.ID, got.Name, got.Provider, want[i].ID, want[i].Name, want[i].Provider)
		}
	}
}

func TestAnSDTNamesEveryServiceInItsLoop(t *testing.T) {
	section := sdtSection(tableIDSDTActual,
		sdtService(1, 4, serviceDescriptorBytes([]byte("Eyevinn"), []byte("Kanal 1"))),
		sdtService(2, 1, serviceDescriptorBytes([]byte("Eyevinn"), []byte("Kanal 2"))),
	)

	parsed, err := ParseSDT(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing a two-service SDT: %v", err)
	}
	if len(parsed.Services) != 2 {
		t.Fatalf("the SDT names %d services, want 2", len(parsed.Services))
	}
	if parsed.Services[0].Name != "Kanal 1" || parsed.Services[1].Name != "Kanal 2" {
		t.Errorf("the services are named %q and %q", parsed.Services[0].Name, parsed.Services[1].Name)
	}
}

// TestAServiceNameCarriesItsCharacterTableThroughTheParse is the join between
// the two halves of this task: a name field is bytes until the section parser
// hands it to the text decoder, and a parser that handed over the selector byte
// as if it were text would produce a name with an invisible control character on
// the front that no comparison against a configured name would ever match.
func TestAServiceNameCarriesItsCharacterTableThroughTheParse(t *testing.T) {
	// 0x0B selects ISO 8859-15, whose 0xA4 is the Euro sign.
	section := sdtSection(tableIDSDTActual,
		sdtService(7, 4, serviceDescriptorBytes(
			[]byte{0x0B, 'S', 'V', 'T'},
			[]byte{0x0B, 'K', 'a', 'n', 'a', 'l', ' ', 0xA4},
		)),
	)

	parsed, err := ParseSDT(section, parsedAt)
	if err != nil {
		t.Fatalf("parsing an SDT with a character table selector: %v", err)
	}
	if got := parsed.Services[0].Name; got != "Kanal €" {
		t.Errorf("the service name decoded to %q, want %q", got, "Kanal €")
	}
	if got := parsed.Services[0].Provider; got != "SVT" {
		t.Errorf("the provider name decoded to %q, want %q", got, "SVT")
	}
}

// TestAServiceWithNoNameIsNotAServiceWithABadName distinguishes the two ways a
// name can be absent. A service announced with no service descriptor at all is
// legal, and a consumer showing "" for it is right; a service whose name is
// bytes no character table maps must not look the same.
func TestAServiceWithNoNameIsNotAServiceWithABadName(t *testing.T) {
	silent := sdtSection(tableIDSDTActual, sdtService(1, 4, nil))
	parsed, err := ParseSDT(silent, parsedAt)
	if err != nil {
		t.Fatalf("parsing a service with no descriptors: %v", err)
	}
	if parsed.Services[0].Name != "" || parsed.Services[0].Provider != "" {
		t.Errorf("a service with no service descriptor is named %q from %q",
			parsed.Services[0].Name, parsed.Services[0].Provider)
	}

	// A name of 0xFF bytes: what a half-written or stuffed descriptor holds.
	// It is four characters of unreadable, not an empty name.
	unreadable := sdtSection(tableIDSDTActual,
		sdtService(1, 4, serviceDescriptorBytes(nil, []byte{0x13, 0xFF, 0xFF, 0xFF, 0xFF})),
	)
	parsed, err = ParseSDT(unreadable, parsedAt)
	if err != nil {
		t.Fatalf("parsing a service whose name is 0xFF bytes: %v", err)
	}
	if got := len([]rune(parsed.Services[0].Name)); got != 4 {
		t.Errorf("a four-byte unreadable name decoded to %d characters, want 4", got)
	}
}

// TestAZeroServiceSDTIsEmptyRatherThanAnError is one of the hostile cases, and
// it is hostile in a quiet way: an SDT with no services at all is well-formed
// DVB, and a parser that treated it as malformed would refuse a legal section —
// leaving the previous section's service names in place as the current truth,
// which is the staleness this task exists to make impossible.
func TestAZeroServiceSDTIsEmptyRatherThanAnError(t *testing.T) {
	parsed, err := ParseSDT(sdtSection(tableIDSDTActual), parsedAt)
	if err != nil {
		t.Fatalf("parsing an SDT with no services: %v", err)
	}
	if len(parsed.Services) != 0 {
		t.Errorf("an empty service loop produced %d services", len(parsed.Services))
	}
}

func TestAnSDTForAnotherTransportStreamSaysSo(t *testing.T) {
	parsed, err := ParseSDT(sdtSection(tableIDSDTOther, sdtService(1, 4, nil)), parsedAt)
	if err != nil {
		t.Fatalf("parsing an SDT other: %v", err)
	}
	if parsed.Actual {
		t.Error("table_id 0x46 describes another transport stream, not this one")
	}
}

// TestATableThatIsNotAnSDTIsRefused is the table_id check the acceptance
// criterion asks for, in the direction that matters here: PID 0x11 carries the
// Bouquet Association Table (0x4A) and other DVB-SI tables alongside the SDT, so
// "it arrived on 0x11" is not evidence that it is an SDT. Inventing a service
// name out of a BAT is worse than inventing an elementary stream out of an SDT,
// because a service name is what an operator is asked to trust.
func TestATableThatIsNotAnSDTIsRefused(t *testing.T) {
	for name, section := range map[string][]byte{
		"a PMT":                    validPMT,
		"a PAT":                    validPAT,
		"a bouquet association":    sdtSection(0x4A, sdtService(1, 4, nil)),
		"an EIT present/following": sdtSection(0x4E, sdtService(1, 4, nil)),
	} {
		if _, err := ParseSDT(section, parsedAt); err == nil {
			t.Errorf("%s parsed as an SDT", name)
		}
	}
}

func TestACorruptSDTIsRefusedRatherThanBelieved(t *testing.T) {
	section := sdtSection(tableIDSDTActual,
		sdtService(1, 4, serviceDescriptorBytes([]byte("Eyevinn"), []byte("Kanal 1"))))

	// One bit, in the middle of the service name. The section is still exactly
	// as long as it claims and its loop lengths still add up; only the CRC
	// knows. A parser that skipped it would publish "Kanal 5" and, because the
	// version field has not moved, keep publishing it after the stream recovers.
	corrupt := append([]byte(nil), section...)
	corrupt[len(corrupt)-6] ^= 0x04

	if _, err := ParseSDT(corrupt, parsedAt); !errors.Is(err, ErrBadCRC) {
		t.Fatalf("a section with a flipped bit in its service name failed with %v, want ErrBadCRC", err)
	}
}

// TestASectionLongerThanTheBytesThatArrivedIsShort is the hostile case where the
// section_length outruns the transport payload — the ordinary shape of a
// mid-stream join, and the one failure a caller should answer by waiting rather
// than by tearing anything down.
func TestASectionLongerThanTheBytesThatArrivedIsShort(t *testing.T) {
	section := sdtSection(tableIDSDTActual,
		sdtService(1, 4, serviceDescriptorBytes([]byte("Eyevinn"), []byte("Kanal 1"))))

	if _, err := ParseSDT(section[:len(section)-3], parsedAt); !errors.Is(err, ErrShortSection) {
		t.Fatalf("a truncated SDT failed with %v, want ErrShortSection", err)
	}
}

// TestALyingLengthInsideAnSDTIsRefused walks the three inner lengths the
// section's own length and CRC cannot vouch for. Each one is free to overrun
// into the CRC or the next entry inside a section that is otherwise exactly as
// long as it says, and each is refused rather than clamped: a clamped name is
// still a name, and it would be displayed (ING-12).
func TestALyingLengthInsideAnSDTIsRefused(t *testing.T) {
	for name, section := range map[string][]byte{
		"the service loop length overruns the section": sdtSection(tableIDSDTActual,
			// running_status 4 and a loop of 64 bytes, none of which are there.
			[]byte{0x00, 0x01, 0xFC, 0x80, 0x40}),

		"a descriptor length overruns its loop": sdtSection(tableIDSDTActual,
			sdtService(1, 4, []byte{descriptorTagService, 0x20, 0x01})), // 32 bytes claimed, 1 present

		"the provider name overruns the descriptor": sdtSection(tableIDSDTActual,
			sdtService(1, 4, []byte{descriptorTagService, 0x04, 0x01, 0x40, 'a', 'b'})),

		"the service name overruns the descriptor": sdtSection(tableIDSDTActual,
			sdtService(1, 4, []byte{descriptorTagService, 0x05, 0x01, 0x01, 'a', 0x40, 'b'})),

		"the descriptor ends where the service name length should be": sdtSection(tableIDSDTActual,
			sdtService(1, 4, []byte{descriptorTagService, 0x03, 0x01, 0x01, 'a'})),

		"the service loop ends inside an entry header": sdtSection(tableIDSDTActual,
			[]byte{0x00, 0x01, 0xFC}),

		// One byte of descriptor loop: a tag with no length behind it. The
		// bound that refuses it is the only thing between a one-byte remainder
		// and an index off the end of the section.
		"the descriptor loop ends inside a descriptor header": sdtSection(tableIDSDTActual,
			sdtService(1, 4, []byte{descriptorTagService})),
	} {
		if _, err := ParseSDT(section, parsedAt); err == nil {
			t.Errorf("%s: the section parsed", name)
		}
	}
}

func FuzzParseSDT(f *testing.F) {
	captured, err := os.ReadFile("testdata/sdt-actual-ffmpeg.section")
	if err != nil {
		f.Fatalf("reading the captured section: %v", err)
	}
	f.Add(captured)
	f.Add(sdtSection(tableIDSDTActual,
		sdtService(1, 4, serviceDescriptorBytes([]byte("Eyevinn"), []byte("Kanal 1")))))
	f.Add(sdtSection(tableIDSDTOther))
	generated, err := os.ReadFile("testdata/sdt-charsets-tsduck.section")
	if err != nil {
		f.Fatalf("reading the generated section: %v", err)
	}
	f.Add(generated)
	f.Add(validPMT)
	f.Add([]byte{0x42, 0xF0, 0x01, 0x00})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, section []byte) {
		parsed, err := ParseSDT(section, parsedAt)
		if err != nil {
			return
		}

		// A section that parsed may not have amplified. Every service costs at
		// least its five-byte header, so a section can never announce more
		// services than it has room for — and a name can never be longer in
		// characters than the section is in bytes.
		if len(parsed.Services)*serviceEntryLen > len(section) {
			t.Fatalf("%d services came out of a %d-byte section", len(parsed.Services), len(section))
		}
		for _, service := range parsed.Services {
			if len([]rune(service.Name))+len([]rune(service.Provider)) > len(section) {
				t.Fatalf("service %d's names are longer than the %d-byte section that carried them",
					service.ID, len(section))
			}
		}
	})
}
