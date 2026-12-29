package demux

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The TS door's ArrivalTS rule (DS1, dev-1711), which UDP, RTP and SRT share
// through this demuxer: a frame is stamped with the arrival of the packet that
// opened it, not of a packet that continued it and not of the next frame's first
// packet, which is the one that closes it. The timing stage anchors on this
// instant, so a change here moves every anchor on the door.
func TestAFrameIsStampedWithTheArrivalOfItsFirstPacket(t *testing.T) {
	session, err := New(Options{
		Input:  "crafted",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	t0 := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)
	var units []api.MediaUnit
	for _, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
			{Type: streamTypeAVC, PID: craftedVideoPID},
		})),
	} {
		if err := session.Feed(pkt, t0, &units); err != nil {
			t.Fatalf("feeding the program information: %v", err)
		}
	}
	session.streams[craftedVideoPID].parser = unitPerFrame{}

	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	fill := bytes.Repeat([]byte{0xAA}, 32)
	t1, t2, t3 := t0.Add(10*time.Millisecond), t0.Add(30*time.Millisecond), t0.Add(70*time.Millisecond)
	for _, fed := range []struct {
		pkt []byte
		at  time.Time
	}{
		{pesPacket(craftedVideoPID, 0, true, append(slices.Clone(header), fill...)), t1},
		{pesPacket(craftedVideoPID, 1, false, fill), t2},
		{pesPacket(craftedVideoPID, 2, true, append(slices.Clone(header), fill...)), t3},
	} {
		if err := session.Feed(fed.pkt, fed.at, &units); err != nil {
			t.Fatalf("feeding the elementary stream: %v", err)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatalf("flushing: %v", err)
	}

	if len(units) != 2 {
		t.Fatalf("got %d units, want one per frame (2)", len(units))
	}
	if !units[0].ArrivalTS.Equal(t1) {
		t.Errorf("a frame spread over packets arriving at %s and %s, closed by a packet at %s, is stamped %s; "+
			"want its first packet's arrival %s", t1, t2, t3, units[0].ArrivalTS, t1)
	}
	if !units[1].ArrivalTS.Equal(t3) {
		t.Errorf("the frame a flush closed is stamped %s, want its first packet's arrival %s", units[1].ArrivalTS, t3)
	}
}

// unitPerFrame emits one unit for each frame it is handed, so the session's
// stamp on it can be read.
type unitPerFrame struct{}

func (unitPerFrame) Parse(_ pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	*out = append(*out, api.MediaUnit{})
	return nil, nil
}
