package ingest

import (
	"errors"
	"fmt"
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
	Marker      bool
	SSRC        uint32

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
		SSRC:        uint32(datagram[8])<<24 | uint32(datagram[9])<<16 | uint32(datagram[10])<<8 | uint32(datagram[11]),
		PayloadType: datagram[1] & 0x7F,
		Marker:      datagram[1]&0x80 != 0,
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
