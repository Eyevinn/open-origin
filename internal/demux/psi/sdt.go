package psi

import (
	"errors"
	"fmt"
	"time"
)

// SDTPID is the PID a Service Description Table always rides on, by definition.
// Like PATPID it is fixed by the specification rather than announced anywhere,
// which is why it can be a constant instead of a field of some other table.
const SDTPID = 0x11

// The two table identifiers an SDT uses: 0x42 when the section describes the
// transport stream it arrived on, 0x46 when it describes another one carried by
// the same network.
//
// Both are parsed, and which one arrived is a field of the result. A monitor
// wants only the actual one — the whole point of DEMUX-6 is confirming that
// *this* stream carries the service that was configured — but reading the other
// one and labelling it is strictly better than reading it and not knowing, which
// is what a parser that accepted 0x42 only would do to a stream where the two
// tables share a PID. They do share a PID: both are on 0x11.
const (
	tableIDSDTActual = 0x42
	tableIDSDTOther  = 0x46
)

// descriptorTagService is the service descriptor (EN 300 468 6.2.33), the one
// descriptor DEMUX-6 needs: it is where the service name and the provider name
// live. Everything else in an SDT's descriptor loop is carried through as raw
// bytes and left alone.
const descriptorTagService = 0x48

// sdtFixedLen is the SDT's fixed part: the section header, transport_stream_id,
// version/current, section and last-section numbers, original_network_id, and
// one reserved byte. The service loop follows it and the CRC ends it.
const sdtFixedLen = 11

// serviceEntryLen is one service's fixed part: service_id, the two EIT flags,
// and the two bytes holding running_status, free_CA_mode and the length of the
// descriptor loop that follows.
const serviceEntryLen = 5

// Service is one entry of an SDT: a service this transport stream carries, and
// the names the multiplex publishes for it.
type Service struct {
	// ID is the service_id, which is the same number as the PAT's
	// program_number for the same service. That equality is what makes an SDT
	// checkable against the program a channel was configured on rather than
	// merely informative: an operator running twenty channels off one multicast
	// group is asking whether the program they demuxed is the service they
	// meant, and only the shared identifier can answer it (DEMUX-6).
	ID uint16

	// Name and Provider are the service_name and service_provider_name of the
	// service descriptor, decoded per EN 300 468 Annex A.
	//
	// Both are empty when the service carries no service descriptor, which is
	// legal and does happen: a service can be announced with only a linkage or
	// a CA identifier. Empty is therefore "the multiplex said nothing", never
	// "the multiplex said something this parser could not read" — an unreadable
	// name arrives as replacement characters, so the two cases stay distinct on
	// an operator's screen.
	Name     string
	Provider string

	// RunningStatus is the service's running_status: 0 undefined, 1 not
	// running, 2 starts in a few seconds, 3 pausing, 4 running, 5 service
	// off-air.
	//
	// It is carried because it is the difference between a service that is
	// present in the multiplex and a service that is on air, and those are
	// different answers to the operator's question. It costs nothing to read:
	// it shares a byte with the descriptor-loop length this parser has to read
	// anyway. service_type and free_CA_mode are read past and deliberately not
	// carried — no requirement asks for them, and a field nothing consumes is a
	// field nothing keeps honest.
	RunningStatus uint8
}

// SDT is a parsed Service Description Table section.
type SDT struct {
	// Actual reports whether this section describes the transport stream it
	// arrived on (table_id 0x42) rather than another one (0x46).
	Actual bool

	// TransportStreamID and OriginalNetworkID identify the multiplex the
	// services below belong to. Together with a service ID they are the
	// globally unique name of a service in DVB, which is what makes "is this
	// the channel I configured" answerable across a network rather than only
	// within one stream.
	TransportStreamID uint16
	OriginalNetworkID uint16

	// Version is the section's version_number and Current its
	// current_next_indicator — the same two freshness fields a PMT carries, and
	// they mean the same thing here.
	Version uint8
	Current bool

	Services []Service

	// At is when this section was parsed.
	//
	// It is a parameter of the parse rather than a clock read inside it, for
	// two reasons. Determinism: nothing in this package may depend on the
	// machine it runs on, because two nodes reading one stream have to agree
	// (HA-4). And honesty: a stream that stops carrying SDT leaves its last
	// section behind, and the only thing that distinguishes "the service is
	// still called this" from "the service was called this when the multiplex
	// last said so" is how long ago it said it. Deciding how much staleness is
	// too much is the consumer's, not this package's (task #33).
	At time.Time
}

