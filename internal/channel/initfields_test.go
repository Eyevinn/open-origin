package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// describesTheSameInit is what decides whether a format change costs a
// Configuration, so this file is one pair per init-defining field. Each pair is
// a real encoder's output — hand-patching an SPS is what #105 cost — and each
// one's command is committed above its bytes.
//
// Two facts about real encoders shape the whole file, and both were measured
// here rather than assumed:
//
// **profile_idc and level_idc are derived from the coded picture.** x264 will
// not emit a High 4:2:2 SPS for 4:2:0 content (`-profile:v high422 -pix_fmt
// yuv420p` produced profile 0x42, byte-identical to plain 4:2:0), and it raises
// level_idc when the resolution or the bitrate rises. So **no naturally
// produced pair isolates resolution, chroma format or bit depth from the codec
// string** — every such pair moves both. That is why the comparison is `==` on
// a comparable struct rather than a field-by-field function: the correctness
// claim cannot rest on isolating fixtures, because for three of the fields
// there are none. Each test below therefore asserts two things: that
// describesTheSameInit distinguishes the pair, and that the *field itself*
// differs in initFieldsOf's output — which is what fails if a field stops being
// read.
//
// **The colour pair is the one that is genuinely isolated**, and it is the pair
// that matters most: same profile, same constraint flags, same level, same
// coded size, same sample grid, differing only in the VUI's colour
// description. It is the #104 trap as a test — the readers behind the codec
// string and the dimensions pass parseVUIBeyondAspectRatio false and report
// every field past the aspect ratio as absent rather than as an error, so a
// comparison built on those two alone declares these two SPSs identical and
// every other test in this tree still passes.

