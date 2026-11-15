package timing

import (
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testsupport/timingshapes"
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
	t.Parallel()
	units := quantisedVideoUnits(4 * quantisedGOP)

	options := StageOptions{
		Classification: api.ClassificationPolicy{JudgeFrames: 1},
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
	t.Parallel()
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
	options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: 2 * time.Second, Debounce: 3}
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

// TestAReferenceSilentAfterItsEpochDoesNotHoldTheOtherTracks bounds the wait an
// out-of-band epoch on the reference leg takes for its next unit (#1864): the
// other tracks are parked through it, and a reference that stops right after
// its restart IDR must not park them until the input ends (review r1 of PR
// #2020, finding 1). Past one segment of their arrivals the epoch is judged as
// classify judged it before #1864, and they go on air.
func TestAReferenceSilentAfterItsEpochDoesNotHoldTheOtherTracks(t *testing.T) {
	t.Parallel()
	const (
		settled = 100
		jump    = 10 * int64(MPEG2TSTimescale)
		after   = 16 * time.Second
	)
	units := skewedVideoUnits(settled, 0)
	epoch := time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale)
	units = append(units, api.MediaUnit{TrackID: "v720", PTS: int64(settled)*videoStep + jump,
		DTS: int64(settled)*videoStep + jump, ArrivalTS: stageEpoch.Add(epoch), RandomAccess: true,
		ParamSets: &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}})
	for frame := 0; ; frame++ {
		unit := audioUnit(frame)
		if unit.ArrivalTS.After(stageEpoch.Add(epoch + after)) {
			break
		}
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	options := twoTracks()
	options.Classification = timingshapes.Feed{Segment: 2 * time.Second}.Policy()
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	// No audio unit waits past the bound: one segment from the epoch, and the
	// audio frame that showed it lapsed.
	gap := s.maxArrivalGap()
	bound := gap + time.Duration(audioStep)*time.Second/time.Duration(MPEG2TSTimescale)
	out := make(chan GridUnit, 4*len(units))
	w := newWatch()
	audio := 0
	for i, unit := range units {
		w.in++
		if !s.forward(t.Context(), unit, out) {
			t.Fatal("the stage stopped")
		}
		for len(out) > 0 {
			gu := <-out
			w.emitted = append(w.emitted, gu)
			if gu.Unit.TrackID == "a-main" && gu.Unit.ArrivalTS.After(stageEpoch.Add(epoch)) {
				audio++
				if waited := unit.ArrivalTS.Sub(gu.Unit.ArrivalTS); waited > bound {
					t.Fatalf("an audio unit left the stage %v after it arrived, past the epoch's bound %v", waited, bound)
				}
			}
		}
		for _, v := range s.violated(w) {
			if strings.HasPrefix(v, "B5") || strings.HasPrefix(v, "D1") {
				t.Fatalf("unit %d: %s", i, v)
			}
		}
		w = s.watched(w)
	}

	// Every audio unit past the epoch that arrived a segment or more before the
	// input's last is out before the flush.
	last := units[len(units)-1].ArrivalTS
	owed := 0
	for _, unit := range units {
		if unit.TrackID == "a-main" && unit.ArrivalTS.After(stageEpoch.Add(epoch)) && last.Sub(unit.ArrivalTS) >= gap {
			owed++
		}
	}
	if audio < owed {
		t.Errorf("%d audio units past the epoch left the stage before the input ended, want at least %d:"+
			" the silent reference's epoch held them", audio, owed)
	}
}

// TestABurstBehindAnEpochIsParkedNoFurtherThanItsBound is the wait's memory
// backstop (#1864; review r2 of PR #2020, nit 1). A burst delivered inside one
// segment of arrival, as a replay stamped at bind is, never lapses the wait by
// arrival, so the parked count is what ends it: at the reference's suspectBound,
// the B5 bound on everything the stage holds behind one run.
func TestABurstBehindAnEpochIsParkedNoFurtherThanItsBound(t *testing.T) {
	t.Parallel()
	const (
		settled = 100
		jump    = 10 * int64(MPEG2TSTimescale)
	)
	units := skewedVideoUnits(settled, 0)
	epoch := stageEpoch.Add(time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale))
	units = append(units, api.MediaUnit{TrackID: "v720", PTS: int64(settled)*videoStep + jump,
		DTS: int64(settled)*videoStep + jump, ArrivalTS: epoch, RandomAccess: true,
		ParamSets: &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}})
	options := twoTracks()
	options.Classification = timingshapes.Feed{Segment: 2 * time.Second}.Policy()
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	burst := 2 * s.suspectBound("v720")
	for frame := 0; ; frame++ {
		unit := audioUnit(frame)
		if unit.ArrivalTS.After(epoch) {
			if burst == 0 {
				break
			}
			unit.ArrivalTS = epoch.Add(time.Millisecond)
			burst--
		}
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	out := make(chan GridUnit, 4*len(units))
	w := newWatch()
	for i, unit := range units {
		w.in++
		if !s.forward(t.Context(), unit, out) {
			t.Fatal("the stage stopped")
		}
		for len(out) > 0 {
			w.emitted = append(w.emitted, <-out)
		}
		for _, v := range s.violated(w) {
			if strings.HasPrefix(v, "B5") || strings.HasPrefix(v, "D1") {
				t.Fatalf("unit %d: %s", i, v)
			}
		}
		w = s.watched(w)
	}
	if s.epochWaits {
		t.Errorf("%d units are parked behind the epoch after a burst of twice its bound", len(s.parked))
	}
}

