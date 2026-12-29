package dash

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A renderer's contract is that it reads api.ManifestInput and nothing else. These
// tests hold it to that by never constructing anything but one: no store, no clock,
// no channel — so a renderer that grew a dependency on any of them would not
// compile against this file.
//
// The bytes themselves are goldened where the whole document matters, which is in
// internal/output beside the route that serves it. What is here is the arithmetic
// and the refusals.

var renderEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

func TestTheRegistryAnswersForDASH(t *testing.T) {
	registered := api.RegisteredProtocols()

	found := false
	for _, protocol := range registered {
		if protocol == api.ProtocolDASH {
			found = true
		}
	}
	if !found {
		t.Errorf("RegisteredProtocols() = %v, want it to include %s", registered, api.ProtocolDASH)
	}
}

// TestTheGridBecomesTheTemplatesArithmetic: $Number$ is the grid position itself,
// which is what makes a URL, a store key and a wall-clock instant the same
// identifier. startNumber is therefore 0 and the period starts at the grid origin —
// anything else would make $Number$ an index into a period instead.
func TestTheGridBecomesTheTemplatesArithmetic(t *testing.T) {
	body := mustRender(t, input(renderEpoch.Add(6*time.Second)))

	for _, fragment := range []string{
		`type="dynamic"`,
		`availabilityStartTime="1970-01-01T00:00:00Z"`,
		`publishTime="2026-08-14T11:00:06Z"`,
		`start="PT0S"`,
		`startNumber="0"`,
		`timescale="240000"`,
		`duration="480000"`,
		`media="../7/v720/$Number$.m4s"`,
		`initialization="../7/v720/init-1.mp4"`,
		`frameRate="25"`,
	} {
		if !strings.Contains(body, fragment) {
			t.Errorf("the MPD does not carry %s:\n%s", fragment, body)
		}
	}
}

// TestTheClockAPlayerSyncsToIsTheNodesOwn: both documents name two UTCTiming
// sources, both the node's (#2626): first an http-head of the document itself,
// by its own relative name, which a player asks afresh on every sync; then
// urn:mpeg:dash:utc:direct:2014, the view instant the document was rendered
// for, to the second as publishTime is. A direct value alone goes stale in a
// player that re-reads it after a segment 404 (test/player/utctiming.test.mjs).
func TestTheClockAPlayerSyncsToIsTheNodesOwn(t *testing.T) {
	for _, at := range []time.Time{
		renderEpoch.Add(6*time.Second + 250*time.Millisecond),
		renderEpoch.Add(9*time.Second + 7*time.Millisecond),
	} {
		for name, render := range renderers {
			body := mustRenderWith(t, render, input(at))
			timings := parseMPD(t, body).UTCTimings
			if len(timings) != 2 ||
				timings[0].SchemeIdUri != "urn:mpeg:dash:utc:http-head:2014" || timings[0].Value != name ||
				timings[1].SchemeIdUri != "urn:mpeg:dash:utc:direct:2014" {
				t.Fatalf("%s at %s: UTCTiming is not http-head of %s, then direct:\n%s", name, at, name, body)
			}
			want := at.Truncate(time.Second)
			if got, err := time.Parse(time.RFC3339, timings[1].Value); err != nil || !got.Equal(want) {
				t.Errorf("%s: direct UTCTiming@value = %q, want the view instant %s", name, timings[1].Value, want.Format(time.RFC3339))
			}
		}
	}
}

