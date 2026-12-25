package ingest

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/url"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/amf0"
	"github.com/bluenviron/gortmplib/pkg/codecs"
	"github.com/bluenviron/gortmplib/pkg/message"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
)

// The Enhanced RTMP floor this package reads against, asserted at compile time
// and then measured, on internal/slate/hi265floor_test.go's model.
//
// gortmplib v1.0.2 and mediacommon v2.9.4 entered go.mod for #157, and the
// plan for #157 rests on four library facts that no signature expresses:
//
//   - The connect command's codec list is reachable *before* the connection is
//     accepted, which is the only place "refused at connect, not on air" is
//     literally possible (m3-contribution's own correction to FR-2).
//   - The routing pair is reachable after AcceptConn and only then, as
//     ServerConn.URL — not as an exported app field, which is why this file
//     measures the shape of URL.Path rather than pinning a field that is
//     unexported.
//   - A publisher's tracks are known only after the sequence headers, which is
//     what makes the Track.Codec switch a backstop rather than the gate.
//   - A parameter set arrives off the track as raw SPS/PPS/VPS bytes and an
//     AudioSpecificConfig struct, which is what internal/paramsets needs and
//     what api.ParamSets.Records carries.
//
// So this is not a test of gortmplib. It is a test of the assumptions
// ertmp.go's design rests on: a bump that keeps every signature and changes one
// of the answers fails here, in the package that would have to change.
// floorConn and floorReader are zero values the assertions below read fields
// off. A field read through a nil pointer panics at package initialisation, so
// the pins are taken off values — the point is the type, not the contents.
var (
	floorConn   gortmplib.ServerConn
	floorReader gortmplib.Reader
	floorH264   codecs.H264
	floorH265   codecs.H265
	floorAAC    codecs.MPEG4Audio
)

var (
	_ io.ReadWriter             = floorConn.RW
	_ amf0.StrictArray          = floorConn.FourCcList
	_ string                    = floorConn.FlashVer
	_ *url.URL                  = floorConn.URL
	_ bool                      = floorConn.Publish
	_ func() error              = floorConn.Initialize
	_ func() error              = floorConn.AcceptConn
	_ func() error              = floorConn.AcceptAction
	_ func() error              = floorConn.RejectAction
	_ gortmplib.Conn            = &floorConn
	_ gortmplib.Conn            = floorReader.Conn
	_ func() error              = floorReader.Initialize
	_ func() []*gortmplib.Track = floorReader.Tracks
	_ func() error              = floorReader.Read

	// The three callback prototypes ertmp.go maps into api.MediaUnit. The H26x
	// one carries a DTS and the two audio ones do not, which is the whole of
	// why an audio unit's DTS is its PTS.
	_ gortmplib.OnDataH26xFunc       = func(_, _ time.Duration, _ [][]byte) {}
	_ gortmplib.OnDataMPEG4AudioFunc = func(_ time.Duration, _ []byte) {}
	_ gortmplib.OnDataAC3Func        = func(_ time.Duration, _ []byte) {}

	// The four codecs an ingest this packager cannot carry must be refused by,
	// and the four it admits. Both sets are pinned as types rather than as
	// names so that a library that renamed one fails to compile here.
	_ codecs.Codec = (*codecs.AV1)(nil)
	_ codecs.Codec = (*codecs.VP9)(nil)
	_ codecs.Codec = (*codecs.Opus)(nil)
	_ codecs.Codec = (*codecs.FLAC)(nil)
	_ codecs.Codec = (*codecs.H264)(nil)
	_ codecs.Codec = (*codecs.H265)(nil)
	_ codecs.Codec = (*codecs.MPEG4Audio)(nil)
	_ codecs.Codec = (*codecs.AC3)(nil)

	// The parameter-set fields, which are the records internal/paramsets
	// splits and api.ParamSets carries.
	_ []byte                          = floorH264.SPS
	_ []byte                          = floorH264.PPS
	_ []byte                          = floorH265.VPS
	_ []byte                          = floorH265.SPS
	_ []byte                          = floorH265.PPS
	_ *mpeg4audio.AudioSpecificConfig = floorAAC.Config
	_ func() ([]byte, error)          = mpeg4audio.AudioSpecificConfig{}.Marshal
)

