package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The ladder tests. Everything here is a fact a one-rendition channel could not
// have: that N Representations land in one AdaptationSet, that each one describes
// itself rather than its neighbour, and that the document's bytes do not depend on
// which order a map happened to be walked in.
//
// The renderer needed no change for any of it — grouping by kind, sorting by
// TrackID and looping the group were written in Phase 1 — which is exactly why the
// tests belong here. A property that holds by accident and a property that holds by
// design read the same until something is asserted about it.
//
// internal/channel's ladder_test.go (same basename) asks the layer below: that
// the trunk's independently fragmented renditions agree on what a segment number
// means before any of it reaches a manifest.

// TestTheLadderIsAGoldenAtAFrozenViewInstant pins the whole document for
// examples/abr-ladder.cue's channel: three video renditions at the bitrates that
// file declares, and the one audio track they share.
func TestTheLadderIsAGoldenAtAFrozenViewInstant(t *testing.T) {
	body, _, err := renderNumber(ladder(renderEpoch.Add(6 * time.Second)))
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	testgolden.Assert(t, "manifest.mpd", body)
}

// TestTheSameLadderRendersTheSameBytesEveryTime: api.ManifestInput.Inits is a map,
// so a renderer that emitted Representations in range order would produce different
// bytes on different runs of one input — the exact failure HA-4 forbids, and the one
// Go's randomized map order will find for you. Four tracks means twenty-four
// orderings, so thirty-two renders is a comfortable margin rather than a ritual.
func TestTheSameLadderRendersTheSameBytesEveryTime(t *testing.T) {
	in := ladder(renderEpoch.Add(6 * time.Second))
	first := mustRender(t, in)

	for range 32 {
		if again := mustRender(t, in); again != first {
			t.Fatalf("two renders of one ladder differ:\n%s\n---\n%s", first, again)
		}
	}
}