// TestEachRepresentationDeclaresItsOwnMediaTimescale is the property that keeps the
// manifest and the boxes speaking one language.
//
// @timescale is the track's media timescale — the one its mdhd declares and its tfdt
// counts in — not the grid's. Declaring the grid's for every track is arithmetically
// right in this mode and wrong for the next one: SegmentTimeline's S@t is a tfdt read
// through @timescale, so a declared timescale that is not the media one turns every
// S@t into a conversion that is exact only by luck.
//
// What must not change is the wall-clock length, which is what the previous rule was
// protecting: @duration over @timescale is two seconds for every track either way.
func TestEachRepresentationDeclaresItsOwnMediaTimescale(t *testing.T) {
	body := mustRender(t, input(renderEpoch.Add(6*time.Second)))

	// Video counts in the Configuration's timescale by definition (TIME-2).
	if !strings.Contains(body, `media="../7/v720/$Number$.m4s" initialization="../7/v720/init-1.mp4" duration="480000" startNumber="0" timescale="240000"`) {
		t.Errorf("the video template does not declare 480000/240000:\n%s", body)
	}
	// Audio keeps its sample rate, and d is restated in it: 96000/48000.
	if !strings.Contains(body, `media="../7/a-main/$Number$.m4s" initialization="../7/a-main/init-1.mp4" duration="96000" startNumber="0" timescale="48000"`) {
		t.Errorf("the audio template does not declare 96000/48000:\n%s", body)
	}

	// The relation both templates have to hold, stated as arithmetic rather than as
	// two literals: every declared segment is the same two seconds.
	for _, declared := range [][2]int64{{480000, 240000}, {96000, 48000}} {
		if seconds := time.Duration(declared[0]) * time.Second / time.Duration(declared[1]); seconds != 2*time.Second {
			t.Errorf("%d/%d declares a %v segment, want 2s", declared[0], declared[1], seconds)
		}
	}
}

// TestA441kHzTrackIsDeclaredInThePackagersTimescale (#660): the packager writes
// every audio track's mdhd in timing.AudioTimescale, a 44.1 kHz one included, so
// that is the audio @timescale the $Number$ document states, and both documents
// render wherever the packager can segment. Declaring the sample rate instead
// made both answer 500 at d = 2.002 s and 6.006 s, where a segment is not a whole
// number of 44100 ticks.
func TestA441kHzTrackIsDeclaredInThePackagersTimescale(t *testing.T) {
	for _, each := range []struct {
		name string
		d    int64
		rate api.Rational
	}{
		{"d=2s", 2 * timing.VideoTimescale, api.Rational{Num: 25, Den: 1}},
		{"d=2.002s", 480480, api.Rational{Num: 30000, Den: 1001}},
		{"d=6.006s", 1441440, api.Rational{Num: 30000, Den: 1001}},
	} {
		t.Run(each.name, func(t *testing.T) {
			in := input(renderEpoch.Add(20 * time.Second))
			in.Grid.SegmentDuration, in.Grid.FrameRate = each.d, each.rate
			in.Events = []api.TimelineEvent{
				api.ConfigurationOpened{ConfigID: 7, Grid: in.Grid, Opened: renderEpoch},
			}
			in.Inits = map[api.TrackID]api.InitRef{
				"a-main": {Track: "a-main", Version: 1, ParamSets: fortyFourOneParamSets},
			}

			audio := representationBlock(t, mustRender(t, in), "a-main")
			for _, attribute := range []string{
				fmt.Sprintf(`timescale="%d"`, timing.AudioTimescale),
				fmt.Sprintf(`duration="%d"`, each.d*timing.AudioTimescale/in.Grid.Timescale),
			} {
				if !strings.Contains(audio, attribute) {
					t.Errorf("the audio template does not state %s, the packager's own mdhd timescale:\n%s", attribute, audio)
				}
			}
			if !strings.Contains(audio, `audioSamplingRate="44100"`) {
				t.Errorf("the sample rate left @audioSamplingRate:\n%s", audio)
			}
			mustRenderTimeline(t, in)
		})
	}
}

