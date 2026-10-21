package pes

import (
	"errors"
	"fmt"

	gotspes "github.com/Comcast/gots/v3/pes"
)

// defaultMaxFrame mirrors internal/demux's MaxPESFrame default. It is restated
// here rather than imported because internal/demux imports this package.
const defaultMaxFrame = 8 << 20

// ptsWrap is the modulus of a 33-bit MPEG-2 timestamp. A wrap is roughly every
// 26.5 hours on the 90 kHz clock, so it is not a rare event for a 24/7 channel;
// it is detected downstream, and named here because the values this package emits
// are inside this range by construction.
const ptsWrap = int64(1) << 33

// ErrFrameTooLarge reports a PES packet that exceeded its bound before a
// payload-unit start closed it. It is a named error because it is the one
// hostile-input outcome a caller may want to treat as "drop this frame and keep
// reading" rather than "fail the input".
var ErrFrameTooLarge = errors.New("pes: the frame exceeded its bound")

// Packet is one transport packet's contribution: the payload bytes, and the
// start and discontinuity flags that describe them.
//
// The flags ride along rather than being looked up later because they are
// properties of the packet that opened the frame, and by the time the frame is
// complete that packet is gone. The random_access_indicator is not carried: the
// demuxer deliberately does not read it (internal/demux/session.go).
type Packet struct {
	// Payload is the transport packet's payload — the adaptation field already
	// removed.
	Payload []byte

	// Start reports the payload-unit start indicator: this payload opens a new
	// PES packet.
	Start bool

	// Discontinuity is a break the caller marks on this packet: one it
	// detected (a continuity-counter break), or Signalled (DEMUX-1).
	Discontinuity bool

	// Signalled is the encoder's own word that its timeline breaks here, which
	// no lost packet raises (DEMUX-10). The caller passes the PCR PID's
	// discontinuity_indicator, latched for this PID's next PES start (#1124),
	// not this packet's own.
	Signalled bool
}

// Frame is one reassembled PES packet.
type Frame struct {
	// PTS and DTS are the source's own, on the 90 kHz clock, exactly as the
	// header stated them. DTS is PTS when the header carried only a PTS, which
	// is what the format means by omitting it.
	PTS, DTS int64

	// HasPTS reports whether the header carried a timestamp at all. A frame
	// without one continues its predecessor's timeline and the caller has to
	// derive its time; nothing here invents one.
	HasPTS bool

	// StreamID is the PES stream_id.
	StreamID uint8

	// Discontinuity and Signalled are the packet's that opened this frame.
	Discontinuity, Signalled bool

	// Payload is the PES packet's data — the header and its optional fields
	// removed. It is the assembler's buffer, not a copy, and it is valid until
	// the assembler closes its next frame: a caller that keeps any of it copies
	// it. The parsers in internal/demux/es all do, since each builds its access
	// units into memory of their own.
	Payload []byte
}

// Assembler reassembles the PES packets on one PID.
//
// It assembles at most one frame's worth of bytes. That is the bound: a frame is
// closed by the next payload-unit start, so the only way to grow the buffer is to
// send payload without ever starting a new packet — which is precisely the input
// MaxPESFrame refuses.
//
// It keeps two buffers and swaps them when a frame closes: the closed frame's
// payload stays in one while the next frame is assembled in the other. That is
// what lets a frame be handed out without copying it, at the cost of a frame's
// lifetime ending at the next close.
type Assembler struct {
	max int

	buf       []byte
	spare     []byte
	open      bool
	discont   bool
	signalled bool
}

// NewAssembler returns an assembler bounded by maxFrame bytes. Zero or less means
// the default bound.
func NewAssembler(maxFrame int) *Assembler {
	if maxFrame <= 0 {
		maxFrame = defaultMaxFrame
	}
	return &Assembler{max: maxFrame}
}

