//go:build live

package live

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/Eyevinn/hls-m3u8/m3u8"
)

// The cues this lane sends, each on its own GOP after the first IDR the relay saw
// once it began: a break of two GOPs on splice_insert, whose two ends name IDRs,
// and a placement opportunity whose start names a picture inside a GOP.
const (
	cuePID        = 0x1F0
	cueOutGOP     = 4
	cueInGOP      = 6
	cueInsideGOP  = 7
	cueInside     = 400 * time.Millisecond
	cueRepeats    = 3
	ticksPerGOP   = 2 * 90000
	cueBreakTicks = (cueInGOP - cueOutGOP) * ticksPerGOP
)

// TestTheCuesOfALiveFeedAreInBothManifests is AD-1, AD-3 and AD-4 on a running
// node: an SCTE-35 PID appears in the PMT of a feed that is on air, its cues are
// announced seconds ahead and sent three times, and both protocols state each
// once, at the instant of the picture it names.
//
// The sections are written here (cueRelay) and not by the package that reads them.
// That internal/ads reads what another encoder writes is its own unit tests', on
// TSDuck's sections.
func TestTheCuesOfALiveFeedAreInBothManifests(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "a-main")
	relay := &cueRelay{}
	h.taps["hi"].rewrite(relay.edit)

	// Until the last cue's splice point is inside the listed media.
	var rows []timelineRecord
	h.WaitFor(40*time.Second, "three cues on the timeline, the last behind the live edge", func() (bool, string, error) {
		rows = recordsOfType(timelineRecords(t, h), "splice.cue")
		last := time.Time{}
		if len(rows) > 0 {
			last = payloadInstant(t, rows[len(rows)-1], "splice")
		}
		return len(rows) >= 3 && time.Since(last) > 6*time.Second, fmt.Sprintf("%d rows, the last splicing at %s", len(rows), last), nil
	})
	if len(rows) != 3 {
		t.Fatalf("the timeline holds %d cues, want 3: each was sent %d times", len(rows), cueRepeats)
	}

	// Where the pictures are, from the anchor the node logged and the PTS the
	// relay read: the node's arithmetic on the cue is not used.
	anchors := recordsOfType(timelineRecords(t, h), "interval.opened")
	anchor := anchors[len(anchors)-1].Payload["anchor"].(map[string]any)
	anchoredAt, err := time.Parse(time.RFC3339Nano, anchor["at"].(string))
	if err != nil {
		t.Fatalf("the anchor's instant: %v", err)
	}
	picture := func(pts int64) time.Time {
		// The anchor's PTS is in the Configuration's timescale, and the feed's is not.
		const timescale = 240000
		return anchoredAt.Add(time.Duration(pts*timescale/90000-int64(anchor["pts"].(float64))) * time.Second / timescale)
	}
	sent := relay.cues()
	for i, row := range rows {
		splice, announced := payloadInstant(t, row, "splice"), payloadInstant(t, row, "announced")
		if want := picture(sent[i].pts); splice.Sub(want).Abs() > time.Microsecond {
			t.Errorf("cue %d splices at %s, want its picture's instant %s", i, splice, want)
		}
		if ahead := splice.Sub(announced); ahead < 5*time.Second {
			t.Errorf("cue %d was announced %s ahead, want more than 5s: it was sent %d GOPs ahead", i, ahead, cueOutGOP)
		}
	}
	out, in, inside := picture(sent[0].pts), picture(sent[1].pts), picture(sent[2].pts)

	t.Run("hls", func(t *testing.T) {
		for _, track := range []string{"v1080", "a-main", "v1080-iframe"} {
			body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/"+track+".m3u8")
			if err != nil || status != 200 {
				t.Fatalf("%s: status %d, %v", track, status, err)
			}
			assertDateRanges(t, track, body, sent, out, in, inside)
		}
	})
	t.Run("dash", func(t *testing.T) {
		for _, document := range []string{"manifest.mpd", "timeline.mpd"} {
			body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/"+document)
			if err != nil || status != 200 {
				t.Fatalf("%s: status %d, %v", document, status, err)
			}
			assertEvents(t, document, body, sent, []time.Time{out, in, inside})
		}
	})
	h.Close()
}

