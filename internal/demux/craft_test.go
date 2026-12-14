package demux

import (
	"bytes"
	"context"
	"errors"
	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Two fixtures ffmpeg cannot produce, per docs/internal/ffmpeg-references.md: a stream
// carrying SCTE-35 and teletext PIDs, and a PES packet whose declared length is a
// lie. They are built here in Go rather than committed as bytes, deliberately — a
// committed blob nobody can regenerate is exactly the unreproducible fixture the
// ffmpeg reference document exists to prevent, and a table-driven builder is a
// thing a reviewer can read.

// The PIDs and stream types the crafted stream uses. They are the ones a real DVB
// multiplex uses, so the test exercises the same table a real feed would.
const (
	craftedPMTPID   = 0x1000
	craftedVideoPID = 0x100
	craftedAudioPID = 0x101
	craftedSCTEPID  = 0x1F0
	craftedTTXPID   = 0x1F1

	streamTypeAVC        = 0x1B
	streamTypeAACADTS    = 0x0F
	streamTypeSCTE35     = 0x86
	streamTypePrivatePES = 0x06
	descriptorTeletext   = 0x56
)

func TestRecognizedButUnmappedPIDsAreLoggedOnceAndOtherwiseUntouched(t *testing.T) {
	log := &recordingHandler{}
	session, err := New(Options{
		Input: "crafted",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo},
			{ID: audioTrack, Kind: KindAudio},
		},
		Logger: slog.New(log),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	streams := []craftedStream{
		{Type: streamTypeAVC, PID: craftedVideoPID},
		{Type: streamTypeAACADTS, PID: craftedAudioPID},
		{Type: streamTypeSCTE35, PID: craftedSCTEPID},
		{Type: streamTypePrivatePES, PID: craftedTTXPID, Descriptors: []byte{descriptorTeletext, 0x00}},
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit

	// The program information is repeated, as a real feed repeats it. The point of
	// the repetition is that the log lines do not repeat with it.
	for round := range 20 {
		for _, pkt := range [][]byte{
			psiPacket(0, round&0x0F, patSection(1, craftedPMTPID)),
			psiPacket(craftedPMTPID, round&0x0F, pmtSection(1, 0, craftedVideoPID, streams)),
			// Payload on the unmapped PIDs. Whatever it is, nothing may come of
			// it: an SCTE-35 section and a teletext page are both things this
			// milestone names and does not carry.
			pesPacket(craftedSCTEPID, round&0x0F, true, []byte{0xFC, 0x30, 0x11, 0x00}),
			pesPacket(craftedTTXPID, round&0x0F, true, []byte{0x00, 0x00, 0x01, 0xBD, 0x00, 0x04, 0x80, 0x00, 0x00}),
		} {
			if err := session.Feed(pkt, arrival, &units); err != nil {
				t.Fatalf("round %d: feeding: %v", round, err)
			}
		}
	}

	if len(units) != 0 {
		t.Errorf("the unmapped PIDs produced %d access units; they must be ignored entirely", len(units))
	}

	for _, want := range []string{"SCTE-35", "teletext"} {
		if said := log.count(want); said != 1 {
			t.Errorf("the log names %s %d times over 20 repetitions of the program information, want once",
				want, said)
		}
	}
	if mapped := mappedTracks(session); mapped[videoTrack] != craftedVideoPID || mapped[audioTrack] != craftedAudioPID {
		t.Errorf("the declared tracks mapped to %v, want v720 on 0x%x and a-main on 0x%x",
			mapped, craftedVideoPID, craftedAudioPID)
	}
}

func TestAPESLengthThatLiesFailsAgainstTheBoundRatherThanAllocating(t *testing.T) {
	const bound = 4096

	session, err := New(Options{
		Input: "crafted",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo},
			{ID: audioTrack, Kind: KindAudio},
		},
		Limits: Limits{MaxPESFrame: bound},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	for _, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
			{Type: streamTypeAVC, PID: craftedVideoPID},
			{Type: streamTypeAACADTS, PID: craftedAudioPID},
		})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding the program information: %v", err)
		}
	}

	// A PES header claiming 64 KiB, followed by continuation packets that never
	// stop. The declared length is never allocated for and the accumulated bytes
	// are refused the moment they pass the bound.
	header := []byte{0x00, 0x00, 0x01, 0xE0, 0xFF, 0xFF, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	var failed error
	for i := range 200 {
		payload := header
		if i > 0 {
			payload = make([]byte, 184)
		}
		err := session.Feed(pesPacket(craftedVideoPID, i&0x0F, i == 0, payload), arrival, &units)
		if err != nil {
			failed = err
			break
		}
		if buffered := session.Buffered(); buffered > bound {
			t.Fatalf("the session holds %d bytes against a %d-byte bound", buffered, bound)
		}
	}

	if failed == nil {
		t.Fatal("200 continuation packets against a 4 KiB bound produced no error at all")
	}
	if !errors.Is(failed, pes.ErrFrameTooLarge) {
		t.Fatalf("the failure is %v, want one that is pes.ErrFrameTooLarge", failed)
	}
	if len(units) != 0 {
		t.Errorf("a frame that never completed produced %d access units", len(units))
	}
}

