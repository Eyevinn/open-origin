package ads

import (
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// PTSWrap is the modulus of a splice time and of every PTS it is compared with:
// SCTE-35 counts on MPEG-2's 90 kHz clock in 33 bits.
const PTSWrap = 1 << 33

// ticksPerSecond is that clock's rate.
const ticksPerSecond = 90000

// ErrEncrypted reports a section whose command is encrypted, which this build has
// no key for.
var ErrEncrypted = errors.New("ads: the splice_info_section is encrypted")

// Kind is what a cue does to the programme.
type Kind uint8

const (
	// Other is a cue that is neither end of a break: a Program Start, a chapter,
	// a time_signal without a segmentation descriptor.
	Other Kind = iota

	// Out starts a break: the splice point leaves the network feed.
	Out

	// In ends one: the splice point returns to it.
	In
)

// Cue is one event a section signals: its splice_insert, or one of its
// segmentation descriptors.
type Cue struct {
	Kind Kind

	// EventID is the splice_event_id or the segmentation_event_id, which the two
	// ends of a break share.
	EventID uint32

	// Insert says the event is a splice_insert's. TypeID is a segmentation
	// descriptor's segmentation_type_id, and 0 for a splice_insert.
	Insert bool
	TypeID uint8

	// Cancel withdraws the event EventID names. Such a cue states nothing else.
	Cancel bool

	// Duration is the break_duration or the segmentation_duration, and 0 where
	// the cue states none.
	Duration time.Duration
}

// Section is what one splice_info_section says.
type Section struct {
	// Cues are its events. A splice_null, a splice_schedule, a
	// bandwidth_reservation and a private_command have none.
	Cues []Cue

	// PTS is the splice time with pts_adjustment applied, in [0, PTSWrap), and
	// Timed is whether the section states one. Without one the splice point is
	// wherever the section arrived.
	PTS   int64
	Timed bool
}

// The splice_command_type values this package reads.
const (
	commandInsert     = 0x05
	commandTimeSignal = 0x06
)

const (
	// headerLen is the section up to and including splice_command_type.
	headerLen = 14

	// crcLen is the CRC_32 that ends it.
	crcLen = 4

	// lengthUnstated is the splice_command_length of an encoder that predates the
	// field: the command then ends where its own syntax does.
	lengthUnstated = 0xFFF

	segmentationTag = 0x02
	identifierCUEI  = "CUEI"
)

// Parse reads a splice_info_section, table_id through CRC_32. The CRC is the
// demuxer's to check; every length here is checked against the bytes that are
// there, because a section can be well formed under its CRC and still lie inside
// (ING-12).
//
// It is written here rather than wrapped from Comcast/scte35-go, which
// REQUIREMENTS.md planned: v1.8.0 reads unique_program_id and the avail fields of
// a cancelled splice_insert, which has none, and so refuses every cancellation.
func Parse(section []byte) (Section, error) {
	if len(section) < headerLen+crcLen {
		return Section{}, fmt.Errorf("ads: %d bytes are too few for a splice_info_section", len(section))
	}
	if section[4]&0x80 != 0 {
		return Section{}, ErrEncrypted
	}
	adjustment := int64(section[4]&0x01)<<32 | int64(binary.BigEndian.Uint32(section[5:9]))
	length := int(section[11]&0x0F)<<8 | int(section[12])
	body := reader{rest: section[headerLen : len(section)-crcLen]}

	command := body
	if length != lengthUnstated {
		command = reader{rest: body.take(length)}
	}

	var parsed Section
	switch section[13] {
	case commandInsert:
		parsed = readInsert(&command)
	case commandTimeSignal:
		parsed.PTS, parsed.Timed = readSpliceTime(&command)
	default:
		return Section{}, nil
	}
	if length == lengthUnstated {
		body = command
	}
	// The loop is there after either command. Behind a splice_insert it holds only
	// an avail_descriptor, which changes nothing here.
	loop := body.take(body.uint16())
	if body.short || command.short {
		return Section{}, fmt.Errorf("ads: a section with splice command 0x%02x ends inside its own fields", section[13])
	}
	if section[13] == commandTimeSignal {
		cues, err := readSegmentations(loop)
		if err != nil {
			return Section{}, err
		}
		if len(cues) == 0 {
			cues = []Cue{{}}
		}
		parsed.Cues = cues
	}
	if parsed.Timed {
		parsed.PTS = (parsed.PTS + adjustment) % PTSWrap
	}
	return parsed, nil
}

// readInsert reads a splice_insert.
func readInsert(r *reader) Section {
	cue := Cue{Insert: true, EventID: r.uint32()}
	if r.uint8()&0x80 != 0 {
		cue.Cancel = true
		return Section{Cues: []Cue{cue}}
	}

	var parsed Section
	flags := r.uint8()
	program, stated, immediate := flags&0x40 != 0, flags&0x20 != 0, flags&0x10 != 0
	cue.Kind = In
	if flags&0x80 != 0 {
		cue.Kind = Out
	}
	switch {
	case program && !immediate:
		parsed.PTS, parsed.Timed = readSpliceTime(r)
	case !program:
		// The deprecated component mode states a time per component. They are one
		// splice of one programme, so the first stated time is the cue's.
		for range int(r.uint8()) {
			r.uint8()
			if immediate {
				continue
			}
			if pts, timed := readSpliceTime(r); timed && !parsed.Timed {
				parsed.PTS, parsed.Timed = pts, true
			}
		}
	}
	if stated {
		cue.Duration = ticks(r.uint40() & (PTSWrap - 1))
	}
	parsed.Cues = []Cue{cue}
	return parsed
}

// readSpliceTime reads a splice_time.
func readSpliceTime(r *reader) (pts int64, timed bool) {
	first := r.uint8()
	if first&0x80 == 0 {
		return 0, false
	}
	return int64(first&0x01)<<32 | int64(r.uint32()), true
}

// readSegmentations reads the segmentation descriptors of a descriptor loop and
// skips every other descriptor.
func readSegmentations(loop []byte) ([]Cue, error) {
	var cues []Cue
	for r := (reader{rest: loop}); len(r.rest) > 0; {
		tag := r.uint8()
		descriptor := reader{rest: r.take(int(r.uint8()))}
		if r.short {
			return nil, errors.New("ads: a splice descriptor runs past its loop")
		}
		if tag != segmentationTag || string(descriptor.take(len(identifierCUEI))) != identifierCUEI {
			continue
		}
		cue := Cue{EventID: descriptor.uint32()}
		if descriptor.uint8()&0x80 != 0 {
			cue.Cancel = true
		} else {
			flags := descriptor.uint8()
			if flags&0x80 == 0 {
				descriptor.take(6 * int(descriptor.uint8()))
			}
			if flags&0x40 != 0 {
				cue.Duration = ticks(descriptor.uint40())
			}
			descriptor.uint8() // segmentation_upid_type
			descriptor.take(int(descriptor.uint8()))
			cue.TypeID = descriptor.uint8()
			cue.Kind = kindOf(cue.TypeID)
		}
		if descriptor.short {
			return nil, errors.New("ads: a segmentation descriptor ends inside its own fields")
		}
		cues = append(cues, cue)
	}
	return cues, nil
}

// kindOf is which end of a break a segmentation type is: a Break, an
// Advertisement, a Placement Opportunity or an Ad Block. Each End is its Start plus
// one. An Overlay Placement Opportunity keeps the network's picture on
// screen, so it is no break.
func kindOf(typeID uint8) Kind {
	switch typeID &^ 1 {
	case 0x22, 0x30, 0x32, 0x34, 0x36, 0x44, 0x46:
		if typeID&1 != 0 {
			return In
		}
		return Out
	default:
		return Other
	}
}

// ticks is a duration on the 90 kHz clock. Whole seconds are scaled apart from the
// rest, because a 40-bit count times 1e9 overflows an int64.
func ticks(n int64) time.Duration {
	return time.Duration(n/ticksPerSecond)*time.Second +
		time.Duration(n%ticksPerSecond)*time.Second/ticksPerSecond
}

// reader takes fields off the front of a byte string. Past the end it returns
// zeros and remembers it, so a caller checks once, after reading.
type reader struct {
	rest  []byte
	short bool
}

func (r *reader) take(n int) []byte {
	if n > len(r.rest) {
		r.rest, r.short = nil, true
		return nil
	}
	taken := r.rest[:n]
	r.rest = r.rest[n:]
	return taken
}

func (r *reader) uint8() uint8 {
	if b := r.take(1); b != nil {
		return b[0]
	}
	return 0
}

func (r *reader) uint16() int { return int(r.uint8())<<8 | int(r.uint8()) }

func (r *reader) uint32() uint32 {
	if b := r.take(4); b != nil {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (r *reader) uint40() int64 { return int64(r.uint8())<<32 | int64(r.uint32()) }
