package psi

import (
	"errors"
	"fmt"
	"slices"

	gotspsi "github.com/Comcast/gots/v3/psi"
)

// The PID a PAT always rides on, by definition.
const PATPID = 0

// sectionHeaderLen is table_id plus the two bytes carrying section_length, which
// is the prefix section_length does not count.
const sectionHeaderLen = 3

// minSectionLen is the smallest section_length a syntactically complete PAT or
// PMT can declare: the five bytes between section_length and the first entry
// (transport-stream or program id, version, section number, last section number)
// plus a four-byte CRC. Anything shorter is malformed rather than empty, and it
// is the input that underflows the descriptor-loop bound in the parser below.
const minSectionLen = 9

// Table identifiers. They are checked rather than assumed: a stream is free to
// put an SDT on a PID a PMT was announced on, and reading an SDT as a PMT is how
// a demuxer invents elementary streams that do not exist.
const (
	tableIDPAT = 0x00
	tableIDPMT = 0x02
)

// ErrShortSection reports a section that ended before its own length field said
// it would. It is a distinct error because it is the ordinary case at a
// mid-stream join — the first section a receiver sees is usually a fragment —
// and a caller wants to wait for the next one rather than fail the input.
var ErrShortSection = errors.New("psi: the section is shorter than its length field claims")

// ErrBadCRC reports a section whose CRC-32 does not match its own bytes.
//
// Checking it is what keeps a corrupt section from becoming a new truth. The
// version field is the only freshness signal a demuxer has, so a flipped bit in a
// section that is adopted anyway installs a PID map nothing later displaces: the
// clean sections that follow carry a version already in force and are skipped as
// duplicates. The result is a channel that stays deaf after its input recovers,
// with a connected socket and no error to show for it — which is worth four bytes
// of arithmetic per section to prevent (ING-12).
var ErrBadCRC = errors.New("psi: the section's CRC-32 does not match its bytes")