// The AVC fixtures, all from ffmpeg 9.0.1 / libx264 in
// docs/internal/ffmpeg-references.md's discipline. The base command is
//
//	ffmpeg -y -f lavfi -i "testsrc2=size=320x240:rate=25:duration=0.2" \
//	  -c:v libx264 -preset ultrafast -pix_fmt <PIX> [extra] -f h264 out.264
//
// and each variable below names the <PIX> and [extra] that produced it.
var (
	// -pix_fmt yuv420p. The control every other video pair is read against:
	// profile 0x42 constraint 0xC0 level 0x0D, 320x240, 4:2:0, 8-bit, and a VUI
	// that describes no colour.
	fieldsBaseSPS = []byte{
		0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x04, 0x40, 0x00, 0x00,
		0x03, 0x00, 0x40, 0x00, 0x00, 0x0C, 0x83, 0xC5, 0x0A, 0xA8,
	}

	// -pix_fmt yuv422p. chroma_format_idc 2, and profile 0x7A with it.
	fields422SPS = []byte{
		0x67, 0x7A, 0x00, 0x0D, 0xBC, 0xB4, 0x0A, 0x0F, 0xD8, 0x08, 0x80, 0x00,
		0x00, 0x03, 0x00, 0x80, 0x00, 0x00, 0x19, 0x07, 0x8A, 0x15, 0x50,
	}

	// -pix_fmt yuv420p10le. Ten-bit luma and chroma, and profile 0x6E with them.
	fields10BitSPS = []byte{
		0x67, 0x6E, 0x00, 0x0D, 0xA6, 0xCB, 0x40, 0xA0, 0xFD, 0x80, 0x88, 0x00,
		0x00, 0x03, 0x00, 0x08, 0x00, 0x00, 0x03, 0x01, 0x90, 0x78, 0xA1, 0x55,
	}

	// -pix_fmt yuv420p, plus
	//   -x264-params "colorprim=bt709:transfer=bt709:colormatrix=bt709:fullrange=on"
	//
	// The same 27-byte SPS m3-codecs-hdr produced for exactly this reason, and
	// the only fixture in this tree whose colour description is present.
	// Full range as well as BT.709, deliberately: video_full_range_flag lives
	// one bit in front of colour_description_present_flag, so a reader that
	// lost its place in the VUI would get the range wrong too.
	fieldsBT709SPS = []byte{
		0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x05, 0xB8, 0x08, 0x08,
		0x0A, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x64, 0x1E,
		0x28, 0x55, 0x40,
	}

	// The absorbed pair, and the one this whole task exists for: the same
	// encoder at two bitrates, with the level pinned so it does not move.
	//
	//	-t 0.4 -pix_fmt yuv420p -b:v {2000,4000}k -maxrate {2000,4000}k \
	//	  -bufsize {4000,8000}k -level 3.1 -x264-params "nal-hrd=cbr"
	//
	// They differ in exactly two bytes — bit_rate_value_minus1 inside
	// nal_hrd_parameters — and in nothing a decoder configures from. Two facts
	// the recipe had to be corrected for, both measured: `nal-hrd=cbr` on its
	// own is **not** enough (with only -b:v and a pinned level the two SPSs came
	// out byte-identical, because x264 wrote no HRD parameters at all, so
	// -maxrate and -bufsize are required), and without the pinned level x264
	// moves level_idc with the bitrate (0x15 to 0x1E), which makes a plain
	// bitrate change init-defining and no absorption at all.
	fieldsCBR2MSPS = []byte{
		0x67, 0x42, 0xC0, 0x1F, 0xDA, 0x05, 0x07, 0xEC, 0x04, 0x40, 0x00, 0x00,
		0x03, 0x00, 0x40, 0x00, 0x00, 0x0C, 0x98, 0xA0, 0x00, 0x3D, 0x09, 0x00,
		0x07, 0xA1, 0x39, 0xB0, 0x80, 0x1E, 0x30, 0x65, 0x40,
	}
	fieldsCBR4MSPS = []byte{
		0x67, 0x42, 0xC0, 0x1F, 0xDA, 0x05, 0x07, 0xEC, 0x04, 0x40, 0x00, 0x00,
		0x03, 0x00, 0x40, 0x00, 0x00, 0x0C, 0x99, 0x28, 0x00, 0x3D, 0x09, 0x00,
		0x07, 0xA1, 0x39, 0xB0, 0x80, 0x1E, 0x30, 0x65, 0x40,
	}

	// Every one of the encodes above emitted this PPS, so it is shared: a pair
	// that varied the PPS too would be two changes.
	fieldsPPS = []byte{0x68, 0xCE, 0x0F, 0xC8}

	// The HDR pair's second half: one SEI NAL carrying x265's own
	// mastering-display and content-light-level values, from the command line
	// that produced internal/demux/testdata/capture-hevc-hdr10.ts —
	// master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)
	// L(10000000,1) and max-cll=1000,400 — written through mp4ff's own SEI
	// encoder and committed as the bytes an encoder would have emitted.
	fieldsHDRSEINAL = []byte{
		0x06, 0x89, 0x18, 0x33, 0xC2, 0x86, 0xC4, 0x1D, 0x4C, 0x0B, 0xB8, 0x84,
		0xD0, 0x3E, 0x80, 0x3D, 0x13, 0x40, 0x42, 0x00, 0x98, 0x96, 0x80, 0x00,
		0x00, 0x03, 0x00, 0x01, 0x90, 0x04, 0x03, 0xE8, 0x01, 0x90, 0x80,
	}
)

func avcSets(sps []byte, extra ...[]byte) api.ParamSets {
	return api.ParamSets{
		Codec:   api.CodecAVC,
		Records: append([][]byte{sps, fieldsPPS}, extra...),
	}
}

