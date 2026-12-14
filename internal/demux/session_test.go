package demux

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"github.com/Eyevinn/open-origin/pkg/api"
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

	if mapped := mappedTracks(session)[videoTrack]; mapped != second {
		t.Errorf("the pinned track mapped to PID 0x%x, want 0x%x", mapped, second)
	}
}

// mappedTracks reads the PID map the session built, so the binding decisions can
// be asserted on without a production accessor nothing outside the tests reads.
func mappedTracks(s *Session) map[api.TrackID]int {
	mapped := map[api.TrackID]int{}
	for pid, st := range s.streams {
		if st.track != "" {
			mapped[st.track] = pid
		}
	}
	return mapped
}

// Two programs share one PMT PID (13818-1 allows several program_map_sections on
// one PID). The session follows the PAT's lowest-numbered program, so program 2's
// section, arriving first, describes a program it is not following (#1150).
func TestAForeignProgramsPMTOnASharedPIDIsNotFollowed(t *testing.T) {
	session, err := New(Options{Input: "crafted", Tracks: []TrackBinding{
		{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio}}})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	pat := section(0x00, []byte{0x00, 0x01, 0xC1, 0x00, 0x00,
		0x00, 0x01, 0xE0 | byte(craftedPMTPID>>8), byte(craftedPMTPID & 0xFF),
		0x00, 0x02, 0xE0 | byte(craftedPMTPID>>8), byte(craftedPMTPID & 0xFF),
		0, 0, 0, 0})
	pmt := func(program, video, audio int) []byte {
		return pmtSection(program, 0, video, []craftedStream{
			{Type: streamTypeAVC, PID: video}, {Type: streamTypeAACADTS, PID: audio}})
	}
	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	for i, pkt := range [][]byte{
		psiPacket(0, 0, pat),
		psiPacket(craftedPMTPID, 0, pmt(2, 0x200, 0x201)),
		// Program 2's tracks are sending when program 1's own PMT arrives, which
		// is what made the second-pmt guard refuse it.
		pesPacket(0x200, 0, true, []byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}),
		pesPacket(0x201, 0, true, []byte{0, 0, 1, 0xC0, 0, 0, 0x80, 0x80, 5, 0x21, 0, 1, 0, 1}),
		psiPacket(craftedPMTPID, 1, pmt(1, 0x100, 0x101)),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding packet %d: %v", i, err)
		}
	}
	got := mappedTracks(session)
	if len(got) != 2 || got[videoTrack] != 0x100 || got[audioTrack] != 0x101 {
		t.Fatalf("tracks mapped to %v, want program 1's PIDs 0x100 and 0x101", got)
	}
}

// A PMT announcing more elementary streams than MaxPIDsPerProgram is refused
// whole, before the session allocates per-PID state for any of them (ING-12's
// PID flood); one announcing exactly the bound is adopted (#2788).
func TestAPMTOverThePIDBoundIsRefusedBeforeAnyStreamIsHeld(t *testing.T) {
	bound := DefaultLimits().MaxPIDsPerProgram
	for _, tc := range []struct {
		streams int
		refused bool
	}{{bound, false}, {bound + 1, true}} {
		session, err := New(Options{Input: "crafted", Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio}}})
		if err != nil {
			t.Fatalf("building the session: %v", err)
		}
		streams := []craftedStream{{Type: streamTypeAVC, PID: craftedVideoPID}, {Type: streamTypeAACADTS, PID: craftedAudioPID}}
		for pid := 0x200; len(streams) < tc.streams; pid++ {
			streams = append(streams, craftedStream{Type: streamTypePrivatePES, PID: pid})
		}

		var units []api.MediaUnit
		var fed error
		packets := append([][]byte{psiPacket(0, 0, patSection(1, craftedPMTPID))},
			sectionPackets(craftedPMTPID, pmtSection(1, 0, craftedVideoPID, streams))...)
		for _, pkt := range packets {
			fed = errors.Join(fed, session.Feed(pkt, time.Unix(0, 0).UTC(), &units))
		}

		held := len(session.streams)
		switch {
		case tc.refused && (fed == nil || held != 0):
			t.Errorf("a PMT of %d streams against a bound of %d: error %v, %d streams held; want refused, none held",
				tc.streams, bound, fed, held)
		case !tc.refused && (fed != nil || held != tc.streams || len(mappedTracks(session)) != 2):
			t.Errorf("a PMT of %d streams at a bound of %d: error %v, %d streams held, tracks %v; want all adopted",
				tc.streams, bound, fed, held, mappedTracks(session))
		}
	}
}