// TestALiveSessionLostAfterItsEpochHoldsNothingWithTheInputOpen is the paced
// half of the bounded wait (#1864; review r2 of PR #2020, finding 1; #2025). A
// live stage reads its session as lost after lostAfter with no arrival, and its
// tick releases what it holds by the wall clock (#889). An encoder that
// restarts, sends its IDR with new sets and then drops leaves the other tracks
// parked behind that epoch, with nothing left to arrive. The tick that reads
// the session as lost ends the wait, with the input still open, so within one
// segment of the wall clock nothing is held: every unit is out or counted, as
// it was before the wait.
func TestALiveSessionLostAfterItsEpochHoldsNothingWithTheInputOpen(t *testing.T) {
	t.Parallel()
	const (
		settled = 100
		jump    = 10 * int64(MPEG2TSTimescale)
	)
	for _, lost := range []time.Duration{100 * time.Millisecond, time.Second, 1900 * time.Millisecond} {
		t.Run(fmt.Sprintf("lost %v after the IDR", lost), func(t *testing.T) {
			t.Parallel()
			units := skewedVideoUnits(settled, 0)
			epoch := stageEpoch.Add(time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale))
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: int64(settled)*videoStep + jump,
				DTS: int64(settled)*videoStep + jump, ArrivalTS: epoch, RandomAccess: true,
				ParamSets: &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}})
			for frame := 0; ; frame++ {
				unit := audioUnit(frame)
				if unit.ArrivalTS.After(epoch.Add(lost)) {
					break
				}
				units = append(units, unit)
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
			last := units[len(units)-1].ArrivalTS

			options := twoTracks()
			// Debounce 3, not the shipped 8: at 8 the 100 ms row holds five
			// audio units in a suspect run before #1864 too, with nothing parked.
			options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 3}
			options.PaceToArrival = true
			options.Clock = NewScriptedClock(last)
			s, err := newStage(options)
			if err != nil {
				t.Fatalf("newStage: %v", err)
			}
			out := make(chan GridUnit, 4*len(units))
			w := newWatch()
			for _, unit := range units {
				w.in++
				if !s.forward(t.Context(), unit, out) {
					t.Fatal("the stage stopped")
				}
			}
			// Nothing arrives from here on, and the input stays open: only the
			// wall clock moves, one tick a step, for one segment.
			for now := last; !now.After(last.Add(s.maxArrivalGap())); now = now.Add(s.lostAfter()) {
				if !s.releaseLost(t.Context(), now, out) {
					t.Fatal("the stage stopped")
				}
			}
			for len(out) > 0 {
				w.emitted = append(w.emitted, <-out)
			}
			if held, holding := s.holding(); held > 0 {
				t.Errorf("a segment after the session was lost, with the input open, the stage holds %d units (%s):"+
					" the lost session's epoch held them", held, holding)
			}
			for _, v := range s.violated(w) {
				if strings.HasPrefix(v, "D1") {
					t.Error(v)
				}
			}
		})
	}
}

// TestTheOtherTracksMeetAnEpochsBreakWhereTheyMetItBeforeTheWait is why the
// other tracks are parked while the reference's out-of-band epoch waits for
// its verdict (#1864; review r1 of PR #2020, findings 2 and 3). Before the wait, the
// break was made on the epoch's IDR, and the audio past it went out on the new
// anchor. Sent during the wait instead, the audio that arrives before the next
// reference frame goes out on the old anchor, mid-run, on every encoder
// restart. A reference unit whose PTS and DTS disagree by a segment is dropped
// unjudged (offsetImplausible), so it is not that frame and must not end the
// wait either, even when its DTS is a frame of another broadcast rate.
func TestTheOtherTracksMeetAnEpochsBreakWhereTheyMetItBeforeTheWait(t *testing.T) {
	t.Parallel()
	const (
		settled = 100
		jump    = 10 * int64(MPEG2TSTimescale)
		late    = 400 * time.Millisecond
	)
	for _, tc := range []struct {
		name        string
		implausible bool
	}{
		{name: "an encoder restart"},
		{name: "an implausible unit after the IDR", implausible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			units := skewedVideoUnits(settled, 0)
			epoch := time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale)
			idr := int64(settled)*videoStep + jump
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr, DTS: idr, ArrivalTS: stageEpoch.Add(epoch),
				RandomAccess: true, ParamSets: &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}})
			if tc.implausible {
				// Its DTS is one 50 fps frame on: a step the rate fit could take.
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr + videoStep/2 + 3*int64(MPEG2TSTimescale),
					DTS: idr + videoStep/2, ArrivalTS: stageEpoch.Add(epoch + late/2)})
			}
			// The resumed run's next frame comes late enough that audio arrives
			// before it, and at the rate the epoch interrupted.
			for k := int64(1); k < 100; k++ {
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr + k*videoStep, DTS: idr + k*videoStep,
					ArrivalTS: stageEpoch.Add(epoch + late + time.Duration(k-1)*40*time.Millisecond), RandomAccess: k%50 == 0})
			}
			for frame := 0; ; frame++ {
				unit := audioUnit(frame)
				if unit.ArrivalTS.After(stageEpoch.Add(epoch + 4*time.Second)) {
					break
				}
				units = append(units, unit)
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			options := twoTracks()
			options.Classification = timingshapes.Feed{Segment: 2 * time.Second}.Policy()
			var before Anchor
			early := 0
			for _, gu := range runStage(t, units, options) {
				if gu.Unit.TrackID != "a-main" {
					continue
				}
				if gu.Unit.ArrivalTS.Before(stageEpoch.Add(epoch)) {
					before = gu.Anchor
				} else if gu.Anchor == before {
					early++
				}
			}
			if early > 0 {
				t.Errorf("%d audio units past the epoch went out on the anchor before it, ahead of its break", early)
			}
		})
	}
}