// TestEachRepresentationDescribesItsOwnRendition. @bandwidth is what a player
// switches on and @width/@height is what it reports, so a value attached to the
// wrong Representation is worse than a wrong value — a client asked for the lowest
// bitrate fetches the highest, with every signal on this node green.
func TestEachRepresentationDescribesItsOwnRendition(t *testing.T) {
	body := mustRender(t, ladder(renderEpoch.Add(6*time.Second)))

	for _, want := range []string{
		`id="v1080" bandwidth="6000000" width="1920" height="1080" frameRate="25" mimeType="video/mp4" codecs="avc1.640028"`,
		`id="v720" bandwidth="3000000" width="1280" height="720" frameRate="25" mimeType="video/mp4" codecs="avc1.64001F"`,
		`id="v540" bandwidth="1200000" width="960" height="540" frameRate="25" mimeType="video/mp4" codecs="avc1.64001F"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the ladder does not carry\n  %s\nin\n%s", want, body)
		}
	}
}

// TestTheLadderIsOneAdaptationSetPerKind: a client switches within a set, so three
// video renditions in one set is what makes them alternatives to each other. Three
// sets would offer a player three unrelated streams and no ladder at all.
func TestTheLadderIsOneAdaptationSetPerKind(t *testing.T) {
	body := mustRender(t, ladder(renderEpoch.Add(6*time.Second)))

	if got, want := strings.Count(body, `contentType="video"`), 1; got != want {
		t.Errorf("the ladder has %d video AdaptationSets, want %d:\n%s", got, want, body)
	}
	if got, want := strings.Count(body, "<Representation "), 4; got != want {
		t.Errorf("the ladder has %d Representations, want one per track (%d):\n%s", got, want, body)
	}
}

// TestCommonAttributesAreNotRepeatedAcrossAnAdaptationSetAndItsRepresentations
// pins the ISO/IEC 23009-1 Schematron rule the offline DASH-IF lane found. A
// common attribute may live at either level, but writing mimeType at both makes
// an otherwise schema-valid MPD non-conformant.
func TestCommonAttributesAreNotRepeatedAcrossAnAdaptationSetAndItsRepresentations(t *testing.T) {
	body := mustRender(t, ladder(renderEpoch.Add(6*time.Second)))

	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, "<AdaptationSet ") && strings.Contains(line, "mimeType=") {
			t.Errorf("an AdaptationSet repeats its Representations' mimeType common attribute:\n%s", body)
		}
	}
	if got, want := strings.Count(body, `mimeType="video/mp4"`), 3; got != want {
		t.Errorf("video mimeType appears %d times, want once on each of %d Representations:\n%s", got, want, body)
	}
	if got, want := strings.Count(body, `mimeType="audio/mp4"`), 1; got != want {
		t.Errorf("audio mimeType appears %d times, want once on its Representation:\n%s", got, body)
	}
}

// TestAnAdaptationSetStatesTheLanguageItsTracksWereDeclaredIn. DASH puts @lang on
// the AdaptationSet and nowhere below it — a Representation has no @lang — so the
// language has to be part of what makes a set rather than an attribute chosen
// after the grouping. A set holding two languages would either state one of them,
// which is false of half its Representations, or state none and throw the
// operator's answer away.
//
// The undeclared half is the one the conformance run cares about: no @lang at all,
// rather than the "und" its HLS counterpart used to carry.
func TestAnAdaptationSetStatesTheLanguageItsTracksWereDeclaredIn(t *testing.T) {
	undeclared := mustRender(t, ladder(renderEpoch.Add(6*time.Second)))
	if strings.Contains(undeclared, "lang=") {
		t.Errorf("a ladder nobody declared a language for still states one:\n%s", undeclared)
	}

	in := ladder(renderEpoch.Add(6 * time.Second))
	swedish := in.Inits["a-main"]
	swedish.Language = "sv"
	in.Inits["a-main"] = swedish
	in.Inits["a-eng"] = api.InitRef{
		Track: "a-eng", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000, Language: "en",
	}

	body := mustRender(t, in)
	if got, want := strings.Count(body, `contentType="audio"`), 2; got != want {
		t.Fatalf("two audio languages became %d AdaptationSets, want %d:\n%s", got, want, body)
	}
	if got, want := strings.Count(body, `contentType="video"`), 1; got != want {
		t.Errorf("the video ladder split into %d sets, want %d:\n%s", got, want, body)
	}
	for _, want := range []string{`lang="en"`, `lang="sv"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the MPD does not carry %s:\n%s", want, body)
		}
	}

	// English before Swedish, because the sets are ordered by the language and not
	// by whichever track the map happened to yield first (HA-4).
	if strings.Index(body, `lang="en"`) > strings.Index(body, `lang="sv"`) {
		t.Errorf("the language groups are not in a fixed order:\n%s", body)
	}
	// And a Representation still carries none: putting it there would be an
	// attribute the schema has no place for.
	if strings.Contains(body, `<Representation `+`id="a-eng" `) &&
		strings.Contains(body, `id="a-eng" lang=`) {
		t.Errorf("a Representation carries @lang, which DASH has no attribute for:\n%s", body)
	}

	// The SegmentTimeline document describes the same packaging, so it states
	// the same languages. Both documents render through the one AdaptationSet
	// builder (representation.go), so agreement holds by construction — the
	// assertion is kept because it checks the rendered bytes through the
	// registry, which is the seam a per-document builder would drift apart at.
	in.Protocol = ProtocolTimeline
	timeline, _, err := api.RenderManifest(in)
	if err != nil {
		t.Fatalf("rendering the same input as a SegmentTimeline MPD: %v", err)
	}
	for _, want := range []string{`lang="en"`, `lang="sv"`} {
		if !strings.Contains(string(timeline), want) {
			t.Errorf("the timeline MPD does not carry %s:\n%s", want, timeline)
		}
	}
}

// --- fixtures -------------------------------------------------------------

// ladder is examples/abr-ladder.cue's channel as an api.ManifestInput.
func ladder(at time.Time) api.ManifestInput {
	in := input(at)
	in.Inits = map[api.TrackID]api.InitRef{
		"v1080":  {Track: "v1080", Version: 1, ParamSets: paramSets1080, Bandwidth: 6_000_000},
		"v720":   {Track: "v720", Version: 1, ParamSets: paramSets720, Bandwidth: 3_000_000},
		"v540":   {Track: "v540", Version: 1, ParamSets: paramSets540, Bandwidth: 1_200_000},
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		// The I-frame tracks PKG-12 derives from the three rungs. They are in
		// the fixture rather than in a test of their own precisely because they
		// must change nothing here: the golden beside this file is the
		// assertion, and it did not move when they arrived.
		"v1080-iframe": {Track: "v1080-iframe", Version: 1, ParamSets: paramSets1080},
		"v720-iframe":  {Track: "v720-iframe", Version: 1, ParamSets: paramSets720},
		"v540-iframe":  {Track: "v540-iframe", Version: 1, ParamSets: paramSets540},
	}
	return in
}

