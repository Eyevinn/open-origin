package slate

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The audio backend's tests are held to the video one's standard next door, and
// answer one extra question it does not have: video slate only has to sit on the
// grid, and audio slate has to sit on it *the same way live audio does*. A frame
// rate divides the segment duration and an AAC frame does not — 96000 audio
// ticks is 93.75 frames — so where a filled audio segment starts and how many
// samples it holds are answers TIME-4 fixed for the live path, and a generator
// that arrived at its own would produce a span a player can decode and a
// timeline nobody can splice.
//
// So the parity assertions below do not compare against a formula restated here.
// They run a filled span and a synthesised live span through the same
// internal/packager and compare the boxes.

// liveAudioStep is one AAC frame in MPEG-2 TS's 90 kHz clock, which is the
// timescale a live audio unit's PTS is counted in on the way out of the demux:
// 1024 samples at 48 kHz is 1920 ticks at 90 kHz, exactly.
const liveAudioStep = samplesPerFrame * timing.MPEG2TSTimescale / timing.AudioTimescale

// audioSets builds a live AudioSpecificConfig at a channel count, the way a
// demux would have captured it — assembled from the three numbers rather than
// typed, so a reader can see which three they are.
func audioSets(t *testing.T, channels byte) api.ParamSets {
	t.Helper()

	var record bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: channels,
		SamplingFrequency:    int(timing.AudioTimescale),
	}
	if err := config.Encode(&record); err != nil {
		t.Fatalf("encoding a %d-channel AudioSpecificConfig: %v", channels, err)
	}
	return api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{record.Bytes()}}
}

// audioTarget is the audio leg of the same Configuration liveTarget describes:
// TIME-2's own 48000 timescale over the grid the video track counts in 240000.
func audioTarget(t *testing.T, channels byte) api.SlateTarget {
	t.Helper()

	video := liveTarget()
	return api.SlateTarget{
		Track:     "a-main",
		Timescale: timing.AudioTimescale,
		Grid:      video.Grid,
		ParamSets: audioSets(t, channels),
	}
}

// TestAFilledAudioTrackBuildsTheLiveInit is GEN-4 for the audio leg, and the
// channel count is the whole of why it runs twice: the packager's own hardcoded
// stereo was invisible to every stereo fixture in this tree and was found by
// Safari stalling on a mono ladder. A slate generator that assumed stereo would
// put the same defect back on the media side of the same init.
func TestAFilledAudioTrackBuildsTheLiveInit(t *testing.T) {
	for _, channels := range []byte{1, 2} {
		t.Run(fmt.Sprintf("%dch", channels), func(t *testing.T) {
			target := audioTarget(t, channels)

			spec := packager.TrackSpec{
				ID: target.Track, Kind: paramsets.KindAudio,
				Timescale: target.Timescale, ParamSets: target.ParamSets,
			}
			live, err := packager.InitSegment(spec)
			if err != nil {
				t.Fatalf("building the live init: %v", err)
			}

			units, err := New(Options{}).Generate(target, api.SlateSpan{
				FirstSegment: 900, Segments: 1, Elapsed: 12 * time.Second,
			})
			if err != nil {
				t.Fatalf("generating silence: %v", err)
			}
			if units[0].ParamSets == nil {
				t.Fatal("the unit that opens the span carries no parameter sets, so nothing downstream can build an init from it")
			}

			spec.ParamSets = *units[0].ParamSets
			filler, err := packager.InitSegment(spec)
			if err != nil {
				t.Fatalf("building the filler init: %v", err)
			}
			if !bytes.Equal(live, filler) {
				t.Errorf("the init built from a filled audio span is %d bytes and the live one is %d;\n"+
					"a player crossing live to filler would be handed a second init (GEN-4)",
					len(filler), len(live))
			}
		})
	}
}

