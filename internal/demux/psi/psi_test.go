package psi

import (
	"errors"
	"testing"
)

// The seeds are the sections the crafted transport streams in internal/demux use,
// restated here because a fuzz target's corpus has to live beside the target. They
// are well-formed on purpose: a fuzzer's job is to find the malformed ones, and
// giving it a valid section to mutate is what lets it reach the interesting
// branches instead of failing the length check every time.
var (
	validPAT = withCRC([]byte{
		0x00,       // table_id
		0xB0, 0x0D, // section_syntax_indicator, section_length 13
		0x00, 0x01, // transport_stream_id
		0xC1,       // version 0, current
		0x00, 0x00, // section_number, last_section_number
		0x00, 0x01, // program_number 1
		0xF0, 0x00, // PMT PID 0x1000
		0x00, 0x00, 0x00, 0x00, // CRC_32, stamped by withCRC
	})

	validPMT = withCRC([]byte{
		0x02,       // table_id
		0xB0, 0x17, // section_length 23
		0x00, 0x01, // program_number
		0xC1,       // version 0, current
		0x00, 0x00, // section_number, last_section_number
		0xE1, 0x00, // PCR PID 0x100
		0xF0, 0x00, // program_info_length 0
		0x1B, 0xE1, 0x00, 0xF0, 0x00, // AVC on 0x100
		0x0F, 0xE1, 0x01, 0xF0, 0x00, // AAC on 0x101
		0x00, 0x00, 0x00, 0x00, // CRC_32, stamped by withCRC
	})
)

// withCRC stamps a section's real CRC-32 into the four zero bytes the literals
// above end with, so a fixture stays readable as the bytes it is about while
// still being a section this package will accept.
func withCRC(section []byte) []byte {
	crc := CRC32(section[:len(section)-4])
	return append(section[:len(section)-4:len(section)-4],
		byte(crc>>24), byte(crc>>16), byte(crc>>8), byte(crc))
}

func TestAValidPATNamesItsProgram(t *testing.T) {
	parsed, err := ParsePAT(validPAT)
	if err != nil {
		t.Fatalf("parsing a valid PAT: %v", err)
	}
	if len(parsed.Programs) != 1 {
		t.Fatalf("the PAT names %d programs, want 1", len(parsed.Programs))
	}
	if got := parsed.Programs[0]; got.Number != 1 || got.PMTPID != 0x1000 {
		t.Errorf("the PAT names program %d on PID 0x%x, want program 1 on 0x1000", got.Number, got.PMTPID)
	}
}

func TestAValidPMTNamesItsStreamsAndItsClockPID(t *testing.T) {
	parsed, err := ParsePMT(validPMT, 8)
	if err != nil {
		t.Fatalf("parsing a valid PMT: %v", err)
	}
	if parsed.PCRPID != 0x100 {
		t.Errorf("the PCR PID is 0x%x, want 0x100", parsed.PCRPID)
	}
	if !parsed.Current {
		t.Error("the section says it is not current, but its current_next_indicator is set")
	}
	if len(parsed.Streams) != 2 {
		t.Fatalf("the PMT announces %d streams, want 2", len(parsed.Streams))
	}
	if parsed.Streams[0].StreamType != 0x1B || parsed.Streams[1].StreamType != 0x0F {
		t.Errorf("the stream types are 0x%02x and 0x%02x, want 0x1b and 0x0f",
			parsed.Streams[0].StreamType, parsed.Streams[1].StreamType)
	}
}

// TestASectionShorterThanItsOwnFixedFieldsIsRefused is the specific input that
// makes the underlying parser walk off the end of the buffer: its descriptor-loop
// bound is computed in unsigned arithmetic, so a section_length below the fixed
// fields' own size underflows to a very large number. The bound check in front of
// it is the whole reason this package wraps rather than re-exports.
func TestASectionShorterThanItsOwnFixedFieldsIsRefused(t *testing.T) {
	for _, section := range [][]byte{
		{0x02, 0xB0, 0x01, 0x00},
		{0x02, 0xB0, 0x00},
		{0x02},
		{},
	} {
		if _, err := ParsePMT(section, 8); err == nil {
			t.Errorf("a %d-byte section parsed as a PMT", len(section))
		}
	}
}

func TestASectionTruncatedMidWayIsShortRatherThanMalformed(t *testing.T) {
	_, err := ParsePMT(validPMT[:len(validPMT)-2], 8)
	if !errors.Is(err, ErrShortSection) {
		t.Fatalf("a truncated section failed with %v, want ErrShortSection so a caller can wait for the next one", err)
	}
}

func TestAPMTAnnouncingMoreStreamsThanAllowedIsRefused(t *testing.T) {
	if _, err := ParsePMT(validPMT, 1); err == nil {
		t.Fatal("a PMT announcing two streams passed a one-stream bound")
	}
}

func TestATableIDFromAnotherTableIsRefused(t *testing.T) {
	if _, err := ParsePAT(validPMT); err == nil {
		t.Fatal("a PMT section parsed as a PAT; a stream may put any table on any PID")
	}
}