// TestAnIFrameTrackIsNotARepresentation. A derived track carries its parent's
// parameter sets, so the kind split in adaptationSets would put it in the video
// AdaptationSet as a fourth Representation — a rung at a fiftieth of the bitrate
// that decodes as one picture every two seconds, which an ABR client would select
// exactly once and then never recover from.
//
// DASH gets silence rather than a rendering, and that is a decision rather than an
// omission: trick mode here would be an EssentialProperty and an AdaptationSet of
// its own, AD-3 emits it only if the derived-track design makes it free, and it
// does not. The right DASH answer to "where is the I-frame track" is that this
// packager does not publish one; the wrong one is a rung that is simply wrong.
func TestAnIFrameTrackIsNotARepresentation(t *testing.T) {
	for _, document := range []string{
		mustRender(t, ladder(renderEpoch.Add(6*time.Second))),
		mustRenderTimeline(t, ladder(renderEpoch.Add(6*time.Second))),
	} {
		for _, derived := range []string{"v1080-iframe", "v720-iframe", "v540-iframe"} {
			if strings.Contains(document, derived) {
				t.Errorf("the MPD names %s, which has no DASH rendering at all:\n%s",
					derived, document)
			}
		}
		if got, want := strings.Count(document, "<Representation"), 4; got != want {
			t.Errorf("the MPD carries %d Representations, want the fixture's %d:\n%s",
				got, want, document)
		}
	}
}

// The parameter sets are real, because a renderer derives a codec string and a
// resolution from them and a fake would only ever exercise the error path. Each was
// produced by encoding one frame at that size and keeping the SPS and PPS the
// encoder emitted:
//
//	ffmpeg -f lavfi -i "testsrc2=size=1920x1080:rate=25" -frames:v 1 \
//	  -c:v libx264 -profile:v high -f h264 -
//
// The three resolutions differ so that a renderer attaching one rendition's
// description to another's Representation fails here rather than in a player.
var (
	paramSets1080 = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0,
				0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xc8, 0x3c,
				0x60, 0xc6, 0x58,
			},
			{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
		},
	}
	paramSets720 = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0x50, 0x05, 0xbb, 0x01, 0x10,
				0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
				0x19, 0x60,
			},
			{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
		},
	}
	paramSets540 = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0xf0, 0x11, 0x7e, 0xf0, 0x11,
				0x00, 0x00, 0x03, 0x00, 0x01, 0x00, 0x00, 0x03, 0x00, 0x32, 0x0f, 0x18,
				0x31, 0x96,
			},
			{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
		},
	}
)

// --- colour ----------------------------------------------------------------

// TestTheHDRLadderIsAGolden pins the whole document for a PQ ladder: two Main 10
// Representations and the three CICP descriptors the AdaptationSet states about
// both of them.
//
// The whole text is goldened rather than three Contains assertions because a
// descriptor's position is load-bearing in a way its presence is not. DASH's
// schema puts a RepresentationBase's children before an AdaptationSet's own, so
// SupplementalProperty has to precede Representation; an MPD carrying the three
// URNs after the Representations would satisfy every substring check here and
// fail a schema validator.
func TestTheHDRLadderIsAGolden(t *testing.T) {
	body, _, err := renderNumber(hdrLadder(renderEpoch.Add(6 * time.Second)))
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	testgolden.Assert(t, "manifest.mpd", body)
}