// TestAFilledAudioSegmentIsIndistinguishableFromALiveOne is the acceptance
// criterion that matters most, and it is asserted on boxes rather than on
// arithmetic: a filled segment and a live one at the same number carry the same
// tfdt and the same number of samples.
//
// Both sides go through the real internal/packager, and the live side arrives
// the way live audio does — a 90 kHz source PTS mapped through an Interval
// anchor — so the two are not two readings of one formula. What the comparison
// catches is a generator whose frames sit on their own lattice: a phase offset
// of even one sample moves the first frame of roughly one segment in four across
// its boundary, which shows up here as a tfdt that differs by 1024 and a sample
// count that differs by one.
func TestAFilledAudioSegmentIsIndistinguishableFromALiveOne(t *testing.T) {
	const (
		firstSegment = 812345
		// Four segments is the shortest span that covers 94/94/94/93 — the
		// pattern that exists because 96000 audio ticks is 93.75 AAC frames —
		// plus a fifth whose first unit closes the fourth.
		compared = 4
	)

	target := audioTarget(t, 2)
	units, err := New(Options{}).Generate(target, api.SlateSpan{
		FirstSegment: firstSegment, Segments: compared + 1, Elapsed: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("generating silence: %v", err)
	}

	filled := packageAudio(t, target, fillerUnits(t, target, units))
	live := packageAudio(t, target, liveUnits(t, target, firstSegment, compared+1))

	for i := range int64(compared) {
		seg := int64(firstSegment) + i
		got, ok := filled[seg]
		if !ok {
			t.Fatalf("the filled span produced no segment %d", seg)
		}
		want, ok := live[seg]
		if !ok {
			t.Fatalf("the live span produced no segment %d", seg)
		}
		if got != want {
			t.Errorf("filled audio segment %d is %+v and the live one is %+v;\n"+
				"  a filled segment and a live one at the same number must carry the same "+
				"sample count and the same tfdt (TIME-4)", seg, got, want)
		}
	}

	// And the counts are the documented ones rather than merely equal to each
	// other, so a change that moved both sides together still fails.
	counts := make([]int, 0, compared)
	for i := range int64(compared) {
		counts = append(counts, filled[int64(firstSegment)+i].samples)
	}
	if want := []int{94, 94, 93, 94}; !slices.Equal(counts, want) {
		t.Errorf("the filled segments hold %v samples, want %v — 96000 ticks is 93.75 frames, "+
			"and which segments hold 94 is a function of where the span starts", counts, want)
	}
}

// TestEveryFilledFrameLandsInTheSegmentItWasAskedFor is the other half of the
// mapping, and the half the parity comparison cannot see: parity holds because
// the frames sit on the grid's own lattice, so it stays green even if the span's
// *edges* are wrong and the caller is handed a frame belonging to the segment
// before the one it asked to fill.
//
// That is not a cosmetic error. The sink fills one segment at a time, and a
// segment before the span is one the live media may already have completed — the
// packager would refuse the unit by name (TIME-1) if it were lucky and write 21
// ms of silence into a two-second position if it were not, which is the shape of
// the defect that took a rendition out of hls.js permanently once already.
//
// So the two claims are: every frame is inside the span, and filling two
// segments one at a time produces exactly what filling both at once does — no
// frame emitted twice, none skipped at the join.
func TestEveryFilledFrameLandsInTheSegmentItWasAskedFor(t *testing.T) {
	const first = 812345

	target := audioTarget(t, 2)
	generator := New(Options{})

	duration, err := timing.TrackSegmentDuration(target.Grid, target.Timescale)
	if err != nil {
		t.Fatalf("the audio segment duration: %v", err)
	}

	both, err := generator.Generate(target, api.SlateSpan{FirstSegment: first, Segments: 2})
	if err != nil {
		t.Fatalf("filling two segments at once: %v", err)
	}

	filled := map[int64]int{}
	for i, unit := range both {
		seg := unit.PTS / duration
		if seg < first || seg >= first+2 {
			t.Fatalf("unit %d presents at %d, which is segment %d — outside the span [%d, %d) it was asked for",
				i, unit.PTS, seg, first, first+2)
		}
		filled[seg]++
	}
	if len(filled) != 2 {
		t.Errorf("a two-segment span filled %d segments: %v", len(filled), filled)
	}

	// Segment by segment is how the sink asks (GEN-7 decides per evaluation
	// tick), so the two ways of asking have to agree frame for frame.
	var apart []api.MediaUnit
	for seg := range int64(2) {
		units, err := generator.Generate(target, api.SlateSpan{FirstSegment: first + seg, Segments: 1})
		if err != nil {
			t.Fatalf("filling segment %d alone: %v", first+seg, err)
		}
		apart = append(apart, units...)
	}
	if len(apart) != len(both) {
		t.Fatalf("filling two segments one at a time produced %d frames and filling both at once produced %d",
			len(apart), len(both))
	}
	for i := range both {
		if apart[i].PTS != both[i].PTS {
			t.Fatalf("frame %d presents at %d when the segments are filled one at a time and at %d when they are filled together",
				i, apart[i].PTS, both[i].PTS)
		}
	}
}

// TestSilenceIsAPureFunctionOfTheGrid is AD-3 for the audio leg, held down by a
// golden per channel count. Regenerability is what the fixture asserts: a
// catch-up view rendering this span next week, or a second node rendering it
// now, must produce these bytes (ARC-3, HA-4).
//
// A second generator asked the same question is the closest a unit test gets to
// that second node.
func TestSilenceIsAPureFunctionOfTheGrid(t *testing.T) {
	for _, channels := range []byte{1, 2} {
		t.Run(fmt.Sprintf("%dch", channels), func(t *testing.T) {
			target := audioTarget(t, channels)
			span := api.SlateSpan{FirstSegment: 812345, Segments: 2, Elapsed: 3 * time.Hour}

			units, err := New(Options{}).Generate(target, span)
			if err != nil {
				t.Fatalf("generating silence: %v", err)
			}
			testgolden.Assert(t, fmt.Sprintf("aac-48k-%dch-silence", channels), render(units))

			second, err := New(Options{}).Generate(target, span)
			if err != nil {
				t.Fatalf("generating silence a second time: %v", err)
			}
			for i := range units {
				if !bytes.Equal(units[i].Payload, second[i].Payload) {
					t.Fatalf("unit %d differs between two generators asked the same question", i)
				}
			}
		})
	}
}

// TestASpanIsOneSilenceFrame is the O(1) claim for audio: a filler span's
// buffers are one frame's, whatever the span's length.
//
// Pointer identity rather than an allocation count, for the reason the video
// test states: a generator that copied the frame per unit would keep an
// allocation counter flat and still be handing out sixty seconds of copies.
func TestASpanIsOneSilenceFrame(t *testing.T) {
	target := audioTarget(t, 2)
	generator := New(Options{})

	distinct := func(segments int64) int {
		t.Helper()
		units, err := generator.Generate(target, api.SlateSpan{
			FirstSegment: 4, Segments: segments, Elapsed: 90 * time.Second,
		})
		if err != nil {
			t.Fatalf("generating %d segments: %v", segments, err)
		}
		seen := map[*byte]bool{}
		for _, unit := range units {
			seen[&unit.Payload[0]] = true
		}
		return len(seen)
	}

	// Thirty segments is the sixty seconds the acceptance criterion names, and
	// three hundred is ten minutes of dead air.
	for _, segments := range []int64{1, 30, 300} {
		if got := distinct(segments); got != 1 {
			t.Errorf("a %d-segment span holds %d distinct frame buffers, want 1 — "+
				"the span's cost is growing with its length", segments, got)
		}
	}
}

// TestTheFilledSamplesAreSilence is the acceptance criterion that the media is
// what it claims to be, verified in-process rather than by ear.
//
// It reads the samples back out of a packaged segment — so what is judged is
// what a player would fetch, not what the generator returned — and then judges
// each one by parsing its AAC syntax. A decoder run would be the other way to do
// this and there is no AAC decoder in this module; the syntax is in fact the
// stronger statement of the two, because max_sfb = 0 empties section_data,
// scale_factor_data and spectral_data at once, and a frame with no spectral
// coefficients reconstructs the integer zero rather than something a threshold
// would have had to call silent.
func TestTheFilledSamplesAreSilence(t *testing.T) {
	for _, channels := range []byte{1, 2} {
		t.Run(fmt.Sprintf("%dch", channels), func(t *testing.T) {
			target := audioTarget(t, channels)
			units, err := New(Options{}).Generate(target, api.SlateSpan{
				FirstSegment: 1000, Segments: 2, Elapsed: time.Minute,
			})
			if err != nil {
				t.Fatalf("generating silence: %v", err)
			}

			written := newAudioWriter()
			pushAudio(t, target, fillerUnits(t, target, units), written)

			body, complete := written.segment(1000)
			if !complete {
				t.Fatal("the first filled segment was never completed")
			}
			parsed, err := mp4.DecodeFile(bytes.NewReader(body))
			if err != nil {
				t.Fatalf("parsing the filled segment: %v", err)
			}

			samples := 0
			for _, fragment := range parsed.Segments[0].Fragments {
				full, err := fragment.GetFullSamples(nil)
				if err != nil {
					t.Fatalf("reading the fragment's samples: %v", err)
				}
				for _, sample := range full {
					samples++
					if err := assertSilent(sample.Data, int(channels)); err != nil {
						t.Fatalf("sample %d of the filled segment is not silence: %v", samples, err)
					}
				}
			}
			if samples == 0 {
				t.Fatal("the filled segment carries no samples at all")
			}
		})
	}
}

// TestAnAudioTrackSlateCannotFillIsRefusedByName covers the refusals. Each of
// these is a real stream somewhere, and each of them would otherwise become a
// wrong picture — or a burst of noise — several stages downstream.
func TestAnAudioTrackSlateCannotFillIsRefusedByName(t *testing.T) {
	cases := map[string]func(*testing.T, *api.SlateTarget){
		"no records": func(_ *testing.T, target *api.SlateTarget) {
			target.ParamSets.Records = nil
		},
		"an undecodable AudioSpecificConfig": func(_ *testing.T, target *api.SlateTarget) {
			target.ParamSets.Records = [][]byte{{0xff}}
		},
		"HE-AAC, whose SBR doubles the frame length": func(t *testing.T, target *api.SlateTarget) {
			var record bytes.Buffer
			config := aac.AudioSpecificConfig{
				ObjectType:           aac.HEAACv1,
				ChannelConfiguration: 2,
				SamplingFrequency:    int(timing.AudioTimescale),
				ExtensionFrequency:   2 * int(timing.AudioTimescale), // SBR's output rate
			}
			if err := config.Encode(&record); err != nil {
				t.Fatalf("encoding an HE-AAC config: %v", err)
			}
			target.ParamSets.Records = [][]byte{record.Bytes()}
		},
		"a channel layout with no committed frame": func(t *testing.T, target *api.SlateTarget) {
			target.ParamSets = audioSets(t, 6)
		},
		"a timescale that is not the sampling rate": func(_ *testing.T, target *api.SlateTarget) {
			target.Timescale = timing.VideoTimescale
		},
		"a segment that is not a whole number of audio ticks": func(_ *testing.T, target *api.SlateTarget) {
			target.Grid.SegmentDuration = 480001
		},
	}

	for name, break_ := range cases {
		t.Run(name, func(t *testing.T) {
			generator := New(Options{})
			target := audioTarget(t, 2)
			break_(t, &target)

			if generator.Supports(target) {
				t.Fatal("claimed as supported")
			}
			units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 1})
			if units != nil {
				t.Errorf("%d units were produced alongside the refusal", len(units))
			}
			if !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Fatalf("error = %v, want it to match api.ErrUnsupportedCodec", err)
			}
			if !strings.Contains(err.Error(), "aac") {
				t.Errorf("error = %q, want it to name the track it refused", err)
			}
		})
	}
}

