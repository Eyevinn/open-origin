package ingest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

// Two RTCP packets as ffmpeg sends them (RFC 3550 §6.4): a sender report with no
// report blocks, 28 bytes, and a receiver report with none, 8. The source
// description follows a report in a compound packet.
var (
	rtcpSenderReport = []byte{
		0x80, 200, 0x00, 0x06, // version 2, SR, length 6 words
		0xDE, 0xAD, 0xBE, 0xEF, // SSRC
		0xEA, 0x1B, 0x2C, 0x3D, 0x00, 0x00, 0x00, 0x00, // NTP timestamp
		0x00, 0x01, 0x38, 0x80, // RTP timestamp
		0x00, 0x00, 0x01, 0x2C, // packet count
		0x00, 0x03, 0x70, 0x40, // octet count
	}
	rtcpReceiverReport = []byte{0x80, 201, 0x00, 0x01, 0xDE, 0xAD, 0xBE, 0xEF}
	rtcpSourceDesc     = []byte{
		0x81, 202, 0x00, 0x03, // version 2, one chunk, SDES, length 3 words
		0xDE, 0xAD, 0xBE, 0xEF, // SSRC
		0x01, 0x03, 'e', 'n', 'c', 0x00, 0x00, 0x00, // CNAME "enc", end, padding
	}
)

// TestTheRTPDoorIgnoresItsSendersRTCP is dev-797: an RTP sender's RTCP reaches the
// input on a multiplexed port, or on the next input's port when a broadcaster
// numbers its inputs one after another (RFC 3550 §11 sends it to port + 1). RFC
// 5761 §4 tells it from RTP by its second byte, and the door drops it before the
// arrival meter, uncounted and unnamed, where an RTP reading took it for payload
// type 72 and counted it on ingest-demux with a WARN. The payload-type rule is
// not widened: a dynamic type is still counted and named, and 33 with the marker
// set still passes.
//
// Each case sends its datagram and then one RTP packet on type 33, through the
// transport's own dial; the second reaching the demuxer says the first has been
// classified. The clock does not move, so the meter's window never closes and
// its open count is every datagram it saw.
func TestTheRTPDoorIgnoresItsSendersRTCP(t *testing.T) {
	marked := rtpDatagram(1, nullPacket())
	marked[1] |= 0x80
	dynamic := rtpDatagram(1, nullPacket())
	dynamic[1] = 96
	dynamicMarked := slices.Clone(dynamic)
	dynamicMarked[1] |= 0x80 // 224, one above RTCP's range

	for _, tc := range []struct {
		name      string
		datagram  []byte
		drops     int
		metered   int
		delivered int
		warning   string
	}{
		{"sender report", rtcpSenderReport, 0, 1, 1, ""},
		{"receiver report", rtcpReceiverReport, 0, 1, 1, ""},
		{"compound sender report and source description",
			append(slices.Clone(rtcpSenderReport), rtcpSourceDesc...), 0, 1, 1, ""},
		{"control: payload type 33 with the marker set", marked, 0, 2, 2, ""},
		{"control: a dynamic payload type", dynamic, 1, 2, 1, "type=96"},
		{"control: a dynamic payload type with the marker set", dynamicMarked, 1, 2, 1, "type=96"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recorder := &recordingReporter{}
			var logged bytes.Buffer
			b := &branch{
				input: InputSpec{
					Name:    "main",
					Address: Address{Transport: TransportRTP, Host: "127.0.0.1", Port: freePort(t)},
					Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
				},
				options: CompositeOptions{
					Clock: timing.NewScriptedClock(time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC)),
					Edge:  "ingest-demux",
				},
				report: report{to: recorder},
				log:    slog.New(slog.NewTextHandler(&logged, nil)),
				// The short-buffer WARN a stock Linux rmem_max draws is dev-2787's,
				// asserted in udp_test.go; this test counts RTCP's warnings.
				said:                  map[string]bool{"receive-buffer": true},
				reportedFormatChanges: map[api.TrackID]int{},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s, err := dialRTP(ctx, b)
			if err != nil {
				t.Fatalf("dialing: %v", err)
			}
			reader := s.(*tsSession).reader
			defer func() { _ = reader.Close() }()

			read := make(chan []byte, 2)
			go func() {
				defer close(read)
				for {
					datagram, _, err := reader.ReadDatagram(ctx)
					if err != nil || datagram == nil {
						return
					}
					read <- slices.Clone(datagram)
				}
			}()

			sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
			if err != nil {
				t.Fatalf("dialing the input: %v", err)
			}
			defer func() { _ = sender.Close() }()
			for _, datagram := range [][]byte{tc.datagram, rtpDatagram(2, nullPacket())} {
				if _, err := sender.Write(datagram); err != nil {
					t.Fatalf("sending: %v", err)
				}
			}

			for range tc.delivered {
				select {
				case <-read:
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("the type-33 packet sent last never reached the demuxer")
				}
			}
			cancel()
			for datagram := range read {
				t.Errorf("a %d-byte payload reached the demuxer beyond the %d expected", len(datagram), tc.delivered)
			}

			// The read goroutine has returned, so the meter and the log are ours.
			if got := recorder.dropped("ingest-demux"); got != tc.drops {
				t.Errorf("ingest-demux counted %d drops, want %d", got, tc.drops)
			}
			if got := meteredDatagrams(reader); got != tc.metered {
				t.Errorf("the arrival meter counted %d datagrams, want %d", got, tc.metered)
			}
			warned := strings.Contains(logged.String(), "level=WARN")
			if tc.warning == "" && warned {
				t.Errorf("the input logged a warning, want none:\n%s", logged.String())
			}
			if tc.warning != "" && (!warned || !strings.Contains(logged.String(), tc.warning)) {
				t.Errorf("the input did not warn naming %s:\n%s", tc.warning, logged.String())
			}
		})
	}
}

