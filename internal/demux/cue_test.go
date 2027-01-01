package demux

import (
	"bytes"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// spliceNull is a splice_null section as TSDuck 3.46's tstabcomp builds it.
func spliceNull(t *testing.T) []byte {
	return cueSection(t, "FC301100000000000000FFF0000000007A4FBFFF")
}

// spliceOut is a splice_insert out of the network, from the same tool.
func spliceOut(t *testing.T) []byte {
	return cueSection(t, "FC302500000000000000FFF01405000012347FEFFE000DBBA0FE002932E0000100000000FEF4F623")
}

func cueSection(t *testing.T, text string) []byte {
	t.Helper()
	section, err := hex.DecodeString(text)
	if err != nil {
		t.Fatalf("the test's own section is not hex: %v", err)
	}
	return section
}

// longCue is a splice_info_section of n bytes, filled out with an alignment
// stuffing nobody reads here: this package delivers a section and does not parse
// it.
func longCue(n int) []byte { return section(psi.SpliceTableID, make([]byte, n-sectionPrefix)) }

const sectionPrefix = 3

// cueFrameParser is a parser that makes one unit of each frame.
type cueFrameParser struct{}

func (cueFrameParser) Parse(frame pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	*out = append(*out, api.MediaUnit{PTS: frame.PTS, DTS: frame.DTS, Payload: slices.Clone(frame.Payload)})
	return nil, nil
}

// cueRig is a session over a video, an audio and an SCTE-35 PID.
type cueRig struct {
	t       *testing.T
	session *Session
	log     *recordingHandler
	units   []api.MediaUnit
	now     time.Time
	cc      map[int]int
}

func newCueRig(t *testing.T, tracks ...TrackBinding) *cueRig {
	t.Helper()
	r := &cueRig{t: t, log: &recordingHandler{}, now: time.Unix(0, 0).UTC(), cc: map[int]int{}}
	session, err := New(Options{Input: "crafted", Tracks: tracks, Logger: slog.New(r.log)})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	r.session = session
	r.program()
	for _, pid := range []int{craftedVideoPID, craftedAudioPID} {
		if st := session.streams[pid]; st.parser != nil {
			st.parser = cueFrameParser{}
		}
	}
	return r
}

func (r *cueRig) program() {
	r.t.Helper()
	r.send(psiPacket(0, r.next(0), patSection(1, craftedPMTPID)))
	r.send(psiPacket(craftedPMTPID, r.next(craftedPMTPID), pmtSection(1, 0, craftedVideoPID, []craftedStream{
		{Type: streamTypeAVC, PID: craftedVideoPID},
		{Type: streamTypeAACADTS, PID: craftedAudioPID},
		{Type: streamTypeSCTE35, PID: craftedSCTEPID},
	})))
}

func (r *cueRig) next(pid int) int {
	cc := r.cc[pid]
	r.cc[pid] = (cc + 1) & 0x0F
	return cc
}

func (r *cueRig) send(pkt []byte) {
	r.t.Helper()
	if err := r.session.Feed(pkt, r.now, &r.units); err != nil {
		r.t.Fatalf("feeding: %v", err)
	}
}

// frame starts a PES packet on pid, which ends the one before it: a unit comes out
// for every frame but the last.
func (r *cueRig) frame(pid int) {
	r.t.Helper()
	header := []byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0x80, 0x05, 0x21, 0x00, 0x01, 0x00, 0x01}
	r.send(pesPacket(pid, r.next(pid), true, append(header, bytes.Repeat([]byte{0xAA}, 32)...)))
}

func (r *cueRig) cue(section []byte) {
	r.t.Helper()
	for _, pkt := range sectionPackets(craftedSCTEPID, section) {
		pkt[3] = pkt[3]&0xF0 | byte(r.next(craftedSCTEPID))
		r.send(pkt)
	}
}

// carried is which cues each unit so far carries, by track.
func (r *cueRig) carried(track api.TrackID) [][][]byte {
	var cues [][][]byte
	for _, unit := range r.units {
		if unit.TrackID == track {
			cues = append(cues, unit.Cues)
		}
	}
	return cues
}

func bothTracks() []TrackBinding {
	return []TrackBinding{{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio}}
}

func TestACueRidesOnTheNextVideoUnit(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	out := spliceOut(t)

	r.frame(craftedVideoPID)
	r.cue(out)
	r.frame(craftedAudioPID)
	r.frame(craftedAudioPID) // an audio unit comes out first, and must not take it
	r.frame(craftedVideoPID)
	r.frame(craftedVideoPID)

	if got := r.carried(audioTrack); len(got) != 1 || got[0] != nil {
		t.Errorf("the audio units carry %x, want one unit and no cue", got)
	}
	video := r.carried(videoTrack)
	if len(video) != 2 || len(video[0]) != 1 || !bytes.Equal(video[0][0], out) || video[1] != nil {
		t.Errorf("the video units carry %x, want the section once, whole, on the first", video)
	}
	if said := r.log.count("SCTE-35"); said != 1 {
		t.Errorf("the log names the SCTE-35 PID %d times, want once", said)
	}
}

