package ingest

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The RTP fixed header, in house and not from pion (ING-2).
//
// The reason is proportion rather than principle: the whole of what M1 needs from
// RTP is twelve bytes of fixed header, an optional CSRC list, an optional extension
// header, and optional padding — about forty lines with every length field checked.
// A general RTP stack brings session management, SRTP, jitter buffers and a
// transitive dependency tree onto the path that reads adversarial datagrams off a
// multicast group, in exchange for code this file already contains.
const (
	// RTPHeaderSize is the fixed header: version, flags, sequence number,
	// timestamp, synchronization source.
	RTPHeaderSize = 12

	// RTPVersion is the only version this reads. A datagram claiming another is
	// not an RTP packet with an unknown feature, it is not an RTP packet.
	RTPVersion = 2

	// RTPPayloadTypeMP2T is MPEG-2 transport stream over RTP, on a 90 kHz clock
	// (RFC 3551). It is what a contribution feed sends and what a mis-declared
	// input will not have.
	RTPPayloadTypeMP2T = 33

	// RTPClockRate is MP2T's RFC 3551 timestamp frequency.
	RTPClockRate = 90000
)

// ErrNotRTP reports a datagram that is not an RTP packet. Named because a caller
// counts these rather than failing on them: on a multicast group anyone can send
// one, so a stray datagram is an ordinary event.
var ErrNotRTP = errors.New("ingest: not an RTP packet")

// RTPPacket is one depacketized datagram.
type RTPPacket struct {
	// Sequence is the 16-bit sequence number the reorder window works in. It
	// wraps, which is why the window compares differences rather than values.
	Sequence uint16

	// Timestamp is the media clock, 90 kHz for MPEG-2 TS. It is read and carried
	// rather than used: the transport's own clock is not the source's media time,
	// and TIME-8 keeps those apart.
	Timestamp uint32

	PayloadType uint8

	// SSRC identifies the sender. A new one is a new sender (RFC 3550 §8), which
	// is how the reorder window tells a restarted encoder from reordering.
	SSRC uint32

	// Payload is the transport-stream bytes, aliasing the datagram. The caller
	// owns the datagram, so a caller that keeps the payload copies it.
	Payload []byte
}

// Depacketize strips the RTP header from one datagram.
//
// Every length in the header is checked against the datagram before it is used,
// including the two that are easy to forget: the contributing-source count
// multiplies by four, and the extension header's length is counted in 32-bit words.
// A datagram that claims more than it carries is refused rather than truncated —
// silently shortening it would hand the demuxer a transport stream that begins in
// the middle of a packet.
//
// The payload type is reported and not enforced. A feed on a dynamic payload type
// is a configuration question and this is a parser; the caller says once that the
// type is not the one it expected, which is more useful than a datagram counter
// that only ever goes up.
func Depacketize(datagram []byte) (RTPPacket, error) {
	if len(datagram) < RTPHeaderSize {
		return RTPPacket{}, fmt.Errorf("%w: %d bytes is shorter than the fixed header", ErrNotRTP, len(datagram))
	}
	if version := datagram[0] >> 6; version != RTPVersion {
		return RTPPacket{}, fmt.Errorf("%w: it claims version %d", ErrNotRTP, version)
	}

	packet := RTPPacket{
		Sequence:    uint16(datagram[2])<<8 | uint16(datagram[3]),
		Timestamp:   uint32(datagram[4])<<24 | uint32(datagram[5])<<16 | uint32(datagram[6])<<8 | uint32(datagram[7]),
		PayloadType: datagram[1] & 0x7F,
		SSRC:        uint32(datagram[8])<<24 | uint32(datagram[9])<<16 | uint32(datagram[10])<<8 | uint32(datagram[11]),
	}

	offset := RTPHeaderSize + int(datagram[0]&0x0F)*4
	if offset > len(datagram) {
		return RTPPacket{}, fmt.Errorf("%w: %d contributing sources need %d bytes and %d arrived",
			ErrNotRTP, datagram[0]&0x0F, offset, len(datagram))
	}

	if datagram[0]&0x10 != 0 {
		// An extension header: two bytes of profile, two of length in 32-bit
		// words, then the words themselves.
		if offset+4 > len(datagram) {
			return RTPPacket{}, fmt.Errorf("%w: an extension header is declared and does not fit", ErrNotRTP)
		}
		words := int(datagram[offset+2])<<8 | int(datagram[offset+3])
		offset += 4 + words*4
		if offset > len(datagram) {
			return RTPPacket{}, fmt.Errorf("%w: an extension header of %d words needs %d bytes and %d arrived",
				ErrNotRTP, words, offset, len(datagram))
		}
	}

	end := len(datagram)
	if datagram[0]&0x20 != 0 {
		// Padding: the last byte counts itself and everything before it that is
		// padding.
		padding := int(datagram[end-1])
		if padding == 0 || end-padding < offset {
			return RTPPacket{}, fmt.Errorf("%w: %d bytes of padding do not fit in %d bytes of payload",
				ErrNotRTP, padding, end-offset)
		}
		end -= padding
	}

	packet.Payload = datagram[offset:end]
	return packet, nil
}