// TestA441kHzTrackGetsNoSlate is TIME-4's 44.1 kHz note on the generator: the
// track is accepted and counted in 48000, the timescale every audio track is
// written in, and the slate refuses it rather than filling it (#738 option (b′),
// recorded by decision 2026-11-18 in #2174).
//
// It is not the table's "a timescale that is not the sampling rate" case. That
// one asks with a 48 kHz config at 240000; this is the target a 44.1 kHz channel
// actually hands the generator, the rate off TIME-2's and the timescale on it.
// The committed silence frame is chosen by channel count alone, so a generator
// that let this target through would fill a 44.1 kHz track with 48 kHz silence
// under an init that says 44100.
func TestA441kHzTrackGetsNoSlate(t *testing.T) {
	var record bytes.Buffer
	config := aac.AudioSpecificConfig{
		ObjectType:           aac.AAClc,
		ChannelConfiguration: 2,
		SamplingFrequency:    44100,
	}
	if err := config.Encode(&record); err != nil {
		t.Fatalf("encoding a 44.1 kHz AudioSpecificConfig: %v", err)
	}
	target := audioTarget(t, 2)
	target.ParamSets.Records = [][]byte{record.Bytes()}
	if target.Timescale != timing.AudioTimescale {
		t.Fatalf("the target counts in %d, want TIME-4's %d", target.Timescale, timing.AudioTimescale)
	}

	generator := New(Options{})
	if generator.Supports(target) {
		t.Error("a 44.1 kHz track at timescale 48000 was claimed as fillable")
	}
	units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 1, Segments: 2})
	if len(units) != 0 {
		t.Errorf("%d units of silence were generated for a 44.1 kHz track", len(units))
	}
	if !errors.Is(err, api.ErrUnsupportedCodec) {
		t.Fatalf("error = %v, want it to match api.ErrUnsupportedCodec", err)
	}
	for _, want := range []string{"aac", "44100", "48000"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %q, want it to name %q", err, want)
		}
	}
}