func TestAnAudioOnlyChannelsCuesRideOnItsAudio(t *testing.T) {
	r := newCueRig(t, TrackBinding{ID: audioTrack, Kind: KindAudio})
	r.frame(craftedAudioPID)
	r.cue(spliceOut(t))
	r.frame(craftedAudioPID)
	if got := r.carried(audioTrack); len(got) != 1 || len(got[0]) != 1 {
		t.Errorf("the audio units carry %x, want the cue on the one there is", got)
	}
}

func TestASectionLongerThanAPacketIsDeliveredWhole(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	long := longCue(700)
	r.frame(craftedVideoPID)
	r.cue(long)
	r.frame(craftedVideoPID)
	if got := r.carried(videoTrack); len(got) != 1 || len(got[0]) != 1 || !bytes.Equal(got[0][0], long) {
		t.Errorf("a %d-byte section did not come out whole", len(long))
	}
}

// TestASectionThatLostAPacketIsNotDelivered: the two halves either side of the
// loss are not one section, and the next section is read as ever.
func TestASectionThatLostAPacketIsNotDelivered(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	r.frame(craftedVideoPID)
	packets := sectionPackets(craftedSCTEPID, longCue(700))
	for i, pkt := range packets {
		cc := r.next(craftedSCTEPID)
		if i == 1 {
			continue
		}
		pkt[3] = pkt[3]&0xF0 | byte(cc)
		r.send(pkt)
	}
	r.cue(spliceOut(t))
	r.frame(craftedVideoPID)
	if got := r.carried(videoTrack); len(got) != 1 || len(got[0]) != 1 || !bytes.Equal(got[0][0], spliceOut(t)) {
		t.Errorf("the unit carries %x, want the section after the loss alone", got)
	}
}

func TestACorruptCueIsRefusedAndAnotherTableIsNotACue(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	r.frame(craftedVideoPID)

	corrupt := spliceOut(t)
	corrupt[20] ^= 0x01
	err := r.session.Feed(psiPacket(craftedSCTEPID, r.next(craftedSCTEPID), corrupt), r.now, &r.units)
	if !errors.Is(err, psi.ErrBadCRC) {
		t.Errorf("a section with a wrong CRC gave %v, want ErrBadCRC", err)
	}
	// 0x86 is a private stream type, so the PID may carry something else.
	r.cue(section(0xC0, make([]byte, 12)))

	r.frame(craftedVideoPID)
	if got := r.carried(videoTrack); len(got) != 1 || got[0] != nil {
		t.Errorf("the unit carries %x, want no cue", got)
	}
}

// TestCuesWithNoMediaAreBounded: an input whose video stopped and whose cues did
// not holds the newest few (ING-12).
func TestCuesWithNoMediaAreBounded(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	r.frame(craftedVideoPID)
	for i := range maxWaitingCues + 5 {
		r.cue(longCue(30 + i))
	}
	r.frame(craftedVideoPID)
	got := r.carried(videoTrack)
	if len(got) != 1 || len(got[0]) != maxWaitingCues || len(got[0][maxWaitingCues-1]) != 30+maxWaitingCues+4 {
		t.Errorf("the unit carries %d cues, want the newest %d", len(got[0]), maxWaitingCues)
	}
}

// TestASectionCutOffByASilenceIsNotFinishedAfterIt: the counter runs on across the
// silence, so nothing but the reset tells the two halves apart, and the second is
// made to complete a section of the first's length.
func TestASectionCutOffByASilenceIsNotFinishedAfterIt(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	r.frame(craftedVideoPID)
	packets := sectionPackets(craftedSCTEPID, longCue(300))
	if len(packets) != 2 {
		t.Fatalf("the section is in %d packets, want 2", len(packets))
	}
	for i, pkt := range packets {
		if i == 1 {
			r.now = r.now.Add(2 * MaxArrivalSilence)
		}
		pkt[3] = pkt[3]&0xF0 | byte(r.next(craftedSCTEPID))
		r.send(pkt)
	}
	r.program()
	r.frame(craftedVideoPID)
	r.frame(craftedVideoPID)
	for _, cues := range r.carried(videoTrack) {
		if cues != nil {
			t.Errorf("the halves on either side of a silence were joined to one section of %d bytes", len(cues[0]))
		}
	}
}

// TestACueDoesNotCrossASilence: the clock after a silence need not be the clock
// the cue's splice time was counted on.
func TestACueDoesNotCrossASilence(t *testing.T) {
	r := newCueRig(t, bothTracks()...)
	r.frame(craftedVideoPID)
	r.cue(spliceOut(t))
	r.now = r.now.Add(2 * MaxArrivalSilence)
	r.program()
	r.frame(craftedVideoPID)
	r.frame(craftedVideoPID)
	for _, cues := range r.carried(videoTrack) {
		if cues != nil {
			t.Errorf("a unit after the silence carries %x", cues)
		}
	}
}