// TestTheFourCCsAreTheNamesTheGateRefusesBy reads the FourCC constants back as
// the four-character strings the connect command carries, because the gate
// compares strings off the wire and the constants are integers.
//
// A library that changed one of these — or a spec revision that renamed a
// codec — would leave the gate compiling and refusing nothing, which is the
// failure this assertion exists for.
func TestTheFourCCsAreTheNamesTheGateRefusesBy(t *testing.T) {
	for _, want := range []struct {
		fourCC message.FourCC
		name   string
	}{
		{message.FourCCAV1, "av01"},
		{message.FourCCVP9, "vp09"},
		{message.FourCCOpus, "Opus"},
		{message.FourCCFLAC, "fLaC"},
		{message.FourCCHEVC, "hvc1"},
		{message.FourCCAVC, "avc1"},
		{message.FourCCMP4A, "mp4a"},
		{message.FourCCAC3, "ac-3"},
	} {
		c := want.fourCC
		got := string([]byte{byte(c >> 24), byte(c >> 16), byte(c >> 8), byte(c)})
		if got != want.name {
			t.Errorf("FourCC %#x spells %q, want %q — the connect gate matches on the name", uint32(want.fourCC), got, want.name)
		}
	}
}

// TestARefusedCodecIsVideoOrAudioAsTheGateAssumes pins the one answer the
// exhaustive switch's default cannot supply: which media kind a refused codec
// occupies. A refusal message that called Opus a video codec would be a
// refusal an operator could not act on.
func TestARefusedCodecIsVideoOrAudioAsTheGateAssumes(t *testing.T) {
	for _, want := range []struct {
		codec codecs.Codec
		video bool
	}{
		{&codecs.AV1{}, true},
		{&codecs.VP9{}, true},
		{&codecs.Opus{}, false},
		{&codecs.FLAC{}, false},
		{&codecs.H264{}, true},
		{&codecs.H265{}, true},
		{&codecs.MPEG4Audio{}, false},
		{&codecs.AC3{}, false},
	} {
		if got := want.codec.IsVideo(); got != want.video {
			t.Errorf("%T reports IsVideo %t, want %t", want.codec, got, want.video)
		}
	}
}

