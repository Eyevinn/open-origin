package timing

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The rate lock and millisecond-quantised timestamps (TIME-3, m3-contribution
// AD-7). Every Enhanced RTMP and FLV publisher counts in milliseconds, so at
// any ×1001 rate its steps are 33 and 34 ms and the "two consecutive equal
// steps" rule reads the quantiser rather than the encoder.

// millisecondTimescale is the clock an FLV timestamp is counted in, and the
// whole reason this file exists: one millisecond is 1/33 of a 29.97 fps frame,
// so no ×1001 rate is expressible in it.
const millisecondTimescale int64 = 1000

// quantisedGOP is the IDR cadence of the fixtures below, in frames. Sixty at
// 30000/1001 is exactly 2.002 s — 60·1001/30 = 2002 ms with no remainder —
// which is what lets the measured cadence divide a 2.002 s grid exactly. It is
// also the fit's own minimum (see maxRateSteps).
const quantisedGOP = 60

// TestAMillisecondQuantisedFeedLocksTheRateItIsNearest is task #160's 29.97 fps
// case, proved without RTMP existing.
//
// On the code before this commit it fails, and the epic's survey re-derived why:
// not "the rate never locks" as the PRD says, but worse. The quantised sequence
// steps 33, 33, 34, 33, 33, 34…, so two consecutive steps *do* agree — on 33 ms
// — and the stage locks 1000/33, 30.303 fps, and goes on air one frame duration
// off with nothing saying so. A rate that is not a rate any broadcast feed
// carries is the signal: an agreement on a quantised clock is the quantiser's.
//
// d is 2.002 s and not 2 s, which is arithmetic rather than preference. A
// 30000/1001 frame is 8008 ticks of the 240000 grid, and no whole number of
// them divides 480000: 480000/8 = 60000 and 1001 shares no factor with it, so
// *no* IDR cadence at a ×1001 rate can land on a 2 s boundary. The committed
// golden says the same thing in its remainder column
// (TestEveryBroadcastRateHasAnIntegerFrameDurationInTheGridTimescale: 30000/1001
// leaves 7528 ticks at d = 480000 and zero at d = 480480).
func TestAMillisecondQuantisedFeedLocksTheRateItIsNearest(t *testing.T) {
	units := quantisedVideoUnits(4 * quantisedGOP)

	options := StageOptions{
		// 2.002 s, the only d a ×1001 cadence divides.
		SegmentDuration: 480480,
		Timescale:       VideoTimescale,
		SourceTimescale: millisecondTimescale,
		ChunkDuration:   500 * time.Millisecond,
		Tracks:          map[api.TrackID]Track{"v720": {Timescale: VideoTimescale, Video: true}},
		ReferenceVideo:  "v720",
	}

	placed := runStage(t, units, options)
	if len(placed) == 0 {
		t.Fatal("the stage placed nothing, so no rate was locked at all")
	}

	got := placed[0].Grid.Config().FrameRate
	want := api.Rational{Num: 30000, Den: 1001}
	if got != want {
		t.Errorf("a millisecond-quantised 29.97 fps feed locked %d/%d, want exactly %d/%d",
			got.Num, got.Den, want.Num, want.Den)
	}

	// And the cadence the stage measured off that feed divides the grid it
	// built, which is PKG-6's encoder contract and the thing an approximate
	// rate silently breaks.
	var cadence int64
	for _, unit := range placed {
		if unit.GOP != 0 {
			cadence = unit.GOP
			break
		}
	}
	if cadence == 0 {
		t.Fatal("no unit carried a measured IDR cadence")
	}
	if err := GOPDividesSegment(placed[0].Grid, cadence); err != nil {
		t.Errorf("the grid the quantised feed built does not admit its own cadence: %v", err)
	}
}

// quantisedVideoUnits is a 29.97 fps feed whose timestamps are counted in
// milliseconds: DTS_k is round(k · 1001/30), which is the sequence an FLV
// muxer writes and which steps 33, 33, 34 and never twice the same thing twice
// running in a way that means the rate.
//
// Arrival comes from a ScriptedClock advanced one frame at a time, so the feed
// has no dependence on wall time at all: the fixture is exactly as
// reproducible as the DTS sequence it is derived from.
func quantisedVideoUnits(frames int) []api.MediaUnit {
	clock := NewScriptedClock(stageEpoch)
	frameNanos := time.Duration(1001) * time.Second / 30000

	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		// round(frame · 1001/30) in integer arithmetic.
		dts := (int64(frame)*1001*2 + 30) / 60
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          dts,
			DTS:          dts,
			ArrivalTS:    clock.Now(),
			RandomAccess: frame%quantisedGOP == 0,
		})
		clock.Advance(frameNanos)
	}
	return units
}