// TestAnEpochFollowedByAStallIsStillBrokenOnItsIDR is the other half of the
// first step's reading (#1864; review r2 of PR #2020, finding 2). An encoder
// that restarts and then stalls sends its next frame several frames late, and
// that step is no broadcast rate's frame: no rate change starts there. The
// epoch is Reconfigured on its IDR, as before the wait, so no reference frame
// is lost to an inband-style judgement and no audio past the epoch goes out on
// the anchor before it.
func TestAnEpochFollowedByAStallIsStillBrokenOnItsIDR(t *testing.T) {
	t.Parallel()
	const (
		settled = 100
		resumed = 150
		jump    = 10 * int64(MPEG2TSTimescale)
	)
	for _, stall := range []int64{5, 25, 50, 75} {
		t.Run(fmt.Sprintf("%d frames", stall), func(t *testing.T) {
			t.Parallel()
			frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
			units := skewedVideoUnits(settled, 0)
			epoch := stageEpoch.Add(settled * frame)
			idr := int64(settled)*videoStep + jump
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr, DTS: idr, ArrivalTS: epoch,
				RandomAccess: true, ParamSets: &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}})
			for k := stall + 1; k <= resumed; k++ {
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr + k*videoStep, DTS: idr + k*videoStep,
					ArrivalTS: epoch.Add(time.Duration(k) * frame), RandomAccess: k%50 == 0})
			}
			video := len(units)
			for i := 0; ; i++ {
				unit := audioUnit(i)
				if unit.ArrivalTS.After(epoch.Add(resumed * frame)) {
					break
				}
				if !unit.ArrivalTS.After(epoch) || unit.ArrivalTS.After(epoch.Add(time.Duration(stall)*frame)) {
					units = append(units, unit)
				}
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			options := twoTracks()
			options.Classification = timingshapes.Feed{Segment: 2 * time.Second}.Policy()
			var before Anchor
			placed, early := 0, 0
			for _, gu := range runStage(t, units, options) {
				switch {
				case gu.Unit.TrackID == "v720":
					placed++
				case gu.Unit.ArrivalTS.Before(epoch):
					before = gu.Anchor
				case gu.Anchor == before:
					early++
				}
			}
			if placed != video {
				t.Errorf("%d of %d reference frames were placed: the stall after the epoch was judged as a run", placed, video)
			}
			if early > 0 {
				t.Errorf("%d audio units past the epoch went out on the anchor before it, ahead of its break", early)
			}
		})
	}
}

// TestAFrameLostAfterAHighRateEpochIsNoRateChange tells a 50 or 60 fps
// reference that loses frames after its out-of-band epoch IDR from one that
// halved its rate there (#1864; reviews r3 and r4 of PR #2020), at the shipped
// policy. The first step is two frames at the locked rate either way, a frame
// of 25 or 30 fps. For a loss the run is no rate change: the epoch breaks on
// its IDR as before #1864. For the halving the run is Rerated at the new rate
// with no re-anchor. Either way the audio parked behind the epoch waits for
// the run's verdict, and none of it goes out on the anchor before the epoch.
func TestAFrameLostAfterAHighRateEpochIsNoRateChange(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name    string
		step    int64   // the locked frame
		first   []int64 // the first post-epoch offsets, in locked frames
		stride  int64   // the cadence after them, in locked frames
		want    api.Rational
		rerated bool
	}{
		{"50 fps losing a frame", 1800, []int64{2}, 1, api.Rational{Num: 50, Den: 1}, false},
		{"60 fps losing a frame", 1500, []int64{2}, 1, api.Rational{Num: 60, Den: 1}, false},
		{"50 fps losing frames 1 and 3", 1800, []int64{2, 4}, 1, api.Rational{Num: 50, Den: 1}, false},
		{"60 fps losing frames 1 and 3", 1500, []int64{2, 4}, 1, api.Rational{Num: 60, Den: 1}, false},
		{"50 fps losing a frame, then a 1 s stall", 1800, []int64{2, 52}, 1, api.Rational{Num: 50, Den: 1}, false},
		{"50 to 25 fps", 1800, []int64{2}, 2, api.Rational{Num: 25, Den: 1}, true},
		{"60 to 30 fps", 1500, []int64{2}, 2, api.Rational{Num: 30, Den: 1}, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			const settled, after = 250, 300
			frame := time.Duration(row.step) * time.Second / time.Duration(MPEG2TSTimescale)
			sets := func(sps byte) *api.ParamSets {
				return &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, sps}, {0x68, 1}}}
			}
			var units []api.MediaUnit
			for f := range int64(settled) {
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: f * row.step, DTS: f * row.step,
					ArrivalTS: stageEpoch.Add(time.Duration(f) * frame), RandomAccess: f%50 == 0})
			}
			units[0].ParamSets = sets(1)
			epoch := stageEpoch.Add(settled * frame)
			idr := settled*row.step + 10*int64(MPEG2TSTimescale)
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr, DTS: idr, ArrivalTS: epoch,
				RandomAccess: true, ParamSets: sets(2)})
			offsets := slices.Clone(row.first)
			for k := offsets[len(offsets)-1] + row.stride; k <= after; k += row.stride {
				offsets = append(offsets, k)
			}
			for _, k := range offsets {
				units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr + k*row.step, DTS: idr + k*row.step,
					ArrivalTS: epoch.Add(time.Duration(k) * frame)})
			}
			video := len(units)
			for i := 0; ; i++ {
				unit := audioUnit(i)
				if unit.ArrivalTS.After(epoch.Add(after * frame)) {
					break
				}
				units = append(units, unit)
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			options := twoTracks()
			options.Classification = timingshapes.Feed{Segment: 2 * time.Second}.Policy()
			var before Anchor
			var rate api.Rational
			placed, early, reconfigures, reanchors := 0, 0, 0, 0
			for _, gu := range runStage(t, units, options) {
				switch {
				case gu.Unit.TrackID == "v720":
					placed++
					rate = gu.Grid.Config().FrameRate
					if gu.Reconfigures {
						reconfigures++
					} else if gu.Boundary {
						reanchors++
					}
				case gu.Unit.ArrivalTS.Before(epoch):
					before = gu.Anchor
				case gu.Anchor == before:
					early++
				}
			}
			if placed != video {
				t.Errorf("%d of %d reference frames were placed", placed, video)
			}
			if rate != row.want {
				t.Errorf("the run ended at %d/%d fps, want %d/%d", rate.Num, rate.Den, row.want.Num, row.want.Den)
			}
			if early > 0 {
				t.Errorf("%d audio units past the epoch went out on the anchor before it, ahead of the run's verdict", early)
			}
			if !row.rerated && (reanchors != 1 || reconfigures != 0) {
				t.Errorf("lost frames: %d re-anchors and %d reconfigures, want 1 and 0, the IDR's break as before #1864",
					reanchors, reconfigures)
			}
			if row.rerated && (reconfigures != 1 || reanchors != 0) {
				t.Errorf("a halved rate: %d reconfigures and %d re-anchors, want 1 and 0", reconfigures, reanchors)
			}
		})
	}
}