// ParseSDT reads a complete SDT section — table_id first, no pointer field.
//
// The section is validated by the same rules a PAT or PMT is: exactly as long as
// it claims, a CRC that closes, a section number inside its own table, and a
// table_id that is one of this table's. That last check is not a formality. The
// warning in this package's PMT path — that a stream is free to put an SDT on a
// PID a PMT was announced on, and that reading an SDT as a PMT invents
// elementary streams that do not exist — applies in reverse and with a second
// twist: PID 0x11 legitimately carries the Bouquet Association Table (0x4A) and,
// on some networks, other DVB-SI tables besides. Reading one of those as an SDT
// would invent a service name, which is worse than inventing a stream, because a
// service name is the thing an operator is being asked to trust.
//
// The result is a value, not a stream. These sections produce facts about a
// service rather than media units, so a caller stores what comes back and
// decides for itself when the fact has gone stale (AD-7, task #33).
func ParseSDT(section []byte, at time.Time) (SDT, error) {
	if err := validate(section, tableIDSDTActual, tableIDSDTOther); err != nil {
		return SDT{}, err
	}

	end := len(section) - 4 // the CRC is not loop bytes
	if sdtFixedLen > end {
		return SDT{}, fmt.Errorf("psi: a %d-byte SDT has no room for its fixed part", len(section))
	}

	out := SDT{
		Actual:            section[0] == tableIDSDTActual,
		TransportStreamID: uint16(section[3])<<8 | uint16(section[4]),
		Version:           section[5] >> 1 & 0x1F,
		Current:           section[5]&0x01 == 1,
		OriginalNetworkID: uint16(section[8])<<8 | uint16(section[9]),
		Services:          nil,
		At:                at,
	}

	for cursor := sdtFixedLen; cursor < end; {
		if cursor+serviceEntryLen > end {
			return SDT{}, fmt.Errorf("psi: the SDT's service loop ends %d bytes into an entry header",
				end-cursor)
		}
		service := Service{
			ID:            uint16(section[cursor])<<8 | uint16(section[cursor+1]),
			Name:          "",
			Provider:      "",
			RunningStatus: section[cursor+3] >> 5,
		}
		loopLen := int(section[cursor+3]&0x0F)<<8 | int(section[cursor+4])
		cursor += serviceEntryLen
		if cursor+loopLen > end {
			return SDT{}, fmt.Errorf("psi: service %d declares %d descriptor bytes with %d left in the section",
				service.ID, loopLen, end-cursor)
		}

		descriptors, err := parseDescriptors(section[cursor:cursor+loopLen],
			fmt.Sprintf("service %d", service.ID))
		if err != nil {
			return SDT{}, err
		}
		if service.Provider, service.Name, err = serviceNames(descriptors); err != nil {
			return SDT{}, fmt.Errorf("psi: service %d: %w", service.ID, err)
		}

		out.Services = append(out.Services, service)
		cursor += loopLen
	}
	return out, nil
}

// serviceNames pulls the provider and service names out of a service's
// descriptor loop, or returns two empty strings if it carries no service
// descriptor.
//
// The two name lengths inside the descriptor are a third layer of claim, under
// the section's own length and under the descriptor's, and neither of those can
// vouch for them: a provider_name_length of 200 inside an 18-byte descriptor is
// a well-formed section all the way down to here. It is refused rather than
// clamped, because a clamped name is a name — it would be displayed, and it
// would be wrong (ING-12).
//
// A section is refused over this while an undecodable *character* is not, and
// the difference is which layer is lying. A byte no character table maps is the
// far end's encoder being wrong about text; a length that overruns its own
// descriptor is the section not being the shape it claims, and nothing else in
// it can be trusted either.
func serviceNames(descriptors []Descriptor) (provider, name string, err error) {
	for _, descriptor := range descriptors {
		if descriptor.Tag != descriptorTagService {
			continue
		}

		// service_type, then a length-prefixed provider name, then a
		// length-prefixed service name.
		payload := descriptor.Payload
		if len(payload) < 2 {
			return "", "", errors.New("the service descriptor is too short to hold a provider name length")
		}
		providerLen := int(payload[1])
		if 2+providerLen > len(payload) {
			return "", "", fmt.Errorf("the service descriptor claims a %d-byte provider name with %d bytes left",
				providerLen, len(payload)-2)
		}
		rest := payload[2+providerLen:]
		if len(rest) < 1 {
			return "", "", errors.New("the service descriptor ends where its service name length should be")
		}
		nameLen := int(rest[0])
		if 1+nameLen > len(rest) {
			return "", "", fmt.Errorf("the service descriptor claims a %d-byte service name with %d bytes left",
				nameLen, len(rest)-1)
		}
		return DecodeText(payload[2 : 2+providerLen]), DecodeText(rest[1 : 1+nameLen]), nil
	}
	return "", "", nil
}