// TestEveryInitDefiningFieldOpensAConfiguration is one row per field. Each row
// says which fields the pair moves, because for three of them a real encoder
// moves two at once and pretending otherwise would be the fiction this file
// exists to avoid.
func TestEveryInitDefiningFieldOpensAConfiguration(t *testing.T) {
	t.Parallel()
	mastering, lightLevel := paramsets.HDRSEIIn(api.CodecAVC, fieldsHDRSEINAL)
	if mastering == nil || lightLevel == nil {
		t.Fatalf("the committed SEI NAL yielded mastering %v and light level %v; both are in it",
			mastering, lightLevel)
	}

	for _, tc := range []struct {
		field string
		a, b  api.ParamSets
		// also names the other field the same change moves, for the pairs no
		// encoder can isolate.
		also string
		// differs reads the one field out of initFieldsOf's output, so a field
		// that stopped being read fails here and not only in the verdict.
		differs func(a, b initFields) bool
	}{
		{
			field:   "profile and level",
			a:       avcSets(fieldsBaseSPS),
			b:       avcSets(reconf720SPS),
			also:    "the coded size",
			differs: func(a, b initFields) bool { return a.codecString != b.codecString },
		},
		{
			field:   "the coded size",
			a:       avcSets(reconf720SPS),
			b:       avcSets(reconf1080SPS),
			also:    "the level, which a real encoder raises with the resolution",
			differs: func(a, b initFields) bool { return a.width != b.width || a.height != b.height },
		},
		{
			field:   "the chroma format",
			a:       avcSets(fieldsBaseSPS),
			b:       avcSets(fields422SPS),
			also:    "the profile, which x264 will not hold across a pixel format",
			differs: func(a, b initFields) bool { return a.sampling.Chroma != b.sampling.Chroma },
		},
		{
			field: "the bit depth",
			a:     avcSets(fieldsBaseSPS),
			b:     avcSets(fields10BitSPS),
			also:  "the profile, for the same reason",
			differs: func(a, b initFields) bool {
				return a.sampling.LumaDepth != b.sampling.LumaDepth ||
					a.sampling.ChromaDepth != b.sampling.ChromaDepth
			},
		},
		{
			field:   "the colour description",
			a:       avcSets(fieldsBaseSPS),
			b:       avcSets(fieldsBT709SPS),
			also:    "nothing — this is the isolated pair",
			differs: func(a, b initFields) bool { return a.colour != b.colour },
		},
		{
			field:   "the mastering display",
			a:       avcSets(fieldsBaseSPS),
			b:       avcSets(fieldsBaseSPS, mastering),
			also:    "nothing",
			differs: func(a, b initFields) bool { return a.hasMastering != b.hasMastering },
		},
		{
			field:   "the content light level",
			a:       avcSets(fieldsBaseSPS),
			b:       avcSets(fieldsBaseSPS, lightLevel),
			also:    "nothing",
			differs: func(a, b initFields) bool { return a.hasLightLevel != b.hasLightLevel },
		},
		{
			field:   "the audio sampling rate",
			a:       api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}},
			b:       api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x12, 0x10}}},
			also:    "nothing",
			differs: func(a, b initFields) bool { return a.samplingRate != b.samplingRate },
		},
		{
			field:   "the audio channel count",
			a:       api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}},
			b:       api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x88}}},
			also:    "nothing",
			differs: func(a, b initFields) bool { return a.channels != b.channels },
		},
		{
			field:   "the codec identity",
			a:       avcSets(fieldsBaseSPS),
			b:       api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}},
			also:    "everything",
			differs: func(a, b initFields) bool { return a.codec != b.codec },
		},
		{
			// DEMUX-10's codec change within one kind: an encoder switched from
			// libx264 to libx265 on the same video track (#1169).
			field:   "the video codec identity",
			a:       avcSets(fieldsBaseSPS),
			b:       x265Sets(x265SPS, x265PPS),
			also:    "the codec string and the coded size",
			differs: func(a, b initFields) bool { return a.codec != b.codec },
		},
	} {
		t.Run(tc.field, func(t *testing.T) {
			first, err := initFieldsOf(tc.a)
			if err != nil {
				t.Fatalf("reading the first epoch's fields: %v", err)
			}
			second, err := initFieldsOf(tc.b)
			if err != nil {
				t.Fatalf("reading the second epoch's fields: %v", err)
			}
			if !tc.differs(first, second) {
				t.Errorf("the two epochs read the same %s, so this pair asserts nothing about it;\n"+
					"  the field is not being read off the records (it also moves %s)",
					tc.field, tc.also)
			}
			if describesTheSameInit(tc.a, tc.b) {
				t.Errorf("a change in %s was absorbed; it is init-defining and must open a Configuration",
					tc.field)
			}
		})
	}
}