// rtpReader is ING-2's producer: the fixed header stripped, the interarrival
// jitter estimated, and the bounded reorder window ING-11 asks for.
//
// The window is here and in no other reader, which is FR-6's negative stated as
// a type: it belongs to the one transport that numbers its packets. An ordered
// transport gets no second window — SRT is ordered by TSBPD, RTMP and
// CMAF-Ingest by TCP — so newWindow(defaultWindow) has exactly one caller in the
// package and a reader that grew a second one would be paying for a recovery its
// transport has already performed.
//
// Everything in it is per session, and a session is not a sender. A redial
// builds a new reader, but on a bound UDP socket a sender that restarts causes
// no redial at all, so the window tells a new sender from reordering itself, by
// SSRC and by how far the sequence jumped (window.probation, #294).
type rtpReader struct {
	*datagramSocket

	window *window

	// released is what the last socket read freed from the window, queued
	// because ReadDatagram hands over one datagram per call: a read that closed
	// a gap releases a run of them, and the branch above must not learn that
	// any reordering happened.
	released [][]byte

	// arrival is the instant of the read that released the queue. Every
	// datagram in it carries that instant, which is the arrival the pre-seam
	// branch stamped a late-released datagram with too.
	arrival time.Time

	// The RFC 3550 interarrival-jitter estimator's state.
	lastArrival   time.Time
	lastTimestamp uint32
	haveTransit   bool
	jitter        float64

	once func(key, message string, args ...any)
	log  *slog.Logger
}

// ReadDatagram releases the next transport-stream payload, reading the socket as
// often as it has to.
//
// A datagram that is not RTP, or is RTP on the wrong payload type, is counted
// and named once and then does not exist: the loop reads again rather than
// returning an error, because on a multicast group a stray datagram from
// something else entirely is an ordinary event and not a reason to rebind the
// input. RTCP is the exception: it is the sender's own, so it is dropped before
// the meter and without a count or a name (isRTCP), once a sender report in it
// has given its one-way latency (senderReport).
func (r *rtpReader) ReadDatagram(ctx context.Context) ([]byte, time.Time, error) {
	for {
		if len(r.released) > 0 {
			payload := r.released[0]
			r.released = r.released[1:]
			return payload, r.arrival, nil
		}

		datagram, arrival, err := r.receive(ctx)
		if err != nil || datagram == nil {
			// A nil datagram with no error is the cancelled read: the socket
			// was closed by the context and there is nothing more to release.
			return nil, time.Time{}, err
		}
		if isRTCP(datagram) {
			r.senderReport(datagram, arrival)
			continue
		}
		r.meter(len(datagram), arrival)
		r.released, r.arrival = r.depacketize(datagram, arrival), arrival
	}
}

// depacketize turns one datagram into the payloads it released, which for RTP
// means stripping the header and passing the result through the bounded reorder
// window.
func (r *rtpReader) depacketize(datagram []byte, arrival time.Time) [][]byte {
	packet, err := Depacketize(datagram)
	if err != nil {
		r.report.Dropped(r.edge, 1)
		r.once("not-rtp", "a datagram on this input is not an RTP packet", "error", err)
		return nil
	}
	if packet.PayloadType != RTPPayloadTypeMP2T {
		r.report.Dropped(r.edge, 1)
		r.once("payload-type", "this input's RTP payload type is not MPEG-2 transport stream",
			"type", packet.PayloadType, "want", RTPPayloadTypeMP2T)
		return nil
	}
	resyncs := r.window.resyncs
	released, lost, recovered := r.window.add(packet.SSRC, packet.Sequence, packet.Payload)
	if r.window.resyncs != resyncs {
		// A new sender's RTP clock has nothing to do with the old one's, so the
		// estimator starts again rather than reading the jump as jitter.
		r.haveTransit = false
		r.log.Info("the RTP sender on this input changed; following the new one",
			"ssrc", packet.SSRC, "sequence", packet.Sequence)
	}
	if !r.window.probing(packet.SSRC, packet.Sequence) {
		r.observeJitter(packet.Timestamp, arrival)
	}
	r.report.Dropped(r.edge, lost)
	r.report.Reordered(r.input, recovered)
	return released
}