// TestARunThatSettledAtANewRateOpensAConfiguration is ADR-0008's fourth
// response: a corroborated run is a re-anchor when it continues at the rate in
// force and a Configuration when it settles at another one, because the frame
// rate belongs to the Configuration (TIME-1, ADR-0004).
//
// How such a run reaches classify at all is worth stating, because it is not
// what the words "a step that settles at a new rate" suggest. `anomalous` is
// the entry trigger and TIME-8 keeps it exactly as it is (see
// TestAStepPastTheDriftToleranceStillReanchors), so a run is only ever judged
// after the track's own timeline broke — and ADR-0008 says that is what a real
// frame-rate change looks like: "A format / frame-rate change on a real feed
// rarely happens frame-to-frame — the encoder reconfigures". The fixture is
// therefore an encoder that stopped, reconfigured from 25 to 50 fps, and came
// back: a jump past the tolerance whose resumed run steps at the new rate.
func TestARunThatSettledAtANewRateOpensAConfiguration(t *testing.T) {
	const (
		settled = 80
		resumed = 40
		newStep = videoStep / 2 // 50 fps on the same 90 kHz clock
		jump    = 10 * int64(MPEG2TSTimescale)
	)

	units := skewedVideoUnits(settled, 0)
	for frame := range resumed {
		dts := int64(settled)*videoStep + jump + int64(frame)*newStep
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     dts,
			DTS:     dts,
			ArrivalTS: stageEpoch.Add(time.Duration(int64(settled)*videoStep+int64(frame)*newStep) *
				time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: frame == 0,
		})
	}

	logged := &strings.Builder{}
	options := videoOnly()
	options.Classification = api.ClassificationPolicy{DriftTolerance: 2 * time.Second, Debounce: 3}
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	placed := runStage(t, units, options)
	if len(placed) == 0 {
		t.Fatal("the stage placed nothing")
	}
	if got, want := placed[0].Grid.Config().FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Fatalf("the feed opened at %d/%d, want %d/%d", got.Num, got.Den, want.Num, want.Den)
	}

	reconfigures, reanchors := 0, 0
	var after api.Rational
	for _, unit := range placed {
		switch {
		case unit.Reconfigures:
			if !unit.Boundary {
				t.Error("a reconfiguring unit carries no Boundary; the sink reads both")
			}
			reconfigures++
			after = unit.Grid.Config().FrameRate
		case unit.Boundary:
			reanchors++
		}
	}
	if reconfigures != 1 {
		t.Errorf("the settled rate change produced %d reconfiguring boundaries, want exactly one", reconfigures)
	}
	if reanchors != 0 {
		t.Errorf("the settled rate change also produced %d re-anchoring boundaries;"+
			" a Configuration change is not one and fluxpackr_reanchors_total must not move", reanchors)
	}
	if want := (api.Rational{Num: 50, Den: 1}); after != want {
		t.Errorf("the Configuration opened at %d/%d, want %d/%d", after.Num, after.Den, want.Num, want.Den)
	}

	// Both rates as exact ratios, because that is the one thing a counter
	// cannot carry and the one thing an operator needs: "29.97 to 30" does not
	// say which of the two 30s it was, and a rate is never rounded (TIME-3).
	for _, rendered := range []string{"from=25/1", "to=50/1"} {
		if !strings.Contains(logged.String(), rendered) {
			t.Errorf("the rate-change log line does not name %s:\n%s", rendered, logged.String())
		}
	}
}

// TestADeclaredFrameRateIsTakenAndAContradictionIsWarnedOnce is TIME-3's
// "operator config overrides", in both halves. The declaration is what the grid
// is built with — a declared channel goes on air at its first step rather than
// after maxRateSteps frames of evidence — and a stream whose steps contradict
// it past the quantisation tolerance says so once, with both rationals, while
// the declaration stands.
//
// Preferring the stream instead would make the manifest disagree with the
// document an operator wrote, which is #77's shape.
func TestADeclaredFrameRateIsTakenAndAContradictionIsWarnedOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared api.Rational
		warns    bool
	}{
		{
			// The feed is 29.97 fps quantised to milliseconds; 30000/1001 is
			// what its steps state, so nothing is warned.
			name:     "a declaration the steps agree with",
			declared: api.Rational{Num: 30000, Den: 1001},
		},
		{
			// 25 fps against 33 ms steps: eight milliseconds out, two orders of
			// magnitude past the quantisation. Kept, and said once.
			name:     "a declaration the steps contradict",
			declared: api.Rational{Num: 25, Den: 1},
			warns:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := &strings.Builder{}
			options := StageOptions{
				SegmentDuration: 480480,
				Timescale:       VideoTimescale,
				SourceTimescale: millisecondTimescale,
				ChunkDuration:   500 * time.Millisecond,
				Tracks:          map[api.TrackID]Track{"v720": {Timescale: VideoTimescale, Video: true}},
				ReferenceVideo:  "v720",
				FrameRate:       tc.declared,
				Logger:          slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn})),
			}

			placed := runStage(t, quantisedVideoUnits(2*quantisedGOP), options)
			if len(placed) == 0 {
				t.Fatal("the stage placed nothing")
			}
			if got := placed[0].Grid.Config().FrameRate; got != tc.declared {
				t.Errorf("the grid was built at %d/%d, want the declared %d/%d",
					got.Num, got.Den, tc.declared.Num, tc.declared.Den)
			}

			warnings := strings.Count(logged.String(), "contradicts the declared frame rate")
			want := 0
			if tc.warns {
				want = 1
			}
			if warnings != want {
				t.Errorf("the stage logged %d contradiction warnings, want %d:\n%s",
					warnings, want, logged.String())
			}
			if tc.warns {
				// Both rationals, because an operator reading "29.97 against 30"
				// cannot tell which of the two 30s it was.
				for _, rendered := range []string{"declared=25/1", "observed=1000/33"} {
					if !strings.Contains(logged.String(), rendered) {
						t.Errorf("the warning does not name %s:\n%s", rendered, logged.String())
					}
				}
			}
		})
	}
}