// A PMT whose program_number the PAT does not list is a mislabelled
// single-program encoder's, not a neighbour's on a shared PID: it is adopted.
func TestAPMTNumberedOutsideThePATIsStillAdopted(t *testing.T) {
	session, err := New(Options{Input: "crafted", Tracks: []TrackBinding{
		{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio}}})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	for i, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, pmtSection(7, 0, 0x100, []craftedStream{
			{Type: streamTypeAVC, PID: 0x100}, {Type: streamTypeAACADTS, PID: 0x101}})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding packet %d: %v", i, err)
		}
	}
	got := mappedTracks(session)
	if len(got) != 2 || got[videoTrack] != 0x100 || got[audioTrack] != 0x101 {
		t.Fatalf("tracks mapped to %v, want the mislabelled PMT's PIDs 0x100 and 0x101", got)
	}
}

// TestADetectedCodecWithNoParserIsRecordedAsUnsupported is DEMUX-2's posture: a
// build that cannot package a codec still says what it found, and it says so by
// the absence of a parser rather than by a separate check. MPEG-2 video is the
// specimen now that HEVC has a parser — it is named in the stream-type table
// and stays unpackaged for good (the PRD's out-of-scope list).
func TestADetectedCodecWithNoParserIsRecordedAsUnsupported(t *testing.T) {
	log := &recordingHandler{}
	session, err := New(Options{
		Input:  "mpeg2",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}},
		Logger: slog.New(log),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	for _, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
			{Type: 0x02, PID: craftedVideoPID}, // MPEG-2 video
		})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding: %v", err)
		}
	}

	if said := log.count("cannot package it"); said != 1 {
		t.Fatalf("the session alarmed %d times, want once", said)
	}
	if named := log.count("MPEG-2 video"); named != 1 {
		t.Fatalf("the alarm names MPEG-2 video %d times, want exactly once", named)
	}
}

// TestAV1AndAC4AreDetectedNamedAndAlarmed is the other half of the same
// posture, for the two codecs that carry no stream type of their own: AV1 rides
// private PES behind a registration descriptor's "AV01" (its TS carriage spec
// makes that mandatory), and AC-4 behind either an "AC-4" registration or the
// DVB extension descriptor's 0x15 tag extension. The PRD requires both
// detected, named, and alarmed — a track mapped onto one must alarm with the
// codec's name, never with "stream type 0x06".
func TestAV1AndAC4AreDetectedNamedAndAlarmed(t *testing.T) {
	for _, tc := range []struct {
		name       string
		kind       Kind
		descriptor []byte
		want       string
	}{
		{name: "AV1 registration", kind: KindVideo,
			descriptor: []byte{0x05, 4, 'A', 'V', '0', '1'}, want: "AV1"},
		{name: "AC-4 registration", kind: KindAudio,
			descriptor: []byte{0x05, 4, 'A', 'C', '-', '4'}, want: "AC-4"},
		{name: "AC-4 DVB extension", kind: KindAudio,
			descriptor: []byte{0x7F, 1, 0x15}, want: "AC-4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			track := videoTrack
			if tc.kind == KindAudio {
				track = audioTrack
			}
			log := &recordingHandler{}
			session, err := New(Options{
				Input:  "private",
				Tracks: []TrackBinding{{ID: track, Kind: tc.kind}},
				Logger: slog.New(log),
			})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}

			arrival := time.Unix(0, 0).UTC()
			var units []api.MediaUnit
			for _, pkt := range [][]byte{
				psiPacket(0, 0, patSection(1, craftedPMTPID)),
				psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
					{Type: streamTypePrivatePES, PID: craftedVideoPID, Descriptors: tc.descriptor},
				})),
			} {
				if err := session.Feed(pkt, arrival, &units); err != nil {
					t.Fatalf("feeding: %v", err)
				}
			}

			if said := log.count("cannot package it"); said != 1 {
				t.Fatalf("the session alarmed %d times, want once", said)
			}
			if named := log.count("codec=" + tc.want); named != 1 {
				t.Fatalf("the alarm names %s %d times, want exactly once by name", tc.want, named)
			}
			if log.count("stream type 0x06") != 0 {
				t.Fatal("the alarm says stream type 0x06 where the codec's name is required")
			}
		})
	}
}