// isRTCP is RFC 5761 §4's test for an RTCP packet among RTP ones: version 2, at
// least the 8 bytes of an RTCP header, and a second byte of 192 to 223, the RTCP
// packet types (SR is 200, RR 201), which an RTP reading would take for a
// marker bit and a payload type of 64 to 95. Payload type 33, MPEG-2 transport
// stream, is a second byte of 33, or 161 with the marker set, and a dynamic
// type is 96 or more, so neither is caught.
//
// The RTP door drops such a packet without counting, naming or metering it. A
// sender's RTCP is the companion of the stream, not a stray: every RFC 3550
// sender sends it to the media port plus one, and one that multiplexes sends it
// to the media port itself, so an RTP input on either port receives it from a
// healthy encoder on a clean network (#797). Counted, it would climb
// ingest-demux and name a payload type the encoder never sent; metered, it
// would keep the arrival-age gauge young after the encoder stopped.
func isRTCP(datagram []byte) bool {
	return len(datagram) >= 8 && datagram[0]>>6 == RTPVersion && datagram[1] >= 192 && datagram[1] <= 223
}

// senderReport reports arrival less the sender's NTP time when an RTCP packet
// opens with a sender report (RFC 3550 §6.4.1: a compound packet's first is an
// SR or an RR). The SR's NTP timestamp is the sender's wall clock at the instant
// it sent the report, so the difference is the report's own transit under
// TIME-10's NTP-synced hosts. Anything else, a receiver report, a header whose
// length does not hold the sender info, a zero or a future NTP time, reports
// nothing and counts nothing (#1663's decision).
//
// Only an SR on the media port is seen: a sender that keeps RFC 3550's default
// sends its RTCP to the port above, which no input binds (rtcpport_test.go), so
// the user guide asks for RTCP multiplexed onto the media port (RFC 5761).
func (r *rtpReader) senderReport(datagram []byte, arrival time.Time) {
	const senderInfoEnd = 28 // header 4, SSRC 4, NTP 8, RTP time 4, counts 8
	length := (int(binary.BigEndian.Uint16(datagram[2:4])) + 1) * 4
	if datagram[1] != 200 || length < senderInfoEnd || length > len(datagram) {
		return
	}
	ntp := binary.BigEndian.Uint64(datagram[8:16])
	if latency, ok := oneWayLatency(arrival, ntp); ok {
		r.report.OneWayLatency(r.input, OneWayRTCPSR, latency)
	}
}

// observeJitter is RFC 3550's smoothed interarrival-jitter estimator. Transit is
// measured in the RTP clock domain so sender pacing and receiver arrival are
// compared without treating the RTP timestamp as media presentation time.
func (r *rtpReader) observeJitter(timestamp uint32, arrival time.Time) {
	if r.haveTransit {
		// Relative deltas are equivalent to subtracting two transit values and
		// avoid converting an epoch-sized Unix timestamp into 90 kHz ticks. The
		// int32 subtraction is the RTP timestamp's wrap-aware distance.
		arrivalDelta := float64(arrival.Sub(r.lastArrival)) * float64(RTPClockRate) / float64(time.Second)
		timestampDelta := float64(int32(timestamp - r.lastTimestamp))
		delta := arrivalDelta - timestampDelta
		if delta < 0 {
			delta = -delta
		}
		r.jitter += (delta - r.jitter) / 16
		r.report.IngestJitter(r.input,
			time.Duration(r.jitter*float64(time.Second)/float64(RTPClockRate)))
	}
	r.lastArrival = arrival
	r.lastTimestamp = timestamp
	r.haveTransit = true
}

// Depth is how many datagrams the window is holding, which on this transport is
// the reorder term of open_origin_queue_depth.
func (r *rtpReader) Depth() int { return r.window.depth() }

// dialRTP opens one RTP session.
func dialRTP(ctx context.Context, b *branch) (session, error) {
	socket, err := dialSocket(ctx, b)
	if err != nil {
		return nil, err
	}
	return b.tsSession(&rtpReader{
		datagramSocket: socket,
		window:         newWindow(defaultWindow),
		once:           b.once,
		log:            b.log,
	})
}

var (
	_ datagramReader   = (*rtpReader)(nil)
	_ constructor      = newRTPSource
	_ api.IngestSource = (*branch)(nil)
)

// newRTPSource is ING-2's constructor.
var newRTPSource = branchSource(dialRTP)

func init() { register(TransportRTP, newRTPSource) }
