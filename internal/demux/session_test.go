package demux

import (
	"errors"
	"github.com/Eyevinn/fluxpackr/internal/demux/psi"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

func TestASessionNeedsADeclaredTrackSet(t *testing.T) {
	if _, err := New(Options{Input: "empty"}); err == nil {
		t.Fatal("a session with no declared tracks was built")
	}
	if _, err := New(Options{
		Input:  "duplicate",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}, {ID: videoTrack, Kind: KindVideo}},
	}); err == nil {
		t.Fatal("a track name declared twice was accepted; a name is a storage key")
	}
	if _, err := New(Options{
		Input:  "kind",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: "subtitle"}},
	}); err == nil {
		t.Fatal("a track of an unknown kind was accepted")
	}
}

// TestAPIDSelectorPinsATrackToOneStream is the disambiguation an input carrying two
// streams of one kind needs. Without it the second one is a mismatch that is
// alarmed rather than guessed at, which is the other half of the same rule.
func TestAPIDSelectorPinsATrackToOneStream(t *testing.T) {
	second := craftedVideoPID + 2
	session, err := New(Options{
		Input: "two-video",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo, PID: &second},
			{ID: audioTrack, Kind: KindAudio},
		},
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
			{Type: streamTypeAVC, PID: second},
			{Type: streamTypeAACADTS, PID: craftedAudioPID},
		})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding: %v", err)
		}
	}

	if mapped := session.Tracks()[videoTrack]; mapped != second {
		t.Errorf("the pinned track mapped to PID 0x%x, want 0x%x", mapped, second)
	}
}

// TestADetectedCodecWithNoParserIsRecordedAsUnsupported is DEMUX-2's posture: a
// build that cannot package a codec still says what it found, and it says so by
// the absence of a parser rather than by a separate check.
func TestADetectedCodecWithNoParserIsRecordedAsUnsupported(t *testing.T) {
	session, err := New(Options{
		Input:  "hevc",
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
			{Type: 0x24, PID: craftedVideoPID}, // HEVC
		})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding: %v", err)
		}
	}

	unsupported := session.Unsupported()
	if len(unsupported) != 1 || unsupported[0] != "HEVC" {
		t.Fatalf("the session reports %v unsupported, want exactly HEVC", unsupported)
	}
}

func TestAPacketThatIsNotOneIsRefusedWithoutBreakingTheSession(t *testing.T) {
	session, err := New(Options{
		Input:  "crafted",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	for _, bad := range [][]byte{nil, {0x47}, make([]byte, PacketSize)} {
		if err := session.Feed(bad, arrival, &units); err == nil {
			t.Errorf("a %d-byte non-packet was accepted", len(bad))
		}
	}
	// And the session still works: one bad packet is one bad packet.
	if err := session.Feed(psiPacket(0, 0, patSection(1, craftedPMTPID)), arrival, &units); err != nil {
		t.Fatalf("a valid packet after three bad ones: %v", err)
	}
}

// FuzzSessionFeed is the integration target: whole packets, in at the top, with
// tiny bounds so amplification is a failure rather than a slow test.
//
// It is also the one target whose corpus grows on its own. A crasher found in a
// layer below reaches this target through a valid packet wrapper, so a seed here
// records the whole path rather than the leaf — which is why the leaves have
// targets of their own and this one is not the only target.
func FuzzSessionFeed(f *testing.F) {
	f.Add(psiPacket(0, 0, patSection(1, craftedPMTPID)), 3)
	f.Add(psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
		{Type: streamTypeAVC, PID: craftedVideoPID},
		{Type: streamTypeAACADTS, PID: craftedAudioPID},
	})), 2)
	f.Add(pesPacket(craftedVideoPID, 0, true,
		[]byte{0x00, 0x00, 0x01, 0xE0, 0x00, 0x00, 0x80, 0xC0, 0x0A,
			0x31, 0x00, 0x03, 0x00, 0x03, 0x11, 0x00, 0x03, 0x00, 0x03,
			0x00, 0x00, 0x00, 0x01, 0x09, 0x10}), 4)
	f.Add(make([]byte, PacketSize), 1)
	f.Add([]byte{0x47}, 1)

	f.Fuzz(func(t *testing.T, pkt []byte, repeats int) {
		const bound = 2048

		session, err := New(Options{
			Input: "fuzz",
			Tracks: []TrackBinding{
				{ID: videoTrack, Kind: KindVideo},
				{ID: audioTrack, Kind: KindAudio},
			},
			Limits: Limits{
				MaxSectionLen:     256,
				MaxPESFrame:       bound,
				MaxNALU:           bound,
				MaxPIDsPerProgram: 4,
			},
		})
		if err != nil {
			t.Fatalf("building the session: %v", err)
		}

		if repeats < 1 || repeats > 32 {
			repeats = 4
		}
		arrival := time.Unix(0, 0).UTC()

		var units []api.MediaUnit
		for i := range repeats {
			// The continuity counter advances, so the packets form a run rather
			// than a repetition the counter check would reject outright.
			fed := pkt
			if len(fed) == PacketSize {
				fed = append([]byte(nil), pkt...)
				fed[3] = fed[3]&0xF0 | byte(i&0x0F)
			}
			_ = session.Feed(fed, arrival, &units)

			if buffered := session.Buffered(); buffered > bound*4 {
				t.Fatalf("the session holds %d bytes against a %d-byte per-frame bound", buffered, bound)
			}
		}
		_ = session.Flush(&units)

		for _, unit := range units {
			if unit.TrackID == "" {
				t.Fatal("an access unit came out with no track; nothing may be emitted unmapped")
			}
			if len(unit.Payload) == 0 {
				t.Fatal("an access unit came out with no payload")
			}
			if len(unit.Payload) > bound {
				t.Fatalf("a %d-byte access unit came out of a %d-byte bound", len(unit.Payload), bound)
			}
		}
	})
}