// CRC32 is the checksum every PSI section carries in its last four bytes: the
// MPEG-2 systems CRC — polynomial 0x04C11DB7, initialised to all ones, most
// significant bit first, with neither reflection nor a final inversion.
//
// It is written out here rather than taken from hash/crc32 because the standard
// library's IEEE variant is reflected and inverted, so it agrees with this one on
// no input at all. Run over a whole section including its trailing CRC, an intact
// section yields zero — which is the form validate uses, and the form that needs
// no slicing to get the boundary right.
//
// Exported because building a section is the other half of parsing one, and the
// crafted-stream fixtures in internal/demux have to produce what this accepts.
func CRC32(section []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range section {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// Accumulator reassembles PSI sections from the payloads of consecutive transport
// packets on one PID.
//
// A section is small — a PAT for one program fits in a single packet — but it is
// not guaranteed to be, and the case that matters is not the large section: it is
// the mid-stream join. A receiver on a multicast group starts reading in the
// middle of whatever was being sent, so the first bytes on the PMT PID are the
// tail of a section whose head it never saw. Discarding until a payload-unit
// start indicator arrives is what makes the join deterministic, which is why
// nothing is accumulated before the first one.
type Accumulator struct {
	max int

	buf     []byte
	want    int
	started bool
}

// NewAccumulator returns an accumulator bounded by maxSectionLen — the largest
// section_length it will believe.
func NewAccumulator(maxSectionLen int) *Accumulator {
	return &Accumulator{max: maxSectionLen}
}

// Add feeds one packet's payload and returns every section that completed.
//
// It returns a slice rather than one section because one payload genuinely can
// complete two: the pointer field says how many bytes of the previous section
// come first, so a packet can carry the tail of one and the head — occasionally
// the whole — of the next. Returning only the first would silently lose a PMT
// update.
//
// A malformed pointer field, or a section claiming more than the accumulator's
// bound, resets the accumulator and reports an error. Resetting matters: leaving
// a poisoned partial section in place would make every subsequent well-formed
// section fail behind it.
func (a *Accumulator) Add(payload []byte, pusi bool) ([][]byte, error) {
	if !pusi {
		if !a.started {
			// Nothing has begun, so these bytes belong to a section whose head
			// this receiver never saw. Dropping them is the join, not a loss.
			return nil, nil
		}
		return a.consume(payload)
	}

	if len(payload) == 0 {
		a.Reset()
		return nil, errors.New("psi: a payload-unit start carries no pointer field")
	}
	pointer, rest := int(payload[0]), payload[1:]
	if pointer > len(rest) {
		a.Reset()
		return nil, fmt.Errorf("psi: the pointer field says %d bytes precede the section but only %d arrived",
			pointer, len(rest))
	}

	var sections [][]byte
	if a.started {
		// The bytes before the pointer finish the section already in progress.
		// If they do not finish it, it was truncated and is dropped: the next
		// section starts at the pointer either way.
		finished, err := a.consume(rest[:pointer])
		if err != nil {
			a.Reset()
			return nil, err
		}
		sections = append(sections, finished...)
	}

	a.Reset()
	a.started = true
	completed, err := a.consume(rest[pointer:])
	if err != nil {
		a.Reset()
		return sections, err
	}
	return append(sections, completed...), nil
}

// Reset drops whatever is in progress. A continuity-counter break is a reason to
// call it: the bytes on either side of a lost packet are not one section.
func (a *Accumulator) Reset() {
	a.buf, a.want, a.started = a.buf[:0], 0, false
}

// consume appends bytes and peels off every section they completed.
func (a *Accumulator) consume(payload []byte) ([][]byte, error) {
	var sections [][]byte

	for len(payload) > 0 {
		if len(a.buf) == 0 && payload[0] == 0xFF {
			// Stuffing. Everything after the first stuffing byte in a section
			// area is stuffing by definition, so there is nothing left to read.
			a.started = false
			return sections, nil
		}

		room := a.max + sectionHeaderLen - len(a.buf)
		if room <= 0 {
			a.Reset()
			return sections, fmt.Errorf("psi: a section exceeded the %d-byte bound", a.max)
		}
		take := min(len(payload), room)
		a.buf = append(a.buf, payload[:take]...)
		payload = payload[take:]

		if a.want == 0 {
			if len(a.buf) < sectionHeaderLen {
				return sections, nil
			}
			// section_length is twelve bits, not ten. Ten is enough for a
			// PAT or a PMT — nothing but a private section may exceed 1021
			// bytes — but EN 300 468 lets an EIT section reach 4093, and
			// masking off the top two would read such a section as a much
			// shorter one and then reject the mismatch. The bound below is
			// what keeps a large claim from being believed; the mask is only
			// meant to drop the reserved bits above the field.
			declared := int(a.buf[1]&0x0F)<<8 | int(a.buf[2])
			if declared < minSectionLen {
				a.Reset()
				return sections, fmt.Errorf("psi: a section declares %d bytes, fewer than the %d its own fields need",
					declared, minSectionLen)
			}
			if declared > a.max {
				a.Reset()
				return sections, fmt.Errorf("psi: a section declares %d bytes, more than the %d-byte bound",
					declared, a.max)
			}
			a.want = sectionHeaderLen + declared
		}

		if len(a.buf) < a.want {
			return sections, nil
		}

		section := make([]byte, a.want)
		copy(section, a.buf[:a.want])
		sections = append(sections, section)

		// Whatever followed the section belongs to the next one. A table can carry
		// several sections and the next one is allowed to continue into a packet
		// with no payload-unit start, so the accumulator stays open: only stuffing
		// or a fresh pointer field closes it.
		rest := a.buf[a.want:]
		a.buf, a.want = a.buf[:0], 0
		payload = append(append([]byte(nil), rest...), payload...)
	}
	return sections, nil
}

// Program is one entry of a PAT: a program number and the PID its PMT rides on.
type Program struct {
	Number int
	PMTPID int
}

// PAT is a parsed Program Association Table section.
type PAT struct {
	Programs []Program
}

// ParsePAT reads a complete PAT section — table_id first, no pointer field.
//
// The section is validated here and parsed by gots. That split is deliberate:
// gots reads the entries with clamped arithmetic and is safe once the buffer
// really is the length it says, and the whole class of bug this function exists
// to prevent is handing it a buffer that is not.
func ParsePAT(section []byte) (PAT, error) {
	if err := validate(section, tableIDPAT); err != nil {
		return PAT{}, err
	}

	parsed, err := gotspsi.NewPAT(withPointerField(section))
	if err != nil {
		return PAT{}, fmt.Errorf("psi: reading the PAT: %w", err)
	}

	programs := make([]Program, 0, parsed.NumPrograms())
	for number, pid := range parsed.ProgramMap() {
		programs = append(programs, Program{Number: number, PMTPID: pid})
	}
	// A map walk is not an order. The programs are sorted by number so that two
	// nodes reading one stream pick the same program when a PAT announces
	// several, which is HA-4's byte-identical output resting on a sort.
	slices.SortFunc(programs, func(a, b Program) int { return a.Number - b.Number })
	return PAT{Programs: programs}, nil
}

// Descriptor is one entry of a descriptor loop: its tag, and its payload.
//
// The tag is what DEMUX-2 refines a stream type by — AC-3 on 0x6a, E-AC-3 on
// 0x7a, teletext on 0x56, DVB subtitles on 0x59 — and for every codec this
// build packages the tag alone is the whole signal. The payload used to be
// deliberately absent, with a note that the first requirement needing one —
// AC-4 arrives behind a registration descriptor's format identifier — should
// add it. That requirement arrived: AV1 is announced as private PES behind a
// registration descriptor carrying "AV01" and AC-4 behind either "AC-4" or a
// DVB extension descriptor whose first payload byte is the tag extension, so
// naming both (DEMUX-2's detect-and-alarm posture) needs the bytes, not just
// the tag. The underlying parser exposes no raw accessor, which is why
// esInfoDescriptors below walks the loop itself.
type Descriptor struct {
	Tag     uint8
	Payload []byte
}

// Stream is one elementary stream a PMT announces.
type Stream struct {
	PID         int
	StreamType  uint8
	Descriptors []Descriptor
}

// PMT is a parsed Program Map Table section.
type PMT struct {
	// ProgramNumber is the program this section maps, which is what makes a
	// section on the announced PID verifiable against the PAT that announced it.
	ProgramNumber int

	// Version is the section's version_number. A change to it is the DEMUX-10
	// anomaly this package detects and does not classify.
	Version uint8

	// Current reports current_next_indicator: a section describing what is in
	// force rather than what will be.
	Current bool

	// PCRPID is the PID the program clock reference rides on.
	PCRPID int

	Streams []Stream
}

// ParsePMT reads a complete PMT section — table_id first, no pointer field.
//
// maxStreams bounds the elementary streams one section may introduce. It is a
// parameter rather than a constant because a PID flood is cheap to send and the
// bound belongs to the channel's configuration, not to this file.
//
// The section is walked here rather than by gots, because the walk has to
// happen anyway: the registration and extension descriptors that name AV1 and
// AC-4 are descriptor payload, which gots keeps to itself. Every inner length
// is checked against the bytes that actually arrived — validate has already
// pinned the section to its declared length and CRC, so an overrun here is a
// lying inner field, and refusing it beats reading a descriptor out of the CRC
// or the next entry (ING-12).
func ParsePMT(section []byte, maxStreams int) (PMT, error) {
	if err := validate(section, tableIDPMT); err != nil {
		return PMT{}, err
	}
	out := PMT{
		// program_number sits immediately after section_length, version and the
		// current/next bit three bytes further on, and the PCR PID after the
		// section and last-section numbers.
		ProgramNumber: int(section[3])<<8 | int(section[4]),
		Version:       section[5] >> 1 & 0x1F,
		Current:       section[5]&0x01 == 1,
		PCRPID:        int(section[8]&0x1F)<<8 | int(section[9]),
	}

	end := len(section) - 4 // the CRC is not loop bytes
	if pmtFixedLen > end {
		return PMT{}, fmt.Errorf("psi: a %d-byte PMT has no room for its fixed part", len(section))
	}
	programInfoLen := int(section[10]&0x0F)<<8 | int(section[11])
	at := pmtFixedLen + programInfoLen
	if at > end {
		return PMT{}, fmt.Errorf("psi: the PMT's program_info_length %d overruns the section", programInfoLen)
	}

	for at < end {
		if at+5 > end {
			return PMT{}, fmt.Errorf("psi: the PMT's ES loop ends %d bytes into an entry header", end-at)
		}
		streamType := section[at]
		pid := int(section[at+1]&0x1F)<<8 | int(section[at+2])
		infoLen := int(section[at+3]&0x0F)<<8 | int(section[at+4])
		at += 5
		if at+infoLen > end {
			return PMT{}, fmt.Errorf("psi: PID %d declares %d bytes of ES info with %d left in the section",
				pid, infoLen, end-at)
		}

		descriptors, err := parseDescriptors(section[at:at+infoLen], fmt.Sprintf("PID %d", pid))
		if err != nil {
			return PMT{}, err
		}
		if len(out.Streams) == maxStreams {
			return PMT{}, fmt.Errorf("psi: the PMT announces more elementary streams than the %d allowed",
				maxStreams)
		}
		out.Streams = append(out.Streams, Stream{PID: pid, StreamType: streamType, Descriptors: descriptors})
		at += infoLen
	}
	return out, nil
}

// pmtFixedLen is the PMT's fixed part: the section header, program_number,
// version/current, section and last-section numbers, the PCR PID, and
// program_info_length. The program-info descriptors and the ES loop follow it.
const pmtFixedLen = 12

// validate is the bounds check the underlying parser does not do.
//
// It insists that the buffer is exactly the section its length field describes.
// Accepting a longer buffer would mean the caller had concatenated two sections
// and this function silently read one; accepting a shorter one is the underflow
// that walks off the end.
//
// wantTables is variadic because a table is not always one table_id. SDT is 0x42
// when it describes this transport stream and 0x46 when it describes another,
// and EIT present/following is 0x4E and 0x4F the same way; both are the same
// syntax and the same parser, and which one arrived is a field of the result
// rather than a reason to have two functions.
func validate(section []byte, wantTables ...uint8) error {
	if len(section) < sectionHeaderLen+minSectionLen {
		return fmt.Errorf("%w: %d bytes is too short to be a section at all", ErrShortSection, len(section))
	}
	if !slices.Contains(wantTables, section[0]) {
		return fmt.Errorf("psi: table_id 0x%02x is not one of the 0x%02x this PID announced",
			section[0], wantTables)
	}
	declared := int(section[1]&0x0F)<<8 | int(section[2])
	if declared < minSectionLen {
		return fmt.Errorf("psi: the section declares %d bytes, fewer than the %d its own fields need",
			declared, minSectionLen)
	}
	if got, want := len(section), sectionHeaderLen+declared; got != want {
		return fmt.Errorf("%w: %d bytes arrived for a section that declares %d", ErrShortSection, got, want)
	}
	// Every long-form section carries these two at the same offset, and a
	// section that numbers itself past the last one its own table declares is
	// self-contradictory: there is no table it can be a part of. Refusing it
	// keeps a caller from adopting one section of a table it can never finish
	// assembling — which for an EIT present/following means the following
	// event installed in the present slot.
	if section[6] > section[7] {
		return fmt.Errorf("psi: section %d of a table whose last section is %d", section[6], section[7])
	}
	// Last, because it is the only check that needs the whole section to be
	// present, and because the three above name a more specific fault when they
	// fire — a truncated section is not usefully described as a checksum failure.
	if CRC32(section) != 0 {
		return fmt.Errorf("%w: table_id 0x%02x, %d bytes", ErrBadCRC, section[0], len(section))
	}
	return nil
}

// SpliceTableID is the table_id of an SCTE-35 splice_info_section.
const SpliceTableID = 0xFC

// CheckSplice reports whether section is a whole splice_info_section. It has the
// short form of a section, with none of the version and numbering fields validate
// reads, so it has its own check. What it says is internal/ads's to read.
func CheckSplice(section []byte) error {
	if len(section) < sectionHeaderLen+minSectionLen {
		return fmt.Errorf("%w: %d bytes is too short to be a section at all", ErrShortSection, len(section))
	}
	if section[0] != SpliceTableID {
		return fmt.Errorf("psi: table_id 0x%02x is not a splice_info_section's", section[0])
	}
	if CRC32(section) != 0 {
		return fmt.Errorf("%w: table_id 0x%02x, %d bytes", ErrBadCRC, section[0], len(section))
	}
	return nil
}

// parseDescriptors walks one descriptor loop, bounded by the bytes that actually
// arrived rather than by what the loop says about itself.
//
// It is shared by every table in this package because the failure it prevents is
// the same in all of them: a descriptor length is an inner claim the section's
// own length and CRC cannot vouch for, so it is free to overrun into the CRC or
// into the next entry inside a section that is otherwise exactly as long as it
// says (ING-12). owner names the entry the loop hangs off, so the error says
// which stream, service or event lied.
func parseDescriptors(loop []byte, owner string) ([]Descriptor, error) {
	var descriptors []Descriptor

	for len(loop) > 0 {
		if len(loop) < 2 {
			return nil, fmt.Errorf("psi: %s's descriptor loop ends inside a descriptor header", owner)
		}
		tag, length := loop[0], int(loop[1])
		if 2+length > len(loop) {
			return nil, fmt.Errorf("psi: %s carries a descriptor 0x%02x of %d bytes with %d left",
				owner, tag, length, len(loop)-2)
		}
		payload := make([]byte, length)
		copy(payload, loop[2:2+length])
		descriptors = append(descriptors, Descriptor{Tag: tag, Payload: payload})
		loop = loop[2+length:]
	}
	return descriptors, nil
}

// withPointerField prefixes the zero pointer field the gots parsers expect. They
// take "concatenated packet payload contents", which begins with it; a section on
// its own does not.
func withPointerField(section []byte) []byte {
	out := make([]byte, 0, len(section)+1)
	return append(append(out, 0x00), section...)
}