// TestAPublisherDeclaresItsRoutingPairInTheURLAndNotInAnAppField is the fact
// the task file got wrong and this floor corrects: there is no exported app,
// and the app and the stream key are the URL's path elements after AcceptConn.
//
// It runs a real handshake over a real socket with gortmplib's own client,
// because the property is about what Initialize and AcceptConn fill in and a
// hand-built connect object would be this test asserting its own fixture.
func TestAPublisherDeclaresItsRoutingPairInTheURLAndNotInAnAppField(t *testing.T) {
	accepted := make(chan *gortmplib.ServerConn, 1)
	listener := serveOneRTMP(t, func(sc *gortmplib.ServerConn) {
		if err := sc.Initialize(); err != nil {
			t.Errorf("the server side of the handshake: %v", err)
			return
		}
		// Before AcceptConn, which is the whole point of gate one: a
		// publisher's declared codec list is readable here.
		if sc.FourCcList != nil {
			t.Errorf("a gortmplib publisher declared %v, want no list", sc.FourCcList)
		}
		if err := sc.AcceptConn(); err != nil {
			t.Errorf("accepting the connection: %v", err)
			return
		}
		if err := sc.AcceptAction(); err != nil {
			t.Errorf("accepting the publish: %v", err)
			return
		}
		accepted <- sc
		// The client's Initialize does not return until the publish is
		// acknowledged, so the connection has to stay up until it has been.
		for {
			if _, err := sc.Read(); err != nil {
				return
			}
		}
	})

	go func() {
		_ = publishERTMP(t, listener.Addr(), "live", "secret-key", ertmpFeed{frames: 1, stepMS: 40})
	}()

	select {
	case sc := <-accepted:
		if !sc.Publish {
			t.Error("the action is a play, want a publish")
		}
		if got, want := sc.URL.Path, "/live/secret-key"; got != want {
			t.Errorf("the accepted URL's path is %q, want %q — the app is every element but the "+
				"last and the stream key is the last", got, want)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no publish reached the server")
	}
}

// TestAPlayersDeclaredCodecListNamesTheFourRefusedOnes is the gate-one fixture,
// and it is a library fact rather than a design choice: gortmplib's client
// sends its fourCcList only when it is playing, so this is the one shape of
// connect this build can produce that carries the list at all.
//
// It matters beyond the fixture. ffmpeg 9.0.1 publishing to this door sends no
// list whatsoever — measured for AVC, HEVC and AV1 — so the connect gate is
// inert for the encoder the live lane uses and the Track.Codec gate is the one
// that refuses AV1 there. The two gates are not redundant; each is the only one
// that fires for some real publisher.
func TestAPlayersDeclaredCodecListNamesTheFourRefusedOnes(t *testing.T) {
	declared := make(chan amf0.StrictArray, 1)
	listener := serveOneRTMP(t, func(sc *gortmplib.ServerConn) {
		if err := sc.Initialize(); err != nil {
			t.Errorf("the server side of the handshake: %v", err)
			return
		}
		declared <- sc.FourCcList
	})

	client := &gortmplib.Client{
		URL:     mustParseRTMP(t, listener, "/live", "secret-key"),
		Publish: false,
	}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	// The connection is dropped by the handler above, so Initialize fails: the
	// list is what this test is for, not the play.
	_ = client.Initialize(ctx)
	client.Close()

	select {
	case list := <-declared:
		names := map[string]bool{}
		for _, entry := range list {
			name, ok := entry.(string)
			if !ok {
				t.Fatalf("a fourCcList entry is a %T, want a string", entry)
			}
			names[name] = true
		}
		for _, want := range []string{"av01", "vp09", "Opus", "fLaC"} {
			if !names[want] {
				t.Errorf("the declared list %v does not name %q", list, want)
			}
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no connect reached the server")
	}
}

// TestTracksAreKnownOnlyAfterTheSequenceHeaders is the fourth floor fact: the
// analyze period. Reader.Initialize does not return until two seconds of media
// time have passed on the wire, and it replays what it buffered — so nothing is
// lost, but the opening burst is real and an eRTMP channel's anchor is snapped
// about two seconds after the publisher started.
//
// It is asserted as the cost it is: the publisher writes four seconds of
// timestamps as fast as it can, and Initialize returns with both tracks.
func TestTracksAreKnownOnlyAfterTheSequenceHeaders(t *testing.T) {
	type result struct {
		tracks []*gortmplib.Track
		err    error
	}
	done := make(chan result, 1)

	listener := serveOneRTMP(t, func(sc *gortmplib.ServerConn) {
		if err := sc.Initialize(); err != nil {
			done <- result{err: err}
			return
		}
		if err := sc.AcceptConn(); err != nil {
			done <- result{err: err}
			return
		}
		if err := sc.AcceptAction(); err != nil {
			done <- result{err: err}
			return
		}
		reader := &gortmplib.Reader{Conn: sc}
		if err := reader.Initialize(); err != nil {
			done <- result{err: err}
			return
		}
		done <- result{tracks: reader.Tracks()}
	})

	go func() {
		// Four seconds of timestamps as fast as the socket takes them, which
		// is twice the analyze period: Initialize returns when two seconds of
		// media *time* have passed on the wire, not two seconds of wall clock.
		_ = publishERTMP(t, listener.Addr(), "live", "secret-key",
			ertmpFeed{frames: 100, stepMS: 40, audio: true})
	}()

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("reading the publisher's tracks: %v", got.err)
		}
		if len(got.tracks) != 2 {
			t.Fatalf("the publisher offered %d tracks, want 2", len(got.tracks))
		}
		if _, ok := got.tracks[0].Codec.(*codecs.H264); !ok {
			t.Errorf("the first track is %T, want *codecs.H264 — video sorts first", got.tracks[0].Codec)
		}
		audio, ok := got.tracks[1].Codec.(*codecs.MPEG4Audio)
		if !ok {
			t.Fatalf("the second track is %T, want *codecs.MPEG4Audio", got.tracks[1].Codec)
		}
		if audio.Config == nil {
			t.Fatal("the MPEG-4 audio track carries no AudioSpecificConfig; the audio epoch has no record")
		}
		encoded, err := audio.Config.Marshal()
		if err != nil {
			t.Fatalf("re-encoding the AudioSpecificConfig: %v", err)
		}
		if len(encoded) == 0 {
			t.Error("the re-encoded AudioSpecificConfig is empty")
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the publisher's tracks were never read")
	}
}

// serveOneRTMP binds a loopback listener and runs handle over the first
// connection, closing it when handle returns.
func serveOneRTMP(t *testing.T, handle func(*gortmplib.ServerConn)) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a loopback RTMP listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		handle(&gortmplib.ServerConn{RW: conn})
	}()
	return listener
}

