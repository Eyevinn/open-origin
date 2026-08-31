package paramsets

import (
	"bytes"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The manifest-facing readers, tested against records a real encoder emitted or
// a real box encoder produced. Two questions: what a well-formed epoch says
// about its track, and what happens to a codec identity no reader here claims —
// which has to be a refusal naming the codec, because the alternative is a
// manifest stating numbers nobody parsed.

// The HEVC parameter sets are internal/demux/testdata/capture-hevc.ts's own,
// extracted through the independent route the demux goldens use (ffmpeg remux,
// mp4ff readback), so the expected codec string below is what mp4ff derives from
// the same SPS on that route rather than a value this package computed for
// itself. They are copied rather than imported for the reason every package in
// this tree keeps its own literal fixture bytes: a fixture shared between two
// packages is a fixture neither one can change.
var (
	testHEVCVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
	}
	testHEVCSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
		0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
		0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
	}
	testHEVCPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}
)

// testSPS and testPPS are a real AVC High profile parameter set pair, carried as
// bytes because that is how they travel everywhere else in this system.
var (
	testSPS = []byte{
		0x67, 0x64, 0x00, 0x15, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x62,
		0xd9, 0x60,
	}
	testPPS = []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}
)

// testASC is an AAC-LC AudioSpecificConfig for 48 kHz stereo, built rather than
// typed so a reader can see which three numbers it is.
var testASC = func() []byte {
	var out bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: 2,
		SamplingFrequency:    48000,
	}
	if err := config.Encode(&out); err != nil {
		panic("paramsets: the test's AudioSpecificConfig does not encode: " + err.Error())
	}
	return out.Bytes()
}()

func hevcSets() api.ParamSets {
	return api.ParamSets{
		Codec:   api.CodecHEVC,
		Records: [][]byte{testHEVCVPS, testHEVCSPS, testHEVCPPS},
	}
}

func avcSets() api.ParamSets {
	return api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{testSPS, testPPS}}
}

func aacSets() api.ParamSets {
	return api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{testASC}}
}

// ac3Sets and eac3Sets carry the records the demux derives from the two Dolby
// captures: an encoded dac3/dec3 box (ETSI TS 102 366 Annex F), built here
// through mp4ff directly so this package's tests do not depend on the framer
// they cross-check.
func ac3Sets(t *testing.T) api.ParamSets {
	t.Helper()
	return api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{encodeTestBox(t, &mp4.Dac3Box{
		FSCod: 0, BSID: 8, BSMod: 0, ACMod: 2, LFEOn: 0, BitRateCode: 10,
	})}}
}

func eac3Sets(t *testing.T) api.ParamSets {
	t.Helper()
	return api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{encodeTestBox(t, &mp4.Dec3Box{
		DataRate: 384,
		EC3Subs:  []mp4.EC3Sub{{FSCod: 0, BSID: 16, ACMod: 7, LFEOn: 1}},
	})}}
}

func encodeTestBox(t *testing.T, box mp4.Box) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := box.Encode(&out); err != nil {
		t.Fatalf("encoding the %s record: %v", box.Type(), err)
	}
	return out.Bytes()
}

func TestTheManifestFacingReadersDescribeHEVCAndDolby(t *testing.T) {
	// The expected string is what mp4ff derives from the same SPS on the
	// independent extraction route, and what ffprobe reads off the capture as
	// Main profile level 93.
	codec, err := VideoCodecString(hevcSets())
	if err != nil {
		t.Fatalf("the HEVC codec string: %v", err)
	}
	if codec != "hvc1.1.6.L93.90" {
		t.Errorf("the HEVC codec string is %q, want hvc1.1.6.L93.90", codec)
	}
	width, height, err := VideoDimensions(hevcSets())
	if err != nil {
		t.Fatalf("the HEVC dimensions: %v", err)
	}
	if width != 1280 || height != 720 {
		t.Errorf("the HEVC dimensions are %dx%d, want 1280x720", width, height)
	}

	for want, spec := range map[string]struct {
		sets     api.ParamSets
		rate     int
		channels int
	}{
		"ac-3": {ac3Sets(t), 48000, 2},
		"ec-3": {eac3Sets(t), 48000, 6},
	} {
		codec, rate, channels, err := AudioCodecString(spec.sets)
		if err != nil {
			t.Fatalf("the %s codec string: %v", want, err)
		}
		if codec != want || rate != spec.rate || channels != spec.channels {
			t.Errorf("the audio description is (%q, %d, %d), want (%q, %d, %d)",
				codec, rate, channels, want, spec.rate, spec.channels)
		}
	}
}

func TestTheManifestFacingReadersRefuseUnsupportedCodecsByName(t *testing.T) {
	video := avcSets()
	video.Codec = api.CodecAV1
	if _, _, err := VideoDimensions(video); err == nil || !strings.Contains(err.Error(), "av1") {
		t.Errorf("the dimension reader treated AV1 records as AVC: %v", err)
	}
	if _, err := VideoCodecString(video); err == nil || !strings.Contains(err.Error(), "av1") {
		t.Errorf("the video codec reader treated AV1 records as AVC: %v", err)
	}

	audio := aacSets()
	audio.Codec = api.CodecID("ac4")
	if _, _, _, err := AudioCodecString(audio); err == nil || !strings.Contains(err.Error(), "ac4") {
		t.Errorf("the audio codec reader treated AC-4 records as AAC: %v", err)
	}
}

// TestADolbyRecordThatContradictsItsCodecIsRefusedByTheReader is the derivation
// side of the seam internal/packager's init test covers on the mux side:
// nothing between the demux and here has vouched for the bytes, so a dec3
// arriving under the ac3 identity — or a record that is no box at all — is
// refused by name rather than described as something it is not. It matters here
// because this is the only validation either half performs: the packager now
// asks this function first and decodes the record afterwards.
func TestADolbyRecordThatContradictsItsCodecIsRefusedByTheReader(t *testing.T) {
	swapped := ac3Sets(t)
	swapped.Records = eac3Sets(t).Records
	if _, _, _, err := AudioCodecString(swapped); err == nil ||
		!strings.Contains(err.Error(), "dec3") {
		t.Errorf("an ac3 track with a dec3 record was described anyway: %v", err)
	}

	garbage := eac3Sets(t)
	garbage.Records = [][]byte{{0x01, 0x02, 0x03}}
	if _, _, _, err := AudioCodecString(garbage); err == nil {
		t.Error("a record that is no box at all was described anyway")
	}
}

// TestKindOfMapsTheCodecIdentitiesBothRenderersGroupBy pins the mapping the two
// manifest renderers share. A codec that moved sides here would put a track in
// an AdaptationSet of the wrong kind and a rendition group it does not belong
// to, in both protocols at once.
func TestKindOfMapsTheCodecIdentitiesBothRenderersGroupBy(t *testing.T) {
	for codec, want := range map[api.CodecID]TrackKind{
		api.CodecAAC:  KindAudio,
		api.CodecAC3:  KindAudio,
		api.CodecEAC3: KindAudio,
		api.CodecAVC:  KindVideo,
		api.CodecHEVC: KindVideo,
		api.CodecAV1:  KindVideo,
	} {
		if got := KindOf(api.ParamSets{Codec: codec}); got != want {
			t.Errorf("KindOf(%s) is %q, want %q", codec, got, want)
		}
	}
}