// assertDateRanges reads a playlist with the reference parser. A break that names
// an IDR has to start where a segment does, and the tag has to be on that segment.
func assertDateRanges(t *testing.T, track string, body []byte, sent []sentCue, out, in, inside time.Time) {
	t.Helper()
	list, _, err := m3u8.DecodeFrom(bytes.NewReader(body), true)
	if err != nil {
		t.Fatalf("%s does not decode: %v\n%s", track, err, body)
	}
	var at time.Time
	starts := map[string][]time.Time{}
	for _, segment := range list.(*m3u8.MediaPlaylist).GetAllSegments() {
		if !segment.ProgramDateTime.IsZero() {
			at = segment.ProgramDateTime
		}
		for _, tag := range segment.SCTE35DateRanges {
			section := tag.SCTE35Out + tag.SCTE35In + tag.SCTE35Cmd
			starts[strings.ToLower(strings.TrimPrefix(section, "0x"))] = []time.Time{at, tag.StartDate}
			switch section := strings.TrimPrefix(tag.SCTE35In, "0x"); {
			case section != "" && (tag.Duration == nil || *tag.Duration != in.Sub(out).Seconds()):
				t.Errorf("%s: the break's return states duration %v, want %v", track, tag.Duration, in.Sub(out).Seconds())
			case section == "" && (tag.PlannedDuration == nil || *tag.PlannedDuration <= 0):
				t.Errorf("%s: the break's start states no planned duration", track)
			}
		}
		at = at.Add(time.Duration(segment.Duration * float64(time.Second)))
	}
	for i, want := range []struct{ segment, start time.Time }{
		{out, out}, {in, out}, {inside.Truncate(2 * time.Second), inside},
	} {
		got, stated := starts[hex.EncodeToString(sent[i].section)]
		if !stated {
			t.Errorf("%s states no date range for cue %d:\n%s", track, i, body)
			continue
		}
		if got[0].Sub(want.segment).Abs() > 25*time.Millisecond || !got[1].Equal(want.start) {
			t.Errorf("%s: cue %d is on the segment at %s with START-DATE %s, want %s and %s",
				track, i, got[0], got[1], want.segment, want.start)
		}
	}
}

func assertEvents(t *testing.T, document string, body []byte, sent []sentCue, want []time.Time) {
	t.Helper()
	parsed, err := mpd.MPDFromBytes(body)
	if err != nil {
		t.Fatalf("%s does not parse: %v", document, err)
	}
	var events []*mpd.EventType
	var timescale int64
	for _, period := range parsed.Periods {
		for _, stream := range period.EventStreams {
			events, timescale = append(events, stream.Events...), int64(*stream.Timescale)
		}
	}
	if len(events) != len(sent) {
		t.Fatalf("%s states %d events, want %d:\n%s", document, len(events), len(sent), body)
	}
	for i, event := range events {
		section, err := base64.StdEncoding.DecodeString(event.Signal.Binary.Value)
		if err != nil || !bytes.Equal(section, sent[i].section) {
			t.Errorf("%s: event %d carries %x (%v), want the section as sent, %x", document, i, section, err, sent[i].section)
		}
		at := time.Unix(int64(event.PresentationTime)/timescale, int64(event.PresentationTime)%timescale*int64(time.Second)/timescale)
		if at.Sub(want[i]).Abs() > time.Microsecond {
			t.Errorf("%s: event %d is at %s, want %s", document, i, at.UTC(), want[i].UTC())
		}
	}
}

// sentCue is one cue: its section, the PTS it names and when in the feed it goes.
type sentCue struct {
	section []byte
	pts     int64
	left    int
}

// cueRelay adds an SCTE-35 PID to the feed a tap forwards. It announces the PID in
// the PMT under a new version, and once it has seen an IDR it sends each cue with
// the video PES packets that follow.
type cueRelay struct {
	mu         sync.Mutex
	sent       []sentCue
	pmtPID     int
	continuity byte
}

func (r *cueRelay) cues() []sentCue { r.mu.Lock(); defer r.mu.Unlock(); return slices.Clone(r.sent) }

func (r *cueRelay) edit(datagram []byte) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	edited := make([]byte, 0, len(datagram)+188)
	for at := 0; at+188 <= len(datagram); at += 188 {
		packet := slices.Clone(datagram[at : at+188])
		pid := int(packet[1]&0x1F)<<8 | int(packet[2])
		opens := packet[1]&0x40 != 0
		switch {
		case pid == 0 && opens:
			// ffmpeg's PAT has one program, after the pointer field and the
			// section's eight fixed bytes.
			r.pmtPID = int(packet[4+1+10]&0x1F)<<8 | int(packet[4+1+11])
		case pid == r.pmtPID && pid != 0 && opens:
			packet = withCuePID(packet)
		}
		edited = append(edited, packet...)

		observed, isPES := mediaPESPTS(packet)
		if !isPES || observed.Kind != "video" {
			continue
		}
		randomAccess := packet[3]&0x20 != 0 && packet[4] > 0 && packet[5]&0x40 != 0
		if r.sent == nil && randomAccess {
			first := int64(observed.PTS90k)
			out, in := first+cueOutGOP*ticksPerGOP, first+cueInGOP*ticksPerGOP
			inside := first + cueInsideGOP*ticksPerGOP + cueInside.Milliseconds()*90
			r.sent = []sentCue{
				{spliceInsert(100, out, true, cueBreakTicks), out, cueRepeats},
				{spliceInsert(100, in, false, 0), in, cueRepeats},
				{placementStart(7, inside, ticksPerGOP), inside, cueRepeats},
			}
			continue // the first cue goes with the next picture
		}
		for i := range r.sent {
			if r.sent[i].left > 0 {
				r.sent[i].left--
				edited = append(edited, r.packet(r.sent[i].section)...)
				break
			}
		}
	}
	return edited
}