func mustParseRTMP(t *testing.T, listener net.Listener, app, key string) *url.URL {
	t.Helper()
	// The client's own format: the stream key is the fragment, which it moves
	// into the publish command (splitURL, client.go).
	parsed, err := url.Parse("rtmp://" + listener.Addr().String() + app + "#" + key)
	if err != nil {
		t.Fatalf("parsing the publish URL: %v", err)
	}
	return parsed
}

// The parameter sets every test here publishes with: ffmpeg 9.0.1's own, off a
// 320x240 25 fps libx264 encode, captured against a real ServerConn.
//
// Real sets rather than plausible ones, because ertmpVideoEpoch validates
// through internal/paramsets — an SPS mp4ff cannot size a picture from is a
// publish this door refuses, so a synthetic set would test the refusal instead
// of the path.
var (
	ertmpTestSPS = []byte{
		0x67, 0x42, 0xc0, 0x0d, 0xda, 0x05, 0x07, 0xec, 0x04, 0x40, 0x00, 0x00,
		0x03, 0x00, 0x40, 0x00, 0x00, 0x0c, 0x83, 0xc5, 0x0a, 0xa8,
	}
	ertmpTestPPS = []byte{0x68, 0xce, 0x0f, 0xc8}
)

// ertmpTestASC is 48 kHz stereo AAC-LC, the audio every lane and every test
// here publishes.
func ertmpTestASC() *mpeg4audio.AudioSpecificConfig {
	return &mpeg4audio.AudioSpecificConfig{
		Type:          mpeg4audio.ObjectTypeAACLC,
		SampleRate:    48000,
		ChannelConfig: 2,
	}
}

// ertmpIDRNAL and ertmpSliceNAL are one coded picture each: an IDR slice and a non-IDR
// one. Only the first byte matters to this path — the NAL type is what decides
// RandomAccess — and the rest is there so a sample has a length.
func ertmpIDRNAL(fill byte) []byte   { return append([]byte{0x65}, bytes.Repeat([]byte{fill}, 24)...) }
func ertmpSliceNAL(fill byte) []byte { return append([]byte{0x41}, bytes.Repeat([]byte{fill}, 24)...) }