// TestTheColourDescriptorsAreOnTheVideoSetAndBothDocumentsCarryThem.
//
// Two claims in one test because they fail together. The descriptors belong to
// the AdaptationSet a client switches within and not to the audio beside it —
// an audio AdaptationSet carrying colour primaries is nonsense a validator will
// not necessarily catch — and both MPDs describe one packaging, so a colour
// volume stated in the $Number$ document and missing from the SegmentTimeline
// one would be a track described two ways.
func TestTheColourDescriptorsAreOnTheVideoSetAndBothDocumentsCarryThem(t *testing.T) {
	in := hdrLadder(renderEpoch.Add(6 * time.Second))

	for _, protocol := range []api.Protocol{api.ProtocolDASH, ProtocolTimeline} {
		in.Protocol = protocol
		raw, _, err := api.RenderManifest(in)
		if err != nil {
			t.Fatalf("rendering %s: %v", protocol, err)
		}
		body := string(raw)

		for _, want := range []string{
			`<SupplementalProperty schemeIdUri="urn:mpeg:mpegB:cicp:ColourPrimaries" value="9">`,
			`<SupplementalProperty schemeIdUri="urn:mpeg:mpegB:cicp:TransferCharacteristics" value="16">`,
			`<SupplementalProperty schemeIdUri="urn:mpeg:mpegB:cicp:MatrixCoefficients" value="9">`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("%s does not carry\n  %s\nin\n%s", protocol, want, body)
			}
		}

		audio := body[strings.Index(body, `contentType="audio"`):]
		if strings.Contains(audio, "cicp") {
			t.Errorf("%s puts a CICP descriptor on the audio AdaptationSet:\n%s", protocol, body)
		}
	}
}

// TestEachCICPDescriptorCarriesItsOwnCodePoint is #366's DASH half, and the
// reason it exists is that the test above cannot tell the three descriptors
// apart. Its stream is 9/16/9, so writing the matrix into ColourPrimaries
// writes 9 where 9 belongs, and a mutation probe that did exactly that at
// representation.go passed every test in the tree (C4). Every colour-described
// set here before these two had primaries equal to matrix.
//
// Both documents, for the test above's reason, and both codecs, because the
// descriptors are one reading of paramsets.Colour whatever wrote the VUI.
func TestEachCICPDescriptorCarriesItsOwnCodePoint(t *testing.T) {
	for name, tc := range map[string]struct {
		sets                        api.ParamSets
		primaries, transfer, matrix string
	}{
		"x264 1/1/6":             {sets: bt601MatrixParamSets, primaries: "1", transfer: "1", matrix: "6"},
		"x265 1/13/6 full range": {sets: fullRangeParamSets, primaries: "1", transfer: "13", matrix: "6"},
	} {
		in := input(renderEpoch.Add(6 * time.Second))
		in.Inits["v720"] = api.InitRef{Track: "v720", Version: 1, ParamSets: tc.sets}
		for _, protocol := range []api.Protocol{api.ProtocolDASH, ProtocolTimeline} {
			in.Protocol = protocol
			raw, _, err := api.RenderManifest(in)
			if err != nil {
				t.Fatalf("%s: rendering %s: %v", name, protocol, err)
			}
			body := string(raw)
			for _, want := range []string{
				`<SupplementalProperty schemeIdUri="urn:mpeg:mpegB:cicp:ColourPrimaries" value="` + tc.primaries + `">`,
				`<SupplementalProperty schemeIdUri="urn:mpeg:mpegB:cicp:TransferCharacteristics" value="` + tc.transfer + `">`,
				`<SupplementalProperty schemeIdUri="urn:mpeg:mpegB:cicp:MatrixCoefficients" value="` + tc.matrix + `">`,
			} {
				if !strings.Contains(body, want) {
					t.Errorf("%s: %s does not carry\n  %s\nin\n%s", name, protocol, want, body)
				}
			}
		}
	}
}

// TestAnAdaptationSetWhoseStreamDescribedNoColourCarriesNoDescriptor is the
// asymmetry with HLS, asserted so that nobody "fixes" it into symmetry.
//
// The HLS renderer states VIDEO-RANGE=SDR for exactly this input, because SDR is
// one of the three words HLS has. DASH has no word for "the encoder did not
// say", so the three descriptors are omitted rather than written with the 2
// internal/paramsets infers — a manifest stating ColourPrimaries 2 would be this
// packager asserting an unknown colour volume in the encoder's voice, and a
// client cannot tell that apart from an encoder that really did signal 2.
//
// This is also the test that keeps every DASH golden in this tree still. If the
// unstated case ever started emitting descriptors, every SDR MPD would move.
func TestAnAdaptationSetWhoseStreamDescribedNoColourCarriesNoDescriptor(t *testing.T) {
	body := mustRender(t, ladder(renderEpoch.Add(6*time.Second)))

	for _, unwanted := range []string{"SupplementalProperty", "cicp"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("an SDR ladder carries %q:\n%s", unwanted, body)
		}
	}
}

