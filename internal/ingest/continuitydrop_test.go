package ingest

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: what the ingest-to-demux edge counts, and warns of, for a
// continuity break and an arrival gap.

// continuityWarning is the line a branch logs beside each datagram whose
// continuity break dropped a frame (dev-2279).
const continuityWarning = "a continuity-counter break on this input dropped the frame in progress"

// TestAContinuityBreakIsCountedOnTheEdgeWithAWarning is dev-2279 through the
// branch: one video packet lost from the committed capture, with the arrival
// stamps of an uninterrupted feed, is one frame dropped on ingest-demux and one
// WARN, where a plain UDP input had nothing to count it by. The control feeds
// the same datagrams with nothing lost.
func TestAContinuityBreakIsCountedOnTheEdgeWithAWarning(t *testing.T) {
	const capturedVideoPID, fed = 256, 200
	for _, tc := range []struct {
		name  string
		lose  bool
		drops int
	}{
		{"one video packet lost mid-PES", true, 1},
		{"control: nothing lost", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			datagrams := captureDatagrams(t)[:fed]
			if tc.lose {
				datagrams = loseOneContinuationPacket(t, datagrams, capturedVideoPID)
			}

			var logged bytes.Buffer
			recorder := &recordingReporter{}
			b := &branch{
				input: InputSpec{
					Name:    "main",
					Address: Address{Transport: TransportUDP},
					Tracks: []demux.TrackBinding{
						{ID: videoTrack, Kind: demux.KindVideo},
						{ID: audioTrack, Kind: demux.KindAudio},
					},
				},
				options:               CompositeOptions{Edge: "ingest-demux"},
				report:                report{to: recorder},
				log:                   slog.New(slog.NewTextHandler(&logged, nil)),
				said:                  map[string]bool{},
				reportedFormatChanges: map[api.TrackID]int{},
			}
			session, err := demux.New(demux.Options{Input: "main", Tracks: b.input.Tracks})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}

			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			for _, datagram := range datagrams {
				b.demuxDatagram(session, datagram, arrival, &units)
			}

			recorder.mu.Lock()
			drops := recorder.drops["ingest-demux"]
			recorder.mu.Unlock()
			if drops != tc.drops {
				t.Errorf("ingest-demux counted %d drops, want %d", drops, tc.drops)
			}
			if got := strings.Count(logged.String(), continuityWarning); got != tc.drops {
				t.Errorf("the branch logged %q %d times, want %d", continuityWarning, got, tc.drops)
			}
		})
	}
}

// loseOneContinuationPacket returns datagrams with the first packet on pid that
// continues a PES already begun replaced by a null packet: one counter gone
// from pid, every other packet and every datagram boundary where it was.
func loseOneContinuationPacket(t *testing.T, datagrams [][]byte, pid int) [][]byte {
	t.Helper()
	begun := false
	out := make([][]byte, len(datagrams))
	for i, datagram := range datagrams {
		out[i] = bytes.Clone(datagram)
	}
	for _, datagram := range out {
		for off := 0; off+demux.PacketSize <= len(datagram); off += demux.PacketSize {
			pkt := datagram[off : off+demux.PacketSize]
			if int(pkt[1]&0x1F)<<8|int(pkt[2]) != pid || pkt[3]&0x10 == 0 {
				continue
			}
			if pkt[1]&0x40 != 0 {
				begun = true
				continue
			}
			if begun {
				copy(pkt, nullPacket())
				return out
			}
		}
	}
	t.Fatalf("no packet on PID %d continues a PES in the %d datagrams", pid, len(datagrams))
	return nil
}

// tearWarning is the line a branch logs beside each datagram whose arrival gap
// dropped a frame (dev-2286).
const tearWarning = "an arrival gap on this input dropped the frame in progress"

// TestAnArrivalGapIsCountedOnTheEdgeWithAWarning is dev-2286 through the branch: a
// feed cut for twice the demux's silence bound, with the datagrams of the cut
// itself lost, drops the frame each declared track held, counts it on
// ingest-demux and says so in one WARN, and none of it at the continuity break
// the lost datagrams leave, which the tear already emptied. The control feeds
// the same datagrams with no silence and nothing lost.
func TestAnArrivalGapIsCountedOnTheEdgeWithAWarning(t *testing.T) {
	const fed, cutAt, resumeAt = 200, 100, 150
	for _, tc := range []struct {
		name string
		cut  bool
	}{
		{"a two-second cut", true},
		{"control: no cut", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			datagrams := captureDatagrams(t)[:fed]

			var logged bytes.Buffer
			recorder := &recordingReporter{}
			b := &branch{
				input: InputSpec{
					Name:    "main",
					Address: Address{Transport: TransportUDP},
					Tracks: []demux.TrackBinding{
						{ID: videoTrack, Kind: demux.KindVideo},
						{ID: audioTrack, Kind: demux.KindAudio},
					},
				},
				options:               CompositeOptions{Edge: "ingest-demux"},
				report:                report{to: recorder},
				log:                   slog.New(slog.NewTextHandler(&logged, nil)),
				said:                  map[string]bool{},
				reportedFormatChanges: map[api.TrackID]int{},
			}
			session, err := demux.New(demux.Options{Input: "main", Tracks: b.input.Tracks})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}

			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			for i, datagram := range datagrams {
				if tc.cut && i >= cutAt && i < resumeAt {
					continue
				}
				if tc.cut && i == resumeAt {
					arrival = arrival.Add(2 * time.Second)
				}
				b.demuxDatagram(session, datagram, arrival, &units)
			}

			recorder.mu.Lock()
			drops := recorder.drops["ingest-demux"]
			recorder.mu.Unlock()
			warnings := strings.Count(logged.String(), tearWarning)
			if !tc.cut {
				if drops != 0 || warnings != 0 {
					t.Errorf("ingest-demux counted %d drops and the branch logged %d tear WARNs over an "+
						"uncut feed, want 0 and 0", drops, warnings)
				}
				return
			}
			t.Logf("the cut dropped %d frames on ingest-demux", drops)
			if drops < 1 || drops > len(b.input.Tracks) {
				t.Errorf("ingest-demux counted %d drops at the cut, want between 1 and %d, one per "+
					"declared track that held a frame", drops, len(b.input.Tracks))
			}
			if warnings != 1 {
				t.Errorf("the branch logged %q %d times, want once for the one tear", tearWarning, warnings)
			}
			if got := session.TearDrops(); got != drops {
				t.Errorf("the session's tear dropped %d frames and the edge counted %d: every drop "+
					"at the cut is the tear's", got, drops)
			}
			if strings.Contains(logged.String(), continuityWarning) {
				t.Errorf("the branch logged %q at a cut the tear already emptied", continuityWarning)
			}
		})
	}
}