// TestAContinuityBreakMidPESDropsTheFrameRatherThanSplicingIt is the reset a
// jump in the counter makes (#282): the frame open across the break is
// dropped, the bytes after it are not appended to it, and the next PES is the
// only frame the track's parser is handed.
func TestAContinuityBreakMidPESDropsTheFrameRatherThanSplicingIt(t *testing.T) {
	session, err := New(Options{
		Input:  "crafted",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	for _, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
			{Type: streamTypeAVC, PID: craftedVideoPID},
		})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding the program information: %v", err)
		}
	}
	parser := &recordingParser{}
	session.streams[craftedVideoPID].parser = parser

	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	fill := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	for _, pkt := range [][]byte{
		pesPacket(craftedVideoPID, 0, true, append(slices.Clone(header), fill(0xAA)...)),
		pesPacket(craftedVideoPID, 1, false, fill(0xAA)),
		// Counter 2 is lost.
		pesPacket(craftedVideoPID, 3, false, fill(0xBB)),
		pesPacket(craftedVideoPID, 4, true, append(slices.Clone(header), fill(0xCC)...)),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding the elementary stream: %v", err)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatalf("flushing: %v", err)
	}

	if len(parser.frames) != 1 || !bytes.Equal(parser.frames[0], fill(0xCC)) {
		t.Fatalf("the parser was handed %x, want only the PES after the break", parser.frames)
	}
}

// TestAContinuityBreakCountsTheFrameItDrops is #2279: the frame the reset above
// drops is counted, once, and a break that finds no frame in progress counts
// nothing, because it dropped nothing.
func TestAContinuityBreakCountsTheFrameItDrops(t *testing.T) {
	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	fill := bytes.Repeat([]byte{0xAA}, 32)
	opening := append(slices.Clone(header), fill...)
	for _, tc := range []struct {
		name    string
		packets [][]byte
		want    int
	}{
		{"one counter lost mid-PES", [][]byte{
			pesPacket(craftedVideoPID, 0, true, opening),
			pesPacket(craftedVideoPID, 1, false, fill),
			pesPacket(craftedVideoPID, 3, false, fill),
			pesPacket(craftedVideoPID, 4, true, opening),
		}, 1},
		{"control: one counter lost before any PES start", [][]byte{
			pesPacket(craftedVideoPID, 0, false, fill),
			pesPacket(craftedVideoPID, 2, false, fill),
			pesPacket(craftedVideoPID, 3, true, opening),
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := New(Options{
				Input:  "crafted",
				Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
			})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}
			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			program := [][]byte{
				psiPacket(0, 0, patSection(1, craftedPMTPID)),
				psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
					{Type: streamTypeAVC, PID: craftedVideoPID},
				})),
			}
			for _, pkt := range program {
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding the program information: %v", err)
				}
			}
			session.streams[craftedVideoPID].parser = &recordingParser{}
			for _, pkt := range tc.packets {
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding the elementary stream: %v", err)
				}
			}
			if got := session.ContinuityDrops(); got != tc.want {
				t.Errorf("the session counted %d frames dropped at a continuity break, want %d", got, tc.want)
			}
		})
	}
}

