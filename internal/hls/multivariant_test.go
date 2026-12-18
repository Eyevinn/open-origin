package hls

import (
	"errors"
	"strings"
	"testing"
	"time"

	// The bandwidth agreement below is a claim about two renderers, so the other
	// one has to be in the build. It is a test-only import: the two protocols share
	// segments, not code, and nothing outside this file reaches across.
	_ "github.com/Eyevinn/open-origin/internal/dash"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A renderer's contract is that it reads api.ManifestInput and nothing else. These
// tests hold it to that by never constructing anything but one: no store, no clock,
// no channel — so a renderer that grew a dependency on any of them would not
// compile against this file.
//
// Both documents are goldened here, over a three-rendition ladder, because a
// playlist's value is in its whole text: an attribute in the wrong place is still
// a valid tag. The route that serves them is goldened again in internal/output,
// against a different fixture, which is what tells "the renderer changed" apart
// from "the bridge changed".

// renderEpoch is the instant the fixture's Configuration opened, and a grid
// boundary. It is internal/dash's epoch, so a reader comparing the two protocols'
// tests is comparing the same channel.
var renderEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// firstSegment is the grid position renderEpoch names: floor(unix / d). It is
// spelled as arithmetic so moving the epoch cannot silently move the expectation.
var firstSegment = renderEpoch.Unix() / 2

// viewInstant6s is six seconds in — three complete segments, and a fourth in
// progress that must not be listed.
var viewInstant6s = renderEpoch.Add(6 * time.Second)

// viewInstant10s is five complete segments in, which is the earliest instant at
// which the deadline backstop can have ruled on a position the fixture's own
// window does not begin with: its grace is timing.DeadlineGraceSegments, so a
// still-open span reaches firstSegment+2 here and no further.
var viewInstant10s = renderEpoch.Add(10 * time.Second)

func TestTheRegistryAnswersForBothHLSDocuments(t *testing.T) {
	registered := api.RegisteredProtocols()

	for _, want := range []api.Protocol{api.ProtocolHLS, ProtocolMedia} {
		found := false
		for _, protocol := range registered {
			if protocol == want {
				found = true
			}
		}
		if !found {
			t.Errorf("RegisteredProtocols() = %v, want it to include %s", registered, want)
		}
	}
}

// TestTheMultivariantPlaylistIsAGolden pins the ladder's whole text. The fixture is
// examples/abr-ladder.cue's ladder: three video renditions at the bitrates that
// file declares, and the one audio track those three share.
func TestTheMultivariantPlaylistIsAGolden(t *testing.T) {
	testgolden.Assert(t, "index.m3u8", []byte(mustRender(t, ladder(viewInstant6s))))
}

// TestTheSameLadderRendersTheSameBytesEveryTime: api.ManifestInput.Inits is a map,
// so a renderer that emitted renditions in range order would produce different
// bytes on different runs of one input — the exact failure HA-4 forbids, and the one
// Go's randomized map order will find for you. Four tracks means twenty-four
// orderings, so thirty-two renders is a comfortable margin rather than a ritual.
func TestTheSameLadderRendersTheSameBytesEveryTime(t *testing.T) {
	in := ladder(viewInstant6s)
	first := mustRender(t, in)

	for range 32 {
		if again := mustRender(t, in); again != first {
			t.Fatalf("two renders of one ladder differ:\n%s\n---\n%s", first, again)
		}
	}
}

// TestEachVariantCarriesItsOwnRenditionsDescription: BANDWIDTH is what a player
// switches on and RESOLUTION is what it reports, so a value attached to the wrong
// rendition is worse than a wrong value — a client asked for the lowest bitrate
// fetches the highest.
func TestEachVariantCarriesItsOwnRenditionsDescription(t *testing.T) {
	body := mustRender(t, ladder(viewInstant6s))

	// The declared bitrate plus the audio group's, because a client playing this
	// variant fetches both. The audio track declares 128000.
	for _, want := range []string{
		`BANDWIDTH=6128000,CODECS="avc1.640028,mp4a.40.2",RESOLUTION=1920x1080,FRAME-RATE=25.000,VIDEO-RANGE=SDR,AUDIO="audio"`,
		`BANDWIDTH=3128000,CODECS="avc1.64001F,mp4a.40.2",RESOLUTION=1280x720,FRAME-RATE=25.000,VIDEO-RANGE=SDR,AUDIO="audio"`,
		`BANDWIDTH=1328000,CODECS="avc1.64001F,mp4a.40.2",RESOLUTION=960x540,FRAME-RATE=25.000,VIDEO-RANGE=SDR,AUDIO="audio"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the ladder does not carry\n  %s\nin\n%s", want, body)
		}
	}

	for _, want := range []string{"v1080.m3u8", "v720.m3u8", "v540.m3u8"} {
		if !strings.Contains(body, "\n"+want+"\n") {
			t.Errorf("the ladder does not point at %s:\n%s", want, body)
		}
	}
}

// TestTheLadderIsOrderedFromCheapestToMostExpensive. The HLS Authoring
// Specification asks a multivariant playlist to list its variants in ascending
// BANDWIDTH, and mediastreamvalidator — the Phase 6 conformance gate — reports on
// it. The startup behaviour is the reason behind the rule: a player with no
// bandwidth estimate has to guess, several guess the first variant listed, and the
// cheapest rendition is the guess that does not stall.
//
// This is deliberately not the order the renditions are named in. Sorting by track
// name put 1080p first here, purely because "v1080" sorts before "v540" as text,
// which is the most expensive variant offered to the client least able to say
// whether it can afford it.
func TestTheLadderIsOrderedFromCheapestToMostExpensive(t *testing.T) {
	body := mustRender(t, ladder(viewInstant6s))

	// The URIs in the order the document lists them, which is the order a client
	// reading top to bottom sees.
	var listed []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasSuffix(line, ".m3u8") && !strings.HasPrefix(line, "#") {
			listed = append(listed, line)
		}
	}

	want := []string{"v540.m3u8", "v720.m3u8", "v1080.m3u8"}
	if len(listed) != len(want) {
		t.Fatalf("the ladder lists %v, want the three video renditions %v:\n%s", listed, want, body)
	}
	for i := range want {
		if listed[i] != want[i] {
			t.Fatalf("the ladder lists %v, want ascending bitrate %v:\n%s", listed, want, body)
		}
	}
}

// TestTheAudioTrackIsARenditionGroupAndNotAVariant. Unified output produces one
// video track per rendition and one audio track beside them, never muxed — so a
// variant's video playlist has no audio in it and the audio has to arrive as a
// group the variant names. A ladder that made audio a fourth variant would offer a
// player a silent stream to switch to.
func TestTheAudioTrackIsARenditionGroupAndNotAVariant(t *testing.T) {
	body := mustRender(t, ladder(viewInstant6s))

	if got, want := strings.Count(body, "#EXT-X-MEDIA:"), 1; got != want {
		t.Errorf("the ladder carries %d EXT-X-MEDIA tags, want %d:\n%s", got, want, body)
	}
	if want := `#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="audio",NAME="a-main",` +
		`DEFAULT=YES,AUTOSELECT=YES,CHANNELS="2",URI="a-main.m3u8"`; !strings.Contains(body, want) {
		t.Errorf("the audio rendition is not described as\n  %s\nin\n%s", want, body)
	}
	if got, want := strings.Count(body, "#EXT-X-STREAM-INF:"), 3; got != want {
		t.Errorf("the ladder has %d variants, want one per video rendition (%d):\n%s", got, want, body)
	}
}

// TestARenditionStatesALanguageOnlyWhenOneWasDeclared. LANGUAGE is OPTIONAL on
// EXT-X-MEDIA, so a track nobody named a language for gets no attribute — and
// getting that wrong is not cosmetic. Every audio rendition used to carry a
// hardcoded LANGUAGE="und", and mediastreamvalidator 1.24.5 refuses "und" as an
// unrecognized primary language subtag: a MUST-fix finding earned by saying
// something instead of nothing.
//
// Both halves are asserted, because only one of them is the defect and only the
// other one is the feature: an implementation that dropped the attribute
// unconditionally would pass the first assertion and lose an operator's answer.
func TestARenditionStatesALanguageOnlyWhenOneWasDeclared(t *testing.T) {
	undeclared := mustRender(t, ladder(viewInstant6s))
	if strings.Contains(undeclared, "LANGUAGE") {
		t.Errorf("a track with no declared language still states one:\n%s", undeclared)
	}
	if strings.Contains(undeclared, "und") {
		t.Errorf("the placeholder mediastreamvalidator refuses is back:\n%s", undeclared)
	}

	in := ladder(viewInstant6s)
	ref := in.Inits["a-main"]
	ref.Language = "sv"
	in.Inits["a-main"] = ref

	declared := mustRender(t, in)
	if want := `NAME="a-main",LANGUAGE="sv",DEFAULT=YES`; !strings.Contains(declared, want) {
		t.Errorf("a declared language does not reach the rendition as\n  %s\nin\n%s", want, declared)
	}
}

// TestAnAudioOnlyConfigurationStillHasAVariant: HLS requires at least one
// EXT-X-STREAM-INF, so a Configuration with no video has to make its audio tracks
// the variants. The alternative is a document with a rendition group and nothing to
// select it from, which no client can play.
func TestAnAudioOnlyConfigurationStillHasAVariant(t *testing.T) {
	in := ladder(viewInstant6s)
	in.Inits = map[api.TrackID]api.InitRef{
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
	}

	body := mustRender(t, in)
	if !strings.Contains(body, `#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS="mp4a.40.2"`) {
		t.Errorf("an audio-only Configuration produced no variant:\n%s", body)
	}
	if strings.Contains(body, "#EXT-X-MEDIA:") {
		t.Errorf("an audio-only Configuration described a rendition group as well:\n%s", body)
	}
}

// TestTheLadderStatesThatItsSegmentsAreIndependent. EXT-X-INDEPENDENT-SEGMENTS
// states what PKG-6 already guarantees — every segment opens on an IDR, so each
// one decodes without the segments before it — and hlsreport grades a ladder that
// leaves the guarantee unstated as a Must Fix (item 6, OUT-10).
//
// It is asserted on the multivariant document and on the audio-only shape,
// because the two take different paths through the renderer and only one of them
// has video to hang a variant on; a tag written inside the video branch would
// pass the ladder and leave the audio-only document silent. Its position is
// asserted too: the tag applies to every playlist this document names, and a
// rendition listed above it is one a strict reader could take as outside the
// claim.
func TestTheLadderStatesThatItsSegmentsAreIndependent(t *testing.T) {
	audioOnly := ladder(viewInstant6s)
	audioOnly.Inits = map[api.TrackID]api.InitRef{
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
	}

	for name, in := range map[string]api.ManifestInput{"ladder": ladder(viewInstant6s), "audio-only": audioOnly} {
		body := mustRender(t, in)
		const tag = "#EXT-X-INDEPENDENT-SEGMENTS\n"
		if got := strings.Count(body, tag); got != 1 {
			t.Errorf("the %s document states independent segments %d times, want once:\n%s", name, got, body)
		}
		at := strings.Index(body, tag)
		for _, rendition := range []string{"#EXT-X-STREAM-INF:", "#EXT-X-MEDIA:"} {
			if first := strings.Index(body, rendition); first >= 0 && first < at {
				t.Errorf("the %s document lists a %s above the independence it claims for it:\n%s",
					name, rendition, body)
			}
		}
	}
}

// TestAnUndeclaredRenditionFallsBackToTheSameFigureDASHUses. Zero means undeclared,
// and both protocols then state a nominal figure. They must state the *same* one:
// mediastreamvalidator checks BANDWIDTH against real segment sizes while DASH-IF
// conformance checks @bandwidth, so a track whose two manifests disagreed would
// fail one gate and pass the other with nothing in either report naming the cause.
//
// The relation is stated as arithmetic rather than as two literals, because two
// literals is what a shared heuristic already is and the point is to catch it
// drifting on one side.
func TestAnUndeclaredRenditionFallsBackToTheSameFigureDASHUses(t *testing.T) {
	in := ladder(viewInstant6s)
	for track, ref := range in.Inits {
		ref.Bandwidth = 0
		in.Inits[track] = ref
	}
	// A measurement on one leg only, so this asserts the agreement over both
	// branches of the rule at once: the measured track and the fallback ones.
	in.MeasuredPeak = map[api.TrackID]int{"v720": 3_458_830}

	asDASH := in
	asDASH.Protocol = api.ProtocolDASH
	mpd, _, err := api.RenderManifest(asDASH)
	if err != nil {
		t.Fatalf("rendering the same input as DASH: %v", err)
	}

	audio := attribute(t, string(mpd), `id="a-main" bandwidth="`)
	for _, track := range []string{"v1080", "v720", "v540"} {
		video := attribute(t, string(mpd), `id="`+track+`" bandwidth="`)
		want := "BANDWIDTH=" + decimal(video+audio) + ","
		if body := mustRender(t, in); !strings.Contains(body, want) {
			t.Errorf("%s's undeclared variant does not state %s, which is DASH's %d plus %d:\n%s",
				track, want, video, audio, body)
		}
	}
}

// TestTheMeasuredPeakRaisesADeclarationItExceeds is the defect
// mediastreamvalidator found: a variant declared 3128000 while its segments
// delivered 3458830, and BANDWIDTH is defined as the peak the variant actually
// delivers rather than the one its author intended.
//
// The declaration is not discarded. It is the floor, so the two directions are
// asserted separately — a measurement above it wins, and a measurement below it
// loses. Over-declaring is a choice an operator is allowed to make (headroom for
// a CDN contract) and under-declaring is the direction that stalls a player, so
// max is not a tie-break, it is the whole rule.
func TestTheMeasuredPeakRaisesADeclarationItExceeds(t *testing.T) {
	in := ladder(viewInstant6s)
	// v720 as the live run measured it, and v540 measured comfortably under its
	// declaration. The audio is unmeasured, so the group still contributes its
	// declared 128000 and the arithmetic below stays readable.
	in.MeasuredPeak = map[api.TrackID]int{"v720": 3_458_830, "v540": 400_000}

	body := mustRender(t, in)
	for _, want := range []string{
		"BANDWIDTH=3586830,", // 3458830 measured + 128000 audio
		"BANDWIDTH=1328000,", // 1200000 declared, the 400000 measurement ignored
		"BANDWIDTH=6128000,", // 6000000 declared, unmeasured
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the ladder does not state %s in\n%s", want, body)
		}
	}
}

// TestTheIFrameColdStartBandwidthIsTheRenditionsWholeSegmentNominal pins the
// fix for the regression the macOS conformance run caught after #145: before
// any segment has been measured, a derived track's BANDWIDTH used to be its
// rendition's nominal bitrate divided by the frames in a position — on the
// theory that one frame is one frame's share of the segment. That theory is
// wrong: the one frame a derived segment carries is an IDR, not an average
// frame, and an IDR is several times an average frame's size. Dividing by
// the frame count (50, on this fixture's grid) manufactured a BANDWIDTH far
// below the segment's true peak, which is exactly the under-declaration RFC
// 8216 §4.3.4.2 forbids.
//
// The fix does not divide: the cold-start figure is the rendition's own
// nominal, undivided. That bounds the true value rather than guessing at
// it, because the IDR is one frame *within* the segment the nominal already
// estimates the whole of — a single frame's bytes cannot exceed the whole
// segment's.
func TestTheIFrameColdStartBandwidthIsTheRenditionsWholeSegmentNominal(t *testing.T) {
	body := mustRender(t, ladder(viewInstant6s))

	for _, want := range []string{
		// timing.NominalVideoBandwidth(960, 540, 25/1) = 600000, undivided.
		`BANDWIDTH=600000,CODECS="avc1.64001F",RESOLUTION=960x540,VIDEO-RANGE=SDR,URI="v540-iframe.m3u8"`,
		// timing.NominalVideoBandwidth(1280, 720, 25/1) = 1200000, undivided.
		`BANDWIDTH=1200000,CODECS="avc1.64001F",RESOLUTION=1280x720,VIDEO-RANGE=SDR,URI="v720-iframe.m3u8"`,
		// timing.NominalVideoBandwidth(1920, 1080, 25/1) = 2600000, undivided.
		`BANDWIDTH=2600000,CODECS="avc1.640028",RESOLUTION=1920x1080,VIDEO-RANGE=SDR,URI="v1080-iframe.m3u8"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the ladder does not state %s in\n%s", want, body)
		}
	}
}

// TestTheIFrameColdStartBandwidthCoversTheDerivedSegmentTheIssueMeasured
// replays the concrete numbers #145's own author measured on this project's
// golden fixtures against a channel's real output: a derived segment of
// about 21 KB against its parent's about 302 KB, over a 2-second grid — this
// fixture's own (480000/240000). That implies a true peak of 21000*8/2 =
// 84000 bit/s for the derived segment, and RFC 8216 §4.3.4.2 requires
// BANDWIDTH to be an upper bound on it even before a single segment has been
// measured, because a client may fetch the multivariant playlist once at
// startup and never see a later, corrected figure.
//
// The formula #145 shipped with (nominal ÷ frames) failed this for every
// rendition in the ladder — 12000, 24000 and 52000 bit/s, all below the
// 84000 floor. The fix must not.
func TestTheIFrameColdStartBandwidthCoversTheDerivedSegmentTheIssueMeasured(t *testing.T) {
	const (
		derivedSegmentBytes = 21_000
		segmentSeconds      = 2 // this fixture's grid: 480000 ticks / 240000 Hz
	)
	measuredFloor := derivedSegmentBytes * 8 / segmentSeconds // 84000 bit/s

	body := mustRender(t, ladder(viewInstant6s))
	for _, track := range []string{"v540-iframe", "v720-iframe", "v1080-iframe"} {
		line := iframeLine(t, body, track)
		got := attribute(t, line, "BANDWIDTH=")
		if got < measuredFloor {
			t.Errorf("%s declares BANDWIDTH=%d, which under-declares the %d bit/s"+
				" a real derived segment this size implies:\n%s", track, got, measuredFloor, line)
		}
	}
}

// iframeLine is the one #EXT-X-I-FRAME-STREAM-INF line naming track, so a test
// can read an attribute that is this variant's rather than the first one in the
// document.
func iframeLine(t *testing.T, body, track string) string {
	t.Helper()

	suffix := `URI="` + track + `.m3u8"`
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:") && strings.HasSuffix(line, suffix) {
			return line
		}
	}
	t.Fatalf("no #EXT-X-I-FRAME-STREAM-INF line for %s in\n%s", track, body)
	return ""
}

// TestAMeasuredVariantStatesItsAverageBandwidth. Apple's authoring specification
// asks a variant for AVERAGE-BANDWIDTH and its report reads it back, and it is
// the counterweight that makes a monotonic peak affordable: a client that plans
// on the average is not pushed down a rung by one spike.
//
// It is emitted only when every track the variant is assembled from has been
// measured. A declared bitrate is an encoder target and not an average, so
// filling the attribute from one would be inventing a fact — the same mistake
// LANGUAGE="und" was.
func TestAMeasuredVariantStatesItsAverageBandwidth(t *testing.T) {
	unmeasured := mustRender(t, ladder(viewInstant6s))
	if strings.Contains(unmeasured, "AVERAGE-BANDWIDTH") {
		t.Errorf("an unmeasured ladder states an average anyway:\n%s", unmeasured)
	}

	in := ladder(viewInstant6s)
	in.MeasuredPeak = map[api.TrackID]int{"v720": 3_458_830, "a-main": 132_000}
	in.MeasuredAverage = map[api.TrackID]int{"v720": 3_010_000, "a-main": 129_000}

	body := mustRender(t, in)
	// v720 is the only video track whose average is known, so it is the only
	// variant that may state one — the other two name the same measured audio
	// group but have no average of their own.
	if got, want := strings.Count(body, "AVERAGE-BANDWIDTH="), 1; got != want {
		t.Errorf("%d variants state an average, want %d:\n%s", got, want, body)
	}
	if want := "BANDWIDTH=3590830,AVERAGE-BANDWIDTH=3139000,"; !strings.Contains(body, want) {
		t.Errorf("v720 does not state\n  %s\nin\n%s", want, body)
	}

	// One unmeasured rendition in the group takes the average away from every
	// variant that names the group, even the ones whose own video is measured. A
	// client may select any rendition in the group, so an average that covered
	// only the measured ones would be an average of a group that is not this one
	// — and it would understate, which is the direction that matters.
	in.Inits["a-alt"] = api.InitRef{
		Track: "a-alt", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000,
	}

	thinned := mustRender(t, in)
	if strings.Contains(thinned, "AVERAGE-BANDWIDTH") {
		t.Errorf("a variant states an average over a group holding an unmeasured rendition:\n%s", thinned)
	}
}

// TestAnIFrameVariantStatesNoAverageBandwidth. AVERAGE-BANDWIDTH is the average
// segment bit rate of the Variant Stream and not an upper bound on it, so the
// cold-start argument that fixed BANDWIDTH cannot be carried across: there is no
// figure a renderer may over-state here and still be right about later. What it
// can state is the mean of however many segments this Configuration has weighed
// at render time, and a multivariant playlist a player fetches once at startup
// keeps that mean for the session.
//
// The numbers are the macOS lane's own at b55d90d, read out of that run's
// validator JSON: the 640x360 derived track declared 55_616 bit/s off its first
// segments and delivered 61_666 over the five minutes that followed.
// mediastreamvalidator reported it as "Measured average bitrate compared to
// multivariant playlist declared value exceeds error tolerance" (-50044),
// 10.88% against a 10% tolerance — the last Must Fix this packager owned.
//
// The ordinary variants keep theirs, and that is the half of this test that
// keeps the fix from over-reaching: one class of variant declines an OPTIONAL
// attribute, the attribute does not leave the ladder.
func TestAnIFrameVariantStatesNoAverageBandwidth(t *testing.T) {
	in := ladder(viewInstant6s)
	in.MeasuredAverage = map[api.TrackID]int{
		"v1080": 5_800_000, "v720": 2_900_000, "v540": 1_100_000, "a-main": 120_000,
		"v1080-iframe": 55_616, "v720-iframe": 41_380, "v540-iframe": 23_192,
	}

	body := mustRender(t, in)
	for _, track := range []string{"v540-iframe", "v720-iframe", "v1080-iframe"} {
		if line := iframeLine(t, body, track); strings.Contains(line, "AVERAGE-BANDWIDTH") {
			t.Errorf("%s states an average that a player reading this document once keeps"+
				" for the life of the session:\n  %s", track, line)
		}
	}
	if got, want := strings.Count(body, "AVERAGE-BANDWIDTH="), 3; got != want {
		t.Errorf("%d variants state an average, want %d — one per declared rendition:\n%s",
			got, want, body)
	}
}

// TestNoVariantStatesAnAverageAboveItsBandwidth is the invariant a validator
// checks and the one place the two measurements can contradict each other: they
// are published together by one writer, so an average above a peak means a
// caller supplied one map and not the other. The renderer folds the average into
// the maximum rather than dropping it, because dropping it would render a
// playlist that hides the disagreement.
func TestNoVariantStatesAnAverageAboveItsBandwidth(t *testing.T) {
	in := ladder(viewInstant6s)
	in.MeasuredAverage = map[api.TrackID]int{
		"v1080": 9_000_000, "v720": 3_500_000, "v540": 1_500_000, "a-main": 200_000,
	}

	body := mustRender(t, in)
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		bandwidth := attribute(t, line, "BANDWIDTH=")
		average := attribute(t, line, "AVERAGE-BANDWIDTH=")
		if average > bandwidth {
			t.Errorf("AVERAGE-BANDWIDTH=%d exceeds BANDWIDTH=%d in\n  %s", average, bandwidth, line)
		}
	}
}

// TestAChannelWithNoConfigurationCannotBeRendered: a renderer projects the events
// it was handed, and no Configuration at the view instant means no grid — which is
// a sentinel rather than an empty document, because an empty playlist is one a
// player retries forever.
func TestAChannelWithNoConfigurationCannotBeRendered(t *testing.T) {
	for name, render := range map[string]api.RendererFunc{
		"multivariant": renderMultivariant,
		"media":        renderMedia,
	} {
		t.Run(name, func(t *testing.T) {
			in := ladder(viewInstant6s)
			in.Events = nil

			if _, _, err := render(in); !errors.Is(err, api.ErrNoTimingLock) {
				t.Errorf("rendering with no events gave %v, want api.ErrNoTimingLock", err)
			}
		})
	}
}

// TestATrackWhoseCodecIsNotPackagedIsRefusedByName: the detection table is broader
// than what M1 packages (DEMUX-2), so a codec that reached a playlist is reported
// rather than emitted as a variant pointing at nothing.
func TestATrackWhoseCodecIsNotPackagedIsRefusedByName(t *testing.T) {
	in := ladder(viewInstant6s)
	in.Inits = map[api.TrackID]api.InitRef{
		"v1080": {Track: "v1080", Version: 1, ParamSets: api.ParamSets{
			Codec: api.CodecAV1, Records: [][]byte{{0x0a}},
		}},
	}

	_, _, err := renderMultivariant(in)
	if err == nil {
		t.Fatal("an AV1 track became a variant")
	}
	if !strings.Contains(err.Error(), "v1080") {
		t.Errorf("the error does not name the track it refused: %v", err)
	}
}

// --- fixtures -------------------------------------------------------------

// ladder is examples/abr-ladder.cue's channel as an api.ManifestInput: three video
// renditions with the bitrates that file declares, and the one audio track they
// share. The ConfigID is 7 rather than 1 so that a path built from it cannot pass
// by coincidence.
func ladder(at time.Time) api.ManifestInput {
	grid := api.GridConfig{
		SegmentDuration:   480000,
		Timescale:         240000,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
	return api.ManifestInput{
		Grid: grid,
		Inits: map[api.TrackID]api.InitRef{
			"v1080":  {Track: "v1080", Version: 1, ParamSets: paramSets1080, Bandwidth: 6_000_000},
			"v720":   {Track: "v720", Version: 1, ParamSets: paramSets720, Bandwidth: 3_000_000},
			"v540":   {Track: "v540", Version: 1, ParamSets: paramSets540, Bandwidth: 1_200_000},
			"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
			// The I-frame track each video rendition is packaged beside
			// (PKG-12, AD-3): the parent's parameter sets under its own key, and
			// no declared bitrate, because the operator declared the rendition.
			// They are in the fixture rather than in a fixture of their own so
			// that every test here is run against the ladder a channel actually
			// announces.
			"v1080-iframe": {Track: "v1080-iframe", Version: 1, ParamSets: paramSets1080},
			"v720-iframe":  {Track: "v720-iframe", Version: 1, ParamSets: paramSets720},
			"v540-iframe":  {Track: "v540-iframe", Version: 1, ParamSets: paramSets540},
		},
		Events: []api.TimelineEvent{
			api.ConfigurationOpened{
				ConfigID: 7,
				Grid:     grid,
				Tracks:   []api.TrackID{"a-main", "v1080", "v540", "v720"},
				Opened:   renderEpoch,
			},
			api.IntervalOpened{
				ConfigID:   7,
				IntervalID: 1,
				Anchor:     api.TimingAnchor{PTS: 0, At: renderEpoch},
				Opened:     renderEpoch,
			},
		},
		Window:   api.Window{From: at.Add(-time.Minute)},
		Protocol: api.ProtocolHLS,
		NowMS:    at.UnixMilli(),
	}
}

// The parameter sets are real, because a renderer derives a codec string, a
// resolution and a channel count from them and a fake would only ever exercise the
// error path. Each was produced by encoding one frame at that size and keeping the
// SPS and PPS the encoder emitted:
//
//	ffmpeg -f lavfi -i "testsrc2=size=1920x1080:rate=25" -frames:v 1 \
//	  -c:v libx264 -profile:v high -f h264 -
//
// The three resolutions differ so that a renderer attaching one rendition's
// description to another's variant fails here rather than in a player.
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

	// An AAC-LC AudioSpecificConfig: 48 kHz, stereo.
	audioParamSets = api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}}
)

// mustRender renders the input's own protocol through the registry, which is the
// path the origin takes.
func mustRender(t *testing.T, in api.ManifestInput) string {
	t.Helper()

	body, got, err := api.RenderManifest(in)
	if err != nil {
		t.Fatalf("rendering %s: %v", in.Protocol, err)
	}
	if want := "application/vnd.apple.mpegurl"; got != want {
		t.Errorf("content type = %q, want %q", got, want)
	}
	return string(body)
}

// attribute reads the integer that follows a prefix, so a cross-protocol relation
// can be stated as arithmetic instead of as a second literal.
func attribute(t *testing.T, body, prefix string) int {
	t.Helper()

	rest, found := cutPrefix(body, prefix)
	if !found {
		t.Fatalf("no %q in\n%s", prefix, body)
	}
	value := 0
	for _, c := range rest {
		if c < '0' || c > '9' {
			break
		}
		value = value*10 + int(c-'0')
	}
	if value == 0 {
		t.Fatalf("the value after %q is not a positive integer", prefix)
	}
	return value
}

func cutPrefix(body, prefix string) (string, bool) {
	at := strings.Index(body, prefix)
	if at < 0 {
		return "", false
	}
	return body[at+len(prefix):], true
}

// decimal renders an int the one way these tests render one.
func decimal(v int) string {
	if v == 0 {
		return "0"
	}
	var digits []byte
	for v > 0 {
		digits = append([]byte{byte('0' + v%10)}, digits...)
		v /= 10
	}
	return string(digits)
}

// --- VIDEO-RANGE ----------------------------------------------------------

// TestTheVideoRangeIsTheTransferFunctionAndNothingElse pins the whole mapping
// table, including the cases no fixture in this tree can produce.
//
// It is a table over paramsets.Colour rather than over parameter sets because
// the rule under test is "which of Apple's three words does this code point
// spell", and building a bitstream for every code point would test mp4ff's VUI
// reader a second time instead. The two rows that matter most are the ones a
// fixture cannot reach: a stream that described nothing arrives here as the
// standard's inferred 2, and mp4ff's leftover 0 arrives here only if
// paramsets.VideoColour ever stopped applying that inference — both must be SDR,
// and both are, so the renderer cannot be the thing that breaks if the inference
// moves.
//
// The wide-gamut SDR row is the one a reader is most likely to think is wrong:
// BT.2020 primaries on a BT.709 transfer is a real and common grading, and it is
// SDR. Keying VIDEO-RANGE on the primaries would call it PQ and every player
// would tone map a picture that needs no tone mapping.
func TestTheVideoRangeIsTheTransferFunctionAndNothingElse(t *testing.T) {
	for _, spec := range []struct {
		name   string
		colour paramsets.Colour
		want   string
	}{
		{"SMPTE ST 2084", paramsets.Colour{Primaries: 9, Transfer: 16, Matrix: 9, Present: true}, "PQ"},
		{"ARIB STD-B67", paramsets.Colour{Primaries: 9, Transfer: 18, Matrix: 9, Present: true}, "HLG"},
		{"BT.709", paramsets.Colour{Primaries: 1, Transfer: 1, Matrix: 1, Present: true}, "SDR"},
		{"BT.601", paramsets.Colour{Primaries: 6, Transfer: 6, Matrix: 6, Present: true}, "SDR"},
		{"wide gamut, SDR transfer", paramsets.Colour{Primaries: 9, Transfer: 1, Matrix: 9, Present: true}, "SDR"},
		{"the stream described nothing", paramsets.Colour{Primaries: 2, Transfer: 2, Matrix: 2}, "SDR"},
		{"mp4ff's leftover zero", paramsets.Colour{}, "SDR"},
	} {
		if got := videoRange(spec.colour); got != spec.want {
			t.Errorf("%s (%+v) renders VIDEO-RANGE=%s, want %s", spec.name, spec.colour, got, spec.want)
		}
	}
}

// TestEveryVariantStatesAVideoRange: the attribute is written on every
// EXT-X-STREAM-INF, not only on an HDR one.
//
// The SDR ladder is the case that matters here. The HLS Authoring Specification
// permits VIDEO-RANGE on an SDR rendition rather than requiring it, so a
// renderer that wrote it only for PQ and HLG would still pass conformance — and
// would leave a reader of the playlist unable to tell "this rendition is SDR"
// from "whatever produced this playlist did not look at the colour". This test
// is the difference between those two, and it is the reason the golden beside it
// changed on every variant.
func TestEveryVariantStatesAVideoRange(t *testing.T) {
	body := mustRender(t, ladder(viewInstant6s))

	variants := 0
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		variants++
		if !strings.Contains(line, "VIDEO-RANGE=SDR") {
			t.Errorf("a variant states no VIDEO-RANGE=SDR:\n  %s", line)
		}
	}
	if variants != 3 {
		t.Fatalf("the ladder rendered %d variants, want the fixture's 3:\n%s", variants, body)
	}
}

// TestTheHDRLadderIsAGolden pins the whole text of a PQ ladder, which is the one
// place the three attributes a client reads to decide it can play HDR appear
// together: hvc1.2.4 for Main 10, the resolution, and VIDEO-RANGE=PQ.
func TestTheHDRLadderIsAGolden(t *testing.T) {
	testgolden.Assert(t, "index.m3u8", []byte(mustRender(t, hdrLadder(viewInstant6s))))
}

// TestTheMainTenCodecStringFallsOutOfTheParameterSet is the assertion the task
// asked for, made where a player reads it rather than where it is computed.
//
// paramsets.VideoCodecString delegates to mp4ff's hevc.CodecString, so
// general_profile_idc 2 and the profile compatibility flags become hvc1.2.4
// without this repository computing anything — which is exactly why it is worth
// asserting: a delegation nobody checks is a delegation that can be replaced by
// a wrong local implementation without a test noticing. The level differs
// between the two rungs (L93 is 3.1, L90 is 3.0) and that is x265 answering for
// the frame size, not this packager rounding.
func TestTheMainTenCodecStringFallsOutOfTheParameterSet(t *testing.T) {
	body := mustRender(t, hdrLadder(viewInstant6s))

	for _, want := range []string{`CODECS="hvc1.2.4.L93.90,mp4a.40.2"`, `CODECS="hvc1.2.4.L90.90,mp4a.40.2"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the HDR ladder does not carry %s in\n%s", want, body)
		}
	}
	if strings.Contains(body, "hvc1.1.") {
		t.Errorf("a Main 10 rendition rendered as Main profile:\n%s", body)
	}
}