// The HEVC parameter sets the extended-path tests publish, and the reason the
// extended path can be driven at all: gortmplib's own Writer announces an AVC
// track at track zero as a legacy FLV sequence header, and an HEVC one as a
// VideoExSequenceStart. So an hvc1 publish is the fixture door onto the FourCC
// path (#167).
//
// Both triples are real captures rather than plausible sets, for the reason
// ertmpTestSPS gives: internal/demux/testdata's capture-hevc.ts (Main) and
// capture-hevc-hdr10.ts (Main 10), both 640x360, so a change between them is a
// **profile** change and not a resolution one — the shape #167 names that a
// picture-size assertion could not tell from a stuck epoch.
var (
	ertmpTestHEVCVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
	}
	ertmpTestHEVCSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
		0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
		0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
	}
	ertmpTestHEVCPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}

	ertmpTestHEVC10VPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
	}
	ertmpTestHEVC10SPS = []byte{
		0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
		0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
		0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
	}
	ertmpTestHEVC10PPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}
)

// ertmpHEVCIDRNAL and ertmpHEVCTrailNAL are one coded picture each, the HEVC
// spelling of the two above: IDR_W_RADL (19) is 0x26 and TRAIL_R (1) is 0x02.
func ertmpHEVCIDRNAL(fill byte) []byte {
	return append([]byte{0x26, 0x01}, bytes.Repeat([]byte{fill}, 24)...)
}

func ertmpHEVCTrailNAL(fill byte) []byte {
	return append([]byte{0x02, 0x01}, bytes.Repeat([]byte{fill}, 24)...)
}

// ertmpHEVCFeed is an hvc1 publish: a run of frames, and optionally a second
// announcement mid-stream.
type ertmpHEVCFeed struct {
	frames int
	stepMS int

	// announce is a further announcement per entry, sent at the frame its key
	// names. gortmplib's Writer has no "re-announce" call, so an announcement
	// is a second Writer over the same connection — which is precisely what an
	// encoder that reconfigures sends: one more VideoExSequenceStart on a
	// publish already in flight.
	announce map[int]*codecs.H265
}

// announceOnly is a connection for a further Writer on one a first Writer
// already reads: since gortmplib v1.0.7 each Writer drains its connection on a
// goroutine of its own, and two of them race on its read buffer.
type announceOnly struct{ gortmplib.Conn }

func (announceOnly) Read() (message.Message, error) { return nil, io.EOF }

// publishERTMPHEVC publishes an hvc1 feed, so every video message on the wire
// is an extended one.
func publishERTMPHEVC(t *testing.T, addr net.Addr, app, key string, feed ertmpHEVCFeed) error {
	t.Helper()

	target, err := url.Parse("rtmp://" + addr.String() + "/" + app + "#" + key)
	if err != nil {
		return err
	}
	client := &gortmplib.Client{URL: target, Publish: true}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		return err
	}
	defer client.Close()

	track := &gortmplib.Track{Codec: &codecs.H265{
		VPS: ertmpTestHEVCVPS, SPS: ertmpTestHEVCSPS, PPS: ertmpTestHEVCPPS,
	}}
	writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{track}}
	if err := writer.Initialize(); err != nil {
		return err
	}

	step := time.Duration(feed.stepMS) * time.Millisecond
	for frame := 0; frame < feed.frames; frame++ {
		at := time.Duration(frame) * step
		if sets := feed.announce[frame]; sets != nil {
			track = &gortmplib.Track{Codec: sets}
			writer = &gortmplib.Writer{Conn: announceOnly{client}, Tracks: []*gortmplib.Track{track}}
			if err := writer.Initialize(); err != nil {
				return err
			}
		}
		au := [][]byte{ertmpHEVCTrailNAL(byte(frame))}
		if frame%25 == 0 {
			au = [][]byte{ertmpHEVCIDRNAL(byte(frame))}
		}
		if err := writer.WriteH265(track, at, at, au); err != nil {
			return err
		}
	}
	return nil
}

