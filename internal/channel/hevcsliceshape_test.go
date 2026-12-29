package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-377 is dev-373's HEVC half. internal/demux strips the VPS, SPS and PPS out of
// every HEVC sample on every transport, so an absorbed HEVC epoch is always
// decoded against the Configuration's sets. The sets below are libx265 4.3's at
// 640x360, from the live suite's own command (-preset ultrafast -tune
// zerolatency -g 50, min-keyint=50:scenecut=0:open-gop=0:repeat-headers=1:
// weightp=0), with one option added to each: every one of them describes the
// same init as the plain encode, hvc1.1.6.L63.90, and what an absorbed one
// decodes to was measured for dev-377.
var (
	x265VPS = mustHex("40010c01ffff01600000030090000003000003003fba0240")
	x265SPS = mustHex("42010101600000030090000003000003003fa005020171f2e5ba4a4c2f016808000003000800000300c840")
	x265PPS = mustHex("4401c0718312")

	// sao=1: sample_adaptive_offset_enabled_flag 0 → 1, in the SPS.
	x265SAOSPS = mustHex("42010101600000030090000003000003003fa005020171f2e5ba4a4caf016808000003000800000300c840")
	// log2-max-poc-lsb=4: log2_max_pic_order_cnt_lsb_minus4 4 → 0, in the SPS.
	x265POCSPS = mustHex("42010101600000030090000003000003003fa005020171f2fba4a4c2f0168080000003008000000c84")
	// ctu=64: log2_diff_max_min_luma_coding_block_size 1 → 2, in the SPS.
	x265CTUSPS = mustHex("42010101600000030090000003000003003fa005020171f2e5ba4e4c2f016808000003000800000300c840")
	// slices=2: pps_loop_filter_across_slices_enabled_flag 1 → 0, in the PPS.
	x265SlicesPPS = mustHex("4401c0718212")

	// vbv-maxrate=800:vbv-bufsize=1600:hrd=1 and the same at 1200/2400: a pair
	// whose SPSs differ in the VUI's HRD parameters alone, and whose PPS is the
	// same (VBV turns cu_qp_delta_enabled_flag on in both).
	x265HRD800SPS  = mustHex("42010101600000030090000003000003003fa005020171f2e5ba4a4c2f016808000003000800000300cb096692f00186a0030d44")
	x265HRD1200SPS = mustHex("42010101600000030090000003000003003fa005020171f2e5ba4a4c2f016808000003000800000300cb052692f000493e000927c4")
	x265HRDPPS     = mustHex("4401c073c189")
)

func x265Sets(sps, pps []byte) api.ParamSets {
	return api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{x265VPS, sps, pps}}
}

// x265Pairs is every pair the two tests below read: which epoch is in force,
// which arrives, and whether they code the same slices.
var x265Pairs = []struct {
	name              string
	inForce, arriving api.ParamSets
	sameShape         bool
}{
	{"sao=1", x265Sets(x265SPS, x265PPS), x265Sets(x265SAOSPS, x265PPS), false},
	{"log2-max-poc-lsb=4", x265Sets(x265SPS, x265PPS), x265Sets(x265POCSPS, x265PPS), false},
	{"ctu=64", x265Sets(x265SPS, x265PPS), x265Sets(x265CTUSPS, x265PPS), false},
	{"slices=2", x265Sets(x265SPS, x265PPS), x265Sets(x265SPS, x265SlicesPPS), false},
	{"a bitrate-only change", x265Sets(x265HRD800SPS, x265HRDPPS), x265Sets(x265HRD1200SPS, x265HRDPPS), true},
}

// TestAnHEVCEpochIsAbsorbedOnlyIfItCodesTheSameSlices is the verdict, read
// where it is reached and counted. The sample is an IDR slice and nothing else,
// which is what every HEVC sample is by the time it reaches the sink.
func TestAnHEVCEpochIsAbsorbedOnlyIfItCodesTheSameSlices(t *testing.T) {
	t.Parallel()
	idr := []byte{0x26, 0x01, 0xaf}
	for _, tc := range x265Pairs {
		t.Run(tc.name, func(t *testing.T) {
			if !describesTheSameInit(tc.inForce, tc.arriving) {
				t.Fatal("the pair no longer describes the same init, so this is not the absorbed case")
			}
			want := monitor.AdoptionAdopted
			if tc.sameShape {
				want = monitor.AdoptionAbsorbed
			}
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
				"v720": tc.inForce,
			}}
			arriving := tc.arriving
			unit := timing.GridUnit{
				Unit: api.MediaUnit{TrackID: "v720", RandomAccess: true, ParamSets: &arriving, Payload: lengthPrefixed(idr)},
				Grid: mustGrid(t),
			}
			if !sink.reconfigureIfChanged(unit) {
				t.Fatal("the epoch was reported unpackageable")
			}
			if !slices.Equal(counted.outcomes, []monitor.Adoption{want}) {
				t.Fatalf("libx265 restarted with %s counted %v, want [%s]: an adopted epoch that codes the "+
					"same slices costs a boundary for nothing, and an absorbed one that does not is decoded "+
					"against sets it was not coded for (dev-377)", tc.name, counted.outcomes, want)
			}
		})
	}
}

// TestAnHEVCConfigurationIsResumedOnlyByAnEncoderThatCodesTheSameSlices is the
// same rule where a Configuration takes its ConfigID, for
// TestAConfigurationIsNotResumedByAnEncoderThatCodesOtherSlices's reason: a
// resume would store the encoder's init over the one it left, under the same key.
func TestAnHEVCConfigurationIsResumedOnlyByAnEncoderThatCodesTheSameSlices(t *testing.T) {
	t.Parallel()
	grid := mustGrid(t)
	for _, tc := range x265Pairs {
		t.Run(tc.name, func(t *testing.T) {
			sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Tracks: declaredFixtureTracks()})
			prior := api.TimingLock{
				ConfigID: 1,
				Grid:     grid.Config(),
				Tracks:   []api.TrackID{"a-main", "v720"},
				Inits: []api.InitRef{
					{Track: "v720", Version: firstInitVersion, ParamSets: tc.inForce},
					{Track: "a-main", Version: firstInitVersion, ParamSets: fixtureAudioSets()},
				},
			}
			restarted := observation{grid: grid, sets: map[api.TrackID]api.ParamSets{
				"v720":   tc.arriving,
				"a-main": fixtureAudioSets(),
			}}
			if got := sink.matches(prior, restarted); got != tc.sameShape {
				t.Errorf("libx265 restarted with %s resumed the Configuration it left: %t, want %t",
					tc.name, got, tc.sameShape)
			}
		})
	}
}