// TestAnArrivalGapCountsTheFrameItDrops is #2286: the tear an input's silence
// makes drops the frame in progress on each declared track, and counts it once,
// whether or not the counter also jumps across the silence. A silence that finds
// no frame in progress counts nothing, and a pause shorter than the bound tears
// nothing.
func TestAnArrivalGapCountsTheFrameItDrops(t *testing.T) {
	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	fill := bytes.Repeat([]byte{0xAA}, 32)
	opening := append(slices.Clone(header), fill...)
	type fed struct {
		pkt   []byte
		after time.Duration
	}
	for _, tc := range []struct {
		name    string
		packets []fed
		want    int
	}{
		{"a silence mid-PES, the counter unbroken", []fed{
			{pesPacket(craftedVideoPID, 0, true, opening), 0},
			{pesPacket(craftedVideoPID, 1, false, fill), 0},
			{pesPacket(craftedVideoPID, 2, false, fill), 2 * MaxArrivalSilence},
			{pesPacket(craftedVideoPID, 3, true, opening), 0},
		}, 1},
		{"a silence mid-PES, the counter jumping across it", []fed{
			{pesPacket(craftedVideoPID, 0, true, opening), 0},
			{pesPacket(craftedVideoPID, 1, false, fill), 0},
			{pesPacket(craftedVideoPID, 9, true, opening), 2 * MaxArrivalSilence},
		}, 1},
		{"control: a silence before any PES start", []fed{
			{pesPacket(craftedVideoPID, 0, false, fill), 0},
			{pesPacket(craftedVideoPID, 1, false, fill), 2 * MaxArrivalSilence},
			{pesPacket(craftedVideoPID, 2, true, opening), 0},
		}, 0},
		{"control: a pause within the bound", []fed{
			{pesPacket(craftedVideoPID, 0, true, opening), 0},
			{pesPacket(craftedVideoPID, 1, false, fill), MaxArrivalSilence / 2},
			{pesPacket(craftedVideoPID, 2, true, opening), 0},
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := New(Options{
				Input:  "crafted",
				Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
			})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}
			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			program := [][]byte{
				psiPacket(0, 0, patSection(1, craftedPMTPID)),
				psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
					{Type: streamTypeAVC, PID: craftedVideoPID},
				})),
			}
			for _, pkt := range program {
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding the program information: %v", err)
				}
			}
			session.streams[craftedVideoPID].parser = &recordingParser{}
			for _, p := range tc.packets {
				arrival = arrival.Add(p.after)
				if err := session.Feed(p.pkt, arrival, &units); err != nil {
					t.Fatalf("feeding the elementary stream: %v", err)
				}
			}
			if got := session.TearDrops(); got != tc.want {
				t.Errorf("the session counted %d frames dropped at an arrival gap, want %d", got, tc.want)
			}
			if got := session.ContinuityDrops(); got != 0 {
				t.Errorf("the session counted %d frames dropped at a continuity break, want 0: the tear "+
					"already dropped and counted them", got)
			}
		})
	}
}

// recordingParser keeps every frame it is handed and emits nothing.
type recordingParser struct{ frames [][]byte }

func (p *recordingParser) Parse(frame pes.Frame, _ *[]api.MediaUnit) (*api.ParamSets, error) {
	p.frames = append(p.frames, frame.Payload)
	return nil, nil
}

// craftedStream is one elementary stream a crafted PMT announces.
type craftedStream struct {
	Type        uint8
	PID         int
	Descriptors []byte
}

// patSection builds a PAT announcing one program.
//
// The four zero bytes where the CRC goes are stamped with the real one by
// section: this demuxer verifies section CRCs, so a fixture carrying a wrong one
// is a fixture the demuxer is right to reject.
func patSection(program, pmtPID int) []byte {
	body := []byte{
		0x00, 0x01, // transport_stream_id
		0xC1, // version 0, current
		0x00, // section_number
		0x00, // last_section_number
		byte(program >> 8), byte(program),
		0xE0 | byte(pmtPID>>8), byte(pmtPID),
		0x00, 0x00, 0x00, 0x00, // CRC_32
	}
	return section(0x00, body)
}