// ertmpFeed is what a test publishes: a run of video and audio at a fixed
// cadence.
type ertmpFeed struct {
	// frames is how many video frames to send, at stepMS apart.
	frames int
	stepMS int

	// audio sends one AAC frame per video frame when true, or this AC-3
	// syncframe when ac3 is set.
	audio bool
	ac3   []byte

	// From frame audioChangeAt the audio changes: the AC-3 syncframe becomes
	// ac3Change, or an AAC config message announces aacChange (#1144).
	audioChangeAt int
	ac3Change     []byte
	aacChange     *mpeg4audio.AudioSpecificConfig
	// aacRepeat re-sends the opening config at frame 25: the config in force,
	// which must open nothing.
	aacRepeat bool

	// sps and pps open the publish. A second pair in changeTo is sent as a
	// mid-stream sequence header at frame changeAt.
	sps, pps []byte
	changeTo []byte
	changeAt int

	// changeAgainTo is a second mid-stream sequence header, so a test can send
	// the sets in force again and then a real change and count the epochs
	// between them.
	changeAgainTo []byte
	changeAgainAt int
}

// publishERTMP publishes a feed to addr with gortmplib's own client, which is
// the only in-process RTMP publisher this repository has. It returns when the
// whole feed is written; the caller closes nothing.
func publishERTMP(t *testing.T, addr net.Addr, app, key string, feed ertmpFeed) error {
	t.Helper()
	return publishERTMPTLS(t, addr, app, key, feed, nil)
}

// publishERTMPTLS is the same publish over rtmps when roots is non-nil, which
// is how a test reaches a door whose #TLS block internal/output would have
// wrapped.
func publishERTMPTLS(
	t *testing.T, addr net.Addr, app, key string, feed ertmpFeed, roots *x509.CertPool,
) error {
	t.Helper()

	scheme := "rtmp://"
	if roots != nil {
		scheme = "rtmps://"
	}
	target, err := url.Parse(scheme + addr.String() + "/" + app + "#" + key)
	if err != nil {
		return err
	}
	client := &gortmplib.Client{URL: target, Publish: true}
	if roots != nil {
		client.TLSConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		return err
	}
	defer client.Close()

	sps, pps := feed.sps, feed.pps
	if sps == nil {
		sps, pps = ertmpTestSPS, ertmpTestPPS
	}
	video := &gortmplib.Track{Codec: &codecs.H264{SPS: sps, PPS: pps}}
	tracks := []*gortmplib.Track{video}
	var audio *gortmplib.Track
	if feed.audio {
		audio = &gortmplib.Track{Codec: &codecs.MPEG4Audio{Config: ertmpTestASC()}}
		if feed.ac3 != nil {
			audio = &gortmplib.Track{Codec: &codecs.AC3{SampleRate: 48000, ChannelCount: 2}}
		}
		tracks = append(tracks, audio)
	}

	writer := &gortmplib.Writer{Conn: client, Tracks: tracks}
	if err := writer.Initialize(); err != nil {
		return err
	}

	step := time.Duration(feed.stepMS) * time.Millisecond
	for frame := 0; frame < feed.frames; frame++ {
		at := time.Duration(frame) * step
		if feed.changeAgainTo != nil && frame == feed.changeAgainAt {
			if err := writer.WriteH264(video, at, at, [][]byte{feed.changeAgainTo, pps}); err != nil {
				return err
			}
		}
		for _, config := range []*mpeg4audio.AudioSpecificConfig{
			ertmpIf(feed.aacRepeat && frame == 25, ertmpTestASC()),
			ertmpIf(feed.aacChange != nil && frame == feed.audioChangeAt, feed.aacChange),
		} {
			if config == nil {
				continue
			}
			err := client.Write(&message.Audio{
				ChunkStreamID: message.AudioChunkStreamID, MessageStreamID: 0x1000000,
				Codec: message.CodecMPEG4Audio, Rate: message.AudioRate44100,
				Depth: message.AudioDepth16, IsStereo: true,
				AACType: message.AudioAACTypeConfig, AACConfig: config,
			})
			if err != nil {
				return err
			}
		}
		if feed.changeTo != nil && frame == feed.changeAt {
			// A mid-stream sequence header, which the legacy FLV video path
			// carries as an access unit of parameter sets.
			if err := writer.WriteH264(video, at, at, [][]byte{feed.changeTo, pps}); err != nil {
				return err
			}
		}
		au := [][]byte{ertmpSliceNAL(byte(frame))}
		if frame%25 == 0 {
			au = [][]byte{ertmpIDRNAL(byte(frame))}
		}
		if err := writer.WriteH264(video, at, at, au); err != nil {
			return err
		}
		if audio != nil && feed.ac3 != nil {
			syncframe := feed.ac3
			if feed.ac3Change != nil && frame >= feed.audioChangeAt {
				syncframe = feed.ac3Change
			}
			if err := writer.WriteAC3(audio, at, syncframe); err != nil {
				return err
			}
		} else if audio != nil {
			if err := writer.WriteMPEG4Audio(audio, at, bytes.Repeat([]byte{0x21}, 16)); err != nil {
				return err
			}
		}
	}
	return nil
}

