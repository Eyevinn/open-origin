package demux

import (
	"errors"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/psi"
)

// The DVB service-information half of a session: what the multiplex publishes
// about the program this session follows, and what it says is on air.
//
// It is read here rather than anywhere else because this is the only layer that
// knows which program the session is following. An SDT describes every service
// in the multiplex and an EIT is addressed to one service_id, so both tables are
// answers to a question — "which service is this?" — that only the PAT can pose.
// A consumer handed the whole SDT would have to re-derive the program number to
// pick a row out of it, and would be re-deriving it from a PAT it does not see
// (DEMUX-6).
//
// The SDT is what MON-5's service and provider names are read from. The EIT is
// parsed and kept, but nothing reads it: a channel's now/next comes from its
// planned schedule (internal/schedule), and in-band EIT is not a schedule source;
// its decoding here is kept, unread (decisions, user, 2026-10-22, #1291, #1294).
//
// Nothing here decides how old is too old. The instant each fact was observed
// travels with it and the SDT's staleness rule belongs to the surface that
// renders it (internal/monitor), for the reason psi.SDT.At states: two nodes
// reading one stream have to agree about what the stream said, and they cannot
// agree about what a clock they do not share says now.

// ServiceInfo is the SDT's description of the service this session's program is.
//
// Name and Provider are the multiplex's free text, decoded but not otherwise
// touched: bounding them for a screen is a display policy, and this is a parser.
type ServiceInfo struct {
	// ID is the service_id, which is the same number as the PAT's
	// program_number for the same service. It is carried because it is what
	// makes the names checkable rather than merely informative.
	ID uint16

	Name     string
	Provider string

	// At is when the section carrying this was parsed, on the injected clock the
	// caller passed to Feed.
	At time.Time
}

// ProgrammeInfo is one half of an EIT present/following pair: one event, and
// which half of the pair announced it.
//
// One half rather than the pair, because that is how the multiplex sends it —
// two sections, separately, each with its own arrival instant. Folding them
// together here would mean inventing an instant for the fold.
type ProgrammeInfo struct {
	// Following is false for the event that is on now and true for the one
	// after it.
	Following bool

	// Title is the short event descriptor's event_name. Empty when the event
	// carried no such descriptor, which is legal.
	Title string

	// Start and Duration are the event's window, both zero when the multiplex
	// did not state them (psi.Event says why a zero Duration means unknown).
	Start    time.Time
	Duration time.Duration

	// At is when the section carrying this was parsed.
	At time.Time
}

// ServiceInfo returns what the SDT last said about this session's program, and
// whether it has said anything at all.
//
// The bool is the difference between "the multiplex has not described this
// service" and "the multiplex described it as nothing", which is the same
// distinction /api/streams already draws for a heartbeat that has never arrived.
func (s *Session) ServiceInfo() (ServiceInfo, bool) { return s.service, s.haveService }

// Programmes returns what the EIT present/following table last said, present
// half first. It is empty until a section arrives, and holds one entry when only
// one half of the pair has. An entry with no title is a slot the multiplex has
// explicitly emptied, which is a different fact from a slot it has never filled.
func (s *Session) Programmes() []ProgrammeInfo {
	out := make([]ProgrammeInfo, 0, 2)
	if s.havePresent {
		out = append(out, s.present)
	}
	if s.haveFollowing {
		out = append(out, s.following)
	}
	return out
}

// feedSDT reads PID 0x11 and keeps the row that describes this session's program.
//
// Three filters stand between a section and a service name on an operator's
// screen, and each of them is a way the wrong name gets there. A section that is
// not "actual" describes a different transport stream carried by the same
// network. A section that is not "current" describes what the multiplex is about
// to become. And a row whose service_id is not the program this session followed
// is a neighbouring channel in the same multiplex — the exact failure DEMUX-6
// exists to prevent, because an operator running twenty channels off one group
// would be shown a name that is real, plausible, and not theirs.
func (s *Session) feedSDT(payload []byte, start bool, at time.Time) error {
	sections, err := s.sdt.Add(payload, start)
	for _, section := range sections {
		parsed, parseErr := psi.ParseSDT(section, at)
		if parseErr != nil {
			err = errors.Join(err, parseErr)
			continue
		}
		if !parsed.Actual || !parsed.Current || s.program < 0 {
			continue
		}
		for _, service := range parsed.Services {
			if int(service.ID) != s.program {
				continue
			}
			s.service = ServiceInfo{
				ID:       service.ID,
				Name:     service.Name,
				Provider: service.Provider,
				At:       parsed.At,
			}
			s.haveService = true
		}
	}
	return err
}

// feedEIT reads PID 0x12 and keeps the present and following events for this
// session's program.
//
// The same three filters, for the same three reasons, plus one before them: a
// schedule table shares this PID and shares this syntax, and "what is on now"
// answered out of next Tuesday is a confident wrong answer. psi.ParseEITPF
// refuses one, and this caller skips it first, since it is not an error.
//
// The first event in the loop wins. A present/following section carries one event
// by specification and that is what real streams send; a second one is not a
// second answer to "what is on now", so taking the last would let a malformed
// section overwrite a good first entry.
func (s *Session) feedEIT(payload []byte, start bool, at time.Time) error {
	sections, err := s.eit.Add(payload, start)
	for _, section := range sections {
		// A schedule table (0x50 to 0x6F) shares this PID on every DVB
		// multiplex. It is a table nobody asked for, not a malformed one, so
		// it is skipped rather than returned as an unusable packet, which
		// would count it as an ingest-demux drop and a WARN (#953).
		if len(section) > 0 && section[0] >= 0x50 && section[0] <= 0x6F {
			continue
		}
		parsed, parseErr := psi.ParseEITPF(section, at)
		if parseErr != nil {
			err = errors.Join(err, parseErr)
			continue
		}
		if !parsed.Actual || !parsed.Current || s.program < 0 || int(parsed.ServiceID) != s.program {
			continue
		}
		if len(parsed.Events) == 0 {
			// A present/following section with an empty loop is how a multiplex
			// says "nothing is scheduled" — legal, and not a reason to keep
			// serving the event it used to announce. The withdrawal is recorded
			// as a titleless entry rather than by deleting the slot, because the
			// instant it happened is the fact a consumer needs: an entry that
			// merely vanished would be indistinguishable from a stream that
			// stopped carrying an EIT at all.
			s.remember(ProgrammeInfo{Following: parsed.Following, At: parsed.At})
			continue
		}
		event := parsed.Events[0]
		s.remember(ProgrammeInfo{
			Following: parsed.Following,
			Title:     event.Name,
			Start:     event.Start,
			Duration:  event.Duration,
			At:        parsed.At,
		})
	}
	return err
}

func (s *Session) remember(p ProgrammeInfo) {
	if p.Following {
		s.following, s.haveFollowing = p, true
		return
	}
	s.present, s.havePresent = p, true
}