// TestAPrivatePESStreamIsNamedByTheDescriptorTagsTheSpecsAssign pins the tag
// numbers classify reads, as written bytes: ETSI EN 300 468 Table 12 (0x56
// teletext, 0x59 subtitling, 0x6A AC-3, 0x7A enhanced AC-3, 0x7F extension) and
// ISO/IEC 13818-1 Table 2-45 (0x05 registration). The captures signal Dolby
// audio with ATSC stream types 0x81 and 0x87, so no capture reaches 0x6A or 0x7A.
func TestAPrivatePESStreamIsNamedByTheDescriptorTagsTheSpecsAssign(t *testing.T) {
	for _, tc := range []struct {
		name        string
		descriptors []psi.Descriptor
		want        string
	}{
		{"DVB AC-3", []psi.Descriptor{{Tag: 0x6A}}, "AC-3"},
		{"DVB enhanced AC-3", []psi.Descriptor{{Tag: 0x7A}}, "E-AC-3"},
		{"teletext", []psi.Descriptor{{Tag: 0x56}}, "teletext"},
		{"DVB subtitling", []psi.Descriptor{{Tag: 0x59}}, "DVB subtitles"},
		{"AC-3 registration", []psi.Descriptor{{Tag: 0x05, Payload: []byte("AC-3")}}, "AC-3"},
		{"E-AC-3 registration", []psi.Descriptor{{Tag: 0x05, Payload: []byte("EAC3")}}, "E-AC-3"},
		{"AC-4 extension", []psi.Descriptor{{Tag: 0x7F, Payload: []byte{0x15}}}, "AC-4"},
		{"an unknown registration, then DVB AC-3",
			[]psi.Descriptor{{Tag: 0x05, Payload: []byte("XXXX")}, {Tag: 0x6A}}, "AC-3"},
		{"an extension that is not AC-4", []psi.Descriptor{{Tag: 0x7F, Payload: []byte{0x14}}}, ""},
	} {
		got, named := classify(0x06, tc.descriptors)
		if named != (tc.want != "") || got.Name != tc.want {
			t.Errorf("%s: stream type 0x06 with %+v is %q (named %v), want %q",
				tc.name, tc.descriptors, got.Name, named, tc.want)
		}
	}
}

// TestACraftedPMTWithADVBAC3DescriptorMapsTheStreamToAC3 is the same pin through
// a whole PMT section: private PES (0x06) carrying descriptor 0x6A, or 0x7A with
// a two-byte payload, is adopted as AC-3 or E-AC-3.
func TestACraftedPMTWithADVBAC3DescriptorMapsTheStreamToAC3(t *testing.T) {
	for _, tc := range []struct {
		descriptor []byte
		want       string
	}{
		{[]byte{0x6A, 1, 0x00}, "AC-3"},
		{[]byte{0x7A, 2, 0x00, 0x00}, "E-AC-3"},
	} {
		session, err := New(Options{Input: "dvb-ac3", Tracks: []TrackBinding{{ID: audioTrack, Kind: KindAudio}}})
		if err != nil {
			t.Fatalf("building the session: %v", err)
		}
		var units []api.MediaUnit
		for _, pkt := range [][]byte{
			psiPacket(0, 0, patSection(1, craftedPMTPID)),
			psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedAudioPID, []craftedStream{
				{Type: 0x06, PID: craftedAudioPID, Descriptors: tc.descriptor},
			})),
		} {
			if err := session.Feed(pkt, time.Unix(0, 0).UTC(), &units); err != nil {
				t.Fatalf("feeding: %v", err)
			}
		}
		st := session.streams[craftedAudioPID]
		if st == nil || st.what.Name != tc.want || st.track != audioTrack {
			t.Errorf("descriptor %x mapped %+v, want %s bound to %s", tc.descriptor, st, tc.want, audioTrack)
		}
	}
}