// TestAnInputThatClosesDuringAnEpochsWaitBreaksOnItsIDR is the drain's half of
// the bounded wait (#1864; review r2 of PR #2020). An input that closes while
// the reference's epoch waits has no next unit coming. The epoch is
// Reconfigured on its IDR, as before the wait, so the IDR is placed and the
// audio parked behind it goes out past its break.
func TestAnInputThatClosesDuringAnEpochsWaitBreaksOnItsIDR(t *testing.T) {
	t.Parallel()
	const (
		settled = 100
		jump    = 10 * int64(MPEG2TSTimescale)
	)
	frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
	units := skewedVideoUnits(settled, 0)
	epoch := stageEpoch.Add(settled * frame)
	idr := int64(settled)*videoStep + jump
	units = append(units, api.MediaUnit{TrackID: "v720", PTS: idr, DTS: idr, ArrivalTS: epoch,
		RandomAccess: true, ParamSets: &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}})
	video := len(units)
	for i := 0; ; i++ {
		unit := audioUnit(i)
		if unit.ArrivalTS.After(epoch.Add(time.Second)) {
			break
		}
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	options := twoTracks()
	options.Classification = timingshapes.Feed{Segment: 2 * time.Second}.Policy()
	var before Anchor
	placed, early := 0, 0
	for _, gu := range runStage(t, units, options) {
		switch {
		case gu.Unit.TrackID == "v720":
			placed++
		case gu.Unit.ArrivalTS.Before(epoch):
			before = gu.Anchor
		case gu.Anchor == before:
			early++
		}
	}
	if placed != video {
		t.Errorf("%d of %d reference frames were placed: the epoch's IDR was not broken on", placed, video)
	}
	if early > 0 {
		t.Errorf("%d audio units past the epoch went out on the anchor before it, ahead of its break", early)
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
	t.Parallel()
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
			// 24000/1001 against 33 ms steps: its own step is 41.7 ms, so the
			// declaration is nearly nine milliseconds out — an order of magnitude
			// past the quantisation the tolerance is derived from. Kept, and said
			// once.
			//
			// The contradicting rate is a 1001-rate and not the 25 fps this case
			// used to declare, because the grid is built with the *declaration*
			// and this stage's d is 2.002 s: since #189 a 25 fps grid at that d
			// is one NewGrid refuses, so the old case would have tested a stage
			// that never built a grid rather than one that warned about a rate.
			// The mirror image of #179's family is exactly that — a whole rate
			// against a 1.001-family d — and the declaration has to sit on the
			// side of it that exists.
			name:     "a declaration the steps contradict",
			declared: api.Rational{Num: 24000, Den: 1001},
			warns:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logged := &strings.Builder{}
			options := StageOptions{
				Classification:  api.ClassificationPolicy{JudgeFrames: 1},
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
				for _, rendered := range []string{"declared=24000/1001", "observed=1000/33"} {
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
	t.Parallel()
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
	t.Parallel()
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

// TestShortCutsOnAlternateIDRsDoNotRelockTheCadence is #73's shape below the
// arrival-gap gate (#1168): an encoder that never leaves -g 50 locks a 2 s
// cadence, and then 0.8 s cuts — shorter than d, so no arrival gap, and no
// transport-break flag — take out every other IDR. The survivors are 4 s apart,
// twice. Re-locking that as the cadence fails a running channel for good once the
// sink judges it against d, for an encoder that did nothing wrong.
func TestShortCutsOnAlternateIDRsDoNotRelockTheCadence(t *testing.T) {
	t.Parallel()
	logged := &strings.Builder{}
	options := videoOnly()
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	// IDRs every 50 frames; from frame 200 on, ten frames either side of every
	// other IDR (200, 300, 400, 500) never arrive.
	var units []api.MediaUnit
	for frame := range 560 {
		if (frame >= 190 && frame%100 >= 90) || (frame >= 200 && frame%100 <= 10) {
			continue
		}
		units = append(units, videoUnit(frame, frame%50 == 0))
	}

	placed := runStage(t, units, options)

	twoSeconds := Rescale(50*videoStep, MPEG2TSTimescale, VideoTimescale)
	for _, unit := range placed {
		if unit.GOP != 0 && unit.GOP != twoSeconds {
			t.Fatalf("a unit carries %s as the encoder's cadence; the cuts' spacing was locked:\n%s",
				renderTicks(unit.GOP, VideoTimescale), logged.String())
		}
	}
	if len(placed) == 0 || placed[len(placed)-1].GOP != twoSeconds {
		t.Fatalf("the stage did not hold the encoder's 2 s cadence through the cuts (%d units placed)", len(placed))
	}
}

// TestAFlaggedBreakWithNoGapRestartsTheCadence is TIME-9's flag arm
// (cadence.go, unit.Discontinuity; #1479 gap 16), the one break the other two
// arms cannot see: arrivals keep their 40 ms pace, so no arrival gap, and the
// PTS steps back, so the step spans fewer frames than arrived and none is
// lost. An encoder on -g 50 locks a 2 s cadence; then twice, 40 frames after
// an IDR, the stream breaks, flagged, and resumes on an IDR stamped 1.2 s
// after the last one. Measured across the breaks the two steps agree, and a
// 1.2 s cadence d does not divide fails the channel for good on PKG-6 (#1258).
func TestAFlaggedBreakWithNoGapRestartsTheCadence(t *testing.T) {
	t.Parallel()
	logged := &strings.Builder{}
	options := videoOnly()
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	var units []api.MediaUnit
	emit := func(frame int, idr, flagged bool) {
		unit := videoUnit(frame, idr)
		unit.Discontinuity = flagged
		unit.ArrivalTS = stageEpoch.Add(time.Duration(len(units)*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
		units = append(units, unit)
	}
	for frame := range 240 { // IDRs at 0, 50, ..., 200: 2 s locked, then 40 frames
		emit(frame, frame%50 == 0, false)
	}
	for frame := 230; frame < 270; frame++ { // back 10 frames: an IDR 1.2 s after 200's
		emit(frame, frame == 230, frame == 230)
	}
	for frame := 260; frame < 500; frame++ { // back 10 again, then -g 50 from 260
		emit(frame, (frame-260)%50 == 0, frame == 260)
	}

	placed := runStage(t, units, options)

	twoSeconds := Rescale(50*videoStep, MPEG2TSTimescale, VideoTimescale)
	for _, unit := range placed {
		if unit.GOP != 0 && unit.GOP != twoSeconds {
			t.Fatalf("a unit carries %s as the encoder's cadence; the steps across the flagged breaks were "+
				"locked:\n%s", renderTicks(unit.GOP, VideoTimescale), logged.String())
		}
	}
	if len(placed) == 0 || placed[len(placed)-1].GOP != twoSeconds {
		t.Fatalf("the stage did not hold the encoder's 2 s cadence through the breaks (%d units placed)", len(placed))
	}
	if strings.Contains(logged.String(), "IDR cadence changed") {
		t.Errorf("the stage warned of a cadence change across a transport break:\n%s", logged.String())
	}
}

// ntscStep is 29.97 fps on the 90 kHz clock the fixtures in this package use:
// 90000·1001/30000 = 3003 ticks, exactly. Two agreeing steps of it name
// 30000/1001, which is in the broadcast set, so the exact-step path locks it —
// and a 2 s segment at that rate is 59.94 frames, which NewGrid refuses (#189).
const ntscStep = 3003

// ntscVideoUnits is a video track at 29.97 fps, every unit an IDR so the anchor
// exists from the first one and every step after it is measured.
func ntscVideoUnits(frames int) []api.MediaUnit {
	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		dts := int64(frame) * ntscStep
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          dts,
			DTS:          dts,
			ArrivalTS:    stageEpoch.Add(time.Duration(dts) * time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: true,
		})
	}
	return units
}

// TestARefusedDiscoveredGridIsReportedWithTheDurationToType is #208's first
// half. #189 made NewGrid refuse a segment that is not a whole number of frames
// and made the refusal name the duration to type instead; observeRate dropped
// that error, so the operator of a channel whose stream discovered 29.97 on a
// 2 s grid was told the stream had stated nothing at all.
//
// Two things are asserted, and the second is why the first matters: the refusal
// reaches the log with "2.002s" in it, and the fault the stage eventually stops
// with no longer describes a silent stream.
func TestARefusedDiscoveredGridIsReportedWithTheDurationToType(t *testing.T) {
	t.Parallel()
	logged := &strings.Builder{}
	var faults []error

	options := videoOnly() // a 2 s segment, and 29.97 is 59.94 frames of it
	options.MaxHeld = 8
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	options.Fault = func(err error) { faults = append(faults, err) }

	placed := runStage(t, ntscVideoUnits(40), options)
	if len(placed) != 0 {
		t.Fatalf("the stage placed %d units on a grid NewGrid refuses to build", len(placed))
	}

	// The remedy, verbatim from NewGrid: 2.002 s is 60 whole frames at 29.97.
	for _, wanted := range []string{"2.002s", "60 whole frames", "30000/1001"} {
		if !strings.Contains(logged.String(), wanted) {
			t.Errorf("the refusal reaching the operator does not name %q:\n%s", wanted, logged.String())
		}
	}
	// Once. observeRate runs per unit until the grid is built, and here it never
	// will be, so an unguarded line would print MaxHeld times and bury itself.
	if got := strings.Count(logged.String(), "the rate is not adopted"); got != 1 {
		t.Errorf("the refusal was logged %d times, want exactly once:\n%s", got, logged.String())
	}

	if len(faults) != 1 {
		t.Fatalf("the stage reported %d faults, want exactly 1: %v", len(faults), faults)
	}
	if strings.Contains(faults[0].Error(), "without the stream stating a grid") {
		t.Errorf("the stage blamed a silent stream for a grid it refused: %v", faults[0])
	}
	if !strings.Contains(faults[0].Error(), "2.002s") {
		t.Errorf("the fault does not carry the duration to type, so the stop says less than "+
			"the WARN that preceded it: %v", faults[0])
	}
}

// TestASettledRateWhoseGridIsRefusedIsReported is #208's second half: rerate
// dropped the same error, so a source that settled at a rate this channel's
// segment duration cannot hold produced no Configuration, no error, no log and
// no counter — the channel went on at the old rate with nothing saying why.
func TestASettledRateWhoseGridIsRefusedIsReported(t *testing.T) {
	t.Parallel()
	const (
		settled = 80
		resumed = 40
		jump    = 10 * int64(MPEG2TSTimescale)
	)

	units := skewedVideoUnits(settled, 0)
	for frame := range resumed {
		dts := int64(settled)*videoStep + jump + int64(frame)*ntscStep
		units = append(units, api.MediaUnit{
			TrackID: "v720",
			PTS:     dts,
			DTS:     dts,
			ArrivalTS: stageEpoch.Add(time.Duration(int64(settled)*videoStep+int64(frame)*ntscStep) *
				time.Second / time.Duration(MPEG2TSTimescale)),
			RandomAccess: frame == 0,
		})
	}

	logged := &strings.Builder{}
	options := videoOnly()
	options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: 2 * time.Second, Debounce: 3}
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

	placed := runStage(t, units, options)
	if len(placed) == 0 {
		t.Fatal("the stage placed nothing")
	}
	for _, unit := range placed {
		if unit.Reconfigures {
			t.Fatalf("a Configuration opened on a grid NewGrid refuses to build: %d/%d",
				unit.Grid.Config().FrameRate.Num, unit.Grid.Config().FrameRate.Den)
		}
	}

	for _, wanted := range []string{"2.002s", "60 whole frames", "30000/1001"} {
		if !strings.Contains(logged.String(), wanted) {
			t.Errorf("the settled rate change that did not happen does not name %q:\n%s",
				wanted, logged.String())
		}
	}
}

// millisecondStampedUnits is a video track at rate whose stamps were cut to the
// millisecond (truncated, as an FLV muxer writes them) and then counted in
// source ticks, IDR every quantisedGOP frames: at 90 kHz an RTMP publish
// remuxed to TS, whose steps are 2970 and 3060 at 29.97 (#1467's 2026-11-05
// capture). steps, when given, replaces the rate's: the k-th step is
// steps[k mod len] milliseconds.
func millisecondStampedUnits(source int64, rate api.Rational, frames int, steps ...int64) []api.MediaUnit {
	units := make([]api.MediaUnit, 0, frames)
	var ms int64
	for frame := range frames {
		if len(steps) == 0 {
			ms = int64(frame) * rate.Den * 1000 / rate.Num
		} else if frame > 0 {
			ms += steps[(frame-1)%len(steps)]
		}
		dts := ms * source / 1000
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          dts,
			DTS:          dts,
			ArrivalTS:    stageEpoch.Add(time.Duration(ms) * time.Millisecond),
			RandomAccess: frame%quantisedGOP == 0,
		})
	}
	return units
}

// TestAMillisecondClockOnAnyTimescaleLocksItsBroadcastRate is #1467: with no
// frameRate declared, millisecond stamps on a 90 kHz clock step by a whole
// quantum (90 ticks) around the exact step, and the fit admitted one tick, so
// it named nothing and the stage took the last step's rate (500/17, 1000/33),
// which a 2.002 s d refuses: no grid, 102 WARN lines, the channel failed at
// MaxHeld. Each feed here locks its own rate at the 60th step, well inside the
// 10 s start grace, loses nothing, logs nothing and breaks no invariant — the
// A1 no-grid clause included, which is red from the 60th step on the
// 30000/1001 row without the fit's fix (#1680 F1).
func TestAMillisecondClockOnAnyTimescaleLocksItsBroadcastRate(t *testing.T) {
	for _, c := range []struct {
		name    string
		source  int64
		rate    api.Rational
		segment int64
	}{
		{"30000/1001 on a 90 kHz clock (the 2026-11-05 capture)", MPEG2TSTimescale, api.Rational{Num: 30000, Den: 1001}, 480480},
		{"30 fps on a 90 kHz clock", MPEG2TSTimescale, api.Rational{Num: 30, Den: 1}, 2 * VideoTimescale},
		{"30 fps on a 1 kHz clock", millisecondTimescale, api.Rational{Num: 30, Den: 1}, 2 * VideoTimescale},
	} {
		t.Run(c.name, func(t *testing.T) {
			logged := &strings.Builder{}
			report := &recordingReporter{}
			options := videoOnly()
			options.SourceTimescale, options.SegmentDuration = c.source, c.segment
			options.TimingInvariants, options.Report = true, report
			options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))

			const frames = 4 * quantisedGOP
			placed := runStage(t, millisecondStampedUnits(c.source, c.rate, frames), options)
			if len(placed) != frames {
				t.Fatalf("placed %d of %d units:\n%s", len(placed), frames, logged.String())
			}
			if got := placed[0].Grid.Config().FrameRate; got != c.rate {
				t.Errorf("locked %d/%d, want %d/%d", got.Num, got.Den, c.rate.Num, c.rate.Den)
			}
			for id, n := range report.invariants {
				if n > 0 {
					t.Errorf("invariant %s counted on %d units", id, n)
				}
			}
			if logged.Len() > 0 {
				t.Errorf("the stage warned:\n%s", logged.String())
			}
		})
	}
}