// TestAVideoLossAndAnAudioLossAreIndependent is AD-5 on the generator: one
// generator serves both legs of a Configuration, and filling one track neither
// needs nor disturbs the other.
func TestAVideoLossAndAnAudioLossAreIndependent(t *testing.T) {
	generator := New(Options{})
	video, audio := liveTarget(), audioTarget(t, 2)

	if !generator.Supports(audio) {
		t.Fatal("the audio leg of a supported Configuration is not supported")
	}
	// Audio alone, which is the partial-loss case GEN-7 fills: a channel whose
	// picture is live and whose sound is gone.
	filled, err := generator.Generate(audio, api.SlateSpan{FirstSegment: 77, Segments: 1})
	if err != nil {
		t.Fatalf("filling the audio leg alone: %v", err)
	}
	for _, unit := range filled {
		if unit.TrackID != audio.Track {
			t.Fatalf("a unit for track %s came out of an audio-only fill", unit.TrackID)
		}
	}

	// And the video leg still answers for itself afterwards, from the same
	// generator and the same cache.
	if _, err := generator.Generate(video, api.SlateSpan{FirstSegment: 77, Segments: 1}); err != nil {
		t.Fatalf("filling the video leg after the audio one: %v", err)
	}
}

// segmentFacts is what a packaged audio segment says about where it starts and
// how much it holds — the two numbers TIME-4 fixes and the two a filled segment
// has to match a live one on.
type segmentFacts struct {
	tfdt     uint64
	samples  int
	duration uint64
}