// TestTheAdvertisedDepthIsTheWindowTheCallerAsked: DASH's timeShiftBufferDepth is
// the window the caller asked for, which is the channel's window, the depth the
// node keeps; the HLS media playlists list hlsWindow of it (#1018).
func TestTheAdvertisedDepthIsTheWindowTheCallerAsked(t *testing.T) {
	at := renderEpoch.Add(10 * time.Minute)

	in := input(at)
	in.Window = api.Window{From: at.Add(-5 * time.Minute)}
	if body := mustRender(t, in); !strings.Contains(body, `timeShiftBufferDepth="PT5M"`) {
		t.Errorf("the MPD does not advertise a five-minute depth:\n%s", body)
	}

	// Never zero: a depth of nothing is a manifest a player cannot seek in at all,
	// and one segment is the floor a live edge always has. A window shorter than
	// one segment still lists that segment; a window of nothing lists nothing,
	// and is no document at all (#338).
	in.Window = api.Window{From: at.Add(-time.Second)}
	if body := mustRender(t, in); !strings.Contains(body, `timeShiftBufferDepth="PT2S"`) {
		t.Errorf("a zero-length window did not floor at one segment:\n%s", body)
	}
}

// TestTheDeclaredBandwidthIsWhatARepresentationStates: @bandwidth is the ABR
// switching input, and it is the one manifest value the stream cannot state — no
// AVC SPS without VUI HRD parameters carries a bitrate and no AudioSpecificConfig
// carries one at all. So it is the operator's declaration, and the declaration has
// to survive the trip through the timeline to here.
//
// The declared numbers below are deliberately not the nominal ones this package
// would otherwise compute for these fixtures (200000 and 128000), so a renderer
// that ignored the field would fail rather than agree by coincidence.
func TestTheDeclaredBandwidthIsWhatARepresentationStates(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.Inits = map[api.TrackID]api.InitRef{
		"v720":   {Track: "v720", Version: 1, ParamSets: videoParamSets, Bandwidth: 4_000_000},
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 96_000},
	}

	body := mustRender(t, in)
	for _, want := range []string{`id="v720" bandwidth="4000000"`, `id="a-main" bandwidth="96000"`} {
		if !strings.Contains(body, want) {
			t.Errorf("the MPD does not carry %s:\n%s", want, body)
		}
	}
	for _, unwanted := range []string{`bandwidth="200000"`, `bandwidth="128000"`} {
		if strings.Contains(body, unwanted) {
			t.Errorf("the MPD still carries the nominal figure %s over a declaration:\n%s", unwanted, body)
		}
	}
}

// TestAnUndeclaredBandwidthFallsBackToTheNominalFigure: zero means undeclared, and
// two things produce one — a timeline row written before InitRef carried the field,
// and a generated track with no operator declaration behind it. Neither may render
// @bandwidth="0", which is a Representation a player will not choose.
func TestAnUndeclaredBandwidthFallsBackToTheNominalFigure(t *testing.T) {
	// input() declares nothing, which is exactly the archived-row shape.
	body := mustRender(t, input(renderEpoch.Add(6*time.Second)))

	for _, want := range []string{`id="v720" bandwidth="200000"`, `id="a-main" bandwidth="128000"`} {
		if !strings.Contains(body, want) {
			t.Errorf("an undeclared track did not fall back to %s:\n%s", want, body)
		}
	}
}

// TestTheMeasuredPeakRaisesADeclarationItExceeds. @bandwidth is a claim about
// what a client must be able to pull, and a declaration is what the encoder was
// asked for rather than what it sent. Decision 7 predicted the gap and Apple's
// mediastreamvalidator measured it at 10.58% on the other protocol; a
// Representation whose @bandwidth sat under its playlist's BANDWIDTH would be
// one track described two ways.
//
// The declaration stays the floor, which is the half a renderer taking the
// measurement alone would lose, so both directions are asserted: a measurement
// above the declaration wins and one below it does not. Both documents are
// checked, because they are two renderings of one packaging.
func TestTheMeasuredPeakRaisesADeclarationItExceeds(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.Inits = map[api.TrackID]api.InitRef{
		"v720":   {Track: "v720", Version: 1, ParamSets: videoParamSets, Bandwidth: 4_000_000},
		"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 96_000},
	}
	in.MeasuredPeak = map[api.TrackID]int{"v720": 4_400_000, "a-main": 80_000}

	for _, protocol := range []api.Protocol{api.ProtocolDASH, ProtocolTimeline} {
		in.Protocol = protocol
		body, _, err := api.RenderManifest(in)
		if err != nil {
			t.Fatalf("rendering %s: %v", protocol, err)
		}
		for _, want := range []string{
			`id="v720" bandwidth="4400000"`, // measured above the declaration
			`id="a-main" bandwidth="96000"`, // measured below it, so the declaration stands
		} {
			if !strings.Contains(string(body), want) {
				t.Errorf("%s does not carry %s:\n%s", protocol, want, body)
			}
		}
	}
}