func TestEveryFormatEpochWithinOnePESIsCounted(t *testing.T) {
	session, err := New(Options{
		Input:  "format-epochs",
		Tracks: []TrackBinding{{ID: audioTrack, Kind: KindAudio}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	opening := &api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{{0x01}}}
	second := &api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{{0x02}}}
	third := &api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{{0x03}}}
	parser := formatEpochParser{epochs: []*api.ParamSets{opening, second, third}}
	st := &stream{pid: craftedAudioPID, track: audioTrack, parser: parser}

	var units []api.MediaUnit
	if err := session.emit(st, pes.Frame{PTS: 1, HasPTS: true}, time.Unix(0, 0).UTC(), &units); err != nil {
		t.Fatalf("emitting one PES with three format epochs: %v", err)
	}
	if len(units) != 3 {
		t.Fatalf("the parser emitted %d units, want 3", len(units))
	}
	if got := session.FormatChanges(audioTrack); got != 2 {
		t.Fatalf("FormatChanges reports %d, want 2 changes after the opening epoch", got)
	}
}

type formatEpochParser struct {
	epochs []*api.ParamSets
}

func (p formatEpochParser) Parse(_ pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	for _, epoch := range p.epochs {
		*out = append(*out, api.MediaUnit{ParamSets: epoch})
	}
	return p.epochs[len(p.epochs)-1], nil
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

// The malformed parameter sets mp4ff v0.56.0's range checks were written
// against, restated here because package es and package demux are different
// packages and a test file cannot import another package's test fixtures. The
// authority for each one — the field, its legal range, the allocation it used to
// cause, and the exact error v0.56.0 now returns — is the block beside the
// matching seed in internal/demux/es/es_test.go and hevc_test.go; only the bytes
// are repeated, and they are the same bytes.
var (
	sliceGroupsPPS = []byte{0x28, 0xC0, 0x00, 0x00, 0x80, 0x00, 0x0E}

	refFrameCycleSPS = []byte{
		0x27, 0x30, 0x30, 0x30, 0x03, 0x25, 0x27, 0x00, 0x00, 0x00, 0x02, 0x42,
		0x42, 0x31, 0x1F, 0x30, 0x31, 0x30, 0x30, 0x30, 0x30, 0x30,
	}

	hrdParametersVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF,
		0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x78, 0xF0, 0x3F, 0xFF, 0xFF, 0xFF, 0xFF,
		0xFF, 0xFF, 0xFF, 0xF0, 0x00, 0x00, 0x40, 0x00, 0x06,
	}
)

// videoPESFrame wraps annex-B NAL units in the PES header a video elementary
// stream arrives behind: a packet start code, stream_id 0xE0, an unbounded
// PES_packet_length of zero, and a five-byte presentation and decoding timestamp
// each. It is the header the crafted access-unit-delimiter seed carries inline,
// factored out so a malformed parameter set can be handed to the session the way
// an encoder hands it one rather than as bare elementary bytes.
func videoPESFrame(nalus ...[]byte) []byte {
	frame := []byte{
		0x00, 0x00, 0x01, 0xE0, 0x00, 0x00,
		0x80, 0xC0, 0x0A,
		0x31, 0x00, 0x03, 0x00, 0x03,
		0x11, 0x00, 0x03, 0x00, 0x03,
	}
	for _, nalu := range nalus {
		frame = append(frame, 0x00, 0x00, 0x00, 0x01)
		frame = append(frame, nalu...)
	}
	return frame
}