// TestAnHLGStreamStatesHLG covers the third value with a real encoder's bytes
// rather than with a hand-set number.
//
// The mapping table above already pins 18 to HLG, so this could look redundant.
// It is not: the table asserts what this renderer does with an 18, and this
// asserts that an ARIB STD-B67 stream actually arrives here as an 18. Those are
// two different claims, and the second one is about paramsets and mp4ff rather
// than about this file — which is the half that would break silently, because
// every other HDR fixture in this tree is PQ and would keep passing.
func TestAnHLGStreamStatesHLG(t *testing.T) {
	in := hdrLadder(viewInstant6s)
	in.Inits = map[api.TrackID]api.InitRef{
		"v720":   {Track: "v720", Version: 1, ParamSets: hlgParamSets720, Bandwidth: 3_000_000},
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
	}

	body := mustRender(t, in)
	if !strings.Contains(body, "VIDEO-RANGE=HLG") {
		t.Errorf("an ARIB STD-B67 rendition does not state VIDEO-RANGE=HLG:\n%s", body)
	}
}

// hdrLadder is the ladder fixture's HDR twin: two Main 10 PQ renditions and the
// same audio track, at the same ConfigID and the same grid, so a diff between
// the two goldens is a diff about colour and codec and nothing else.
func hdrLadder(at time.Time) api.ManifestInput {
	in := ladder(at)
	in.Inits = map[api.TrackID]api.InitRef{
		"v720":   {Track: "v720", Version: 1, ParamSets: pqParamSets720, Bandwidth: 3_000_000},
		"v540":   {Track: "v540", Version: 1, ParamSets: pqParamSets540, Bandwidth: 1_200_000},
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		// The I-frame tracks the packager derives from the two rungs (PKG-12).
		// They are in this fixture as well as in the SDR one because
		// VIDEO-RANGE is the attribute an HDR ladder is read for, and an
		// EXT-X-I-FRAME-STREAM-INF that said SDR over a PQ rendition would tell
		// a client the scrub track is a different stream from the one it is
		// scrubbing.
		"v720-iframe": {Track: "v720-iframe", Version: 1, ParamSets: pqParamSets720},
		"v540-iframe": {Track: "v540-iframe", Version: 1, ParamSets: pqParamSets540},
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
// writer and its reader agree about where the colour description sits.
//
// pqParamSets720 is internal/demux/testdata/capture-hevc-hdr10.ts's own VPS, SPS
// and PPS — the capture #103 produced and #104 read the colour out of — carried
// here as a literal under this tree's rule that a fixture shared between
// packages is a fixture neither package can change. The other two were produced
// the same way, from libx265 4.3 under ffmpeg 9.0.1, and differ from it only in
// the one field each is here to exercise:
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=960x540:rate=25:duration=0.2" \
//	  -c:v libx265 -preset ultrafast -pix_fmt yuv420p10le \
//	  -x265-params "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:\
//	keyint=5:min-keyint=5:open-gop=0:repeat-headers=1:info=0" -f hevc -
//
// with transfer=arib-std-b67 and size=1280x720 for the HLG one. info=0 is set
// where #103 deliberately left it out: that capture wants its producer recorded
// in an unregistered SEI, and these are three parameter sets with no SEI at all.
//
// What each reads back as, which is the whole reason they are here:
//
//	pqParamSets720   1280x720  hvc1.2.4.L93.90  primaries 9, transfer 16, matrix 9
//	pqParamSets540    960x540  hvc1.2.4.L90.90  primaries 9, transfer 16, matrix 9
//	hlgParamSets720  1280x720  hvc1.2.4.L93.90  primaries 9, transfer 18, matrix 9
//
// The two levels are x265's answer to the two frame sizes and not a rounding
// this packager applies.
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
	hlgParamSets720 = api.ParamSets{
		Codec: api.CodecHEVC,
		Records: [][]byte{
			{
				0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
				0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
			},
			{
				0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
				0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
				0x65, 0x95, 0x95, 0x29, 0x30, 0xBC, 0x05, 0xA8, 0x48, 0x90, 0x48, 0x20,
				0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
			},
			{0x44, 0x01, 0xC0, 0x73, 0xC1, 0x89},
		},
	}
)