// Add feeds one transport packet's payload.
//
// It returns the frame the payload *closed*, not the frame it contributed to: a
// PES packet is complete when the next one starts, so a frame is always handed
// over one packet late. That is a property of the format rather than a choice, and
// it is why Flush exists — the last frame of a stream is closed by the stream
// ending.
func (a *Assembler) Add(p Packet) (Frame, bool, error) {
	if !p.Start {
		if !a.open {
			// Payload for a PES packet whose start this receiver never saw. At a
			// mid-stream join that is every packet until the first start bit, and
			// keeping it would hand out an access unit with its head missing.
			return Frame{}, false, nil
		}
		if err := a.append(p.Payload); err != nil {
			return Frame{}, false, err
		}
		return Frame{}, false, nil
	}

	frame, complete, err := a.close()

	a.buf, a.open = a.buf[:0], true
	a.discont, a.signalled = p.Discontinuity, p.Signalled
	if appendErr := a.append(p.Payload); appendErr != nil {
		// The new frame is already over its bound. The closed one is still good
		// and is handed over with the error beside it, because dropping a valid
		// frame to report a problem with the next one loses data twice.
		return frame, complete, appendErr
	}
	return frame, complete, err
}

// Flush closes whatever frame is open, for the end of a stream.
func (a *Assembler) Flush() (Frame, bool, error) {
	frame, complete, err := a.close()
	a.Reset()
	return frame, complete, err
}

// Reset drops the frame in progress. A continuity-counter break is a reason to
// call it: the bytes on either side of a lost packet are not one access unit, and
// packaging them as one would put a corrupt frame on the grid rather than a
// missing one.
func (a *Assembler) Reset() {
	a.buf, a.open, a.discont, a.signalled = a.buf[:0], false, false, false
}

// Buffered is how many bytes the frame in progress holds. It is the queue depth
// this layer can report.
func (a *Assembler) Buffered() int { return len(a.buf) }

func (a *Assembler) append(payload []byte) error {
	if len(a.buf)+len(payload) > a.max {
		held := len(a.buf) + len(payload)
		a.Reset()
		return fmt.Errorf("%w: %d bytes against a %d-byte bound", ErrFrameTooLarge, held, a.max)
	}
	a.buf = append(a.buf, payload...)
	return nil
}

// close parses the buffered bytes as one PES packet.
func (a *Assembler) close() (Frame, bool, error) {
	if !a.open || len(a.buf) == 0 {
		return Frame{}, false, nil
	}

	buf := a.buf
	a.open = false

	// The start code prefix is checked here rather than trusted, because
	// everything after it is read at fixed offsets: a payload that is not a PES
	// packet at all would otherwise be read as one with plausible-looking
	// timestamps.
	if len(buf) < 6 || buf[0] != 0x00 || buf[1] != 0x00 || buf[2] != 0x01 {
		return Frame{}, false, errors.New("pes: the frame does not begin with a packet start code prefix")
	}

	// A declared length of zero means "delimited by the next start", which is
	// the ordinary case for video. A non-zero length that disagrees with what
	// arrived is reported: it is either loss or a lie, and both are worth naming.
	declared := int(buf[4])<<8 | int(buf[5])
	if declared != 0 && declared+6 != len(buf) {
		return Frame{}, false, fmt.Errorf(
			"pes: the header declares a %d-byte packet but %d bytes arrived", declared+6, len(buf))
	}

	header, err := gotspes.NewPESHeader(buf)
	if err != nil {
		return Frame{}, false, fmt.Errorf("pes: reading the header: %w", err)
	}

	frame := Frame{
		StreamID:      header.StreamId(),
		Discontinuity: a.discont,
		Signalled:     a.signalled,
		HasPTS:        header.HasPTS(),
		Payload:       header.Data(),
	}
	if frame.HasPTS {
		frame.PTS = int64(header.PTS() % uint64(ptsWrap))
		frame.DTS = frame.PTS
		if header.HasDTS() {
			frame.DTS = int64(header.DTS() % uint64(ptsWrap))
		}
	}
	if len(frame.Payload) == 0 {
		// A PES packet with a header and no data is legal and carries nothing a
		// track can use. Reporting it as no frame keeps every consumer from
		// having to special-case an empty access unit.
		return Frame{}, false, nil
	}
	// header.Data aliases buf, so buf goes with the frame and the next frame
	// is assembled in the spare.
	a.buf, a.spare = a.spare[:0], buf
	return frame, true, nil
}
