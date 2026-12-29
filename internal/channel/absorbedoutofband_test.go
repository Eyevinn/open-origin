package channel

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/decoder"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-373 is dev-371's other half. An epoch that describes the same init as the
// Configuration's is absorbed and reaches no init. Over a transport stream the
// encoder's own SPS and PPS ride in every IDR, so the real frames decode against
// them whatever slice shape they code. Over eRTMP and CMAF-Ingest with avc1 the
// samples carry none, so a decoder has only the init's sets, and libx264's
// frames on a declared hi264 channel were decoded against a pic_order_cnt_type
// they were not coded for: 10 of 10 served positions decoded 2 to 4 of their 50
// frames (measured for dev-373).

// TestAnEpochWhoseSamplesCarryNoSetsIsAbsorbedOnlyIfItCodesTheSameSlices is the
// verdict, read where it is reached and counted.
func TestAnEpochWhoseSamplesCarryNoSetsIsAbsorbedOnlyIfItCodesTheSameSlices(t *testing.T) {
	t.Parallel()
	declared, err := slate.SynthesiseAVC(640, 360, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the declared format: %v", err)
	}
	x264 := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{x264SPS, x264PPS}}
	if !describesTheSameInit(declared, x264) {
		t.Fatal("libx264's sets no longer describe the declared init, so nothing below is the absorbed case")
	}
	idr := []byte{0x65, 0x88, 0x84}

	for _, tc := range []struct {
		name     string
		inForce  api.ParamSets
		arriving api.ParamSets
		sample   []byte
		want     monitor.Adoption
	}{
		{
			// eRTMP and CMAF-Ingest avc1: the sets were in the sequence header
			// or the avcC, and the IDR is only a slice.
			name:    "libx264 on a declared channel, samples carrying no sets",
			inForce: declared, arriving: x264,
			sample: lengthPrefixed(idr),
			want:   monitor.AdoptionAdopted,
		},
		{
			// A transport stream: dev-371's case, which stays absorbed.
			name:    "libx264 on a declared channel, the IDR carrying its sets",
			inForce: declared, arriving: x264,
			sample: lengthPrefixed(x264SPS, x264PPS, idr),
			want:   monitor.AdoptionAbsorbed,
		},
		{
			// The dev-161 pair differs in the HRD's bitrate alone, which codes
			// no slice differently, so it stays absorbed with nothing in band.
			name:    "a bitrate-only change, samples carrying no sets",
			inForce: avcSets(fieldsCBR2MSPS), arriving: avcSets(fieldsCBR4MSPS),
			sample: lengthPrefixed(idr),
			want:   monitor.AdoptionAbsorbed,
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
				"v720": tc.inForce,
			}}
			arriving := tc.arriving
			unit := timing.GridUnit{
				Unit: api.MediaUnit{TrackID: "v720", RandomAccess: true, ParamSets: &arriving, Payload: tc.sample},
				Grid: mustGrid(t),
			}
			if !sink.reconfigureIfChanged(unit) {
				t.Fatal("the epoch was reported unpackageable")
			}
			if !slices.Equal(counted.outcomes, []monitor.Adoption{tc.want}) {
				t.Fatalf("counted %v, want [%s]", counted.outcomes, tc.want)
			}
			if adopted := sink.pending != nil; adopted != (tc.want == monitor.AdoptionAdopted) {
				t.Errorf("a pending reconfiguration is open: %t, want %t", adopted, !adopted)
			}
		})
	}
}

// TestAnEncoderWhoseSamplesCarryNoSetsDecodesFromItsOwnInit is the defect end to
// end: dev-371's declared channel and libx264's real sets, but the IDRs carry no
// sets, as over eRTMP. Every stored position is decoded as a player does, from
// its Configuration's init and then its own samples.
func TestAnEncoderWhoseSamplesCarryNoSetsDecodesFromItsOwnInit(t *testing.T) {
	t.Parallel()
	run := startDeclared640(t)
	run.starve(fillTimeout + 2*sinkSegment)

	units := codedFeed(t, run.clock.Now(), x264SPS, x264PPS, 4*reconfGOP+20)
	for i, unit := range units {
		if unit.TrackID == "v720" && unit.RandomAccess {
			units[i].Payload = withoutParamSets(t, unit.Payload)
		}
	}
	feedOrFail(t, run, units)
	run.starve(fillTimeout + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	configs := configurations(t, run)
	if len(configs) != 2 {
		t.Fatalf("libx264's sets opened %d Configurations, want the declared one and one of its own: an "+
			"epoch whose slices the declared init cannot parse and whose samples carry no sets of their "+
			"own was absorbed (dev-373)", len(configs))
	}
	decodedEncoder := 0
	for _, config := range configs {
		ref := api.TrackRef{Channel: "ch-a", ConfigID: config.ConfigID, Track: "v720"}
		init, err := run.segments.ReadInit(ref, firstInitVersion)
		if err != nil {
			t.Fatalf("reading Configuration %d's init: %v", config.ConfigID, err)
		}
		initSets := initAVCSets(t, init)
		for _, seg := range run.segments.SegmentNumbers(ref) {
			samples := samplesUnder(t, run, ref, seg)
			nalus := slices.Clone(initSets)
			for _, sample := range samples {
				got, err := avc.GetNalusFromSample(sample.Data)
				if err != nil {
					t.Fatalf("Configuration %d position %d: splitting a sample: %v", config.ConfigID, seg, err)
				}
				nalus = append(nalus, got...)
			}
			decoded, err := decoder.New().DecodeAllFrames(nalus)
			if err != nil {
				t.Errorf("Configuration %d position %d (%d samples) does not decode from its init and its "+
					"own bytes: %v", config.ConfigID, seg, len(samples), err)
				continue
			}
			if len(decoded) != len(samples) {
				t.Errorf("Configuration %d position %d decoded %d pictures from %d samples",
					config.ConfigID, seg, len(decoded), len(samples))
			}
			if bytes.Equal(initSets[0], x264SPS) {
				decodedEncoder++
			}
		}
	}
	if decodedEncoder == 0 {
		t.Error("no position under libx264's own init was decoded, so nothing above read its frames")
	}
}

// feedOrFail is feedUnits for a run whose sink may stop on what it is fed: the
// sends leave from their own goroutine, so a sink that returned fails the test
// with its own error rather than leaving the feed blocked behind it.
func feedOrFail(t *testing.T, run *starvedRun, units []api.MediaUnit) {
	t.Helper()

	before := run.sink.Units()
	go func() {
		for _, unit := range units {
			select {
			case run.in <- unit:
			case <-t.Context().Done():
				return
			}
		}
	}()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); run.sink.Units() < before+int64(len(units)); {
		select {
		case err := <-run.drained:
			t.Fatalf("the sink stopped after placing %d of %d fed units: %v",
				run.sink.Units()-before, len(units), err)
		default:
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("the sink placed %d of %d fed units before the test's deadline", run.sink.Units()-before, len(units))
		}
		time.Sleep(time.Millisecond)
	}
}