// ertmpIf is value when ok, and nil otherwise.
func ertmpIf(ok bool, value *mpeg4audio.AudioSpecificConfig) *mpeg4audio.AudioSpecificConfig {
	if ok {
		return value
	}
	return nil
}

// ertmpOneMessageConn is a gortmplib.Conn that reads one message, forever. It
// is what the floor test below needs and nothing more: the library's dispatch
// decides on the message's Go type alone.
type ertmpOneMessageConn struct{ msg message.Message }

func (c *ertmpOneMessageConn) BytesReceived() uint64          { return 0 }
func (c *ertmpOneMessageConn) BytesSent() uint64              { return 0 }
func (c *ertmpOneMessageConn) Read() (message.Message, error) { return c.msg, nil }
func (c *ertmpOneMessageConn) Write(_ message.Message) error  { return nil }

var _ gortmplib.Conn = (*ertmpOneMessageConn)(nil)

// TestTheReadersDispatchDropsAnExtendedSequenceStart is the fifth library fact,
// and the one ertmpSequenceTap exists for (#167).
//
// Reader.Read's switch names *message.Video, VideoExCodedFrames and
// VideoExFramesX, so those three reach a track's callback — and on a reader
// with no tracks set up they say so, by name. A VideoExSequenceStart falls off
// the end of the same switch and Read returns nil: not refused, not counted,
// not dispatched. That asymmetry is the measurement. A publisher on the FourCC
// path announces every parameter-set change in exactly that message, so without
// a reading of our own an OBS-class HEVC encoder's reconfiguration is not
// observable here at all.
//
// When a gortmplib bump starts dispatching it, this test fails — and that is
// the signal that the tap can go.
func TestTheReadersDispatchDropsAnExtendedSequenceStart(t *testing.T) {
	dispatched := func(msg message.Message) bool {
		reader := &gortmplib.Reader{Conn: &ertmpOneMessageConn{msg: msg}}
		// No Initialize, so no track is set up: a message the switch dispatches
		// reports that, and one it does not returns nil.
		return reader.Read() != nil
	}

	if dispatched(&message.VideoExSequenceStart{FourCC: message.FourCCHEVC}) {
		t.Error("gortmplib now dispatches a VideoExSequenceStart; ertmpSequenceTap can be removed (#167)")
	}
	// The control: the two extended messages that *are* dispatched, so the
	// assertion above is about this message and not about the fixture.
	if !dispatched(&message.VideoExFramesX{FourCC: message.FourCCHEVC}) {
		t.Error("a VideoExFramesX was not dispatched either; the fixture proves nothing")
	}
	if !dispatched(&message.VideoExCodedFrames{FourCC: message.FourCCHEVC}) {
		t.Error("a VideoExCodedFrames was not dispatched either; the fixture proves nothing")
	}
}