// packageAudio runs a run of grid units through a real packager and reads the
// facts back out of the boxes.
func packageAudio(t *testing.T, target api.SlateTarget, units []timing.GridUnit) map[int64]segmentFacts {
	t.Helper()

	written := newAudioWriter()
	pushAudio(t, target, units, written)

	facts := map[int64]segmentFacts{}
	for seg, body := range written.complete() {
		parsed, err := mp4.DecodeFile(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("parsing segment %d: %v", seg, err)
		}

		fact := segmentFacts{
			tfdt: parsed.Segments[0].Fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime(),
		}
		for _, fragment := range parsed.Segments[0].Fragments {
			for _, sample := range fragment.Moof.Traf.Trun.Samples {
				fact.samples++
				fact.duration += uint64(sample.Dur)
			}
		}
		facts[seg] = fact
	}
	return facts
}

// pushAudio packages one track's units.
func pushAudio(t *testing.T, target api.SlateTarget, units []timing.GridUnit, written *audioWriter) {
	t.Helper()

	media, err := packager.New(packager.Options{
		Writer: written,
		Tracks: []packager.TrackSpec{{
			ID: target.Track, Kind: paramsets.KindAudio,
			Timescale: target.Timescale, ParamSets: target.ParamSets,
		}},
		Clock: timing.SystemClock{},
	})
	if err != nil {
		t.Fatalf("building the packager: %v", err)
	}
	for _, unit := range units {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
}

// testGrid is the Configuration's grid as internal/timing builds it.
func testGrid(t *testing.T, target api.SlateTarget) timing.Grid {
	t.Helper()

	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   target.Grid.SegmentDuration,
		Timescale:         target.Grid.Timescale,
		FrameRate:         target.Grid.FrameRate,
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the target's grid: %v", err)
	}
	return grid
}

