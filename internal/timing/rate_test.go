package timing

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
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
// back: a step past the drift tolerance whose resumed run steps at the new rate.
func TestARunThatSettledAtANewRateOpensAConfiguration(t *testing.T) {
	t.Parallel()
	const (
		settled = 80
		resumed = 40
		newStep = videoStep / 2 // 50 fps on the same 90 kHz clock
		stepBy  = 10 * int64(MPEG2TSTimescale)
	)

	units := skewedVideoUnits(settled, 0)
	for frame := range resumed {
		dts := int64(settled)*videoStep + stepBy + int64(frame)*newStep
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
			" a Configuration change is not one and open_origin_reanchors_total must not move", reanchors)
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
		after   = 16 * time.Second
	)
	units := skewedVideoUnits(settled, 0)
	epoch := time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale)
	units = append(units, api.MediaUnit{TrackID: "v720", PTS: int64(settled)*videoStep + stepBy,
		DTS: int64(settled)*videoStep + stepBy, ArrivalTS: stageEpoch.Add(epoch), RandomAccess: true,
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
	)
	units := skewedVideoUnits(settled, 0)
	epoch := stageEpoch.Add(time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale))
	units = append(units, api.MediaUnit{TrackID: "v720", PTS: int64(settled)*videoStep + stepBy,
		DTS: int64(settled)*videoStep + stepBy, ArrivalTS: epoch, RandomAccess: true,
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
	if s.waits == waitEpoch {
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
	)
	for _, lost := range []time.Duration{100 * time.Millisecond, time.Second, 1900 * time.Millisecond} {
		t.Run(fmt.Sprintf("lost %v after the IDR", lost), func(t *testing.T) {
			t.Parallel()
			units := skewedVideoUnits(settled, 0)
			epoch := stageEpoch.Add(time.Duration(settled) * videoStep * time.Second / time.Duration(MPEG2TSTimescale))
			units = append(units, api.MediaUnit{TrackID: "v720", PTS: int64(settled)*videoStep + stepBy,
				DTS: int64(settled)*videoStep + stepBy, ArrivalTS: epoch, RandomAccess: true,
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

// TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap is the hold #2033 asked
// about, kept as intended. A run too short to judge (under the Debounce) waits
// for its track's next unit however long no unit arrives, a segment or more
// included: the lost session's tick ends the epoch's wait and drains the pacer
// by the wall clock, and leaves the run open.
//
// Only the next unit tells a lost session from a gap that carries on, so the
// run is judged with it. A feed that stalls and catches up sends media that runs
// straight through the gap; a session that returns in real time sends media
// that skipped it. Judged with that unit, both leave the audio beside its video,
// with its video reordered too (#2078): the run's audio then presents before the
// IDR and is all put below its new map's boundary, and the stalled feed's next
// unit, the stall late, was judged from nothing placed and given a second map
// off its arrival. Released at a segment instead (#2072, withdrawn), the run would go on the
// anchor in force, and the stalled feed's audio would stay off its video by the
// length of the stall for as long as the feed ran. Each shape runs with a gap
// shorter than the video's step and with one longer: judged as one run with the
// lost session's tail, the return was released on the anchor in force, which
// places it once the gap reaches the step, the step off its arrival, and every
// unit after it continued it there (#2077). With the step's IDR off the GOP
// lattice (an encoder restart opens on an IDR at any frame), the feed's next
// lattice IDR, in the burst, realigns the map, and the run that held the audio
// across it was measured against the video's offset read on that late IDR: the
// audio sat the burst's lateness off its video (#2092). With the step a segment
// in, the audio's first reading is too near the break to give its skew over its
// reordered video, and with the step off the lattice the re-map follows the
// realign, a second break, which keeps none: the audio was put on the video's
// reading alone, which its arrival in decode order puts its reorder delay late,
// and sat four frames behind its video, gap or none (#2095). With the step off
// the lattice and the stall past it, the realigned IDR came the stall late, and
// the anchor snapped from its arrival moved the map by the stall: the video
// seconds behind, its audio held (#2099); put at the anchor in force's own
// position for it, the IDR stepped back into a position already sent, the video
// a segment and more behind its arrival. With the step mid-GOP, on a frame that
// is no IDR, the video's run breaks only at the next lattice IDR, in the burst:
// the audio re-mapped off its arrival there sat the burst's lateness off its
// video, and past the step the same-map release (#1421) left it the whole step
// off. Its own timeline continued, so it follows its video's (PKG-6, #2103;
// user 2026-11-16). The same follows where the video's run is released
// concealed, on the anchor in force with no break: a mid-GOP step a stall
// past it held judged Reconfigured (#2134), or a step back within the drift
// tolerance with no gap at all (#2136; user 2026-11-17). Left on that anchor,
// the audio sat the step off its video for as long as the feed ran, or until
// the next IDR moved the map by the step. An audio that stepped with its video
// holds its own run then, and has not continued: it stays on the anchor in
// force, beside its video. A step forward within the drift tolerance with no
// gap leaves the video's run on the anchor in force too, judged by nothing:
// the audio sat the step behind its video (#2138). It follows the step at the
// video's next break, or at the video's first IDR past the step that opens a
// new position (user 2026-11-17). An audio that lost the stretch its video
// lost, its arrival paused for it, continued its timeline across it: read as
// a step, it sat a step back or forward off its video, and so did the audio
// of a feed that stalled after a step forward (#2142; user 2026-11-17). So
// does one whose first unit after the gap arrives 15 ms late, or whose frames
// come two or three to a PES, each stamped with the PES's arrival: its skip
// less its pause is within half its video's step of none (#2152; user
// 2026-11-18). A follow still inside its debounce when its video breaks again
// is carried across that break, not dropped (#2150). A lost session's step
// back of ten seconds is held, and its
// head refused as a lone outlier: the audio does not follow it, which put it
// the step less the gap off its video at the next break. The bounds are law
// 5's lip-sync and the arrival snap's segment.
func TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap(t *testing.T) {
	t.Parallel()
	const (
		lost = 100 * time.Millisecond
		// back: how long the feed runs on after the gap, past the break a
		// lost session's step back of ten seconds mid-GOP comes to (#2142).
		back = 9 * time.Second
	)
	instant := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(ticks) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	media := func(unit api.MediaUnit, ticks int64) api.MediaUnit {
		unit.Payload = binary.BigEndian.AppendUint64(nil, uint64(ticks))
		return unit
	}
	for _, tc := range []struct {
		name string
		// skips: the media in the gap is never sent (a session that returns in
		// real time); otherwise it arrives in one burst at the gap's end.
		skips bool
		// gap: how long no unit arrives, two segments or past the step;
		// none is a feed that steps and carries on.
		gap time.Duration
		// reorder: how many frames each video frame presents after it decodes.
		reorder int64
		// step: the frame the video steps at, on an IDR; zero is frame 100, on
		// the 50-frame GOP lattice the rest of the feed keeps.
		step int
		// midGOP: the frame the video steps at is no IDR.
		midGOP bool
		// stepBy: how far the video's timestamps step; zero is 10 s forward.
		stepBy time.Duration
		// audioSteps: the audio steps by stepBy with its video, at its instant.
		audioSteps bool
		// jitter: how late the first audio unit after a lost session's gap
		// arrives; pes: how many audio frames share one PES, all under one
		// arrival, as the demux stamps every frame of a PES with the arrival of
		// the packet that opened it (demux.Session's emit), here the arrival of
		// the PES's last frame.
		jitter time.Duration
		pes    int
		// returnsOnABoundary: the feed returns on a position boundary after a
		// step back within the drift tolerance, where the video sits a segment
		// and 0.6 s behind its arrival, with or without the fix for its audio:
		// the video's placement, not the follow's (found on #2150), and #2161's
		// off shape, accepted (docs/timing/predicates.md C11).
		returnsOnABoundary bool
	}{
		{name: "a lost session returns in real time", skips: true, gap: 4 * time.Second},
		{name: "a lost session returns in real time after the step", skips: true, gap: 12 * time.Second},
		{name: "a feed stalls and catches up", gap: 4 * time.Second},
		{name: "a feed stalls and catches up after the step", gap: 12 * time.Second},
		{name: "a lost session with reordered video returns in real time", skips: true, gap: 4 * time.Second, reorder: 4},
		{name: "a lost session with reordered video returns in real time after the step", skips: true, gap: 12 * time.Second, reorder: 4},
		{name: "a feed with reordered video stalls and catches up", gap: 4 * time.Second, reorder: 4},
		{name: "a feed with reordered video stalls and catches up after the step", gap: 12 * time.Second, reorder: 4},
		{name: "a feed stalls and catches up after a step off the GOP lattice", gap: 4 * time.Second, step: 75},
		{name: "a feed stalls and catches up after a step just before the GOP lattice", gap: 3 * time.Second, step: 130},
		{name: "a feed stalls past the step and catches up after a step off the GOP lattice", gap: 12 * time.Second, step: 75},
		{name: "a feed with reordered video stalls and catches up after a step a segment in", gap: 2500 * time.Millisecond, reorder: 4, step: 50},
		{name: "a lost session with reordered video returns in real time after a step a segment in", skips: true, gap: 2500 * time.Millisecond, reorder: 4, step: 50},
		{name: "a feed with reordered video steps a segment in with no gap", reorder: 4, step: 50},
		{name: "a feed with reordered video stalls and catches up after a step off the GOP lattice", gap: 2500 * time.Millisecond, reorder: 4, step: 75},
		{name: "a feed stalls and catches up after a step mid-GOP", gap: 2500 * time.Millisecond, step: 75, midGOP: true},
		{name: "a feed stalls past the step and catches up after a step mid-GOP", gap: 12 * time.Second, step: 75, midGOP: true},
		{name: "a feed with reordered video stalls and catches up after a step mid-GOP", gap: 2500 * time.Millisecond, reorder: 4, step: 75, midGOP: true},
		{name: "a feed stalls past the step and catches up after a step mid-GOP its run conceals", gap: 12 * time.Second, step: 110, midGOP: true},
		{name: "a feed with reordered video stalls past the step and catches up after a step mid-GOP its run conceals", gap: 10 * time.Second, reorder: 4, step: 75, midGOP: true},
		{name: "a feed steps back a second mid-GOP with no gap", step: 75, midGOP: true, stepBy: -time.Second},
		{name: "a feed with reordered video steps back a second mid-GOP with no gap", reorder: 4, step: 110, midGOP: true, stepBy: -time.Second},
		{name: "a feed steps back half a second mid-GOP with no gap", step: 75, midGOP: true, stepBy: -500 * time.Millisecond},
		{name: "a feed steps back half a second mid-GOP with its audio, with no gap", step: 75, midGOP: true, stepBy: -500 * time.Millisecond, audioSteps: true},
		{name: "a feed with reordered video steps back 233 ms mid-GOP with its audio, with no gap", reorder: 4, step: 120, midGOP: true, stepBy: -233 * time.Millisecond, audioSteps: true},
		{name: "a feed steps forward half a second mid-GOP with no gap", step: 75, midGOP: true, stepBy: 500 * time.Millisecond},
		{name: "a feed with reordered video steps forward a second mid-GOP with no gap", reorder: 4, step: 110, midGOP: true, stepBy: time.Second},
		{name: "a feed steps forward half a second on an IDR off the GOP lattice with no gap", step: 75, stepBy: 500 * time.Millisecond},
		{name: "a feed with reordered video steps forward a second on an IDR off the GOP lattice with no gap", reorder: 4, step: 130, stepBy: time.Second},
		{name: "a feed steps forward half a second mid-GOP with its audio, with no gap", step: 75, midGOP: true, stepBy: 500 * time.Millisecond, audioSteps: true},
		{name: "a lost session returns in real time after a step back a second mid-GOP", skips: true, gap: 4 * time.Second, step: 75, midGOP: true, stepBy: -time.Second},
		{name: "a lost session returns in real time a second on after a step back a second mid-GOP", skips: true, gap: time.Second, step: 75, midGOP: true, stepBy: -time.Second},
		{name: "a lost session with reordered video returns in real time after a step back a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, reorder: 4, step: 75, stepBy: -time.Second},
		{name: "a lost session returns in real time after a step forward a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, step: 75, stepBy: time.Second},
		{name: "a lost session's audio returns 15 ms late after a step back a second mid-GOP", skips: true, gap: 4 * time.Second, step: 75, midGOP: true, stepBy: -time.Second, jitter: 15 * time.Millisecond},
		{name: "a lost session's audio returns 15 ms late a second on after a step back a second mid-GOP", skips: true, gap: time.Second, step: 75, midGOP: true, stepBy: -time.Second, jitter: 15 * time.Millisecond},
		{name: "a lost session's audio returns 15 ms late with reordered video after a step back a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, reorder: 4, step: 75, stepBy: -time.Second, jitter: 15 * time.Millisecond},
		{name: "a lost session's audio returns 15 ms late after a step forward a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, step: 75, stepBy: time.Second, jitter: 15 * time.Millisecond},
		{name: "a lost session with two audio frames to a PES returns after a step back a second mid-GOP", skips: true, gap: 4 * time.Second, step: 75, midGOP: true, stepBy: -time.Second, pes: 2},
		{name: "a lost session with two audio frames to a PES returns a second on after a step back a second mid-GOP", skips: true, gap: time.Second, step: 75, midGOP: true, stepBy: -time.Second, pes: 2},
		{name: "a lost session with two audio frames to a PES and reordered video returns after a step back a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, reorder: 4, step: 75, stepBy: -time.Second, pes: 2},
		{name: "a lost session with two audio frames to a PES returns after a step forward a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, step: 75, stepBy: time.Second, pes: 2},
		{name: "a lost session with three audio frames to a PES returns after a step back a second mid-GOP", skips: true, gap: 4 * time.Second, step: 75, midGOP: true, stepBy: -time.Second, pes: 3},
		{name: "a lost session with three audio frames to a PES returns a second on after a step back a second mid-GOP", skips: true, gap: time.Second, step: 75, midGOP: true, stepBy: -time.Second, pes: 3},
		{name: "a lost session with three audio frames to a PES and reordered video returns after a step back a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, reorder: 4, step: 75, stepBy: -time.Second, pes: 3},
		{name: "a lost session with three audio frames to a PES returns after a step forward a second on an IDR off the GOP lattice", skips: true, gap: 4 * time.Second, step: 75, stepBy: time.Second, pes: 3},
		{name: "a lost session returns in real time after a step back ten seconds mid-GOP", skips: true, gap: 4 * time.Second, step: 75, midGOP: true, stepBy: -10 * time.Second},
		{name: "a lost session returns in real time 9.5 s on after a step back half a second mid-GOP", skips: true, gap: 9500 * time.Millisecond, step: 110, midGOP: true, stepBy: -500 * time.Millisecond, returnsOnABoundary: true},
		{name: "a lost session with reordered video returns in real time 9.5 s on after a step back 0.9 s mid-GOP", skips: true, gap: 9500 * time.Millisecond, reorder: 4, step: 210, midGOP: true, stepBy: -900 * time.Millisecond, returnsOnABoundary: true},
		{name: "a feed stalls and catches up after a step forward 1.5 s mid-GOP", gap: 3 * time.Second, step: 75, midGOP: true, stepBy: 1500 * time.Millisecond},
		{name: "a feed with reordered video stalls and catches up after a step forward 1.5 s mid-GOP", gap: 4 * time.Second, reorder: 4, step: 110, midGOP: true, stepBy: 1500 * time.Millisecond},
		{name: "a feed stalls and catches up after a step forward half a second mid-GOP", gap: 4 * time.Second, step: 75, midGOP: true, stepBy: 500 * time.Millisecond},
		{name: "a feed with reordered video stalls and catches up after a step forward a second on an IDR off the GOP lattice", gap: 4 * time.Second, reorder: 4, step: 110, stepBy: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stepTicks := cmp.Or(tc.stepBy, 10*time.Second).Milliseconds() * int64(MPEG2TSTimescale) / 1000
			settled := cmp.Or(tc.step, 100)
			epoch := instant(int64(settled) * videoStep)
			silent, resumed := epoch.Add(lost), epoch.Add(lost+tc.gap)
			// The lost session's encoder sent its IDR and no frame after it
			// (the row #2072 showed); the stalled feed's video carries on.
			videoSilent := silent
			if tc.skips {
				videoSilent = epoch
			}
			arrival := func(at, silent time.Time) (time.Time, bool) {
				if !at.After(silent) || !at.Before(resumed) {
					return at, true
				}
				return resumed, !tc.skips
			}
			// The video steps by stepBy at an IDR with new sets and carries on;
			// the audio does not step, unless audioSteps, so past the IDR it is a
			// suspect run.
			var units []api.MediaUnit
			for frame := 0; instant(int64(frame) * videoStep).Before(resumed.Add(back)); frame++ {
				unit := videoUnit(frame, frame%50 == 0 || frame == settled && !tc.midGOP)
				at, sent := arrival(unit.ArrivalTS, videoSilent)
				if !sent {
					continue
				}
				unit.ArrivalTS = at
				unit.PTS += tc.reorder * videoStep
				if frame >= settled {
					unit.PTS += stepTicks
					unit.DTS += stepTicks
				}
				if frame == settled {
					unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
				}
				units = append(units, media(unit, (int64(frame)+tc.reorder)*videoStep))
			}
			jittered := false
			for frame := 0; ; frame++ {
				unit := audioUnit(frame)
				if !unit.ArrivalTS.Before(resumed.Add(back)) {
					break
				}
				if tc.pes > 1 {
					unit.ArrivalTS = audioUnit(frame/tc.pes*tc.pes + tc.pes - 1).ArrivalTS
				}
				at, sent := arrival(unit.ArrivalTS, silent)
				if !sent {
					continue
				}
				if tc.skips && !jittered && !at.Before(resumed) {
					at, jittered = at.Add(tc.jitter), true
				}
				unit.ArrivalTS = at
				if tc.audioSteps && !instant(unit.DTS).Before(epoch) {
					unit.PTS += stepTicks
					unit.DTS += stepTicks
				}
				units = append(units, media(unit, int64(frame)*audioStep))
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			options := twoTracks()
			options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8}
			options.PaceToArrival = true
			options.Clock = NewScriptedClock(stageEpoch)
			s, err := newStage(options)
			if err != nil {
				t.Fatalf("newStage: %v", err)
			}
			out := make(chan GridUnit, 4*len(units))
			tick, waited := stageEpoch, 0
			advance := func(to time.Time) {
				for ; !tick.Add(s.lostAfter()).After(to); tick = tick.Add(s.lostAfter()) {
					if !s.releaseLost(t.Context(), tick.Add(s.lostAfter()), out) {
						t.Fatal("the stage stopped")
					}
					if quiet := tick.Add(s.lostAfter()).Sub(s.arrived); quiet >= s.maxArrivalGap() {
						// Mid-GOP, the video holds nothing until its next IDR, so neither
						// does the audio. A step within the drift tolerance makes none of
						// the audio a suspect run. Nor does a stepped IDR still waiting
						// for its next position's first unit (steppedOffLattice, #2149).
						if _, holding := s.suspect["a-main"]; !holding && s.waits != waitStep && !tc.midGOP &&
							cmp.Or(tc.stepBy, 10*time.Second).Abs() > options.Classification.DriftTolerance {
							t.Fatalf("%v with no arrival, the audio's undecided run is gone before its next unit", quiet)
						}
						waited++
					}
				}
			}
			for _, unit := range units {
				advance(unit.ArrivalTS)
				if !s.forward(t.Context(), unit, out) {
					t.Fatal("the stage stopped")
				}
			}
			if waited == 0 && tc.gap > s.maxArrivalGap() {
				t.Fatal("no tick came a segment after the last arrival: the gap does not test the hold")
			}
			advance(units[len(units)-1].ArrivalTS.Add(s.lostAfter()))

			// The last unit placed on each track, as grid instant less media
			// instant (a video frame's at its presentation): equal on both when
			// the audio sits beside its video.
			// A step back is a run of audio placed at or behind the newest
			// instant it was placed at, which the packager drops as already
			// settled. The audio that follows a step back steps back once: a
			// second is the follow's lag re-waited at the next break, the audio
			// put the step ahead of its video and then back (#2141).
			offset := map[api.TrackID]time.Duration{}
			var newest time.Time
			stepsBack, behind := 0, false
			for len(out) > 0 {
				gu := <-out
				ts := options.Tracks[gu.Unit.TrackID].Timescale
				at := gu.Grid.InstantOf(gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, ts), ts)
				ticks := int64(binary.BigEndian.Uint64(gu.Unit.Payload))
				offset[gu.Unit.TrackID] = at.Sub(instant(ticks))
				if gu.Unit.TrackID == "a-main" {
					if !at.After(newest) && !behind {
						stepsBack++
					}
					if behind = !at.After(newest); !behind {
						newest = at
					}
				}
			}
			if stepsBack > 1 {
				t.Errorf("the audio stepped back %d times", stepsBack)
			}
			if skew := (offset["a-main"] - offset["v720"]).Abs(); skew > 20*time.Millisecond {
				t.Errorf("the run judged by its track's next unit leaves the audio %v off its video (audio %v, video %v)",
					skew, offset["a-main"], offset["v720"])
			}
			// The arrival snap leaves the reference up to a segment behind its
			// arrival; a realign that sat it further back stepped its media back
			// into a position already sent.
			grid := s.grid.Config()
			if segment := time.Duration(ticksToNanos(grid.SegmentDuration, grid.Timescale)); offset["v720"] <= -segment && !tc.returnsOnABoundary {
				t.Errorf("the video sits %v behind its arrival, a segment (%v) or more", -offset["v720"], segment)
			}
		})
	}
}

// TestAnOwedStepCarriesTheMiddleOfItsNewestThreeOffsets is SM13.M2 and M3 of
// the machines audit (#2667), the owed step #2138's rows leave unpinned
// (stepOn). The reference steps two frames forward, arriving a frame after the
// unit before it, so the step is owed. A unit 10 ms late on its slot moves the
// follow to the newest offset (lag) but not the carry (kept), which is the
// middle of the newest three offsets, none before the step (review r2 on
// #2145). A unit that steps back the two frames leaves 10 ms, within half a
// frame of none, and nothing is owed.
func TestAnOwedStepCarriesTheMiddleOfItsNewestThreeOffsets(t *testing.T) {
	t.Parallel()
	const late = 900 // 10 ms on the source clock
	s := &stage{reference: "v720", grid: mustGrid(t, 25, 1), options: StageOptions{SourceTimescale: MPEG2TSTimescale}}
	s.stepOn(videoUnit(0, true))
	dts, frames := int64(0), 0
	// advance sends the next unit a frame after the last, its decode time by
	// more.
	advance := func(by int64) {
		frames++
		dts += videoStep + by
		unit := api.MediaUnit{TrackID: "v720", PTS: dts, DTS: dts,
			ArrivalTS: stageEpoch.Add(ticksDuration(int64(frames)*videoStep, MPEG2TSTimescale))}
		s.stepOn(unit)
	}
	advance(2 * videoStep)
	if owed := s.stepped["v720"]; owed.lag != 2*videoStep || owed.kept != 2*videoStep {
		t.Fatalf("a two-frame step owes lag %d and kept %d, want both %d", owed.lag, owed.kept, 2*videoStep)
	}
	advance(late)
	if owed := s.stepped["v720"]; owed.lag != 2*videoStep+late || owed.kept != 2*videoStep {
		t.Errorf("a unit 10 ms late owes lag %d and kept %d, want %d and %d, the middle of 0, %d and %d",
			owed.lag, owed.kept, 2*videoStep+late, 2*videoStep, 2*videoStep, 2*videoStep+late)
	}
	advance(-2 * videoStep)
	if owed, open := s.stepped["v720"]; open {
		t.Errorf("a step taken back to within half a frame is still owed: lag %d, kept %d", owed.lag, owed.kept)
	}
}

// TestAnAudioRunHeldAcrossAMisplacedRealignIsCarriedOnTheReplacedAnchor is
// #2106: the video steps ten seconds on an IDR off the GOP lattice and the
// feed stalls past it, so the step is broken on its IDR and then realigned
// on the next, misplaced. The audio, which did not step, holds its run across
// both. Released on a map of its own on the realign's anchor, the run fell
// below the new boundary and was discarded, the audio from the stepped IDR to
// the realign's, three seconds; its video was kept. Carried on the replaced
// anchor, as a judged jump carries it (epic #1254 decisions 26 and 33; user
// 2026-11-16), none of it is discarded, and B4 reads it below the boundary on
// its own map, which a step back puts the step off the channel's.
//
// Stepped forward, the IDR's snap lands behind the video already placed, so it
// is concealed as the anchor in force's continuation and the map moves once,
// at the next lattice IDR (#2149, V1; user 2026-11-17): every video frame is
// placed, where the break on the stepped IDR lost 75 of them at the packager.
func TestAnAudioRunHeldAcrossAMisplacedRealignIsCarriedOnTheReplacedAnchor(t *testing.T) {
	t.Parallel()
	const (
		settled = 75
		lost    = 100 * time.Millisecond
		gap     = 3 * time.Second
		back    = 9 * time.Second
	)
	instant := func(ticks int64) time.Time {
		return stageEpoch.Add(time.Duration(ticks) * time.Second / time.Duration(MPEG2TSTimescale))
	}
	for _, stepBy := range []time.Duration{-10 * time.Second, 10 * time.Second} {
		for _, reorder := range []int64{0, 4} {
			t.Run(fmt.Sprintf("step %v reorder %d", stepBy, reorder), func(t *testing.T) {
				t.Parallel()
				step := stepBy.Milliseconds() * int64(MPEG2TSTimescale) / 1000
				epoch := instant(int64(settled) * videoStep)
				silent, resumed := epoch.Add(lost), epoch.Add(lost+gap)
				arrival := func(at time.Time) time.Time {
					if at.After(silent) && at.Before(resumed) {
						return resumed
					}
					return at
				}
				var units []api.MediaUnit
				for frame := 0; instant(int64(frame) * videoStep).Before(resumed.Add(back)); frame++ {
					unit := videoUnit(frame, frame%50 == 0 || frame == settled)
					unit.ArrivalTS = arrival(unit.ArrivalTS)
					unit.PTS += reorder * videoStep
					if frame >= settled {
						unit.PTS += step
						unit.DTS += step
					}
					if frame == settled {
						unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}}}
					}
					unit.Payload = binary.BigEndian.AppendUint64(nil, uint64((int64(frame)+reorder)*videoStep))
					units = append(units, unit)
				}
				for frame := 0; ; frame++ {
					unit := audioUnit(frame)
					if !unit.ArrivalTS.Before(resumed.Add(back)) {
						break
					}
					unit.ArrivalTS = arrival(unit.ArrivalTS)
					unit.Payload = binary.BigEndian.AppendUint64(nil, uint64(int64(frame)*audioStep))
					units = append(units, unit)
				}
				slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

				options := twoTracks()
				options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8}
				options.PaceToArrival = true
				options.Clock = NewScriptedClock(stageEpoch)
				report := &recordingReporter{}
				options.TimingInvariants, options.Report = true, report
				s, err := newStage(options)
				if err != nil {
					t.Fatalf("newStage: %v", err)
				}
				out := make(chan GridUnit, 4*len(units))
				tick := stageEpoch
				advance := func(to time.Time) {
					for ; !tick.Add(s.lostAfter()).After(to); tick = tick.Add(s.lostAfter()) {
						if !s.releaseLost(t.Context(), tick.Add(s.lostAfter()), out) {
							t.Fatal("the stage stopped")
						}
					}
				}
				for _, unit := range units {
					advance(unit.ArrivalTS)
					if !s.forward(t.Context(), unit, out) {
						t.Fatal("the stage stopped")
					}
				}
				advance(units[len(units)-1].ArrivalTS.Add(s.lostAfter()))

				offset := map[api.TrackID]time.Duration{}
				placed := map[int64]bool{}
				var decoded time.Time
				var before time.Duration
				video, behind, boundaries := 0, 0, 0
				for len(out) > 0 {
					gu := <-out
					ts := options.Tracks[gu.Unit.TrackID].Timescale
					at := gu.Grid.InstantOf(gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, ts), ts)
					ticks := int64(binary.BigEndian.Uint64(gu.Unit.Payload))
					offset[gu.Unit.TrackID] = at.Sub(instant(ticks))
					if gu.Unit.TrackID == "a-main" {
						placed[ticks] = true
						continue
					}
					video++
					dts := gu.Grid.InstantOf(gu.Anchor.GridTime(gu.Grid, gu.Unit.DTS, ts), ts)
					if !dts.After(decoded) {
						behind++
					} else {
						decoded = dts
					}
					// The stepped IDR is off the lattice and its snap lands behind
					// the video already placed: it is concealed as the anchor in
					// force's continuation, and the map moves at the next lattice
					// IDR, frame 100, by less than half a frame (#2149, V1).
					if moved := (at.Sub(instant(ticks)) - before).Abs(); gu.Boundary && stepBy > 0 &&
						(ticks/videoStep-reorder != 100 || moved > 20*time.Millisecond) {
						t.Errorf("the video's Boundary is on frame %d, the map moved %v there, not on the lattice IDR",
							ticks/videoStep-reorder, moved)
					}
					before = at.Sub(instant(ticks))
					if gu.Boundary {
						boundaries++
					}
				}
				if stepBy > 0 && boundaries != 1 {
					t.Errorf("%d video Boundaries, not the lattice IDR's one", boundaries)
				}
				// A video frame decoded at or behind one placed before it is
				// dropped by the packager: the 75 frames from the stepped IDR to
				// the next fragment's when its own snap broke the map (#2149).
				sent := 0
				for _, unit := range units {
					if unit.TrackID == "v720" {
						sent++
					}
				}
				if behind != 0 || video != sent {
					t.Errorf("%d of %d video frames placed, %d decoded at or behind one placed before", video, sent, behind)
				}
				if s.breaks < 1 {
					t.Fatalf("%d breaks: the feed's map never moves past the step", s.breaks)
				}
				// From the stepped IDR's presentation on, every audio unit is
				// placed. The audio before it, presented with the video before the
				// step, is below the break's boundary with reordered video, stall or
				// none.
				shown := epoch.Add(time.Duration(reorder) * time.Second * time.Duration(videoStep) / time.Duration(MPEG2TSTimescale))
				missing := 0
				for ticks := int64(0); instant(ticks).Before(resumed.Add(back)); ticks += audioStep {
					if !placed[ticks] && !instant(ticks).Before(shown) {
						missing++
					}
				}
				if missing != 0 {
					t.Errorf("%d audio units past the stepped IDR were not placed (%d discarded below a re-anchor's boundary)",
						missing, report.droppedTracks[ReanchorEdge]["a-main"])
				}
				for id, n := range report.invariants {
					if n != 0 {
						t.Errorf("invariant %s violated %d times", id, n)
					}
				}
				if skew := (offset["a-main"] - offset["v720"]).Abs(); skew > 20*time.Millisecond {
					t.Errorf("the audio sits %v off its video (audio %v, video %v)", skew, offset["a-main"], offset["v720"])
				}
			})
		}
	}
}

// TestAnAudioTrackThatSteppedWithItsVideoDoesNotFollowItsStep is the other
// side of #2103's follow: an audio track that stepped with its video carries
// the step on its own timeline, so following the video's too would put it
// off by the step (law 5). Its step hides from a check of its units placed
// past the video's last: stepped back by more than its own frame, the step
// lands behind that unit; by less, the step reads as a short frame; by one
// frame on a clock that rounds it to one, its first unit repeats the last
// and is refused, so only the refused repeat shows the step.
func TestAnAudioTrackThatSteppedWithItsVideoDoesNotFollowItsStep(t *testing.T) {
	t.Parallel()
	for _, f := range []timingshapes.Feed{
		{
			Family: "ladder", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 50, Den: 1}, Declared: true,
			GOP: 100, Segment: 4 * time.Second, Frames: 1000, Phase: 170 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V1080, Stepped: true}, {ID: timingshapes.V720, Skew: -143, Stepped: true}},
			Audio: true, StepAt: 400, Step: -2010, StepAudio: true,
			Order: []api.TrackID{timingshapes.V1080, timingshapes.V720},
		},
		{
			Family: "step", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 60000, Den: 1001}, Declared: true,
			GOP: 30, Segment: 1001 * time.Millisecond, Frames: 300, Phase: 861 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true, Jitter: map[int]int64{120: -732, 121: 750}}},
			Audio: true, StepAt: 90, Step: -1814, StepAudio: true, Reorder: 2,
		},
		{
			Family: "ladder", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 60000, Den: 1001}, Declared: true, Clock: 90,
			GOP: 120, Segment: 2002 * time.Millisecond, Frames: 1200, Phase: 1010 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V1080, Stepped: true}, {ID: timingshapes.V720, Skew: 695, Stepped: true}},
			Audio: true, StepAt: 600, Step: -1896, StepAudio: true,
			Order: []api.TrackID{timingshapes.V1080, timingshapes.V720},
		},
		{
			// Stepped forward by about its own frame, the audio's step reads as
			// one frame when its unit step was last measured across the step
			// itself (#2138; draw 192295 of 100k at seed 1256).
			Family: "ladder", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 50, Den: 1}, Declared: true,
			GOP: 25, Segment: time.Second, Frames: 250, Phase: 911 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V1080, Stepped: true}, {ID: timingshapes.V720, Skew: 81, Stepped: true}},
			Audio: true, StepAt: 100, Step: 1833, StepAudio: true,
			Order: []api.TrackID{timingshapes.V720, timingshapes.V1080},
		},
	} {
		t.Run(f.String(), func(t *testing.T) {
			t.Parallel()
			for _, broken := range lipSyncHolds(t, runOracle(t, f)) {
				t.Error(broken)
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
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
			idr := int64(settled)*videoStep + stepBy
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
	)
	for _, stall := range []int64{5, 25, 50, 75} {
		t.Run(fmt.Sprintf("%d frames", stall), func(t *testing.T) {
			t.Parallel()
			frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
			units := skewedVideoUnits(settled, 0)
			epoch := stageEpoch.Add(settled * frame)
			idr := int64(settled)*videoStep + stepBy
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
	)
	frame := time.Duration(videoStep) * time.Second / time.Duration(MPEG2TSTimescale)
	units := skewedVideoUnits(settled, 0)
	epoch := stageEpoch.Add(settled * frame)
	idr := int64(settled)*videoStep + stepBy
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
		stepBy  = 10 * int64(MPEG2TSTimescale)
	)

	units := skewedVideoUnits(settled, 0)
	for frame := range resumed {
		dts := int64(settled)*videoStep + stepBy + int64(frame)*ntscStep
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

// TestMillisecondStampsCarriedOnAnMP4ClockLockTheirRateAtNinetyKHz is #1934 on
// the path the node runs: millisecond stamps written into a 15360 or 12800 Hz
// mdhd (truncated, or rounded) and rescaled by the CMAF-Ingest door to 90 kHz
// with rescaleTicks' floor, so the stage meets them at 90000. Each stamp is
// then off its millisecond by up to one mdhd tick and one 90 kHz tick (6.9 and
// 8.0 ticks), and the fit's window of one tick around the two quantised steps
// refused all eight rates on a truncated 15360 Hz feed (the rate is not
// adopted, no grid). Each feed here locks its own rate, places every unit and
// warns nothing.
func TestMillisecondStampsCarriedOnAnMP4ClockLockTheirRateAtNinetyKHz(t *testing.T) {
	for _, mdhd := range []int64{15360, 12800} {
		for _, rounded := range []bool{false, true} {
			for _, rate := range broadcastRates {
				segment := int64(2 * VideoTimescale)
				if rate.Den == 1001 {
					segment = 480480
				}
				name := fmt.Sprintf("%d/%d in a %d Hz mdhd, rounded %t", rate.Num, rate.Den, mdhd, rounded)
				t.Run(name, func(t *testing.T) {
					const frames = 4 * quantisedGOP
					units := millisecondStampedUnits(millisecondTimescale, rate, frames)
					for i := range units {
						ms := units[i].DTS
						ticks := ms * mdhd / 1000
						if rounded {
							ticks = (ms*mdhd + 500) / 1000
						}
						// The door's cmafTrack.rescale: rescaleTicks into 90 kHz, a floor.
						units[i].DTS = ticks * MPEG2TSTimescale / mdhd
						units[i].PTS = units[i].DTS
					}

					logged := &strings.Builder{}
					report := &recordingReporter{}
					options := videoOnly()
					options.SourceTimescale, options.SegmentDuration = MPEG2TSTimescale, segment
					options.TimingInvariants, options.Report = true, report
					options.Logger = slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
					options.Fault = func(error) {}

					placed := runStage(t, units, options)
					if len(placed) != frames {
						t.Fatalf("placed %d of %d units:\n%s", len(placed), frames, logged.String())
					}
					if got := placed[0].Grid.Config().FrameRate; got != rate {
						t.Errorf("locked %d/%d, want %d/%d", got.Num, got.Den, rate.Num, rate.Den)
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