// TestAFeedThatFitsNoBroadcastRateLocksTheOneNearestItsMean is #1467's
// fallback (user, 2026-11-10): millisecond steps of 30 and 37 ms in turn on a
// 90 kHz clock, a quantised clock, fit no broadcast rate to the quantum, and
// the stage used to lock the last step's rate (1000/37 fps, which no grid of
// whole frames at 2.002 s holds). It locks the broadcast rate nearest the mean
// of 33.5 ms, 30000/1001, and says so once.
func TestAFeedThatFitsNoBroadcastRateLocksTheOneNearestItsMean(t *testing.T) {
	logged := &strings.Builder{}
	options := videoOnly()
	options.SourceTimescale, options.SegmentDuration = MPEG2TSTimescale, 480480
	options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	options.Fault = func(error) {}

	placed := runStage(t, millisecondStampedUnits(MPEG2TSTimescale, api.Rational{}, 4*quantisedGOP, 30, 37), options)
	if len(placed) == 0 {
		t.Fatalf("no grid was built:\n%s", logged.String())
	}
	want := api.Rational{Num: 30000, Den: 1001}
	if got := placed[0].Grid.Config().FrameRate; got != want {
		t.Errorf("locked %d/%d, want the broadcast rate nearest the mean, %d/%d", got.Num, got.Den, want.Num, want.Den)
	}
	if got := strings.Count(logged.String(), "fit no broadcast frame rate"); got != 1 {
		t.Errorf("the fallback was logged %d times, want once:\n%s", got, logged.String())
	}
}