// fillerUnits places generated units on the grid the way the sink will (GEN-4,
// issue #7): the generator's timestamps are already grid time, so the anchor
// that carries them is the identity map.
func fillerUnits(t *testing.T, target api.SlateTarget, units []api.MediaUnit) []timing.GridUnit {
	t.Helper()

	grid := testGrid(t, target)
	track, err := grid.Track(target.Timescale)
	if err != nil {
		t.Fatalf("the track's grid: %v", err)
	}
	anchor := timing.Anchor{PTS: 0, Timescale: target.Timescale, At: timing.Epoch()}

	placed := make([]timing.GridUnit, 0, len(units))
	for _, unit := range units {
		placed = append(placed, timing.GridUnit{
			Unit:    unit,
			Grid:    grid,
			Anchor:  anchor,
			Segment: track.Segment(anchor.GridTime(grid, unit.PTS, target.Timescale)),
		})
	}
	return placed
}

// liveUnits is what an ingested 48 kHz audio track looks like over the same
// span: frames on the source's own 90 kHz clock, mapped onto the grid by an
// Interval anchor, which is the path internal/timing puts a real unit through.
//
// The payload is a byte pattern rather than a coded frame. What the comparison
// judges is where the samples land and how many there are, and a live encoder's
// bytes would only make the fixture look more real without making it say more.
func liveUnits(t *testing.T, target api.SlateTarget, firstSegment, segments int64) []timing.GridUnit {
	t.Helper()

	grid := testGrid(t, target)
	track, err := grid.Track(target.Timescale)
	if err != nil {
		t.Fatalf("the track's grid: %v", err)
	}

	// The anchor pins the source clock's zero to the grid's origin, which is
	// what an Interval opened at the epoch does. The first frame the loop emits
	// is then the first one at or after the span's first boundary — TIME-4's
	// rule as the ingest path reaches it.
	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: timing.Epoch()}

	first := ceilDiv(track.PresentationStart(firstSegment), samplesPerFrame)
	past := ceilDiv(track.PresentationStart(firstSegment+segments), samplesPerFrame)

	placed := make([]timing.GridUnit, 0, past-first)
	for frame := first; frame < past; frame++ {
		pts := frame * liveAudioStep
		placed = append(placed, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      target.Track,
				Payload:      bytes.Repeat([]byte{0xa5}, 96),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    grid.InstantOf(frame*samplesPerFrame, target.Timescale),
				RandomAccess: true,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: track.Segment(anchor.GridTime(grid, pts, target.Timescale)),
		})
	}
	return placed
}