// lengthPrefixed frames NAL units the way an avcC with lengthSizeMinusOne=3
// declares.
func lengthPrefixed(nalus ...[]byte) []byte {
	var out []byte
	for _, nalu := range nalus {
		out = binary.BigEndian.AppendUint32(out, uint32(len(nalu)))
		out = append(out, nalu...)
	}
	return out
}

// withoutParamSets is a sample with its SPS and PPS NAL units removed: what an
// FLV or avc1 CMAF sample of the same picture holds.
func withoutParamSets(t *testing.T, sample []byte) []byte {
	t.Helper()

	nalus, err := avc.GetNalusFromSample(sample)
	if err != nil {
		t.Fatalf("splitting a sample: %v", err)
	}
	var kept [][]byte
	for _, nalu := range nalus {
		if kind := avc.GetNaluType(nalu[0]); kind != avc.NALU_SPS && kind != avc.NALU_PPS {
			kept = append(kept, nalu)
		}
	}
	return lengthPrefixed(kept...)
}

// samplesUnder is storedSamples for a Configuration other than the first.
func samplesUnder(t *testing.T, run *starvedRun, ref api.TrackRef, seg int64) []mp4.FullSample {
	t.Helper()

	reader, size, err := run.segments.Read(ref, seg)
	if err != nil {
		t.Fatalf("reading %v position %d: %v", ref, seg, err)
	}
	body := make([]byte, size)
	if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading %v position %d: %v", ref, seg, err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil || len(parsed.Segments) != 1 {
		t.Fatalf("%v position %d does not parse as one segment: %v", ref, seg, err)
	}
	var samples []mp4.FullSample
	for _, fragment := range parsed.Segments[0].Fragments {
		got, err := fragment.GetFullSamples(nil)
		if err != nil {
			t.Fatalf("%v position %d: reading its samples: %v", ref, seg, err)
		}
		samples = append(samples, got...)
	}
	return samples
}

// TestAConfigurationIsNotResumedByAnEncoderThatCodesOtherSlices is the same rule
// where a Configuration takes its ConfigID. The adoption above opens its
// Configuration through Sink.matches, and a match there would resume the
// declared one and store libx264's init over the declared init under the same
// key, which the store refuses and the channel stops on. A restart has no sample
// to read, so the shape is required whatever the carriage; a bitrate-only
// restart still resumes (TestARestartResumesItsConfigurationWhenOnlyTheBitrateMovedUnderBothCarriages).
func TestAConfigurationIsNotResumedByAnEncoderThatCodesOtherSlices(t *testing.T) {
	t.Parallel()
	declared, err := slate.SynthesiseAVC(640, 360, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the declared format: %v", err)
	}
	grid := mustGrid(t)
	sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Tracks: declaredFixtureTracks()})
	prior := api.TimingLock{
		ConfigID: 1,
		Grid:     grid.Config(),
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "v720", Version: firstInitVersion, ParamSets: declared},
			{Track: "a-main", Version: firstInitVersion, ParamSets: fixtureAudioSets()},
		},
	}
	x264 := observation{grid: grid, sets: map[api.TrackID]api.ParamSets{
		"v720":   {Codec: api.CodecAVC, Records: [][]byte{x264SPS, x264PPS}},
		"a-main": fixtureAudioSets(),
	}}
	if sink.matches(prior, x264) {
		t.Error("libx264's sets resumed the declared Configuration, whose init holds an SPS its slices " +
			"do not parse against (dev-373)")
	}
}