// TestAMeasuredAverageCannotExceedTheStatedBandwidth. HLS may state an
// AVERAGE-BANDWIDTH beside its BANDWIDTH, and a Representation whose @bandwidth
// sat below the average its playlist declares would be the two protocols
// disagreeing about one track. The average is therefore folded into the maximum
// here as well, where it never binds in practice — a mean is at most a peak —
// and binds exactly when a caller supplied one map and not the other.
func TestAMeasuredAverageCannotExceedTheStatedBandwidth(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.MeasuredAverage = map[api.TrackID]int{"v720": 900_000}

	body := mustRender(t, in)
	if want := `id="v720" bandwidth="900000"`; !strings.Contains(body, want) {
		t.Errorf("an average above the nominal figure did not raise @bandwidth to %s:\n%s", want, body)
	}
}

// TestVideoAndAudioBecomeTheirOwnAdaptationSets: a client switches within a group,
// so grouping by what the track carries is what makes an ABR ladder switchable and
// an audio track not a rendition of the video.
func TestVideoAndAudioBecomeTheirOwnAdaptationSets(t *testing.T) {
	body := mustRender(t, input(renderEpoch.Add(6*time.Second)))

	video := strings.Index(body, `contentType="video"`)
	audio := strings.Index(body, `contentType="audio"`)
	switch {
	case video < 0 || audio < 0:
		t.Fatalf("the MPD has %d video and %d audio adaptation sets:\n%s", video, audio, body)
	case video > audio:
		// Fixed rather than derived from a map, so adding a codec cannot reorder an
		// existing manifest (HA-4).
		t.Error("audio precedes video; the group order is meant to be fixed")
	}
}

// TestAChannelWithNoConfigurationCannotBeRendered: a renderer projects the events it
// was handed, and no Configuration at the view instant means no grid — which is a
// sentinel rather than an empty document, because an empty MPD is one a player
// retries forever.
func TestAChannelWithNoConfigurationCannotBeRendered(t *testing.T) {
	in := input(renderEpoch)
	in.Events = nil

	_, _, err := renderNumber(in)
	if !errors.Is(err, api.ErrNoTimingLock) {
		t.Errorf("rendering with no events gave %v, want api.ErrNoTimingLock", err)
	}
}

// TestATrackWhoseCodecIsNotPackagedIsRefusedByName: the detection table is broader
// than what M1 packages (DEMUX-2), so a codec that reached a manifest is reported
// rather than emitted as an empty Representation.
func TestATrackWhoseCodecIsNotPackagedIsRefusedByName(t *testing.T) {
	in := input(renderEpoch.Add(6 * time.Second))
	in.Inits = map[api.TrackID]api.InitRef{
		"v720": {Track: "v720", Version: 1, ParamSets: api.ParamSets{Codec: api.CodecAV1, Records: [][]byte{{0x0a}}}},
	}

	_, _, err := renderNumber(in)
	if err == nil {
		t.Fatal("an AV1 track was rendered as a Representation")
	}
	if !strings.Contains(err.Error(), "v720") {
		t.Errorf("the error does not name the track it refused: %v", err)
	}
}