// assertSilent parses one AAC-LC raw_data_block and reports why it is not
// silence, or nil when it is.
//
// It is an independent reader rather than a comparison against the embedded
// asset on purpose: comparing bytes would only say the generator handed out the
// file it embeds, and what has to be true is what those bytes mean. The rule it
// checks is a single one — no channel element carries any spectral data — read
// out of ISO/IEC 14496-3's syntax field by field.
func assertSilent(frame []byte, channels int) error {
	r := &bitReader{in: frame}

	elements := 0
	for {
		id, err := r.read(3)
		if err != nil {
			return err
		}
		if id == 0x7 { // ID_END
			break
		}

		switch id {
		case 0x0: // ID_SCE
			if _, err := r.read(4); err != nil { // element_instance_tag
				return err
			}
			if err := readChannelStream(r, true); err != nil {
				return err
			}
			elements++
		case 0x1: // ID_CPE
			if _, err := r.read(4); err != nil { // element_instance_tag
				return err
			}
			common, err := r.read(1)
			if err != nil {
				return err
			}
			if common == 1 {
				if err := readICSInfo(r); err != nil {
					return err
				}
				if _, err := r.read(2); err != nil { // ms_mask_present
					return err
				}
			}
			for range 2 {
				if err := readChannelStream(r, common == 0); err != nil {
					return err
				}
				elements++
			}
		default:
			return fmt.Errorf("syntactic element %d is not a channel element, "+
				"so this frame carries something other than audio", id)
		}
	}

	if elements != channels {
		return fmt.Errorf("the frame codes %d channels and its Configuration declares %d",
			elements, channels)
	}
	if err := r.padding(); err != nil {
		return err
	}
	return nil
}

// readChannelStream reads one individual_channel_stream() and refuses anything
// that could carry spectral content.
func readChannelStream(r *bitReader, ownWindow bool) error {
	if _, err := r.read(8); err != nil { // global_gain, which scales nothing here
		return err
	}
	if ownWindow {
		if err := readICSInfo(r); err != nil {
			return err
		}
	}
	// section_data(), scale_factor_data() and spectral_data() are empty at
	// max_sfb = 0, which readICSInfo has already insisted on, so the three
	// tool-presence flags follow immediately.
	for _, tool := range []string{"pulse", "TNS", "gain control"} {
		present, err := r.read(1)
		if err != nil {
			return err
		}
		if present != 0 {
			return fmt.Errorf("the frame carries %s data, which can put spectral content back", tool)
		}
	}
	return nil
}

// readICSInfo reads ics_info() and insists on the one field that makes the frame
// silent.
func readICSInfo(r *bitReader) error {
	if _, err := r.read(1); err != nil { // ics_reserved_bit
		return err
	}
	sequence, err := r.read(2)
	if err != nil {
		return err
	}
	if sequence != 0 {
		return fmt.Errorf("window_sequence is %d, not ONLY_LONG_SEQUENCE, so the frame is windowed as eight short blocks", sequence)
	}
	if _, err := r.read(1); err != nil { // window_shape
		return err
	}
	maxSFB, err := r.read(6)
	if err != nil {
		return err
	}
	if maxSFB != 0 {
		return fmt.Errorf("max_sfb is %d, so the frame codes %d scalefactor bands of spectral data", maxSFB, maxSFB)
	}
	predictor, err := r.read(1)
	if err != nil {
		return err
	}
	if predictor != 0 {
		return errors.New("predictor_data_present is set, so the frame reconstructs from a prediction rather than from nothing")
	}
	return nil
}

// bitReader reads MSB-first, which is the only order MPEG bitstreams have.
type bitReader struct {
	in []byte
	at int // bit position
}

func (r *bitReader) read(n int) (uint32, error) {
	if r.at+n > len(r.in)*8 {
		return 0, fmt.Errorf("the frame ends %d bits into a %d-bit field", len(r.in)*8-r.at, n)
	}
	var out uint32
	for range n {
		bit := r.in[r.at/8] >> (7 - r.at%8) & 1
		out = out<<1 | uint32(bit)
		r.at++
	}
	return out, nil
}