// pmtSection builds a PMT for one program.
func pmtSection(program, version, pcrPID int, streams []craftedStream) []byte {
	body := []byte{
		byte(program >> 8), byte(program),
		0xC1 | byte(version&0x1F)<<1,
		0x00, 0x00,
		0xE0 | byte(pcrPID>>8), byte(pcrPID),
		0xF0, 0x00, // program_info_length
	}
	for _, stream := range streams {
		body = append(body,
			stream.Type,
			0xE0|byte(stream.PID>>8), byte(stream.PID),
			0xF0|byte(len(stream.Descriptors)>>8), byte(len(stream.Descriptors)))
		body = append(body, stream.Descriptors...)
	}
	body = append(body, 0x00, 0x00, 0x00, 0x00) // CRC_32
	return section(0x02, body)
}

// section prefixes a table id and the section length its body implies, then
// stamps the section's own CRC-32 over the four zero bytes every body above ends
// with. Computing it here rather than in each builder is what keeps a fixture's
// bytes about the fixture: nothing that constructs a section has to think about
// the checksum, and none of them can forget it.
func section(tableID byte, body []byte) []byte {
	out := []byte{tableID, 0xB0 | byte(len(body)>>8), byte(len(body))}
	out = append(out, body...)

	crc := psi.CRC32(out[:len(out)-4])
	copy(out[len(out)-4:], []byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)})
	return out
}

// psiPacket wraps one section in a transport packet: the pointer field first,
// because a section area begins where the payload begins, and 0xFF stuffing after
// the section, because that is what the format says follows one.
func psiPacket(pid, cc int, body []byte) []byte {
	pkt := transportHeader(pid, cc, true)
	payload := append([]byte{0x00}, body...)
	if len(payload) > payloadRoom {
		payload = payload[:payloadRoom]
	}
	copy(pkt[headerLen:], payload)
	for i := headerLen + len(payload); i < PacketSize; i++ {
		pkt[i] = 0xFF
	}
	return pkt
}

// sectionPackets splits one section over as many transport packets as it takes,
// the pointer field in the first and 0xFF stuffing after the last.
func sectionPackets(pid int, body []byte) [][]byte {
	payload := append([]byte{0x00}, body...)
	var packets [][]byte
	for cc := 0; len(payload) > 0; cc++ {
		n := min(len(payload), payloadRoom)
		pkt := transportHeader(pid, cc, cc == 0)
		copy(pkt[headerLen:], payload[:n])
		for i := headerLen + n; i < PacketSize; i++ {
			pkt[i] = 0xFF
		}
		packets = append(packets, pkt)
		payload = payload[n:]
	}
	return packets
}

// pesPacket wraps arbitrary payload bytes in a transport packet.
//
// A short payload is pushed to the end of the packet and the room in front of it
// is taken by an adaptation field, which is what a real muxer does with the same
// problem: zero-padding in front would be read as coded bytes.
func pesPacket(pid, cc int, start bool, payload []byte) []byte {
	pkt := transportHeader(pid, cc, start)
	if len(payload) > payloadRoom {
		payload = payload[:payloadRoom]
	}

	if stuffing := payloadRoom - len(payload); stuffing > 0 {
		pkt[3] |= 0x20
		pkt[headerLen] = byte(stuffing - 1)
		for i := headerLen + 2; i < headerLen+stuffing; i++ {
			pkt[i] = 0xFF
		}
	}
	copy(pkt[PacketSize-len(payload):], payload)
	return pkt
}

const (
	headerLen   = 4
	payloadRoom = PacketSize - headerLen
)

func transportHeader(pid, cc int, start bool) []byte {
	pkt := make([]byte, PacketSize)
	pkt[0] = 0x47
	pkt[1] = byte(pid >> 8)
	if start {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid)
	pkt[3] = 0x10 | byte(cc&0x0F)
	return pkt
}

// recordingHandler collects log records so a test can assert that something was
// said once rather than every time it was seen.
type recordingHandler struct {
	mu   sync.Mutex
	said []string
}

func (h *recordingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordingHandler) Handle(_ context.Context, record slog.Record) error {
	var line strings.Builder
	line.WriteString(record.Message)
	record.Attrs(func(attr slog.Attr) bool {
		line.WriteString(" " + attr.String())
		return true
	})

	h.mu.Lock()
	defer h.mu.Unlock()
	h.said = append(h.said, line.String())
	return nil
}

func (h *recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordingHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordingHandler) count(substring string) int {
	h.mu.Lock()
	defer h.mu.Unlock()

	seen := 0
	for _, line := range h.said {
		if strings.Contains(line, substring) {
			seen++
		}
	}
	return seen
}