// TestAnExactClockKeepsARateOutsideTheBroadcastList is the bound on #1467's
// fallback (user, 2026-11-10: "Only quantised clocks", review r1 #1 of PR
// #1791): an undeclared feed on an exact clock at a rate no broadcast feed
// carries fits no broadcast rate, and locks its own rate as it did before the
// fix, with nothing said, rather than the broadcast rate nearest it (15 fps on
// 24000/1001's grid, refused at d = 2 s; 48 fps on 50's).
func TestAnExactClockKeepsARateOutsideTheBroadcastList(t *testing.T) {
	rates := []api.Rational{{Num: 10, Den: 1}, {Num: 25, Den: 2}, {Num: 15, Den: 1}, {Num: 20, Den: 1},
		{Num: 48, Den: 1}, {Num: 100, Den: 1}, {Num: 120, Den: 1}, {Num: 15000, Den: 1001}}
	for _, source := range []int64{MPEG2TSTimescale, millisecondTimescale} {
		for _, rate := range rates {
			step := source * rate.Den / rate.Num
			if step*rate.Num != source*rate.Den {
				continue // no exact clock at this rate in this timescale
			}
			t.Run(fmt.Sprintf("%d/%d on %d Hz", rate.Num, rate.Den, source), func(t *testing.T) {
				// d is 2 s, or 2.002 s at a ×1001 rate: whole frames either way.
				segment := int64(2 * VideoTimescale)
				if rate.Den == 1001 {
					segment = 480480
				}
				gop := int(Rescale(segment, VideoTimescale, source) / step)
				units := make([]api.MediaUnit, 0, 4*maxRateSteps)
				for frame := range 4 * maxRateSteps {
					dts := int64(frame) * step
					units = append(units, api.MediaUnit{TrackID: "v720", PTS: dts, DTS: dts,
						ArrivalTS:    stageEpoch.Add(time.Duration(dts) * time.Second / time.Duration(source)),
						RandomAccess: frame%gop == 0})
				}
				logged := &strings.Builder{}
				options := videoOnly()
				options.SourceTimescale, options.SegmentDuration = source, segment
				options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
				options.Fault = func(error) {}

				placed := runStage(t, units, options)
				if len(placed) == 0 {
					t.Fatalf("no grid was built:\n%s", logged.String())
				}
				if got := placed[0].Grid.Config().FrameRate; got != rate {
					t.Errorf("locked %d/%d, want the feed's own %d/%d", got.Num, got.Den, rate.Num, rate.Den)
				}
				if logged.Len() > 0 {
					t.Errorf("the stage warned:\n%s", logged.String())
				}
			})
		}
	}
}