// TestACorruptPMTIsNotANewTruth is the regression test for the Phase 2 manual
// verification (Test 4, the corrupted stream).
//
// A bitflip in a PMT section used to be adopted as a new PID map, because the
// version field was the only freshness signal and a corrupt section announces
// whatever version its corrupted bits say. The failure that made this worth a
// named test is not the wrong map: it is that the map was permanent. A second
// corrupt section carrying the version already in force left the bad map in place
// and made every clean section that followed look like a duplicate — so the
// channel stayed deaf after its input recovered, with a connected socket, a
// running lifecycle, and nothing in the logs.
func TestACorruptPMTIsNotANewTruth(t *testing.T) {
	session, err := New(Options{
		Input: "crafted",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo},
			{ID: audioTrack, Kind: KindAudio},
		},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit

	clean := func(version int) []byte {
		return pmtSection(1, version, craftedVideoPID, []craftedStream{
			{Type: streamTypeAVC, PID: craftedVideoPID},
			{Type: streamTypeAACADTS, PID: craftedAudioPID},
		})
	}

	for _, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, clean(0)),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding the clean program information: %v", err)
		}
	}
	mapped := func() (int, int) {
		tracks := session.Tracks()
		return tracks[videoTrack], tracks[audioTrack]
	}
	if video, audio := mapped(); video != craftedVideoPID || audio != craftedAudioPID {
		t.Fatalf("the clean PMT mapped video/audio to 0x%x/0x%x, want 0x%x/0x%x",
			video, audio, craftedVideoPID, craftedAudioPID)
	}

	// Two corrupt sections: one announcing a version that is new, and one
	// announcing the version already in force. The first is what installed the bad
	// map, and the second is what made it permanent.
	for _, version := range []int{1, 0} {
		corrupt := clean(version)
		// A flipped bit inside the stream loop, which is where a datagram bitflip
		// lands most of the time. Everything else about the section stays
		// well-formed, so only the CRC can tell it is wrong.
		corrupt[len(corrupt)-6] ^= 0x40

		err := session.Feed(psiPacket(craftedPMTPID, version, corrupt), arrival, &units)
		if !errors.Is(err, psi.ErrBadCRC) {
			t.Fatalf("a corrupt PMT announcing version %d was refused with %v, want psi.ErrBadCRC",
				version, err)
		}
		if video, audio := mapped(); video != craftedVideoPID || audio != craftedAudioPID {
			t.Fatalf("a corrupt PMT announcing version %d remapped video/audio to 0x%x/0x%x",
				version, video, audio)
		}
	}

	// The input recovers. The section is byte-for-byte the one already in force, so
	// it is skipped as the duplicate it is — and the map it would have restored is
	// the map that is still there.
	if err := session.Feed(psiPacket(craftedPMTPID, 0, clean(0)), arrival, &units); err != nil {
		t.Fatalf("feeding a clean PMT after the corruption: %v", err)
	}
	if video, audio := mapped(); video != craftedVideoPID || audio != craftedAudioPID {
		t.Errorf("after the input recovered the session maps video/audio to 0x%x/0x%x, want 0x%x/0x%x",
			video, audio, craftedVideoPID, craftedAudioPID)
	}
}
