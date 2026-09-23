package ingest

import (
	"bytes"
	"errors"
	"testing"
)

// rtpDatagram builds one RTP packet carrying payload.
func rtpDatagram(sequence uint16, payload []byte) []byte {
	header := []byte{
		0x80, RTPPayloadTypeMP2T,
		byte(sequence >> 8), byte(sequence),
		0x00, 0x01, 0x38, 0x80, // timestamp
		0xDE, 0xAD, 0xBE, 0xEF, // SSRC
	}
	return append(header, payload...)
}

func TestTheFixedHeaderIsStrippedAndTheSequenceIsRead(t *testing.T) {
	payload := bytes.Repeat([]byte{0x47}, 188)

	packet, err := Depacketize(rtpDatagram(4242, payload))
	if err != nil {
		t.Fatalf("depacketizing: %v", err)
	}
	if packet.Sequence != 4242 {
		t.Errorf("the sequence number is %d, want 4242", packet.Sequence)
	}
	if packet.PayloadType != RTPPayloadTypeMP2T {
		t.Errorf("the payload type is %d, want %d", packet.PayloadType, RTPPayloadTypeMP2T)
	}
	if packet.SSRC != 0xDEADBEEF {
		t.Errorf("the SSRC is %#x, want 0xdeadbeef", packet.SSRC)
	}
	if !bytes.Equal(packet.Payload, payload) {
		t.Errorf("the payload is %d bytes, want the %d that went in", len(packet.Payload), len(payload))
	}
}

func TestContributingSourcesAndAnExtensionHeaderAreSkipped(t *testing.T) {
	payload := []byte{0x47, 0x01, 0x02, 0x03}

	// Two contributing sources and a one-word extension header.
	datagram := []byte{
		0x92, RTPPayloadTypeMP2T, 0x00, 0x07,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x11, 0x11, 0x11, 0x11, // CSRC 1
		0x22, 0x22, 0x22, 0x22, // CSRC 2
		0xBE, 0xDE, 0x00, 0x01, // extension profile, one word
		0x33, 0x33, 0x33, 0x33, // the word
	}
	datagram = append(datagram, payload...)

	packet, err := Depacketize(datagram)
	if err != nil {
		t.Fatalf("depacketizing: %v", err)
	}
	if !bytes.Equal(packet.Payload, payload) {
		t.Errorf("the payload is %x, want %x", packet.Payload, payload)
	}
}

func TestPaddingIsRemoved(t *testing.T) {
	datagram := append(rtpDatagram(1, []byte{0x47, 0x01}), 0x00, 0x00, 0x03)
	datagram[0] |= 0x20 // padding

	packet, err := Depacketize(datagram)
	if err != nil {
		t.Fatalf("depacketizing: %v", err)
	}
	if !bytes.Equal(packet.Payload, []byte{0x47, 0x01}) {
		t.Errorf("the payload is %x, want 4701", packet.Payload)
	}
}

// TestALengthThatDoesNotFitIsRefusedRatherThanTruncated is the whole hostile-input
// posture of this file in one test. Silently shortening a datagram would hand the
// demuxer a transport stream that begins in the middle of a packet, which is worse
// than no datagram at all.
func TestALengthThatDoesNotFitIsRefusedRatherThanTruncated(t *testing.T) {
	cases := map[string][]byte{
		"shorter than the fixed header": {0x80, 0x21, 0x00, 0x01},
		"a version that is not two":     rtpDatagram(1, nil)[:12],
		"contributing sources that do not fit": append([]byte{0x8F, 0x21, 0x00, 0x01},
			bytes.Repeat([]byte{0x00}, 8)...),
		"an extension header that does not fit": {
			0x90, 0x21, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xBE, 0xDE,
		},
		"an extension longer than the datagram": {
			0x90, 0x21, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			0xBE, 0xDE, 0xFF, 0xFF,
		},
		"padding larger than the payload": {
			0xA0, 0x21, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x40,
		},
	}
	// The version case needs a version that is not two.
	versioned := rtpDatagram(1, []byte{0x47})
	versioned[0] = 0x40
	cases["a version that is not two"] = versioned

	for name, datagram := range cases {
		if _, err := Depacketize(datagram); !errors.Is(err, ErrNotRTP) {
			t.Errorf("%s: the error is %v, want one that is ErrNotRTP", name, err)
		}
	}
}

// FuzzRTPDepacketize is the transport-level target. The invariant is containment:
// whatever the header claims, the payload it hands back has to be a window inside
// the datagram that went in.
func FuzzRTPDepacketize(f *testing.F) {
	f.Add(rtpDatagram(1, bytes.Repeat([]byte{0x47}, 188)))
	f.Add(rtpDatagram(0xFFFF, nil))
	f.Add([]byte{0x90, 0x21, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xBE, 0xDE, 0xFF, 0xFF})
	f.Add([]byte{0xA0, 0x21, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xFF})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, datagram []byte) {
		packet, err := Depacketize(datagram)
		if err != nil {
			return
		}
		if len(packet.Payload) > len(datagram) {
			t.Fatalf("a %d-byte payload came out of a %d-byte datagram", len(packet.Payload), len(datagram))
		}
		if len(packet.Payload) > 0 && len(datagram) < RTPHeaderSize+len(packet.Payload) {
			t.Fatalf("a %d-byte payload plus a %d-byte header exceeds the %d-byte datagram",
				len(packet.Payload), RTPHeaderSize, len(datagram))
		}
	})
}