// TestAnExactClockWhoseFrameIsNoWholeTickIsNotQuantised: 48 or 120 fps on a
// 16 kHz clock steps 333 and 334 ticks, which differ as millisecond stamps'
// steps do, but no step is a multiple of the 16-tick quantum, so the clock is
// exact and the fallback does not put it on 50's or 60's grid: it keeps the
// last step, as before #1467 (review r1 of PR #1791).
func TestAnExactClockWhoseFrameIsNoWholeTickIsNotQuantised(t *testing.T) {
	const source = 16000
	for _, rate := range []api.Rational{{Num: 48, Den: 1}, {Num: 120, Den: 1}} {
		units := make([]api.MediaUnit, 0, 4*maxRateSteps)
		for frame := range int64(4 * maxRateSteps) {
			dts := frame * source * rate.Den / rate.Num
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: dts, DTS: dts,
				ArrivalTS:    stageEpoch.Add(time.Duration(dts) * time.Second / source),
				RandomAccess: frame%int64(2*rate.Num) == 0})
		}
		logged := &strings.Builder{}
		options := videoOnly()
		options.SourceTimescale = source
		options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
		options.Fault = func(error) {}

		placed := runStage(t, units, options)
		if strings.Contains(logged.String(), "fit no broadcast frame rate") {
			t.Errorf("%d/%d on an exact 16 kHz clock fell back to a broadcast rate:\n%s", rate.Num, rate.Den, logged.String())
		}
		if len(placed) > 0 && isBroadcastRate(placed[0].Grid.Config().FrameRate) {
			got := placed[0].Grid.Config().FrameRate
			t.Errorf("%d/%d on an exact 16 kHz clock locked the broadcast rate %d/%d", rate.Num, rate.Den, got.Num, got.Den)
		}
	}
}