// TestALadderThatDisagreesAboutItsColourVolumeIsRefused.
//
// One AdaptationSet carries one set of descriptors, so a ladder holding a PQ
// rendition beside an SDR one has no honest rendering: stating either volume
// describes half the Representations wrongly, and stating neither throws away
// what both encoders said. Refusing is the remaining answer, and it is the only
// place the "one colour volume per channel" assumption is enforced rather than
// documented — the configuration has no colour field to check it in.
//
// The error names both tracks, because "the ladder disagrees" sends an operator
// looking at three encoders and "v540 and v720 disagree" sends them at two.
func TestALadderThatDisagreesAboutItsColourVolumeIsRefused(t *testing.T) {
	in := hdrLadder(renderEpoch.Add(6 * time.Second))
	in.Inits["v540"] = api.InitRef{Track: "v540", Version: 1, ParamSets: hlgParamSets540, Bandwidth: 1_200_000}

	_, _, err := renderNumber(in)
	if err == nil {
		t.Fatal("a ladder mixing a PQ rendition with an SDR one rendered a manifest")
	}
	for _, want := range []string{"v540", "v720", "one colour volume per channel"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q: %v", want, err)
		}
	}
}

// TestARenditionThatStatedNothingDoesNotContradictOneThatDid: an unstated colour
// is silence, not a third opinion.
//
// The mixed-ladder refusal above must not fire on a ladder where one encoder
// simply wrote no colour description — that is one rendition saying nothing
// beside one saying BT.2020, which is not a disagreement, and refusing it would
// take a channel off air over an encoder's omission. The stated volume is what
// the AdaptationSet carries.
func TestARenditionThatStatedNothingDoesNotContradictOneThatDid(t *testing.T) {
	in := hdrLadder(renderEpoch.Add(6 * time.Second))
	in.Inits["v540"] = api.InitRef{Track: "v540", Version: 1, ParamSets: hevcSDRParamSets, Bandwidth: 1_200_000}

	body := mustRender(t, in)
	if !strings.Contains(body, `schemeIdUri="urn:mpeg:mpegB:cicp:TransferCharacteristics" value="16"`) {
		t.Errorf("the volume the one describing rendition stated was dropped:\n%s", body)
	}
}

// hdrLadder is the ladder fixture's HDR twin: two Main 10 PQ renditions and the
// same audio track, on the same grid and the same ConfigID, so a diff between
// the two goldens is a diff about colour and codec and nothing else.
func hdrLadder(at time.Time) api.ManifestInput {
	in := input(at)
	in.Inits = map[api.TrackID]api.InitRef{
		"v720":   {Track: "v720", Version: 1, ParamSets: pqParamSets720, Bandwidth: 3_000_000},
		"v540":   {Track: "v540", Version: 1, ParamSets: pqParamSets540, Bandwidth: 1_200_000},
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
	}
	for i, event := range in.Events {
		if opened, ok := event.(api.ConfigurationOpened); ok {
			opened.Tracks = []api.TrackID{"a-main", "v540", "v720"}
			in.Events[i] = opened
		}
	}
	return in
}

