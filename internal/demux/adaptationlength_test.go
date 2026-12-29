package demux

import (
	"bytes"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// An adaptation field's flags byte exists only when its adaptation_field_length
// is above 0. A length of 0 is a single stuffing byte (ISO/IEC 13818-1
// §2.4.3.4), and the byte after it is payload. A muxer writes such a field
// whenever a PES packet's last transport packet is one byte short of full.
// gots reads the flags from byte 5 whatever the length says, so the session
// checks the length first (dev-1431). Read as flags, a payload byte of 0xF4 is a
// discontinuity_indicator and a PCR_flag. On the PCR PID that latched a
// signalled break for every declared track. A real ffmpeg feed got two of them
// in 12 s, each one restarting the GOP cadence measurement, so a 3 s GOP was
// refused at 18 s rather than 6 s.

// TestAZeroLengthAdaptationFieldCarriesNoFlags crafts one continuation packet on
// the PCR PID and reads the unit the next PES start opens. A zero-length field
// before 0xF4 signals nothing. A field that has a flags byte, with the indicator
// set, still signals: that is the guard's other side. The third row is HasPCR's
// half: a counter break on a zero-length field's packet is not a PCR packet's
// break, so the session does not announce one.
func TestAZeroLengthAdaptationFieldCarriesNoFlags(t *testing.T) {
	const misread = 0xF4 // discontinuity_indicator and PCR_flag, if read as flags
	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	zeroLength := func(cc int) []byte {
		payload := append([]byte{misread}, bytes.Repeat([]byte{0xAA}, payloadRoom-2)...)
		pkt := pesPacket(craftedVideoPID, cc, false, payload)
		if pkt[4] != 0 || pkt[5] != misread {
			t.Fatalf("the crafted packet's adaptation_field_length is %d and byte 5 is 0x%02x, want 0 and 0x%02x",
				pkt[4], pkt[5], misread)
		}
		return pkt
	}
	flagged := func(cc int) []byte {
		pkt := pesPacket(craftedVideoPID, cc, false, bytes.Repeat([]byte{0xAA}, 170))
		pkt[5] = 0x80 // discontinuity_indicator, in a field that has a flags byte
		return pkt
	}

	for _, tc := range []struct {
		name      string
		cc        int
		packet    func(cc int) []byte
		signalled bool
	}{
		{"a zero-length field before a payload byte 0xF4", 1, zeroLength, false},
		{"a field with a flags byte and the indicator set", 1, flagged, true},
		{"a zero-length field before 0xF4, after a counter break", 2, zeroLength, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &recordingHandler{}
			session, err := New(Options{
				Input:  "crafted",
				Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
				Logger: slog.New(log),
			})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}
			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			feed := func(pkt []byte) {
				t.Helper()
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding: %v", err)
				}
			}
			feed(psiPacket(0, 0, patSection(1, craftedPMTPID)))
			feed(psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
				{Type: streamTypeAVC, PID: craftedVideoPID},
			})))
			session.streams[craftedVideoPID].parser = &unitPerFrameParser{}

			feed(pesPacket(craftedVideoPID, 0, true, header))
			feed(tc.packet(tc.cc))
			// The next PES start opens the unit a latch marks; Flush closes it.
			feed(pesPacket(craftedVideoPID, tc.cc+1, true, append(slices.Clone(header), 0xCC)))
			if err := session.Flush(&units); err != nil {
				t.Fatalf("flushing: %v", err)
			}

			if len(units) == 0 {
				t.Fatalf("no unit came out, so nothing here is tested")
			}
			opened := units[len(units)-1]
			if opened.SignalledDiscontinuity != tc.signalled {
				t.Errorf("the unit opened after the packet has SignalledDiscontinuity %t, want %t",
					opened.SignalledDiscontinuity, tc.signalled)
			}
			if said := log.count("the program clock reference signalled a discontinuity"); said != 0 {
				t.Errorf("the session announced a PCR discontinuity %d times, want 0: the packet carries no PCR", said)
			}
		})
	}
}

// unitPerFrameParser emits one bare access unit per frame, so a test can read
// the flags the session stamps on it without a real bitstream.
type unitPerFrameParser struct{}

func (unitPerFrameParser) Parse(_ pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	*out = append(*out, api.MediaUnit{})
	return nil, nil
}
