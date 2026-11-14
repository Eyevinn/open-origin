package ingest

import (
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestEachVideoFramesMuxDelayReachesTheReporterUnderItsInput is MON-17's wire
// (#1662): the demux keeps what it measured and takes no reporter, so a sample
// reaches monitoring only if the branch drains the session after each datagram.
// The committed capture, fed as a muxer would send it, reports one delay per
// video frame it opens, under the input's name, each where the demux's own test
// measured the capture: above 0.60 s and at most 0.75 s.
func TestEachVideoFramesMuxDelayReachesTheReporterUnderItsInput(t *testing.T) {
	reporter := &recordingReporter{}
	b := &branch{
		input: InputSpec{
			Name:    "main",
			Address: Address{Transport: TransportUDP},
			Tracks: []demux.TrackBinding{
				{ID: videoTrack, Kind: demux.KindVideo},
				{ID: audioTrack, Kind: demux.KindAudio},
			},
		},
		report:                report{to: reporter},
		log:                   slog.New(slog.DiscardHandler),
		said:                  map[string]bool{},
		reportedFormatChanges: map[api.TrackID]int{},
	}
	session, err := demux.New(demux.Options{Input: b.input.Name, Tracks: b.input.Tracks})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	var units []api.MediaUnit
	for _, datagram := range captureDatagrams(t) {
		b.demuxDatagram(session, datagram, time.Unix(0, 0).UTC(), &units)
	}

	got := reporter.muxDelays[b.input.Name]
	if len(reporter.muxDelays) != 1 || len(got) == 0 {
		t.Fatalf("mux delays reported per input: %v, want samples under %q alone", reporter.muxDelays, b.input.Name)
	}
	// Every video unit out was opened by a PES start the session measured, and
	// the frame still open at the end was measured too.
	video := 0
	for _, unit := range units {
		if unit.TrackID == videoTrack {
			video++
		}
	}
	if len(got) != video+1 {
		t.Errorf("reported %d mux delays for %d video units out and one still open, want one per frame",
			len(got), video)
	}
	for i, delay := range got {
		if delay <= 600*time.Millisecond || delay > 750*time.Millisecond {
			t.Errorf("mux delay %d is %v, outside the capture's (0.60 s, 0.75 s]", i, delay)
		}
	}
}