// senderReportAt is rtcpSenderReport stamped with the given NTP time.
func senderReportAt(ntp uint64) []byte {
	report := slices.Clone(rtcpSenderReport)
	binary.BigEndian.PutUint64(report[8:16], ntp)
	return report
}

// TestAnRTCPSenderReportGivesTheRTPInputsOneWayLatency is MON-17 on RTP
// (dev-1663): a sender report on the media port reports its arrival less the NTP
// time it carries, under source rtcp-sr. Nothing else does (dev-1663's decision:
// no sender report or no NTP sync, nothing): a zero stamp, a stamp ahead of the
// arrival, a receiver report as long as a sender report, and a sender report
// whose length does not hold the sender info. The arrival is the scripted
// clock less the report's real wait in the socket's queue (dev-2290), so the
// latency is half a second less at most as long as the test has run.
func TestAnRTCPSenderReportGivesTheRTPInputsOneWayLatency(t *testing.T) {
	clock := timing.NewScriptedClock(time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC))
	second := uint64(clock.Now().Unix()+ntpEpochOffset) << 32
	const half = 1 << 31 // half a second in the fraction's units

	truncated := senderReportAt(second - half)
	truncated[3] = 0x05 // six words long: no room for the counts
	truncated = truncated[:24]
	// A receiver report with one report block (RFC 3550 §6.4.2) is 32 bytes,
	// long enough to pass for a sender report. Its bytes 8 to 16, the block's
	// SSRC and loss counts, are written here as a past NTP time, so only the
	// payload type refuses it.
	receiverReport := make([]byte, 32)
	copy(receiverReport, []byte{0x81, 201, 0x00, 0x07, 0xDE, 0xAD, 0xBE, 0xEF})
	binary.BigEndian.PutUint64(receiverReport[8:16], second-2*half)

	recorder := &recordingReporter{}
	b := &branch{
		input: InputSpec{
			Name:    "main",
			Address: Address{Transport: TransportRTP, Host: "127.0.0.1", Port: freePort(t)},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		},
		options:               CompositeOptions{Clock: clock, Edge: "ingest-demux"},
		report:                report{to: recorder},
		log:                   slog.New(slog.DiscardHandler),
		said:                  map[string]bool{},
		reportedFormatChanges: map[api.TrackID]int{},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s, err := dialRTP(ctx, b)
	if err != nil {
		t.Fatalf("dialing: %v", err)
	}
	reader := s.(*tsSession).reader
	defer func() { _ = reader.Close() }()

	sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
	if err != nil {
		t.Fatalf("dialing the input: %v", err)
	}
	defer func() { _ = sender.Close() }()
	sent := time.Now()
	for _, datagram := range [][]byte{
		senderReportAt(0),
		senderReportAt(second + half),
		receiverReport,
		truncated,
		senderReportAt(second - half),
		rtpDatagram(1, nullPacket()),
	} {
		if _, err := sender.Write(datagram); err != nil {
			t.Fatalf("sending: %v", err)
		}
	}
	// The RTP packet sent last reaching the demuxer says every report before
	// it has been read.
	if _, _, err := reader.ReadDatagram(ctx); err != nil {
		t.Fatalf("reading: %v", err)
	}
	residency := time.Since(sent)

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	const want = 500 * time.Millisecond
	got := recorder.oneWay["main"][OneWayRTCPSR]
	if len(recorder.oneWay) != 1 || len(recorder.oneWay["main"]) != 1 || len(got) != 1 ||
		got[0] > want || got[0] < want-residency {
		t.Errorf("one-way latencies reported = %v, want only the stamped report's %v less at most %v",
			recorder.oneWay, want, residency)
	}
}

// TestAnNTPTimestampIsReadInItsEra is RFC 4330 §3's rollover: a seconds field
// with its top bit clear is after 2036-02-07, and a zero is no stamp at all.
func TestAnNTPTimestampIsReadInItsEra(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		ntp  uint64
		want time.Time
		ok   bool
	}{
		{0, time.Time{}, false},
		{uint64(0xE6000000) << 32, time.Unix(0xE6000000-ntpEpochOffset, 0), true},
		{1 << 32, time.Unix(1<<32+1-ntpEpochOffset, 0), true},
		{uint64(0xE6000000)<<32 | 1<<30, time.Unix(0xE6000000-ntpEpochOffset, int64(time.Second/4)), true},
	} {
		got, ok := ntpTime(tc.ntp)
		if ok != tc.ok || !got.Equal(tc.want) {
			t.Errorf("ntpTime(%#x) = %v, %t; want %v, %t", tc.ntp, got, ok, tc.want, tc.ok)
		}
	}
}
