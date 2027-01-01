package demux

import (
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	gots "github.com/Comcast/gots/v3"
	"github.com/Comcast/gots/v3/packet"
	"github.com/Comcast/gots/v3/packet/adaptationfield"

	"github.com/Eyevinn/open-origin/internal/demux/es"
	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// PacketSize is the transport packet size, 188 bytes. Named because a datagram is
// a multiple of it and three call sites would otherwise carry the number.
const PacketSize = packet.PacketSize

// syncByte opens every transport packet. It is checked on every packet rather
// than only on the first: a receiver that trusted its alignment once would parse
// the shifted bytes after a lost datagram as a packet with an arbitrary PID.
const syncByte = 0x47

// MaxArrivalSilence is how long an input may say nothing before the next packet
// on it is evidence that media was lost (dev-252).
//
// The continuity counter is four bits wide, so a cut that loses an exact
// multiple of sixteen payload packets on a PID advances it exactly as an
// unbroken stream would. Measured over the hysteresis lane's six 6 s cuts, that
// hid half of them on the video PID — three detected of six, against six of six
// on audio and six of six on the PSI PIDs — because video carries the most
// packets per second and so lands on a multiple of sixteen most often. A gap in
// arrivals is the evidence that survives it, being the receiver's own
// observation rather than an inference from what the stream says about itself.
//
// It is an absolute bound and not a multiple of the input's own observed
// spacing, and that is the whole of what makes it safe on a capture replayed at
// socket speed: such a replay arrives *faster* than real time, so every gap in
// it is smaller than a live feed's and this clause cannot fire on one. A rule
// scaled to measured spacing would do the reverse — where datagrams are
// microseconds apart, one scheduling hiccup is a thousandfold excursion.
//
// The value brackets both ends. The format's own conformance thresholds put a
// PAT no more than half a second apart (TR 101 290's PAT_error) and stuff the
// space between media with null packets, so an input of any bitrate silent for
// twice that is not merely sparse. And it is below every loss timeout a
// transport-stream channel may carry — two segments by default, and the loader
// refuses a written one at or under it (internal/config's checkArrivalSilence)
// — so a tear is stamped on the media that resumes rather than arriving after
// something upstream has declared the input down and built this session again.
//
// So it is written as that derivation (dev-2677): twice patInterval, 1 s. It is
// exported for that refusal.
const MaxArrivalSilence = 2 * patInterval

// patInterval is TR 101 290's PAT_error bound: a PAT no more than 500 ms apart.
const patInterval = 500 * time.Millisecond

// elementary is the one operation an elementary-stream parser has. Keeping the
// interface here rather than in internal/demux/es is what makes registering a
// codec a decision of this package: es supplies parsers, this package decides
// which stream types have one, and DEMUX-2's detect-but-don't-support posture is
// the absence of an entry rather than a check.
type elementary interface {
	// Parse splits one PES payload into access units, reporting a parameter-set
	// epoch when the sets the bitstream carries change. The epoch also rides on
	// the unit that opened it, which is api.MediaUnit's own rule.
	//
	// frame.Payload is the assembler's buffer and is reused once Parse returns
	// (pes.Frame), so the units and the parameter sets are built from copies.
	Parse(frame pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error)
}

// TrackBinding is one declared track as the demux needs it: the name it will be
// stored and served under, what it carries, and an optional PID that pins it.
type TrackBinding struct {
	// ID is the operator's track name — a storage-key component, so it is
	// declared and never derived from stream contents.
	ID api.TrackID

	// Kind is how this track is matched to a demuxed PID.
	Kind Kind

	// PID pins the track to one elementary stream. It is needed only when an
	// input carries two streams of one kind: without it, a second video stream is
	// a mismatch that is alarmed rather than guessed at.
	PID *int

	// Codec is an optional expectation. A stream that resolves to a different
	// codec is alarmed; nothing is chosen from this field.
	Codec string
}

// Options are one session's inputs.
type Options struct {
	// Input names the input this session demuxes, for the log.
	Input string

	// Tracks is the declared track set this input contributes.
	Tracks []TrackBinding

	// Limits bounds every allocation a length field can ask for.
	Limits Limits

	// Logger is where a once-per-stream observation goes — an unmapped PID, an
	// unsupported codec. Nil discards.
	Logger *slog.Logger
}

// Session demuxes one single-program transport stream.
//
// One per input, which is why it holds no channel-level state: a resolution change
// on one rendition of a pre-encoded ladder is an alignment violation and the same
// change on every rendition is a reconfiguration, and from inside one session
// those are indistinguishable. So anomalies are detected here and reported on the
// unit that carries them; the verdict is internal/timing's (DEMUX-10).
type Session struct {
	options Options
	limits  Limits
	log     *slog.Logger

	pat *psi.Accumulator
	pmt *psi.Accumulator

	// sdt and eit reassemble the two DVB service-information tables, which ride
	// fixed PIDs and so need no announcement to be followed (serviceinfo.go).
	sdt *psi.Accumulator
	eit *psi.Accumulator

	// pmtPID is the PID the PAT announced for the program this session follows,
	// or -1 before a PAT arrived.
	pmtPID int

	// pmtArrival is when a packet last arrived on pmtPID: whether the program
	// this session follows is still being sent, which is what a PAT naming
	// another PMT PID is weighed against (dev-737).
	pmtArrival time.Time

	// program is that program's program_number, or -1 before a PAT arrived. It
	// is the service_id an SDT row and an EIT section have to carry to be about
	// this session rather than about a neighbour in the same multiplex.
	program int

	// listed is the program numbers the PAT in force lists, so a PMT section on a
	// shared PMT PID can be told from a mislabelled one (dev-1150).
	listed map[int]bool

	// The service information last published for that program, and whether any
	// has been. Nothing here expires: how old is too old is the rendering
	// surface's rule, decided against the instant travelling in each fact.
	service            ServiceInfo
	haveService        bool
	present, following ProgrammeInfo
	havePresent        bool
	haveFollowing      bool

	// pmtVersion is the version of the section in force, so a change to it is
	// detectable rather than merely re-parsed.
	pmtVersion int
	havePMT    bool
	pcrPID     int

	// streams is every elementary PID the PMT announced, mapped or not.
	streams map[int]*stream

	// continuity is the last continuity counter seen per PID, for every PID
	// including the PSI ones.
	continuity map[int]int

	// lastPayload is the last payload-bearing packet per PID, which a duplicate
	// (ISO/IEC 13818-1 §2.4.3.3) is compared against.
	lastPayload map[int]packet.Packet

	// lastArrival is when this input last delivered anything, which is the half
	// of discontinuity detection the continuity counter cannot carry.
	//
	// Per input and not per PID, deliberately. A gap is a fact about the
	// receiver — it stopped hearing — and a PID that legitimately delivers
	// rarely, a spare audio language or a subtitle stream, has no established
	// rate of its own to be late against. The cost of that choice is stated
	// where it falls: a gap tears every declared track, including one that
	// happened to lose nothing, because nothing in the silence says which
	// stream was in the datagrams that did not come.
	lastArrival time.Time

	// announced remembers what has already been said once, so an unmapped PID
	// produces one log line for a channel's lifetime rather than one per second.
	announced map[string]bool

	// unsupported counts the elementary streams dropped for a codec this build
	// does not package — one per stream, incremented where the line is logged,
	// so the counter and the log line can never say different numbers.
	unsupported int

	// continuityDrops counts the frames a continuity break discarded: one for
	// each break that found a frame in progress on a declared track (dev-2279).
	continuityDrops int

	// tearDrops counts the frames an arrival gap's tear discarded: one for each
	// declared track that had a frame in progress when the input went silent
	// (dev-2286).
	tearDrops int

	// pending is a discontinuity detected on the transport that has not yet been
	// stamped on a unit.
	pending map[int]bool

	// signalled is the PCR PID's discontinuity_indicator, latched for each
	// declared PID until that PID's next PES start carries it (dev-1124).
	signalled map[int]bool

	formatSeen map[api.TrackID]int

	// cues are the splice_info_sections that wait for a unit to ride on (cue.go).
	cues [][]byte

	// pcr is the program clock reference last read off pcrPID, on the 27 MHz
	// clock, and havePCR whether one has been read since the time base last
	// broke. muxDelays is PTS − pcr at each video PES start since the caller
	// last drained them (MuxDelays, MON-17).
	pcr       uint64
	havePCR   bool
	muxDelays []time.Duration
}

// stream is one elementary PID: what it is, and the parsing state it needs if it
// feeds a declared track.
type stream struct {
	pid  int
	what recognized

	// track is the declared track this PID feeds, or empty.
	track api.TrackID

	assembler *pes.Assembler
	parser    elementary

	// cues reassembles the sections of an SCTE-35 PID, and is nil on every other
	// (cue.go).
	cues *psi.Accumulator

	// arrived is when a packet last arrived on this PID: whether the stream a
	// track is bound to is still being sent, which is what a PMT withdrawing it
	// is weighed against (dev-846).
	arrived time.Time

	// started is the arrival instant of the packet that opened the frame in
	// progress, and previous is the one for the frame before it. A PES packet is
	// closed by the next one's first packet, so the arrival that belongs to a
	// completed frame is the earlier of the two.
	started  time.Time
	previous time.Time
}

// New returns a session for one input.
func New(o Options) (*Session, error) {
	if len(o.Tracks) == 0 {
		return nil, errors.New("demux: a session needs at least one declared track")
	}
	seen := map[api.TrackID]bool{}
	for _, track := range o.Tracks {
		if track.ID == "" {
			return nil, errors.New("demux: a declared track has no name")
		}
		if seen[track.ID] {
			return nil, fmt.Errorf("demux: track %s is declared twice on input %s", track.ID, o.Input)
		}
		seen[track.ID] = true
		if track.Kind != KindVideo && track.Kind != KindAudio {
			return nil, fmt.Errorf("demux: track %s has kind %q, which is neither video nor audio",
				track.ID, track.Kind)
		}
	}

	limits := o.Limits.WithDefaults()
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Session{
		options:     o,
		limits:      limits,
		log:         log.With("input", o.Input),
		pat:         psi.NewAccumulator(limits.MaxSectionLen),
		pmt:         psi.NewAccumulator(limits.MaxSectionLen),
		sdt:         psi.NewAccumulator(limits.MaxSectionLen),
		eit:         psi.NewAccumulator(limits.MaxEITSectionLen),
		pmtPID:      -1,
		program:     -1,
		pcrPID:      -1,
		pmtVersion:  -1,
		streams:     map[int]*stream{},
		continuity:  map[int]int{},
		lastPayload: map[int]packet.Packet{},
		announced:   map[string]bool{},
		pending:     map[int]bool{},
		signalled:   map[int]bool{},
		formatSeen:  map[api.TrackID]int{},
	}, nil
}

// Feed demuxes one transport packet, appending whatever access units it completed.
//
// An error is about this packet and never about the session: the session stays
// usable, and a caller counts errors rather than failing on them. That is ING-12's
// posture as a signature — malformed input must not panic and must not amplify
// memory, and the way to keep a channel running through a corrupt feed is for one
// bad packet to be one bad packet.
func (s *Session) Feed(pkt []byte, arrival time.Time, out *[]api.MediaUnit) error {
	if len(pkt) != PacketSize {
		return fmt.Errorf("demux: not a transport packet: %d bytes", len(pkt))
	}
	if pkt[0] != syncByte {
		return fmt.Errorf("demux: not a transport packet: it starts with 0x%02x rather than 0x47", pkt[0])
	}

	var tsPacket packet.Packet
	copy(tsPacket[:], pkt)

	// Before the null-packet return, because stuffing is delivery: an input
	// sending nothing but null packets is an input that has not gone silent.
	if s.arrivalGap(arrival) {
		s.tear()
	}

	pid := packet.Pid(&tsPacket)
	if packet.IsNull(&tsPacket) {
		return nil
	}

	// A duplicate is dropped before anything reads it: it carries nothing the
	// original did not, and feeding its payload twice corrupts or splits a unit.
	if s.duplicate(pid, &tsPacket) {
		return nil
	}

	// flagged is the discontinuity_indicator, whose meaning is its PID's
	// (ISO/IEC 13818-1 §2.4.3.5). On the PCR PID it is the encoder's word that
	// the program's time base breaks, latched from whichever packet carries it
	// for every declared track's next unit (latch). On any other PID it says only
	// that this packet's continuity counter may jump, so it reaches no unit.
	// An adaptation_field_length of 0 is one stuffing byte and no flags byte
	// (§2.4.3.4), but gots reads the flags from byte 5 regardless: that byte is
	// then payload, read as a break the encoder never signalled (dev-1431).
	flagged := packet.ContainsAdaptationField(&tsPacket) && adaptationfield.Length(&tsPacket) >= 1 &&
		adaptationfield.IsDiscontinuous(&tsPacket)
	if flagged && pid == s.pcrPID {
		s.latch()
	}
	broken := s.continuityBroken(pid, &tsPacket, flagged)

	if !packet.ContainsPayload(&tsPacket) {
		s.observePCR(pid, &tsPacket, flagged || broken)
		return nil
	}
	payload, err := packet.Payload(&tsPacket)
	if err != nil {
		return fmt.Errorf("demux: reading the payload of PID %d: %w", pid, err)
	}
	s.observePCR(pid, &tsPacket, flagged || broken)

	start := packet.PayloadUnitStartIndicator(&tsPacket)

	switch pid {
	case psi.PATPID:
		return s.feedPAT(payload, start, arrival)
	case s.pmtPID:
		s.pmtArrival = arrival
		return s.feedPMT(payload, start, arrival)
	case psi.SDTPID:
		return s.feedSDT(payload, start, arrival)
	case psi.EITPID:
		return s.feedEIT(payload, start, arrival)
	default:
		return s.feedElementary(pid, payload, start, arrival, broken, &tsPacket, out)
	}
}

// Flush closes every frame in progress, for the end of a stream.
func (s *Session) Flush(out *[]api.MediaUnit) error {
	var errs []error
	for _, pid := range s.sortedStreamPIDs() {
		st := s.streams[pid]
		if st.parser == nil {
			continue
		}
		frame, complete, err := st.assembler.Flush()
		if err != nil {
			errs = append(errs, err)
		}
		if complete {
			if err := s.emit(st, frame, st.started, out); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// Buffered is the total bytes held in frames in progress — the queue depth this
// layer can report.
func (s *Session) Buffered() int {
	total := 0
	for _, st := range s.streams {
		if st.assembler != nil {
			total += st.assembler.Buffered()
		}
	}
	return total
}

// duplicate reports whether pkt repeats the last payload-bearing packet on its
// PID: the same counter and every byte equal except the PCR (§2.4.3.3). It
// remembers pkt as that last packet.
func (s *Session) duplicate(pid int, pkt *packet.Packet) bool {
	if !packet.ContainsPayload(pkt) {
		return false
	}
	prev, known := s.lastPayload[pid]
	s.lastPayload[pid] = *pkt
	return known && withoutPCR(prev) == withoutPCR(*pkt)
}

// withoutPCR returns pkt with its PCR field, if it has one, zeroed.
func withoutPCR(pkt packet.Packet) packet.Packet {
	if packet.ContainsAdaptationField(&pkt) && pkt[4] >= 7 && pkt[5]&0x10 != 0 {
		clear(pkt[6:12])
	}
	return pkt
}

// continuityBroken checks the continuity counter and reports a break.
//
// A repeated counter is not a break. A §2.4.3.3 duplicate never reaches here (Feed
// drops it); what does is a packet with the same counter and different bytes,
// which is left as it was. A jump is a break, and it
// invalidates whatever is being accumulated on that PID: the bytes on either side
// of a lost packet are not one section and not one access unit, and packaging them
// as one puts a corrupt frame on the grid instead of a missing one.
func (s *Session) continuityBroken(pid int, pkt *packet.Packet, signalled bool) bool {
	counter := int(packet.ContinuityCounter(pkt))
	last, known := s.continuity[pid]
	s.continuity[pid] = counter

	if !known || signalled {
		return false
	}
	if counter == last {
		return false
	}
	if !packet.ContainsPayload(pkt) {
		// A packet with no payload does not advance the counter.
		return counter != last
	}
	if counter == (last+1)&0x0F {
		return false
	}

	if st, known := s.streams[pid]; known && st.assembler != nil && st.assembler.Buffered() > 0 {
		s.continuityDrops++
	}
	s.reset(pid)
	return true
}

// arrivalGap reports whether this input went silent for longer than a healthy
// one can, and records this packet's arrival either way.
//
// The first packet of a session is not a gap: there is nothing before it to have
// been silent since. Neither is an arrival that does not move the stamp forward —
// every packet of one datagram shares an instant, and a reorder buffer can
// release two of them out of order — because that is delivery all the same.
func (s *Session) arrivalGap(arrival time.Time) bool {
	last := s.lastArrival
	if arrival.After(last) {
		s.lastArrival = arrival
	}
	return !last.IsZero() && arrival.Sub(last) > MaxArrivalSilence
}

// tear drops what every PID was accumulating, the way a continuity break drops
// what one was, and leaves each declared track a discontinuity to stamp on the
// unit it completes next.
//
// Every PID for the reason lastArrival is per input, and dropping rather than
// merely marking for continuityBroken's reason: the bytes on either side of the
// silence are no more one access unit than they are across a lost packet, and
// the unit that must carry the flag is the first one after the gap rather than
// the truncated one held across it.
func (s *Session) tear() {
	s.announceOnce("arrival-gap",
		"this input went silent for longer than a healthy one can; the media across it is torn",
		"silence", MaxArrivalSilence)

	s.pat.Reset()
	s.pmt.Reset()
	s.sdt.Reset()
	s.eit.Reset()
	clear(s.lastPayload)
	s.havePCR = false
	for pid, st := range s.streams {
		if st.assembler != nil && st.assembler.Buffered() > 0 {
			s.tearDrops++
		}
		s.resetStream(pid)
	}
	// A cue still waiting is timed on the clock before the silence, which the
	// next unit need not share.
	s.cues = nil
}

// reset drops whatever was being accumulated on one PID.
func (s *Session) reset(pid int) {
	switch pid {
	case psi.PATPID:
		s.pat.Reset()
	case s.pmtPID:
		s.pmt.Reset()
	case psi.SDTPID:
		s.sdt.Reset()
	case psi.EITPID:
		s.eit.Reset()
	default:
		s.resetStream(pid)
	}
}

// resetStream is reset's elementary arm, named because tear reaches it for every
// PID at once and a second copy of it would be a second rule.
func (s *Session) resetStream(pid int) {
	st, known := s.streams[pid]
	if !known {
		return
	}
	if st.assembler != nil {
		st.assembler.Reset()
		s.pending[pid] = true
	}
	if st.cues != nil {
		st.cues.Reset()
	}
}

// latch holds the PCR PID's discontinuity_indicator for the next PES start of
// every declared PID (dev-1124). The time base is the program's, so each track's
// next unit is on the new one, and the packet that says so need open no PES:
// most PCR-bearing packets continue one, and many carry no payload at all.
func (s *Session) latch() {
	for pid, st := range s.streams {
		if st.parser != nil {
			s.signalled[pid] = true
		}
	}
}

// observePCR watches the program clock reference PID for the one bit that says
// the clock jumped, which is what DEMUX-10 detects, and keeps the value for the
// mux delay alone (sampleMuxDelay). The grid is anchored on arrival time, not on
// the PCR, so nothing placed or judged reads it.
//
// A break on the PCR PID, signalled or detected, drops the reference before
// this packet's PCR, if it carries one, becomes the new one (MON-17): a PES
// start between the break and the next PCR has no clock on its own side of the
// break, and is not measured across it.
func (s *Session) observePCR(pid int, pkt *packet.Packet, discontinuity bool) {
	if pid != s.pcrPID {
		return
	}
	if discontinuity {
		s.havePCR = false
	}
	// Seven bytes hold the flags byte and the PCR; a shorter field's byte 5 is
	// not a PCR flag (dev-1431, as at Feed's flagged).
	if !packet.ContainsAdaptationField(pkt) || adaptationfield.Length(pkt) < 7 ||
		!adaptationfield.HasPCR(pkt) {
		return
	}
	if discontinuity {
		s.announceOnce("pcr-discontinuity",
			"the program clock reference signalled a discontinuity", "pid", pid)
	}
	if field, err := adaptationfield.PCR(pkt); err == nil {
		s.pcr, s.havePCR = gots.ExtractPCR(field), true
	}
}

// pcrWrap is the PCR's modulus on the 27 MHz clock: a 33-bit base of 90 kHz
// ticks, 300 of the clock's to each.
const pcrWrap = int64(1) << 33 * 300

// sampleMuxDelay measures how far ahead of the program clock the video frame
// opening on this packet is presented: its PTS against the PCR last read
// (MON-17). At the PES start and not at the frame's completion, because a large
// IDR spans many packets and the PCR read at its last one is a later clock than
// the one it was sent against.
//
// The difference is taken modulo the 33-bit wrap and read as the nearer of its
// two signs, so a PTS past the wrap and a PCR not yet past it measure the
// frame's true distance and never 26.5 hours: a wrap is not a break of the time
// base. A late frame, presented before the clock reaches it, is a negative
// delay and is kept.
func (s *Session) sampleMuxDelay(payload []byte) {
	// The PES header's fixed part and a PTS fill fourteen bytes, and the
	// PTS_DTS_flags' high bit says the PTS is there (ISO/IEC 13818-1 §2.4.3.6).
	if !s.havePCR || len(payload) < 14 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 ||
		payload[7]&0x80 == 0 {
		return
	}
	ticks := (int64(gots.ExtractTime(payload[9:14]))*300 - int64(s.pcr)) % pcrWrap
	if ticks < 0 {
		ticks += pcrWrap
	}
	if ticks >= pcrWrap/2 {
		ticks -= pcrWrap
	}
	s.muxDelays = append(s.muxDelays, time.Duration(ticks)*time.Microsecond/27)
}

// MuxDelays appends to out the mux delays sampled since the last call and
// forgets them: the pull internal/ingest makes after each datagram, beside its
// FormatChanges pull. Nothing else bounds what is held, so a caller that never
// drains holds one duration per video frame it fed.
func (s *Session) MuxDelays(out []time.Duration) []time.Duration {
	out = append(out, s.muxDelays...)
	s.muxDelays = s.muxDelays[:0]
	return out
}

func (s *Session) feedPAT(payload []byte, start bool, arrival time.Time) error {
	sections, err := s.pat.Add(payload, start)
	for _, section := range sections {
		parsed, parseErr := psi.ParsePAT(section)
		if parseErr != nil {
			err = errors.Join(err, parseErr)
			continue
		}
		if len(parsed.Programs) == 0 {
			continue
		}
		if len(parsed.Programs) > 1 {
			// This build ingests single-program streams. The lowest-numbered program is
			// followed rather than refused, because refusing would turn an operator's
			// working multi-program feed into a dead channel — but it is said once, so
			// nobody has to guess which program is on air.
			s.announceOnce("multi-program",
				"the PAT announces several programs; following the lowest-numbered one",
				"programs", len(parsed.Programs), "program", parsed.Programs[0].Number)
		}
		chosen := parsed.Programs[0]
		if s.pmtPID >= 0 && chosen.PMTPID != s.pmtPID && arrival.Sub(s.pmtArrival) <= MaxArrivalSilence {
			// The program in force is still being sent, so this PAT is a second
			// sender's on the same input. Following each PAT in turn spliced the two
			// into one track every PSI interval, and the splice's misplaced IDRs
			// took the channel off air for good (dev-737). The sender already followed
			// keeps the input until its PMT goes as quiet as MaxArrivalSilence says
			// a live input cannot.
			s.announceOnce("second-program",
				"a PAT names another program while the one followed is still being sent; keeping the one followed",
				"followed", s.pmtPID, "announced", chosen.PMTPID)
			continue
		}
		s.listed = make(map[int]bool, len(parsed.Programs))
		for _, p := range parsed.Programs {
			s.listed[p.Number] = true
		}
		if s.program != chosen.Number {
			// A different program is being followed, so everything the service
			// information said is about a service this session is no longer on.
			// Keeping it would leave a neighbour's name on an operator's screen
			// with nothing to say it had moved (DEMUX-6).
			s.program = chosen.Number
			s.service, s.haveService = ServiceInfo{}, false
			s.present, s.havePresent = ProgrammeInfo{}, false
			s.following, s.haveFollowing = ProgrammeInfo{}, false
		}
		if s.pmtPID != chosen.PMTPID {
			s.pmt.Reset()
			s.pmtPID, s.pmtVersion, s.havePMT = chosen.PMTPID, -1, false
		}
	}
	return err
}

func (s *Session) feedPMT(payload []byte, start bool, arrival time.Time) error {
	sections, err := s.pmt.Add(payload, start)
	for _, section := range sections {
		parsed, parseErr := psi.ParsePMT(section, s.limits.MaxPIDsPerProgram)
		if parseErr != nil {
			err = errors.Join(err, parseErr)
			continue
		}
		if !parsed.Current {
			// A next-in-force section describes what will be, not what is.
			continue
		}
		if parsed.ProgramNumber != s.program && s.listed[parsed.ProgramNumber] {
			// Several programs may share one PMT PID (13818-1); the section of
			// another program the PAT lists is skipped, as SDT and EIT sections are.
			// A number the PAT does not list is a mislabelled encoder's, adopted.
			continue
		}
		if s.havePMT && int(parsed.Version) == s.pmtVersion && s.sameStreams(parsed) {
			// A repeat. The streams are compared as well as the version because an
			// encoder restarted onto other PIDs starts again at the version the old
			// one had, and a version-only check never followed it (dev-846).
			continue
		}
		if pid, sending := s.withdrawsASendingTrack(parsed, arrival); sending {
			// Two senders on one PMT PID with other elementary PIDs: following each
			// PMT in turn moved every track between them each PSI interval, the
			// splice dev-737 took off air when the PMT PIDs differed. A track keeps the
			// PID it is bound to until that PID goes as quiet as MaxArrivalSilence
			// says a live input cannot.
			s.announceOnce("second-pmt",
				"a PMT withdraws a stream a track is bound to while it is still being sent; keeping the one followed",
				"pmtPID", s.pmtPID, "pid", pid)
			continue
		}
		switch {
		case !s.havePMT:
		case int(parsed.Version) == s.pmtVersion:
			s.announceOnce("pmt-streams",
				"the PMT's streams changed at the same version", "version", s.pmtVersion)
		default:
			s.announceOnce("pmt-version",
				"the PMT version changed", "from", s.pmtVersion, "to", int(parsed.Version))
		}
		s.adopt(parsed)
	}
	return err
}

// sameStreams reports whether a PMT announces exactly the streams in force: the
// same PIDs, each carrying what it carries now.
func (s *Session) sameStreams(pmt psi.PMT) bool {
	if len(pmt.Streams) != len(s.streams) {
		return false
	}
	for _, announced := range pmt.Streams {
		st, held := s.streams[announced.PID]
		if !held {
			return false
		}
		if st.what != recognize(announced) {
			return false
		}
	}
	return true
}

// recognize is what an announced stream carries, with a stream type no codec
// claims named by its number.
func recognize(announced psi.Stream) recognized {
	what, known := classify(announced.StreamType, announced.Descriptors)
	if !known {
		what = recognized{
			Name: fmt.Sprintf("stream type 0x%02x", announced.StreamType),
			Kind: KindData,
		}
	}
	return what
}

// withdrawsASendingTrack names a PID a declared track is bound to that a PMT no
// longer announces while packets are still arriving on it.
func (s *Session) withdrawsASendingTrack(pmt psi.PMT, arrival time.Time) (int, bool) {
	for _, pid := range s.sortedStreamPIDs() {
		st := s.streams[pid]
		if st.track == "" || st.arrived.IsZero() || arrival.Sub(st.arrived) > MaxArrivalSilence {
			continue
		}
		if !slices.ContainsFunc(pmt.Streams, func(announced psi.Stream) bool { return announced.PID == pid }) {
			return pid, true
		}
	}
	return 0, false
}

// adopt rebuilds the PID map from a PMT section.
//
// Streams that keep their PID and their kind keep their parsing state: a PMT is
// repeated every hundred milliseconds in a well-formed feed, and rebuilding a
// PES assembler each time would cut every access unit that happened to straddle
// one.
func (s *Session) adopt(pmt psi.PMT) {
	if pmt.PCRPID != s.pcrPID {
		s.havePCR = false
	}
	s.pmtVersion, s.havePMT, s.pcrPID = int(pmt.Version), true, pmt.PCRPID

	next := make(map[int]*stream, len(pmt.Streams))
	for _, announced := range pmt.Streams {
		what := recognize(announced)
		if existing, held := s.streams[announced.PID]; held && existing.what == what {
			next[announced.PID] = existing
			existing.track = ""
			continue
		}
		next[announced.PID] = &stream{pid: announced.PID, what: what}
		if announced.StreamType == typeSCTE35 {
			next[announced.PID].cues = psi.NewAccumulator(s.limits.MaxCueSectionLen)
		}
	}
	s.streams = next

	s.bind(pmt)
	s.describe(pmt)
}

// bind maps declared tracks onto announced PIDs.
//
// By kind, in the order the operator declared them against the order the PMT
// announced them, with a pid selector overriding. Kind rather than PID because a
// PID is encoder-assigned plumbing and a PMT remap is a stream event the demux has
// to tolerate — making it a config error would turn a routine encoder restart into
// an operator's problem.
func (s *Session) bind(pmt psi.PMT) {
	taken := map[int]bool{}

	for _, track := range s.options.Tracks {
		if track.PID == nil {
			continue
		}
		st, announced := s.streams[*track.PID]
		if !announced {
			s.announceOnce("pinned-pid-absent-"+string(track.ID),
				"the PID this track is pinned to is not in the PMT",
				"track", string(track.ID), "pid", *track.PID)
			continue
		}
		if st.what.Kind != track.Kind {
			s.announceOnce("pinned-pid-kind-"+string(track.ID),
				"the PID this track is pinned to carries the wrong kind",
				"track", string(track.ID), "pid", *track.PID,
				"declared", string(track.Kind), "found", st.what.Name)
			continue
		}
		s.attach(st, track)
		taken[st.pid] = true
	}

	for _, track := range s.options.Tracks {
		if track.PID != nil {
			continue
		}
		matched := false
		for _, pid := range sortedPIDs(pmt) {
			st, announced := s.streams[pid]
			if !announced || taken[pid] || st.what.Kind != track.Kind {
				continue
			}
			s.attach(st, track)
			taken[pid] = true
			matched = true
			break
		}
		if !matched {
			s.announceOnce("track-unmatched-"+string(track.ID),
				"no elementary stream of this track's kind is left to map it to",
				"track", string(track.ID), "kind", string(track.Kind))
		}
	}
}

// attach gives a stream its track and the parser its codec needs, or records that
// there is none.
func (s *Session) attach(st *stream, track TrackBinding) {
	st.track = track.ID

	if track.Codec != "" && track.Codec != st.what.Codec {
		s.announceOnce("codec-mismatch-"+string(track.ID),
			"the stream's codec is not the one this track declares",
			"track", string(track.ID), "declared", track.Codec, "found", st.what.Name)
	}

	if st.parser != nil {
		return
	}
	switch st.what.Codec {
	case codecAVC:
		st.parser = es.NewAVC(s.limits.MaxNALU)
	case codecHEVC:
		st.parser = es.NewHEVC(s.limits.MaxNALU)
	case codecAAC:
		if st.what.Name != "AAC (ADTS)" {
			// LATM is a different framing behind the same codec identity, and a
			// framer that assumed ADTS would resynchronize on coded audio.
			break
		}
		st.parser = es.NewADTS(s.limits.MaxPESFrame)
	case codecAC3, codecEAC3:
		// One framer for both: the syntaxes share a syncframe shape and the
		// bitstream's own bsid decides which one each frame is, so a feed the
		// PMT mislabels still gets described as what it carries.
		st.parser = es.NewAC3(s.limits.MaxPESFrame)
	}
	if st.parser == nil {
		s.unsupportedOnce(st, track)
		return
	}
	st.assembler = pes.NewAssembler(s.limits.MaxPESFrame)
}

// unsupportedOnce names a codec this build detects and cannot package, once.
func (s *Session) unsupportedOnce(st *stream, track TrackBinding) {
	key := "unsupported-" + st.what.Name
	if s.announced[key] {
		return
	}
	s.announced[key] = true
	s.unsupported++
	s.log.Warn("this build detects this codec and cannot package it",
		"track", string(track.ID), "pid", st.pid, "codec", st.what.Name)
}

// UnsupportedCodecs is how many elementary streams this session has dropped for
// a codec this build does not package — one per stream, counted at the same
// place the line above is logged.
//
// It is read off the session rather than pushed through a reporter this package
// would have to be handed, which is FormatChanges' rule and for FormatChanges'
// reason: a second edge out of the demux would need its own lifetime and its own
// back-pressure answer to carry one integer. It is also why this package still
// knows nothing about doors — the fact here is "a track was dropped", and
// whether that is also a door's refusal is internal/ingest's translation to
// make (dev-191).
func (s *Session) UnsupportedCodecs() int { return s.unsupported }

// ContinuityDrops is how many frames in progress a continuity break discarded
// (dev-2279): the reset continuityBroken makes drops the open frame rather than
// splicing it, and this counts one per break that tore a frame, read off the
// session for UnsupportedCodecs' reason. It is a lower bound on frames lost: a
// lost packet that held a frame's start loses the frame held before it and the
// next one, and counts one. A break that found nothing in progress drops
// nothing here, and neither does an arrival gap's tear, which is the same reset
// for every PID and is counted by TearDrops.
func (s *Session) ContinuityDrops() int { return s.continuityDrops }

// TearDrops is how many frames in progress an arrival gap's tear discarded
// (dev-2286): one per declared track that held a frame when the input went silent
// for longer than MaxArrivalSilence. A video PES without a length is held until
// the next one starts, so almost every such silence drops the video track's last
// frame, complete or not. A counter that also jumps across the silence finds the
// frame already gone and counts nothing more at its continuity break.
func (s *Session) TearDrops() int { return s.tearDrops }

// describe says once what the input carries that no track claimed.
//
// Once, and then never: a teletext PID or a spare audio language riding a feed is
// normal, and a log line per second about it is how the line that matters gets
// missed.
func (s *Session) describe(pmt psi.PMT) {
	for _, pid := range sortedPIDs(pmt) {
		st := s.streams[pid]
		if st.cues != nil {
			s.announceOnce(fmt.Sprintf("cues-%d", pid),
				"this input carries SCTE-35 cues; the manifests state them", "pid", pid)
			continue
		}
		if st.track != "" {
			continue
		}
		s.announceOnce(fmt.Sprintf("unmapped-%d", pid),
			"this input carries an elementary stream no declared track claims; ignoring it",
			"pid", pid, "stream", st.what.Name)
	}
}

func (s *Session) feedElementary(
	pid int, payload []byte, start bool, arrival time.Time, discontinuity bool,
	pkt *packet.Packet, out *[]api.MediaUnit,
) error {
	st, announced := s.streams[pid]
	if announced {
		st.arrived = arrival
		if st.cues != nil {
			return s.feedCue(st, payload, start, discontinuity)
		}
	}
	if !announced || st.parser == nil {
		// Either the PMT has not arrived yet or nothing maps this PID. Both are
		// ordinary; neither is an error.
		return nil
	}

	// The PCR PID's latched indicator opens this PID's next frame: the
	// encoder's own word that its timeline breaks here, which travels apart from
	// the breaks this demuxer only detects (api.MediaUnit.SignalledDiscontinuity,
	// dev-1062) and joins them in Discontinuity.
	signalled := start && s.signalled[pid]
	if start {
		st.previous, st.started = st.started, arrival
		delete(s.signalled, pid)
		if st.what.Kind == KindVideo {
			s.sampleMuxDelay(payload)
		}
	}

	// The adaptation field's random_access_indicator is deliberately not read:
	// it is a transport-level hint an encoder may set on a packet carrying no
	// IDR, so api.MediaUnit.RandomAccess is derived from the bitstream instead
	// (an IDR slice for AVC, an IRAP unit for HEVC).
	frame, complete, err := st.assembler.Add(pes.Packet{
		Payload:       payload,
		Start:         start,
		Discontinuity: discontinuity || signalled,
		Signalled:     signalled,
	})
	if !complete {
		return err
	}
	return errors.Join(err, s.emit(st, frame, st.previous, out))
}

// emit turns one reassembled frame into access units on the declared track.
func (s *Session) emit(st *stream, frame pes.Frame, arrival time.Time, out *[]api.MediaUnit) error {
	first := len(*out)
	_, err := st.parser.Parse(frame, out)
	if err != nil {
		return err
	}

	broken := s.pending[st.pid]
	delete(s.pending, st.pid)
	s.rideOn(st, (*out)[first:])
	for i := first; i < len(*out); i++ {
		(*out)[i].TrackID = st.track
		(*out)[i].ArrivalTS = arrival
		if i == first {
			(*out)[i].Discontinuity = broken || frame.Discontinuity
			(*out)[i].SignalledDiscontinuity = frame.Signalled
		}
		if (*out)[i].ParamSets != nil {
			s.formatSeen[st.track]++
			if s.formatSeen[st.track] > 1 {
				s.log.Info("the parameter sets on this track changed",
					"track", string(st.track), "pid", st.pid, "epoch", s.formatSeen[st.track])
			}
		}
	}
	return nil
}

// FormatChanges is how many times a track's parameter sets changed after the first
// epoch. The opening declaration is not a change, which is what makes this a
// counter of encoder events rather than of channel starts.
func (s *Session) FormatChanges(track api.TrackID) int {
	if seen := s.formatSeen[track]; seen > 1 {
		return seen - 1
	}
	return 0
}

func (s *Session) announceOnce(key, message string, args ...any) {
	if s.announced[key] {
		return
	}
	s.announced[key] = true
	s.log.Info(message, args...)
}

func (s *Session) sortedStreamPIDs() []int {
	pids := make([]int, 0, len(s.streams))
	for pid := range s.streams {
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	return pids
}

// sortedPIDs is the PMT's announcement order reduced to a deterministic one.
//
// By PID rather than by position in the section, because a re-announcement is free
// to reorder the loop and a track set that depended on that order would be a track
// set that changed for no reason an operator could see.
func sortedPIDs(pmt psi.PMT) []int {
	pids := make([]int, 0, len(pmt.Streams))
	for _, stream := range pmt.Streams {
		pids = append(pids, stream.PID)
	}
	slices.Sort(pids)
	return pids
}