// TestABitrateChangeThatAltersNoInitDefiningFieldIsAbsorbed is the case this
// task exists for, as bytes: two libx264 encodes of the same source at 2 and 4
// Mbit/s with the level pinned, differing in bit_rate_value_minus1 inside
// nal_hrd_parameters and in nothing else.
//
// Before this change it cost a configID namespace, an init, a DASH Period, an
// EXT-X-DISCONTINUITY and a player re-initialisation, because the comparison
// was `bytes.Equal` over the records.
func TestABitrateChangeThatAltersNoInitDefiningFieldIsAbsorbed(t *testing.T) {
	t.Parallel()
	low, high := avcSets(fieldsCBR2MSPS), avcSets(fieldsCBR4MSPS)

	if sameParamSets(low, high) {
		t.Fatal("the two fixtures are byte-equal, so this test would pass for the wrong reason")
	}
	// And they differ in exactly the two HRD bytes. Asserted because a
	// transcription slip in one of these literals is #105's whole defect class:
	// two bytes wrong in an SPS fixture stayed invisible for four phases
	// because nothing read that far, and here a mistyped byte could parse to
	// the same fields and make this test pass for no reason.
	if len(fieldsCBR2MSPS) != len(fieldsCBR4MSPS) {
		t.Fatalf("the two SPS fixtures are %d and %d bytes; the pair is one encoder at two bitrates",
			len(fieldsCBR2MSPS), len(fieldsCBR4MSPS))
	}
	differing := 0
	for i := range fieldsCBR2MSPS {
		if fieldsCBR2MSPS[i] != fieldsCBR4MSPS[i] {
			differing++
		}
	}
	if differing != 2 {
		t.Errorf("the two SPS fixtures differ in %d bytes, want exactly the 2 of "+
			"bit_rate_value_minus1", differing)
	}
	if !describesTheSameInit(low, high) {
		first, _ := initFieldsOf(low)
		second, _ := initFieldsOf(high)
		t.Errorf("a bitrate-only change opened a Configuration;\n  2 Mbit/s: %+v\n  4 Mbit/s: %+v",
			first, second)
	}
}

// TestRecordsNoReaderCanParseFallBackToTheByteComparison is the fail-safe half,
// and it is the shape of every defect the m3-codecs-hdr verification found:
// "unreadable" must mean "identical only if byte-equal", never "identical
// because nothing could be compared".
func TestRecordsNoReaderCanParseFallBackToTheByteComparison(t *testing.T) {
	t.Parallel()
	garbage := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0xFF}, fieldsPPS}}
	if _, err := initFieldsOf(garbage); err == nil {
		t.Skip("the fixture parses after all; this test needs records no reader accepts")
	}

	if !describesTheSameInit(garbage, garbage) {
		t.Error("two byte-identical unreadable epochs read as two inits; a re-sent blob would " +
			"open a Configuration per access unit")
	}
	readable := avcSets(fieldsBaseSPS)
	if describesTheSameInit(garbage, readable) {
		t.Error("an unreadable epoch was declared the same init as a readable one")
	}
}

