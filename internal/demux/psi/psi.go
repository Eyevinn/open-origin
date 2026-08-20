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
// section_length it will believe. Zero or less means the format's own ceiling.
func NewAccumulator(maxSectionLen int) *Accumulator {
	if maxSectionLen <= 0 {
		maxSectionLen = defaultMaxSectionLen
	}
	return &Accumulator{max: maxSectionLen}
}

// defaultMaxSectionLen is the format's ceiling, restated here because this
// package cannot import internal/demux — internal/demux imports it.
const defaultMaxSectionLen = 1021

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
			declared := int(a.buf[1]&0x03)<<8 | int(a.buf[2])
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

// Descriptor is one entry of a descriptor loop, reduced to its tag.
//
// The tag is what DEMUX-2 refines a stream type by — AC-3 on 0x6a, E-AC-3 on
// 0x7a, teletext on 0x56, DVB subtitles on 0x59 — and for every codec M1 packages
// the tag alone is the whole signal. The payload bytes are deliberately not
// carried: the underlying parser exposes no raw accessor for them, and inventing
// a second descriptor-loop walk to recover bytes nothing reads would be a parser
// with no consumer to keep it honest. The first requirement that needs one — AC-4
// arrives behind a registration descriptor's format identifier — is what should
// add it.
type Descriptor struct {
	Tag uint8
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
func ParsePMT(section []byte, maxStreams int) (PMT, error) {
	if err := validate(section, tableIDPMT); err != nil {
		return PMT{}, err
	}
	if maxStreams <= 0 {
		maxStreams = defaultMaxPIDsPerProgram
	}

	parsed, err := gotspsi.NewPMT(withPointerField(section))
	if err != nil {
		return PMT{}, fmt.Errorf("psi: reading the PMT: %w", err)
	}

	streams := parsed.ElementaryStreams()
	if len(streams) > maxStreams {
		return PMT{}, fmt.Errorf("psi: the PMT announces %d elementary streams, more than the %d allowed",
			len(streams), maxStreams)
	}

	out := PMT{
		// program_number sits immediately after section_length; version and the
		// current/next bit are read by gots, and the PCR PID two bytes further
		// on is not exposed by it.
		ProgramNumber: int(section[3])<<8 | int(section[4]),
		Version:       parsed.VersionNumber(),
		Current:       parsed.CurrentNextIndicator(),
		PCRPID:        int(section[8]&0x1F)<<8 | int(section[9]),
		Streams:       make([]Stream, 0, len(streams)),
	}
	for _, stream := range streams {
		out.Streams = append(out.Streams, Stream{
			PID:         stream.ElementaryPid(),
			StreamType:  stream.StreamType(),
			Descriptors: descriptorsOf(stream.Descriptors()),
		})
	}
	return out, nil
}

// defaultMaxPIDsPerProgram mirrors internal/demux's default, restated for the
// same reason defaultMaxSectionLen is.
const defaultMaxPIDsPerProgram = 64

func descriptorsOf(in []gotspsi.PmtDescriptor) []Descriptor {
	if len(in) == 0 {
		return nil
	}
	out := make([]Descriptor, 0, len(in))
	for _, descriptor := range in {
		out = append(out, Descriptor{Tag: descriptor.Tag()})
	}
	return out
}

// validate is the bounds check the underlying parser does not do.
//
// It insists that the buffer is exactly the section its length field describes.
// Accepting a longer buffer would mean the caller had concatenated two sections
// and this function silently read one; accepting a shorter one is the underflow
// that walks off the end.
func validate(section []byte, wantTable uint8) error {
	if len(section) < sectionHeaderLen+minSectionLen {
		return fmt.Errorf("%w: %d bytes is too short to be a section at all", ErrShortSection, len(section))
	}
	if section[0] != wantTable {
		return fmt.Errorf("psi: table_id 0x%02x is not the 0x%02x this PID announced", section[0], wantTable)
	}
	declared := int(section[1]&0x03)<<8 | int(section[2])
	if declared < minSectionLen {
		return fmt.Errorf("psi: the section declares %d bytes, fewer than the %d its own fields need",
			declared, minSectionLen)
	}
	if got, want := len(section), sectionHeaderLen+declared; got != want {
		return fmt.Errorf("%w: %d bytes arrived for a section that declares %d", ErrShortSection, got, want)
	}
	// Last, because it is the only check that needs the whole section to be
	// present, and because the three above name a more specific fault when they
	// fire — a truncated section is not usefully described as a checksum failure.
	if CRC32(section) != 0 {
		return fmt.Errorf("%w: table_id 0x%02x, %d bytes", ErrBadCRC, section[0], len(section))
	}
	return nil
}

// withPointerField prefixes the zero pointer field the gots parsers expect. They
// take "concatenated packet payload contents", which begins with it; a section on
// its own does not.
func withPointerField(section []byte) []byte {
	out := make([]byte, 0, len(section)+1)
	return append(append(out, 0x00), section...)
}