// packet is one section in one transport packet on the cue PID.
func (r *cueRelay) packet(section []byte) []byte {
	packet := bytes.Repeat([]byte{0xFF}, 188)
	copy(packet, []byte{0x47, 0x40 | cuePID>>8, cuePID & 0xFF, 0x10 | r.continuity, 0x00})
	r.continuity = (r.continuity + 1) & 0x0F
	copy(packet[5:], section)
	return packet
}

// withCuePID is a PMT packet with the cue PID announced: the CUEI registration in
// the program loop, one more stream of type 0x86, and the next version.
func withCuePID(packet []byte) []byte {
	section := packet[5:]
	length := int(section[1]&0x0F)<<8 | int(section[2])
	section = section[:3+length-4] // without the CRC
	programInfo := int(section[10]&0x0F)<<8 | int(section[11])

	next := append(slices.Clone(section[:12+programInfo]), 0x05, 0x04, 'C', 'U', 'E', 'I')
	next = append(next, section[12+programInfo:]...)
	next = append(next, 0x86, 0xE0|cuePID>>8, cuePID&0xFF, 0xF0, 0x00)
	next[5] = next[5]&0xC1 | (next[5]>>1+1)&0x1F<<1
	binary.BigEndian.PutUint16(next[10:], 0xF000|uint16(programInfo+6))
	binary.BigEndian.PutUint16(next[1:], 0xB000|uint16(len(next)-3+4))
	next = binary.BigEndian.AppendUint32(next, mpegCRC32(next))

	edited := bytes.Repeat([]byte{0xFF}, 188)
	copy(edited, packet[:5])
	copy(edited[5:], next)
	return edited
}

// spliceSection is a splice_info_section around one command and its descriptors.
func spliceSection(command byte, body, descriptors []byte) []byte {
	section := []byte{0xFC, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xFF, 0xF0 | byte(len(body)>>8), byte(len(body)), command}
	section = append(section, body...)
	section = binary.BigEndian.AppendUint16(section, uint16(len(descriptors)))
	section = append(section, descriptors...)
	binary.BigEndian.PutUint16(section[1:], 0x3000|uint16(len(section)-3+4))
	return binary.BigEndian.AppendUint32(section, mpegCRC32(section))
}

// spliceTime is a splice_time that states pts.
func spliceTime(pts int64) []byte {
	return binary.BigEndian.AppendUint32([]byte{0xFE | byte(pts>>32&1)}, uint32(pts))
}

// spliceInsert is a program splice of event id at pts, out of the network for
// duration ticks or back into it.
func spliceInsert(id uint32, pts int64, out bool, duration int64) []byte {
	body := append(binary.BigEndian.AppendUint32(nil, id), 0x7F)
	flags := byte(0x4F)
	if out {
		flags |= 0xA0 // out_of_network_indicator, duration_flag
	}
	body = append(append(body, flags), spliceTime(pts)...)
	if out {
		body = append(body, spliceTime(duration)...) // break_duration, auto_return set
	}
	return spliceSection(0x05, append(body, 0x00, 0x01, 0x00, 0x00), nil)
}

// placementStart is a time_signal with a Provider Placement Opportunity Start.
func placementStart(id uint32, pts, duration int64) []byte {
	descriptor := append([]byte("CUEI"), binary.BigEndian.AppendUint32(nil, id)...)
	descriptor = append(descriptor, 0x7F, 0xFF, byte(duration>>32))
	descriptor = binary.BigEndian.AppendUint32(descriptor, uint32(duration))
	descriptor = append(descriptor, 0x00, 0x00, 0x34, 0x01, 0x01)
	return spliceSection(0x06, spliceTime(pts), append([]byte{0x02, byte(len(descriptor))}, descriptor...))
}