// FuzzSessionFeed is the integration target: whole packets, in at the top, with
// tiny bounds so amplification is a failure rather than a slow test.
//
// It is also the one target whose corpus grows on its own. A crasher found in a
// layer below reaches this target through a valid packet wrapper, so a seed here
// records the whole path rather than the leaf — which is why the leaves have
// targets of their own and this one is not the only target.
//
// Three of the four unbounded allocations mp4ff v0.56.0 fixed have a seed here,
// and the fourth has none anywhere in this repository. The `alst` sample group
// entry underflowed its count of optional entries when roll_count implied more
// bytes than the signalled description_length, and a 32-byte `sgpd` box
// allocated over 4 GiB from it — but nothing here decodes an `sgpd`: neither
// four-character code appears in any .go file in the tree, because this packager
// writes the boxes a fragmented MP4 needs and reads none of them back. A seed
// pretending otherwise would be a corpus entry that exercises nothing and a
// checklist tick that lies, so the shape is recorded as unreachable instead. Of
// the three that do have seeds, only the sequence-parameter-set count is read by
// code in this repository at all, and the two comment blocks in package es say
// which of them reaches which parser and which is a fence over bytes that merely
// pass through.
//
// One thing the wrapper cannot do on its own: this target feeds a single packet,
// repeated, so a seed carrying only a PES packet arrives on a PID no program map
// has claimed and its payload never reaches an elementary-stream parser. What
// these three seeds contribute is the malformed bytes inside a well-formed
// envelope, for the mutation engine to pair with the program-map seed above.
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
	// The three shapes mp4ff v0.56.0 taught its parameter-set parsers to refuse,
	// each in the wrapper an encoder would have put it in. See the block above
	// this function for what each count claims and what it used to cost.
	f.Add(pesPacket(craftedVideoPID, 0, true, videoPESFrame(sliceGroupsPPS)), 1)
	f.Add(pesPacket(craftedVideoPID, 0, true, videoPESFrame(refFrameCycleSPS)), 1)
	f.Add(pesPacket(craftedVideoPID, 0, true, videoPESFrame(hrdParametersVPS)), 1)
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
				MaxEITSectionLen:  256,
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
		tracks := mappedTracks(session)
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

// TestEveryStreamDroppedForAnUnpackagedCodecIsCountedOnce is #191's half of the
// fact inside this package: the line that names a codec this build cannot
// package now also moves a number, so the two doors that carry MPEG-2 TS can be
// counted beside the two that answer a connection.
//
// It counts streams and not announcements. A PMT repeating every hundred
// milliseconds re-announces the same PID for the life of the channel, and a
// counter that grew with it would be a rate of PMT sections wearing the name of
// a codec problem.
func TestEveryStreamDroppedForAnUnpackagedCodecIsCountedOnce(t *testing.T) {
	session, err := New(Options{
		Input: "two-unpackaged",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo},
			{ID: audioTrack, Kind: KindAudio},
		},
		Logger: slog.New(&recordingHandler{}),
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	if counted := session.UnsupportedCodecs(); counted != 0 {
		t.Fatalf("a session that has seen nothing counts %d, want 0", counted)
	}

	arrival := time.Unix(0, 0).UTC()
	var units []api.MediaUnit
	// The PMT is fed twice, which is what a real multiplex does: MPEG-2 video
	// and MPEG-1 audio, neither of them packaged, both announced for good.
	for _, pkt := range [][]byte{
		psiPacket(0, 0, patSection(1, craftedPMTPID)),
		psiPacket(craftedPMTPID, 0, pmtSection(1, 0, craftedVideoPID, []craftedStream{
			{Type: 0x02, PID: craftedVideoPID},
			{Type: 0x03, PID: craftedAudioPID},
		})),
		psiPacket(craftedPMTPID, 1, pmtSection(1, 0, craftedVideoPID, []craftedStream{
			{Type: 0x02, PID: craftedVideoPID},
			{Type: 0x03, PID: craftedAudioPID},
		})),
	} {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding: %v", err)
		}
	}

	if counted := session.UnsupportedCodecs(); counted != 2 {
		t.Errorf("the session counted %d dropped codecs, want one per stream (2)", counted)
	}
}