func TestTheAccumulatorReassemblesASectionSplitAcrossPayloads(t *testing.T) {
	accumulator := NewAccumulator(1021)

	sections, err := accumulator.Add(append([]byte{0x00}, validPMT[:10]...), true)
	if err != nil {
		t.Fatalf("the first half: %v", err)
	}
	if len(sections) != 0 {
		t.Fatalf("half a section completed %d sections", len(sections))
	}

	sections, err = accumulator.Add(validPMT[10:], false)
	if err != nil {
		t.Fatalf("the second half: %v", err)
	}
	if len(sections) != 1 {
		t.Fatalf("the second half completed %d sections, want 1", len(sections))
	}
	if _, err := ParsePMT(sections[0], 8); err != nil {
		t.Fatalf("the reassembled section does not parse: %v", err)
	}
}

// TestTheAccumulatorDropsBytesBeforeTheFirstPayloadUnitStart is the mid-stream
// join: the first bytes a receiver sees on a PSI PID are the tail of a section
// whose head it never saw, and keeping them would parse a fragment as a table.
func TestTheAccumulatorDropsBytesBeforeTheFirstPayloadUnitStart(t *testing.T) {
	accumulator := NewAccumulator(1021)

	sections, err := accumulator.Add(validPMT[8:], false)
	if err != nil {
		t.Fatalf("a tail without a start: %v", err)
	}
	if len(sections) != 0 {
		t.Fatalf("a tail with no head completed %d sections", len(sections))
	}

	sections, err = accumulator.Add(append([]byte{0x00}, validPAT...), true)
	if err != nil {
		t.Fatalf("the next start: %v", err)
	}
	if len(sections) != 1 {
		t.Fatalf("the section after the join completed %d sections, want 1", len(sections))
	}
}

func TestTheAccumulatorRefusesASectionOverItsBound(t *testing.T) {
	accumulator := NewAccumulator(32)

	// section_length 0x0FF, well past a 32-byte bound.
	_, err := accumulator.Add([]byte{0x00, 0x02, 0xB0, 0xFF, 0x00, 0x01}, true)
	if err == nil {
		t.Fatal("a section declaring 255 bytes passed a 32-byte bound")
	}
}

func FuzzParsePAT(f *testing.F) {
	f.Add(validPAT)
	f.Add(validPMT)
	f.Add([]byte{0x00, 0xB0, 0x00})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, section []byte) {
		parsed, err := ParsePAT(section)
		if err != nil {
			return
		}
		// A section that parsed must have said something usable about every
		// program it named: a zero PID would route a PMT reader to the PAT.
		for _, program := range parsed.Programs {
			if program.Number == 0 {
				t.Fatalf("program number 0 is reserved for the network information table")
			}
			if program.PMTPID < 0 || program.PMTPID > 0x1FFF {
				t.Fatalf("PMT PID %d is outside the 13-bit PID space", program.PMTPID)
			}
		}
	})
}

func FuzzParsePMT(f *testing.F) {
	f.Add(validPMT)
	f.Add(validPAT)
	f.Add([]byte{0x02, 0xB0, 0x01, 0x00})
	f.Add([]byte{0x02})

	f.Fuzz(func(t *testing.T, section []byte) {
		parsed, err := ParsePMT(section, 8)
		if err != nil {
			return
		}
		if len(parsed.Streams) > 8 {
			t.Fatalf("%d streams passed an eight-stream bound", len(parsed.Streams))
		}
		for _, stream := range parsed.Streams {
			if stream.PID < 0 || stream.PID > 0x1FFF {
				t.Fatalf("elementary PID %d is outside the 13-bit PID space", stream.PID)
			}
		}
		if parsed.PCRPID < 0 || parsed.PCRPID > 0x1FFF {
			t.Fatalf("PCR PID %d is outside the 13-bit PID space", parsed.PCRPID)
		}
	})
}

// FuzzSectionAccumulator drives the reassembly rather than the parse. The bound
// is small so that memory amplification is a failure rather than a slow test:
// whatever the input says, the accumulator may never hold more than the bound plus
// one section header.
func FuzzSectionAccumulator(f *testing.F) {
	f.Add(append([]byte{0x00}, validPAT...), true)
	f.Add(validPMT, false)
	f.Add([]byte{0xFF}, true)
	f.Add([]byte{}, true)

	f.Fuzz(func(t *testing.T, payload []byte, start bool) {
		const bound = 64
		accumulator := NewAccumulator(bound)

		// Fed repeatedly, because the interesting states are the ones a single
		// payload cannot reach: a section in progress meeting a new pointer field.
		for range 8 {
			sections, err := accumulator.Add(payload, start)
			if err != nil {
				continue
			}
			for _, section := range sections {
				if len(section) > bound+3 {
					t.Fatalf("a %d-byte section came out of a %d-byte bound", len(section), bound)
				}
			}
		}
	})
}