// TestARestartResumesItsConfigurationWhenOnlyTheBitrateMovedUnderBothCarriages
// is the comparison's second call site, and the more consequential one.
//
// Sink.matches decides whether a restarting channel resumes its Configuration
// or mints a namespace, and its own derived-I-frame case already states the
// cost of getting it wrong: "a restart that changed nothing would mint a
// namespace and strand the whole window the previous one spilled". Before this
// change an encoder that came back with the same settings and a differently
// framed SPS *had* changed something, by the only measure there was. It now
// resumes.
//
// Under both carriages, and asserted rather than assumed, because the carriage
// decides which init the resumed Configuration's bytes came from and a rule
// that loosened under one of them only would put a restart on a different
// configID from the one a running channel would have stayed on (#116, #119).
func TestARestartResumesItsConfigurationWhenOnlyTheBitrateMovedUnderBothCarriages(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t)

	for _, carriage := range []struct {
		name   string
		inband bool
	}{{"out-of-band", false}, {"inband", true}} {
		t.Run(carriage.name, func(t *testing.T) {
			sink := NewSink(SinkOptions{
				SegmentDuration: sinkSegment,
				Channel:         "ch-a",
				Tracks:          declaredFixtureTracks(),
				Classification: api.ClassificationPolicy{
					JudgeFrames:    1,
					DriftTolerance: time.Second, Debounce: 8,
					InbandParamSets: carriage.inband,
				},
			})

			// What the log holds: a Configuration whose video init was built
			// from the 2 Mbit/s SPS.
			prior := api.TimingLock{
				ConfigID: 1,
				Grid:     grid.Config(),
				Tracks:   []api.TrackID{"a-main", "v720"},
				Inits: []api.InitRef{
					{Track: "v720", Version: firstInitVersion, ParamSets: avcSets(fieldsCBR2MSPS)},
					{Track: "a-main", Version: firstInitVersion, ParamSets: fixtureAudioSets()},
				},
			}

			// What the restarted encoder revealed: the same settings at the
			// other bitrate.
			resumed := observation{grid: grid, sets: map[api.TrackID]api.ParamSets{
				"v720":   avcSets(fieldsCBR4MSPS),
				"a-main": fixtureAudioSets(),
			}}
			if !sink.matches(prior, resumed) {
				t.Errorf("a restart whose SPS moved only in bit_rate_value_minus1 minted a new " +
					"namespace; the whole window the previous Configuration spilled is then " +
					"served by URL and named in no manifest (#116)")
			}

			// And the direction that must not loosen: a restart at another
			// resolution is another Configuration under either carriage.
			rescaled := observation{grid: grid, sets: map[api.TrackID]api.ParamSets{
				"v720":   avcSets(reconf1080SPS),
				"a-main": fixtureAudioSets(),
			}}
			if sink.matches(prior, rescaled) {
				t.Error("a restart at another coded size resumed the previous Configuration; " +
					"its init describes a picture the stream no longer sends")
			}
		})
	}
}

// TestAnAbsorbedEpochLeavesTheConfigurationsRecordsAlone is the invariant the
// absorbed path rests on, and it is not observable from the outside — no
// Configuration opens either way, so only the records say which branch ran.
//
// They must not move. The Configuration's records are what its inits were built
// from and what an inband track's samples carry, so updating them on an
// absorbed epoch would leave Sink.matches comparing a restart against records
// no init was ever built from, and would leave an inband channel prepending
// sets its own init does not describe. Under inband carriage the records are
// frozen for the Configuration's life.
func TestAnAbsorbedEpochLeavesTheConfigurationsRecordsAlone(t *testing.T) {
	t.Parallel()
	for _, carriage := range []struct {
		name   string
		inband bool
	}{{"out-of-band", false}, {"inband", true}} {
		t.Run(carriage.name, func(t *testing.T) {
			sink := NewSink(SinkOptions{
				SegmentDuration: sinkSegment,
				Channel:         "ch-a",
				Tracks:          declaredFixtureTracks(),
				Classification: api.ClassificationPolicy{
					JudgeFrames:    1,
					DriftTolerance: time.Second, Debounce: 8,
					InbandParamSets: carriage.inband,
				},
			})
			inForce := avcSets(fieldsCBR2MSPS)
			sink.observed = observation{grid: mustGrid(t), sets: map[api.TrackID]api.ParamSets{
				"v720": inForce,
			}}

			arriving := avcSets(fieldsCBR4MSPS)
			unit := timing.GridUnit{
				Unit: api.MediaUnit{TrackID: "v720", RandomAccess: true, ParamSets: &arriving},
				Grid: mustGrid(t),
			}
			if !sink.reconfigureIfChanged(unit) {
				t.Fatal("the absorbed epoch was reported unpackageable")
			}

			if sink.pending != nil {
				t.Error("an absorbed epoch opened a pending reconfiguration; no Configuration " +
					"boundary belongs to a change that altered no init-defining field")
			}
			if !sameParamSets(sink.observed.sets["v720"], inForce) {
				t.Errorf("the Configuration's records moved to the absorbed epoch's bytes;\n"+
					"  in force: %x\n  now:      %x\n"+
					"an inband track would then prepend sets its own init does not describe, and "+
					"Sink.matches would compare a restart against records no init was built from",
					inForce.Records, sink.observed.sets["v720"].Records)
			}
		})
	}
}

