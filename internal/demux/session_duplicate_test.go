package demux

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// withPCR returns a copy of a packet whose stuffing adaptation field (at least
// 7 bytes long here) carries a PCR with the given mark in it.
func withPCR(pkt []byte, mark byte) []byte {
	out := slices.Clone(pkt)
	out[5] = 0x10
	copy(out[6:12], []byte{0, 0, 0, 0, mark, 0})
	return out
}

// TestADuplicatePacketIsNotFedToTheAssemblerTwice is ING-4: a packet repeating
// the previous one on its PID, byte for byte except the PCR, is dropped
// (ISO/IEC 13818-1 §2.4.3.3), while an equal counter on different bytes is not.
func TestADuplicatePacketIsNotFedToTheAssemblerTwice(t *testing.T) {
	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	fill := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	first := pesPacket(craftedVideoPID, 0, true, append(slices.Clone(header), fill(0xAA)...))
	second := pesPacket(craftedVideoPID, 1, false, fill(0xBB))
	next := pesPacket(craftedVideoPID, 2, true, append(slices.Clone(header), fill(0xCC)...))

	for _, tc := range []struct {
		name string
		feed [][]byte
		want []byte
	}{
		{"exact copy", [][]byte{first, second, second, next}, slices.Concat(fill(0xAA), fill(0xBB))},
		{"PES-start copy", [][]byte{first, first, second, next}, slices.Concat(fill(0xAA), fill(0xBB))},
		{"copy differing in the PCR", [][]byte{first, withPCR(second, 1), withPCR(second, 2), next}, slices.Concat(fill(0xAA), fill(0xBB))},
		{"same counter, other bytes", [][]byte{first, second, pesPacket(craftedVideoPID, 1, false, fill(0xDD)), next},
			slices.Concat(fill(0xAA), fill(0xBB), fill(0xDD))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, err := New(Options{Input: "crafted", Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}}})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}
			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			for _, pkt := range [][]byte{
				psiPacket(0, 0, patSection(1, craftedPMTPID)),
				psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{{Type: streamTypeAVC, PID: craftedVideoPID}})),
			} {
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding the program information: %v", err)
				}
			}
			parser := &recordingParser{}
			session.streams[craftedVideoPID].parser = parser
			for _, pkt := range tc.feed {
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding: %v", err)
				}
			}
			if len(parser.frames) != 1 || !bytes.Equal(parser.frames[0], tc.want) {
				t.Fatalf("the parser was handed %x, want one frame %x", parser.frames, tc.want)
			}
		})
	}
}

// TestADuplicatePSIPacketIsDroppedAndASilenceForgetsIt pins that the check sits
// ahead of the PID switch, and that an arrival gap clears the remembered packet:
// a repeat after a silence is not consecutive with it.
func TestADuplicatePSIPacketIsDroppedAndASilenceForgetsIt(t *testing.T) {
	session, err := New(Options{Input: "crafted", Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}}})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	pat := psiPacket(0, 0, patSection(1, craftedPMTPID))
	pmt := psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{{Type: streamTypeAVC, PID: craftedVideoPID}}))
	t0 := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	feed := func(pkt []byte, at time.Time) {
		t.Helper()
		if err := session.Feed(pkt, at, &units); err != nil {
			t.Fatalf("feeding: %v", err)
		}
	}
	feed(pat, t0)
	feed(pmt, t0)
	feed(pmt, t0.Add(time.Millisecond))
	if !session.pmtArrival.Equal(t0) {
		t.Fatalf("a duplicate PMT packet was fed: pmtArrival %v, want %v", session.pmtArrival, t0)
	}
	later := t0.Add(10 * maxArrivalSilence)
	feed(pat, later)
	feed(pmt, later)
	if !session.pmtArrival.Equal(later) {
		t.Fatalf("a PMT repeat after a silence was dropped: pmtArrival %v, want %v", session.pmtArrival, later)
	}
}