// TestAGOPLengthChangeIsWarnedOncePerChange: observeGOP used to return at
// `c.gop != 0` and so could never see a second cadence. Now it keeps measuring
// and says so — once per change, with both cadences as durations, the way
// align.go renders one.
func TestAGOPLengthChangeIsWarnedOncePerChange(t *testing.T) {
	logged := &strings.Builder{}
	options := videoOnly()
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// 120 frames at a 50-frame cadence, then 120 at a 25-frame one: a 2 s GOP
	// becoming a 1 s GOP on a 25 fps feed, with no transport break anywhere.
	units := make([]api.MediaUnit, 0, 240)
	for frame := range 240 {
		cadence := 50
		if frame >= 120 {
			cadence = 25
		}
		unit := videoUnit(frame, frame%cadence == 0)
		units = append(units, unit)
	}

	runStage(t, units, options)

	if got := strings.Count(logged.String(), "IDR cadence changed"); got != 1 {
		t.Errorf("the stage logged %d cadence-change warnings, want exactly one:\n%s", got, logged.String())
	}
	for _, rendered := range []string{"from=2s", "to=1s"} {
		if !strings.Contains(logged.String(), rendered) {
			t.Errorf("the warning does not name %s as a duration:\n%s", rendered, logged.String())
		}
	}
}

// TestAPeriodicOutageIsNotACadenceChange is #73, and it is the reason the
// cadence warning had to be added *after* observeGOP's torn gate rather than in
// place of its early return.
//
// A 6 s off / 2 s on relay puts the surviving IDRs its own period apart rather
// than the encoder's, twice — which is how it locked an 8 s GOP and failed a
// channel for it. A cadence measured across a transport break is the outage's,
// so the run replayed here must produce no warning at all: not "one per
// outage", which is what adding the warning without that gate would give, and
// which would reach an operator as an encoder fault on every recovery.
func TestAPeriodicOutageIsNotACadenceChange(t *testing.T) {
	logged := &strings.Builder{}
	options := videoOnly()
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// #73's shape: 2 s of content — one 50-frame GOP at 25 fps — then 6 s of
	// nothing, three times, with the first unit after each gap carrying the
	// demux's transport-break flag.
	const (
		onFrames  = 50
		offFrames = 150
		cycles    = 3
	)
	var units []api.MediaUnit
	frame := 0
	for range cycles {
		for i := range onFrames {
			unit := videoUnit(frame, i == 0)
			unit.Discontinuity = i == 0 && frame > 0
			units = append(units, unit)
			frame++
		}
		frame += offFrames
	}

	placed := runStage(t, units, options)

	if got := strings.Count(logged.String(), "IDR cadence changed"); got != 0 {
		t.Errorf("a 6 s off / 2 s on relay produced %d cadence-change warnings (#73):\n%s",
			got, logged.String())
	}

	// The zero-warning assertion above is necessary and not sufficient, and
	// this is the half that discriminates. Zero warnings is also what the
	// *broken* reading gives on this shape — with the torn gate removed the
	// surviving IDRs are the outage's period apart twice, so it locks that
	// period and then has nothing to report a change against, which is #73
	// exactly. So what is asserted is the number: no unit may carry the
	// outage's 8 s cadence, whatever the log says.
	outage := Rescale((onFrames+offFrames)*videoStep, MPEG2TSTimescale, VideoTimescale)
	for _, unit := range placed {
		if unit.GOP == outage {
			t.Fatalf("a unit carries the outage's own period (%s) as the encoder's cadence (#73)",
				renderTicks(outage, VideoTimescale))
		}
	}
}