// TestTheSmallestAcceptedDStatesItsStartNumberToTheEndOfTheHorizon (#567): the
// loader refuses a segmentDuration below 1 s because @startNumber is 32 bits,
// and on a 1 s grid a second Configuration that takes over at the last
// position 32 bits can state, 2106-02-07T06:28:15Z, still renders manifest.mpd.
// One position later is past the horizon and refused by name, so the floor and
// this guard meet exactly.
func TestTheSmallestAcceptedDStatesItsStartNumberToTheEndOfTheHorizon(t *testing.T) {
	const last = int64(1<<32 - 1)
	for _, c := range []struct {
		handover int64
		renders  bool
	}{{last, true}, {last + 1, false}} {
		opened := time.Unix(c.handover, 0).UTC()
		in := input(opened.Add(10 * time.Second))
		in.Grid.SegmentDuration = in.Grid.Timescale
		first := in.Events[0].(api.ConfigurationOpened)
		first.Grid = in.Grid
		second := first
		second.ConfigID, second.Opened = 8, opened
		in.Events = []api.TimelineEvent{first, in.Events[1], second,
			api.IntervalOpened{ConfigID: 8, IntervalID: 1, Anchor: api.TimingAnchor{PTS: 0, At: opened}, Opened: opened}}

		body, _, err := renderNumber(in)
		if !c.renders {
			if err == nil || !strings.Contains(err.Error(), "@startNumber cannot state in 32 bits") {
				t.Errorf("a handover at position %d rendered, or was refused for another reason: %v", c.handover, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("a handover at %s on a 1 s grid did not render: %v", opened.Format(time.RFC3339), err)
		}
		if want := `startNumber="4294967295"`; !strings.Contains(string(body), want) {
			t.Errorf("manifest.mpd does not state %s:\n%s", want, body)
		}
	}
}

// --- fixtures -------------------------------------------------------------

// input is one Configuration's ManifestInput. The ConfigID is 7 rather than 1 so
// that a path built from it cannot pass by coincidence.
func input(at time.Time) api.ManifestInput {
	grid := api.GridConfig{
		SegmentDuration:   480000,
		Timescale:         240000,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
	return api.ManifestInput{
		Grid: grid,
		Inits: map[api.TrackID]api.InitRef{
			"v720":   {Track: "v720", Version: 1, ParamSets: videoParamSets},
			"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets},
		},
		Events: []api.TimelineEvent{
			api.ConfigurationOpened{
				ConfigID: 7,
				Grid:     grid,
				Tracks:   []api.TrackID{"a-main", "v720"},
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
		Protocol: api.ProtocolDASH,
		NowMS:    at.UnixMilli(),
	}
}

// videoParamSets is x264's own High profile parameter set pair for a 480x270
// frame at level 3.1, carried unmodified:
//
//	ffmpeg -f lavfi -i "testsrc2=size=480x270:rate=25" -frames:v 1 \
//	  -c:v libx264 -profile:v high -level 3.1 -f h264 -
//
// It used to be that SPS with two bytes hand-patched into its VUI —
// num_units_in_tick 1001 and time_scale 48000 written over the emulation
// prevention that follows the aspect ratio, leaving the set two bytes shorter.
// Nothing read that far, so nothing noticed: mp4ff's AVC parser stops at the
// aspect ratio unless it is asked for the whole VUI, and both VideoDimensions
// and VideoCodecString ask for less. The colour reader this package gained for
// PKG-13 asks for all of it, and got EOF out of every Representation in this
// file — the fixture telling the truth about itself for the first time.
//
// The replacement is byte-identical through the patch point and yields the same
// 480x270 and the same avc1.64001F, so no expectation in this package moves.
// The frame rate that patched timing was trying to state was never read from
// here in any case: DASH's @frameRate comes from the grid.
var (
	videoParamSets = api.ParamSets{
		Codec: api.CodecAVC,
		Records: [][]byte{
			{
				0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x41, 0xe0, 0x8f, 0xeb, 0x01, 0x10,
				0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
				0x19, 0x60,
			},
			{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
		},
	}
	audioParamSets = api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}}

	// An AAC-LC AudioSpecificConfig at 44.1 kHz stereo — sampling frequency index 4
	// rather than 48 kHz's 3.
	fortyFourOneParamSets = api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x12, 0x10}}}
)

func mustRender(t *testing.T, in api.ManifestInput) string {
	t.Helper()

	body, contentType, err := renderNumber(in)
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	if got, want := contentType, "application/dash+xml"; got != want {
		t.Errorf("content type = %q, want %q", got, want)
	}
	return string(body)
}