// padding checks that what is left is byte_alignment()'s zeros and nothing else.
func (r *bitReader) padding() error {
	left := len(r.in)*8 - r.at
	if left >= 8 {
		return fmt.Errorf("%d bits follow the block's end, which is more than byte alignment needs", left)
	}
	bits, err := r.read(left)
	if err != nil {
		return err
	}
	if bits != 0 {
		return errors.New("the block's trailing padding is not zero")
	}
	return nil
}

// audioWriter records what the packager wrote, per segment. It is the smallest
// api.OutputWriter that can answer "what bytes did segment N end up with", which
// is all these tests ask.
type audioWriter struct {
	open      map[int64]*bytes.Buffer
	completed map[int64][]byte
}

func newAudioWriter() *audioWriter {
	return &audioWriter{open: map[int64]*bytes.Buffer{}, completed: map[int64][]byte{}}
}

func (w *audioWriter) segment(seg int64) ([]byte, bool) {
	body, ok := w.completed[seg]
	return body, ok
}

func (w *audioWriter) complete() map[int64][]byte { return w.completed }

func (w *audioWriter) WriteInit(api.TrackID, int, []byte) error { return nil }

func (w *audioWriter) BeginSegment(_ api.TrackID, seg int64) (api.SegmentWriter, error) {
	body := &bytes.Buffer{}
	w.open[seg] = body
	return &audioSegmentWriter{writer: w, seg: seg, body: body}, nil
}

func (w *audioWriter) StartInterval(api.IntervalBoundary) error { return nil }
func (w *audioWriter) RemoveSegment(api.TrackID, int64) error   { return nil }
func (w *audioWriter) Close() error                             { return nil }

func (w *audioWriter) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", errors.New("this writer renders no manifests")
}

type audioSegmentWriter struct {
	writer *audioWriter
	seg    int64
	body   *bytes.Buffer
}

func (s *audioSegmentWriter) Append(chunk []byte) error {
	s.body.Write(chunk)
	return nil
}

func (s *audioSegmentWriter) Complete() error {
	s.writer.completed[s.seg] = s.body.Bytes()
	return nil
}

var _ api.OutputWriter = (*audioWriter)(nil)

// TestASynthesisedAudioConfigurationIsTheLiveOne is GEN-5's audio half, and it
// is a stronger statement than its video peer can make: the AudioSpecificConfig
// a 48 kHz stereo AAC-LC track states is a function of those two numbers alone,
// so the record a cold start synthesises is byte-identical to the record the
// real encoder will send.
//
// That is criterion three of #9 for audio, held at the only place it can be
// held down cheaply: when the media arrives the sink compares epochs by bytes,
// finds them equal, and adopts the track with no Configuration change and no new
// init at all.
func TestASynthesisedAudioConfigurationIsTheLiveOne(t *testing.T) {
	synthesised, err := SynthesiseAAC(int(timing.AudioTimescale), 2)
	if err != nil {
		t.Fatalf("synthesising a stereo 48 kHz config: %v", err)
	}

	live := audioSets(t, 2)
	if len(synthesised.Records) != 1 || !bytes.Equal(synthesised.Records[0], live.Records[0]) {
		t.Fatalf("the synthesised record is %x and a live one is %x; real media matching the "+
			"synthesised default would reconfigure the channel", synthesised.Records, live.Records)
	}

	target := audioTarget(t, 2)
	target.ParamSets = synthesised
	if !New(Options{}).Supports(target) {
		t.Error("a track carrying the synthesised config cannot be filled, so a cold-started " +
			"channel would open an audio track it never fills")
	}

	// A layout with no committed silence frame is refused here rather than at the
	// first outage: a Configuration opened for a track this package cannot fill
	// is a channel that went on air to serve nothing.
	if _, err := SynthesiseAAC(int(timing.AudioTimescale), 6); !errors.Is(err, api.ErrUnsupportedCodec) {
		t.Errorf("synthesising 5.1 returned %v, want api.ErrUnsupportedCodec", err)
	}
}