// TestEachRefusedGridIsSaidOnce: refuseGrid compared a refusal only with the
// last one, so a stream naming two rates in turn said both on every unit
// (#1467's capture: 102 lines). Each is said once, and the last is the one the
// MaxHeld fault and A1's no-grid clause read.
func TestEachRefusedGridIsSaidOnce(t *testing.T) {
	logged := &strings.Builder{}
	s := &stage{options: StageOptions{Logger: slog.New(slog.NewTextHandler(logged, nil))}}
	rates := []api.Rational{{Num: 500, Den: 17}, {Num: 1000, Den: 33}}
	for i := range 10 {
		rate := rates[i%2]
		s.refuseGrid(rate, fmt.Errorf("a 2.002s segment at %d/%d fps is not a whole number of frames", rate.Num, rate.Den))
	}
	if got := strings.Count(logged.String(), "the rate is not adopted"); got != 2 {
		t.Errorf("two refusals in turn were logged %d times, want twice:\n%s", got, logged.String())
	}
	if s.refusedRate != rates[1] || !strings.Contains(s.gridRefusal.Error(), "1000/33") {
		t.Errorf("the refusal kept is %d/%d (%v), want the last, 1000/33", s.refusedRate.Num, s.refusedRate.Den, s.gridRefusal)
	}
}

// TestARefusedBroadcastRateIsNoStageWithoutAGrid is A1 no grid's exception: a
// 29.97 feed on a 2 s d names a broadcast rate whose grid NewGrid refuses
// (#189), a decided behaviour whose MaxHeld fault names the d to type, and not
// a stage holding units with no grid it could have built.
func TestARefusedBroadcastRateIsNoStageWithoutAGrid(t *testing.T) {
	report := &recordingReporter{}
	options := videoOnly()
	options.TimingInvariants, options.Report = true, report
	options.Logger = slog.New(slog.DiscardHandler)
	options.Fault = func(error) {}

	if placed := runStage(t, ntscVideoUnits(2*maxRateSteps), options); len(placed) != 0 {
		t.Fatalf("placed %d units on a grid NewGrid refuses", len(placed))
	}
	if n := report.invariants["A1"]; n != 0 {
		t.Errorf("A1 counted on %d units of a refused broadcast rate", n)
	}
}

// TestTheEarlyStepShapeUndeclaredHoldsEveryLaw is #1472's 30 fps named shape
// with its rate undeclared, the residue the milestone lead gave #1467 (user,
// 2026-11-10 on #1467 and #1472): on its truncated millisecond clock the fit
// named no rate and the stage locked the last step's, losing 3 units over 2
// Intervals. With the fit to the quantum it locks 30, and every law that
// ranges over the shape holds.
func TestTheEarlyStepShapeUndeclaredHoldsEveryLaw(t *testing.T) {
	var f timingshapes.Feed
	for _, named := range timingshapes.Named() {
		if strings.HasPrefix(named.Name, "#1472 step -1485 ") {
			f = named
		}
	}
	if f.Name == "" {
		t.Fatal("no #1472 step -1485 named shape")
	}
	f.Declared = false
	r := runOracle(t, f)
	if len(r.placed) == 0 {
		t.Fatalf("%s: nothing placed (fault %v)", f, r.fault)
	}
	if got := r.placed[0].Grid.Config().FrameRate; got != f.Rate {
		t.Errorf("locked %d/%d, want %d/%d", got.Num, got.Den, f.Rate.Num, f.Rate.Den)
	}
	for _, law := range oracleLaws {
		if !law.applies(f) {
			continue
		}
		if v := law.holds(t, r); len(v) > 0 {
			t.Errorf("law %s: %v", law.name, v)
		}
	}
}