// fixtureAudioSets is the declared audio track's epoch, so the two tests above
// vary only the video one.
func fixtureAudioSets() api.ParamSets {
	return api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
}

// TestTheOutcomeCountedIsTheVerdictReached closes MON-12's vocabulary on the
// series #160 landed: the three outcomes are the three things a channel can do
// about a format change, and this asserts the two this task adds are counted
// where the verdict is reached rather than inferred downstream.
//
// The negative half matters as much as the positive one. Every sync sample of
// an avc3 feed restates its parameter sets, and most encoders restate them on
// every IDR out-of-band too, so a counter that moved on a byte-identical
// re-send would report one absorption per GOP forever and say nothing about
// anything. An absorption is a change the channel did not have to pay for,
// which means there has to have been a change.
func TestTheOutcomeCountedIsTheVerdictReached(t *testing.T) {
	t.Parallel()
	inForce := avcSets(fieldsCBR2MSPS)

	for _, tc := range []struct {
		name     string
		arriving api.ParamSets
		want     []monitor.Adoption
	}{
		{
			name:     "a change that altered no init-defining field",
			arriving: avcSets(fieldsCBR4MSPS),
			want:     []monitor.Adoption{monitor.AdoptionAbsorbed},
		},
		{
			name:     "a change that altered one",
			arriving: avcSets(reconf1080SPS),
			want:     []monitor.Adoption{monitor.AdoptionAdopted},
		},
		{
			name:     "the same epoch restated byte for byte",
			arriving: avcSets(fieldsCBR2MSPS),
			want:     nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counted := &adoptionRecorder{}
			sink := NewSink(SinkOptions{
				SegmentDuration: sinkSegment,
				Channel:         "ch-a",
				Tracks:          declaredFixtureTracks(),
				Report:          counted,
				Classification: api.ClassificationPolicy{
					JudgeFrames:    1,
					DriftTolerance: time.Second, Debounce: 8,
				},
			})
			sink.observed = observation{grid: mustGrid(t), sets: map[api.TrackID]api.ParamSets{
				"v720": inForce,
			}}

			arriving := tc.arriving
			unit := timing.GridUnit{
				Unit: api.MediaUnit{TrackID: "v720", RandomAccess: true, ParamSets: &arriving},
				Grid: mustGrid(t),
			}
			if !sink.reconfigureIfChanged(unit) {
				t.Fatal("the epoch was reported unpackageable")
			}

			if len(counted.outcomes) != len(tc.want) {
				t.Fatalf("counted %v, want %v", counted.outcomes, tc.want)
			}
			for i, outcome := range tc.want {
				if counted.outcomes[i] != outcome {
					t.Errorf("outcome %d is %q, want %q", i, counted.outcomes[i], outcome)
				}
			}
			for _, track := range counted.tracks {
				if track != "v720" {
					t.Errorf("an outcome was counted against track %q, want the one that changed", track)
				}
			}
		})
	}
}

// adoptionRecorder keeps what FormatAdopted was called with, in order, and
// discards every other SLI. It embeds monitor.Reporter rather than implementing
// it so a method added to that interface does not have to be added here — the
// nil embedded value panics if anything else is called, which is the honest
// behaviour for a double this narrow.
type adoptionRecorder struct {
	monitor.Reporter
	tracks   []api.TrackID
	outcomes []monitor.Adoption
}

func (r *adoptionRecorder) FormatAdopted(track api.TrackID, outcome monitor.Adoption) {
	r.tracks = append(r.tracks, track)
	r.outcomes = append(r.outcomes, outcome)
}
