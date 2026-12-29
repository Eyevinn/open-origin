package channel

import (
	"bytes"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The parameter sets libx264 put in band on dev-371's declared channel, copied out
// of the IDR samples the dev-360 rig captured (runs/rsm-1). Baseline 3.0 at
// 640x360, which is what the channel declared, so its init fields match the
// declared generator's and the epoch is absorbed. pic_order_cnt_type is 2 where
// the declared generator's is 0 with a 4-bit pic_order_cnt_lsb, so a P slice
// header coded against one of them does not parse against the other.
var (
	x264SPS = mustHex("6742c01eda0280bfe5c044000003000400000300ca3c58ba80")
	x264PPS = mustHex("68ce0fc8")
)

func mustHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

// TestAPadDecodesAgainstTheParameterSetsInForce is dev-371: an encoder whose
// parameter sets describe the same init as the declared ones, but code a slice
// header differently, is absorbed without a Configuration change — and the pad
// that covers a cut in its stream was coded against the declared sets, which no
// decoder had in force by then. Both players failed on it in 15 of 15 restarts.
//
// A player decodes a position from the init's sets and then whatever sets the
// samples carry in band, so that is how every stored position is decoded here:
// the init's avcC first, then each sample's NAL units in order. The decoder
// checks that every non-IDR slice header parses and is followed by a whole
// picture of skipped macroblocks, which a pad coded against the wrong
// pic_order_cnt_type is not.
//
// Two ways the cut ends. The input is lost, and the slate follows it. Or the
// encoder restarts at once as one that states the declared generator's own sets,
// whose first IDR is what closes the cut position: the pad is coded while that
// IDR is being pushed, and it is not the one in force for the pad.
func TestAPadDecodesAgainstTheParameterSetsInForce(t *testing.T) {
	t.Parallel()
	declared, err := slate.SynthesiseAVC(640, 360, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the declared format: %v", err)
	}
	for _, ending := range []struct {
		name    string
		restart bool
	}{
		{"the input is lost", false},
		{"the encoder restarts stating the declared sets", true},
	} {
		t.Run(ending.name, func(t *testing.T) {
			padsAgainstTheSetsInForce(t, declared, ending.restart)
		})
	}
}

func padsAgainstTheSetsInForce(t *testing.T, declared api.ParamSets, restart bool) {
	run := startDeclared640(t)
	run.starve(fillTimeout + 2*sinkSegment)

	// Four whole GOPs and twenty frames of the fifth: the first positions may
	// land where the slate already stood (live-wins drops those), and the cut
	// leaves the last one thirty frames short for the pad to cover.
	const frames = 4*reconfGOP + 20
	now := run.clock.Now()
	units := codedFeed(t, now, x264SPS, x264PPS, frames)
	if restart {
		// 0.12 s after the last frame, inside the dev-360 rig's 0.02-0.4 s gaps,
		// with its timestamps starting over.
		back := now.Add(frames*40*time.Millisecond + 120*time.Millisecond)
		units = append(units, codedFeed(t, back, declared.Records[0], declared.Records[1], 2*reconfGOP)...)
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	}
	run.feedUnits(units)
	run.starve(fillTimeout + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	// The case is the absorbed one: libx264's sets changed no init field, so
	// the declared Configuration stayed and its init still holds the declared
	// generator's sets.
	if configs := configurations(t, run); len(configs) != 1 {
		t.Fatalf("libx264's sets opened %d Configurations, want 1: the case is an epoch the "+
			"declared Configuration absorbs", len(configs))
	}
	initSets := initAVCSets(t, readInit(t, run.segments, "v720"))

	// The cut was covered by a pad, on a position that opened on libx264's own
	// IDR; otherwise nothing below exercised a pad at all.
	cut := int64(-1)
	for _, row := range concealedPositions(t, run) {
		if row.Track == "v720" && row.Policy == api.ConcealPad {
			cut = row.Position
		}
	}
	if cut < 0 {
		t.Fatal("no v720 position was concealed with a pad, so the cut was never covered and this " +
			"test proved nothing")
	}
	if samples := storedSamples(t, run, "v720", cut); len(samples) != reconfGOP ||
		!bytes.Contains(samples[0].Data, x264SPS) {
		t.Fatalf("the padded position %d holds %d samples, opening on libx264's IDR: %t; want %d "+
			"samples opening on it", cut, len(samples), bytes.Contains(samples[0].Data, x264SPS), reconfGOP)
	}

	for _, seg := range storedSegments(t, run.segments, "v720") {
		samples := storedSamples(t, run, "v720", seg)
		nalus := slices.Clone(initSets)
		for _, sample := range samples {
			got, err := avc.GetNalusFromSample(sample.Data)
			if err != nil {
				t.Fatalf("position %d: splitting a sample: %v", seg, err)
			}
			nalus = append(nalus, got...)
		}
		decoded, err := decoder.New().DecodeAllFrames(nalus)
		if err != nil {
			t.Errorf("position %d (%d samples; the cut is %d) does not decode from its init and its "+
				"own bytes: %v", seg, len(samples), cut, err)
			continue
		}
		if len(decoded) != len(samples) {
			t.Errorf("position %d decoded %d pictures from %d samples", seg, len(decoded), len(samples))
		}
	}

	// The restart's audio follows the closed run's in one position, which then
	// holds more than its span: the re-anchor's seam, recorded by its
	// interval.opened row, so no output identity counts it (dev-1259).
	if broken := run.states.identityViolations(); len(broken) != 0 {
		t.Errorf("output identities broken with no row recording why: %v", broken)
	}
}

// startDeclared640 is startDeclared at the size dev-371's channel declared, under
// the pad policy.
func startDeclared640(t *testing.T) *starvedRun {
	t.Helper()

	return startDeclaredOn(t, store.NewMemory(store.Options{}), newEvents(t), func(o *SinkOptions) {
		o.Filler.GOPPolicy = "pad"
		o.Tracks[0].width, o.Tracks[0].height = 640, 360
	})
}

// initAVCSets is the SPS and PPS a stored init's avcC carries.
func initAVCSets(t *testing.T, init []byte) [][]byte {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(init))
	if err != nil || parsed.Init == nil {
		t.Fatalf("parsing the init: %v", err)
	}
	avcC := parsed.Init.Moov.Trak.Mdia.Minf.Stbl.Stsd.AvcX.AvcC
	return slices.Concat(avcC.SPSnalus, avcC.PPSnalus)
}

// codedFeed is an encoder on the declared channel stating the given SPS and PPS:
// IDRs carrying them in band every reconfGOP frames, P_Skip frames coded against
// them, and the declared audio, cut after the given number of video frames.
func codedFeed(t *testing.T, at time.Time, spsNAL, ppsNAL []byte, frames int) []api.MediaUnit {
	t.Helper()

	sps, err := avc.ParseSPSNALUnit(spsNAL, true)
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	pps, err := avc.ParsePPSNALUnit(ppsNAL, map[uint32]*avc.SPS{sps.ParameterID: sps})
	if err != nil {
		t.Fatalf("parsing the PPS: %v", err)
	}
	idr, err := encode.GenerateIDRWithSPSPPS(encode.EncodeParams{Width: 640, Height: 360}, sps, pps,
		yuv.NewPlaneGrid(40, 23, 16), 0)
	if err != nil {
		t.Fatalf("coding an IDR against the sets: %v", err)
	}
	startCode := []byte{0, 0, 0, 1}
	idrSample := avc.ConvertByteStreamToNaluSample(slices.Concat(startCode, spsNAL, startCode, ppsNAL, idr))
	sets := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{spsNAL, ppsNAL}}
	maxFrameNum := 1 << (sps.Log2MaxFrameNumMinus4 + 4)

	audio, err := slate.SynthesiseAAC(int(timing.AudioTimescale), 2)
	if err != nil {
		t.Fatalf("synthesising the declared audio format: %v", err)
	}

	var units []api.MediaUnit
	for frame := range frames {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    at.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		if unit.RandomAccess {
			unit.Payload = idrSample
		} else {
			inGOP := frame % reconfGOP
			slice, err := encode.EncodePSkipSlice(sps, pps, uint32(inGOP%maxFrameNum), uint32(2*inGOP), 0)
			if err != nil {
				t.Fatalf("coding frame %d against the sets: %v", frame, err)
			}
			unit.Payload = avc.ConvertByteStreamToNaluSample(slice)
		}
		if frame == 0 {
			unit.ParamSets = &sets
		}
		units = append(units, unit)
	}
	for frame := range int64(frames) * reconfVideoStep / reconfAudioStep {
		pts := frame * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    at.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &audio
		}
		units = append(units, unit)
	}
	return units
}
