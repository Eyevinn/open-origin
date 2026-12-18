//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// MON-5 end to end: a real stream's service information reaching /api/streams,
// and the channel's planned schedule, not the stream's EIT, as its now/next
// (MON-5 as amended for epic #1291, #1294).
//
// **What is real here and what is not.** The SDT is real. ffmpeg's mpegts muxer
// emits one every half second with no persuading — that is where "Service01" and
// "FFmpeg" below come from, and they are asserted verbatim rather than
// configured, so a change in what the producer publishes fails this test instead
// of passing it quietly. The EIT is synthesised: ffmpeg emits no EIT at all, and
// no capture in this repository carries one (issue #42), so the present/following
// pair is crafted here and injected onto the same input port. What that buys is
// still an end-to-end assertion — the section is reassembled by the running
// node's demux from real transport packets off a real socket, not handed to a
// parser — but the bytes were written by this file, and a reader should know it.
// It is injected so that it can be ignored: the channel declares no schedule, so
// its now/next is the hourly default's, whatever the EIT says.
//
// The five-second bound is the acceptance criterion's. It is generous against
// the tables' own cadence — ffmpeg repeats an SDT every 500 ms and the injector
// below every second — and that is deliberate: what is being asserted is that
// nothing between the socket and the response holds the fact back, not that a
// particular repetition arrives.

const (
	// injectedServiceID is ffmpeg's own default mpegts service id, which it uses
	// as the PAT's program_number and as the SDT's service_id alike. The EIT
	// injected below has to carry the same one or the node will correctly ignore
	// it as another service's schedule.
	injectedServiceID = 1

	injectedNowTitle  = "Live Service Test"
	injectedNextTitle = "What Comes After"
)

func TestServiceAndProgrammeReachTheStreamsAPI(t *testing.T) {
	h := newHarness(t, "ladder")

	// The EIT rides the same port ffmpeg's stream arrives on. Two senders to one
	// UDP socket is what a real multiplex looks like from the receiver's side,
	// and it is the only way to add a table to a stream whose producer will not
	// emit one.
	stop := injectEIT(t, h.ports.Hi)
	defer stop()

	waitForLive(t, h, "v1080", "a-main")

	var seen channelReadout
	h.WaitFor(5*time.Second, "service and programme on /api/streams",
		func() (bool, string, error) {
			readout, body, err := streamsChannel(h, "ladder")
			if err != nil {
				return false, body, err
			}
			seen = readout
			return readout.Service != nil && readout.Programme != nil &&
				readout.Programme.Now != nil && readout.Programme.Next != nil, body, nil
		})

	if seen.Service.ServiceID != injectedServiceID {
		t.Errorf("/api/streams reports service_id %d, want the one the PAT and SDT agree on, %d",
			seen.Service.ServiceID, injectedServiceID)
	}
	if seen.Service.Name != "Service01" || seen.Service.Provider != "FFmpeg" {
		t.Errorf("the SDT read as name=%q provider=%q, want ffmpeg's own Service01 / FFmpeg",
			seen.Service.Name, seen.Service.Provider)
	}
	if seen.Service.Stale {
		t.Error("a stream repeating its SDT twice a second is reported stale")
	}

	// The hourly default's now/next, read off the block's own instants so an
	// hour boundary between two reads cannot fail it: now is the UTC hour
	// observed_at falls in, titled "ladder HH:00", and next is the hour after.
	observed, err := time.Parse(time.RFC3339, seen.Programme.ObservedAt)
	if err != nil {
		t.Fatalf("observed_at %q: %v", seen.Programme.ObservedAt, err)
	}
	hour := observed.UTC().Truncate(time.Hour)
	for _, c := range []struct {
		name  string
		entry *programmeReadout
		from  time.Time
	}{{"now", seen.Programme.Now, hour}, {"next", seen.Programme.Next, hour.Add(time.Hour)}} {
		want := fmt.Sprintf("ladder %02d:00", c.from.Hour())
		if c.entry.Title != want || c.entry.Start != c.from.Format(time.RFC3339) {
			t.Errorf("%s is %q from %s, want the hourly default's %q from %s (the EIT says %q, %q)",
				c.name, c.entry.Title, c.entry.Start, want, c.from.Format(time.RFC3339),
				injectedNowTitle, injectedNextTitle)
		}
	}
	if seen.Programme.Stale {
		t.Error("the hourly default is reported stale")
	}

	// MON-12 on the running node rather than on a handler in a test: the same
	// process that just served these names in a body must not have turned any of
	// them into a series.
	metrics, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping the node: %v", err)
	}
	for _, text := range []string{"Service01", "FFmpeg", injectedNowTitle, injectedNextTitle} {
		if strings.Contains(string(metrics), text) {
			t.Errorf("%q reached /metrics; free text off the network is body content only", text)
		}
	}
	// The hourly default reads nothing and is never old (#1294).
	if age := `open_origin_schedule_age_seconds{channel="ladder"} 0`; !strings.Contains(string(metrics), age) {
		t.Errorf("/metrics does not carry %s", age)
	}
}

// --- the response, as much of it as this file reads -----------------------

type channelReadout struct {
	ID string `json:"id"`

	// Inputs is what the channel is ingesting, which this file does not read
	// and the contribution lanes do (#166). The rate fields are pointers
	// because only the datagram transports meter one, and a zero there would be
	// indistinguishable from a live input delivering nothing.
	Inputs []struct {
		Name              string   `json:"name"`
		Transport         string   `json:"transport"`
		Endpoint          string   `json:"endpoint"`
		TimelineInherited bool     `json:"timeline_inherited"`
		BitsPerSecond     *float64 `json:"bits_per_second"`
		SRTLatencyMS      *int64   `json:"srt_latency_ms"`
	} `json:"inputs"`

	Service *struct {
		ServiceID int    `json:"service_id"`
		Name      string `json:"name"`
		Provider  string `json:"provider"`
		Stale     bool   `json:"stale"`
	} `json:"service"`
	Programme *struct {
		Now        *programmeReadout `json:"now"`
		Next       *programmeReadout `json:"next"`
		ObservedAt string            `json:"observed_at"`
		Stale      bool              `json:"stale"`
	} `json:"programme"`
}