// The HEVC parameter sets are libx265's own, for the same reason the AVC ones
// above are x264's: a set this package synthesised would prove only that its
// writer and its reader agree about where a colour description sits. They are
// carried as literals in internal/hls too, under this tree's rule that a fixture
// shared between packages is a fixture neither package can change.
//
// pqParamSets720 is internal/demux/testdata/capture-hevc-hdr10.ts's own VPS, SPS
// and PPS — the capture #103 produced and #104 read the colour out of.
// pqParamSets540 was produced the same way at a second frame size,
// hlgParamSets540 differs from it in transfer=arib-std-b67 alone, and
// hevcSDRParamSets is x265 with no colour flags at all, which is the shape that
// leaves colour_description_present_flag clear:
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=960x540:rate=25:duration=0.2" \
//	  -c:v libx265 -preset ultrafast -pix_fmt yuv420p10le \
//	  -x265-params "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:\
//	keyint=5:min-keyint=5:open-gop=0:repeat-headers=1:info=0" -f hevc -
//
// What each reads back as, which is the whole reason they are here:
//
//	pqParamSets720    1280x720  hvc1.2.4.L93.90  9 / 16 / 9, described
//	pqParamSets540     960x540  hvc1.2.4.L90.90  9 / 16 / 9, described
//	hlgParamSets540    960x540  hvc1.2.4.L90.90  9 / 18 / 9, described
//	hevcSDRParamSets  1280x720  hvc1.1.6.L93.90  nothing described
var (
	pqParamSets720 = api.ParamSets{
		Codec: api.CodecHEVC,
		Records: [][]byte{
			{
				0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
				0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
			},
			{
				0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
				0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
				0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
				0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
			},
			{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40},
		},
	}
	pqParamSets540 = api.ParamSets{
		Codec: api.CodecHEVC,
		Records: [][]byte{
			{
				0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
				0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5A, 0x95, 0x94, 0x09,
			},
			{
				0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
				0x03, 0x00, 0x00, 0x03, 0x00, 0x5A, 0xA0, 0x07, 0x82, 0x00, 0x88, 0x7D,
				0xB6, 0x59, 0x59, 0x52, 0x93, 0x0B, 0xC0, 0x5A, 0x84, 0x88, 0x04, 0x82,
				0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
			},
			{0x44, 0x01, 0xC0, 0x73, 0xC1, 0x89},
		},
	}
	hlgParamSets540 = api.ParamSets{
		Codec: api.CodecHEVC,
		Records: [][]byte{
			{
				0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
				0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5A, 0x95, 0x94, 0x09,
			},
			{
				0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
				0x03, 0x00, 0x00, 0x03, 0x00, 0x5A, 0xA0, 0x07, 0x82, 0x00, 0x88, 0x7D,
				0xB6, 0x59, 0x59, 0x52, 0x93, 0x0B, 0xC0, 0x5A, 0x84, 0x89, 0x04, 0x82,
				0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
			},
			{0x44, 0x01, 0xC0, 0x73, 0xC1, 0x89},
		},
	}
	hevcSDRParamSets = api.ParamSets{
		Codec: api.CodecHEVC,
		Records: [][]byte{
			{
				0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
				0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
			},
			{
				0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
				0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
				0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
				0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
			},
			{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40},
		},
	}
)

// bt601MatrixParamSets and fullRangeParamSets are the demuxed epochs of
// internal/demux/testdata's capture-avc-bt601-matrix.ts and
// capture-hevc-full-range.ts, the two captures #366 added so that some stream
// in this tree has primaries that are not its matrix (commands in
// docs/internal/ffmpeg-references.md, "The two colour captures"):
//
//	bt601MatrixParamSets  640x360  x264  1 / 1 / 6, limited
//	fullRangeParamSets    640x360  x265  1 / 13 / 6, full range
var (
	bt601MatrixParamSets = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x1E, 0xAC, 0xB4, 0x05, 0x01, 0x7F, 0xCB, 0x80, 0xB5,
				0x01, 0x01, 0x06, 0x40, 0x00, 0x00, 0x03, 0x00, 0x40, 0x00, 0x00, 0x0C,
				0x83, 0xC5, 0x8B, 0xA8,
			},
			{0x68, 0xEF, 0x3C, 0xB0},
		},
	}
	fullRangeParamSets = api.ParamSets{
		Codec: api.CodecHEVC,
		Records: [][]byte{
			{
				0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
				0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x3F, 0x95, 0x94, 0x09,
			},
			{
				0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
				0x03, 0x00, 0x00, 0x03, 0x00, 0x3F, 0xA0, 0x05, 0x02, 0x01, 0x71, 0xF2,
				0xE5, 0x95, 0x95, 0x29, 0x30, 0xBC, 0x05, 0xB8, 0x08, 0x68, 0x30, 0x20,
				0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
			},
			{0x44, 0x01, 0xC0, 0x73, 0xC1, 0x89},
		},
	}
)