type programmeReadout struct {
	Title string `json:"title"`
	Start string `json:"start"`
}

func streamsChannel(h *Harness, id string) (channelReadout, string, error) {
	body, status, err := h.get(h.control, h.controlBase+"/api/streams")
	if err != nil {
		return channelReadout{}, string(body), err
	}
	if status != 200 {
		return channelReadout{}, string(body), fmt.Errorf("/api/streams status %d", status)
	}

	var response struct {
		Channels []channelReadout `json:"channels"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return channelReadout{}, string(body), err
	}
	for _, channel := range response.Channels {
		if channel.ID == id {
			return channel, string(body), nil
		}
	}
	return channelReadout{}, string(body), fmt.Errorf("no channel %q in /api/streams", id)
}

// --- the synthesised EIT --------------------------------------------------

// injectEIT sends a present/following pair to the node's input port once a
// second until the returned function is called.
//
// Once a second rather than once, because the point of the assertion is a
// readout a running node keeps current — a single section would leave the test
// unable to tell "the node read it" from "the node read it and then forgot".
func injectEIT(t *testing.T, port int) func() {
	t.Helper()

	conn, err := net.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		t.Fatalf("dialling the input port to inject an EIT: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer func() { _ = conn.Close() }()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()

		// One continuity counter for the PID, advanced per packet rather than per
		// round. Two packets sent back to back with the same counter are a
		// legal duplicate rather than a new section, and a stream that repeated
		// its counter every second would be telling the receiver something
		// about loss that had not happened.
		continuity := 0
		for {
			now := time.Now().UTC()
			for _, packet := range [][]byte{
				eitTSPacket(0, continuity,
					eitEventBytes(1, now.Add(-30*time.Minute), time.Hour, injectedNowTitle)),
				eitTSPacket(1, continuity+1,
					eitEventBytes(2, now.Add(30*time.Minute), time.Hour, injectedNextTitle)),
			} {
				_, _ = conn.Write(packet)
			}
			continuity += 2

			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() { close(done) }
}

// eitTSPacket wraps one EIT present/following section in a transport packet on
// PID 0x12, with the pointer field a section area starts with and 0xFF stuffing
// after it.
func eitTSPacket(sectionNumber, continuity int, event []byte) []byte {
	body := []byte{
		byte(injectedServiceID >> 8), byte(injectedServiceID),
		0xC1, // version 0, current
		byte(sectionNumber), 0x01,
		0x00, 0x01, // transport_stream_id
		0x00, 0x01, // original_network_id
		0x01, 0x4E, // segment_last_section_number, last_table_id
	}
	body = append(body, event...)
	body = append(body, 0, 0, 0, 0) // the CRC, filled in below

	section := []byte{0x4E, 0xB0 | byte(len(body)>>8), byte(len(body))}
	section = append(section, body...)
	crc := mpegCRC32(section[:len(section)-4])
	copy(section[len(section)-4:], []byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)})

	packet := make([]byte, 188)
	packet[0], packet[1], packet[2], packet[3] = 0x47, 0x40, 0x12, 0x10|byte(continuity&0x0F)
	packet[4] = 0x00 // the pointer field
	copy(packet[5:], section)
	for i := 5 + len(section); i < len(packet); i++ {
		packet[i] = 0xFF
	}
	return packet
}

// eitEventBytes builds one event loop entry with a short event descriptor. The
// title carries the 0x15 selector, so it is UTF-8 rather than the ISO 6937 the
// default table would read it as.
func eitEventBytes(id int, start time.Time, duration time.Duration, title string) []byte {
	name := append([]byte{0x15}, title...)
	descriptor := []byte{0x4D, 0x00, 'e', 'n', 'g', byte(len(name))}
	descriptor = append(descriptor, name...)
	descriptor = append(descriptor, 0x00) // an empty short description
	descriptor[1] = byte(len(descriptor) - 2)

	start = start.UTC().Truncate(time.Second)
	mjd := int(start.Truncate(24*time.Hour).
		Sub(time.Date(1858, time.November, 17, 0, 0, 0, 0, time.UTC)) / (24 * time.Hour))

	entry := []byte{
		byte(id >> 8), byte(id),
		byte(mjd >> 8), byte(mjd),
		bcdByte(start.Hour()), bcdByte(start.Minute()), bcdByte(start.Second()),
		bcdByte(int(duration.Hours())), bcdByte(int(duration.Minutes()) % 60),
		bcdByte(int(duration.Seconds()) % 60),
		0x80 | byte(len(descriptor)>>8), byte(len(descriptor)),
	}
	return append(entry, descriptor...)
}

func bcdByte(n int) byte { return byte(n/10<<4 | n%10) }

// mpegCRC32 is the checksum every PSI section carries. It is written out here
// rather than imported from internal/demux/psi because this package builds the
// stream the node reads, and a fixture that shared the parser's arithmetic could
// agree with it about a value they were both wrong about.
func mpegCRC32(section []byte) uint32 {
	crc := uint32(0xFFFFFFFF)
	for _, b := range section {
		crc ^= uint32(b) << 24
		for range 8 {
			if crc&0x80000000 != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}
