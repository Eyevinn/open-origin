package channel

import (
	"errors"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The phase check is the one permanent defect that is decided from the stream
// rather than from a declaration, and #58 is what that cost before these tests
// existed: a channel died forever — LifecycleFailed, no retry, restarts_total 0 —
// because one segment of one rendition opened on a non-sync sample while a foreign
// transport stream was arriving on its reused UDP port.
//
// Two facts were wrong at once and each is asserted here on its own:
//
//   - A brand-new Configuration's first consecutive segment pair was judged as if
//     it were the channel's opening contract. The grid is per Configuration
//     (ADR-0004) and a Configuration boundary is a join by every argument
//     checkSegmentStart already makes about joins.
//   - One observation was a permanent verdict. ADR-0012's mid-stream posture is to
//     continue degraded, and a lost IDR, a corrupt frame and a stray transport
//     packet all look exactly like a misconfigured encoder for one segment.
//
// What must not change is the third fact, which is what the check is for and is
// asserted alongside them in ladder_test.go: an encoder that genuinely places its
// IDRs off the grid still takes the channel off air, permanently, with the same
// reason. It just has to say so for sapMissesForDefect consecutive segments first.
//
// The stream is hand-built rather than the committed capture for the reason
// reconfigure_test.go's is: the capture is three segments long and carries one
// Configuration, and neither a run of consecutive segments nor a reconfiguration
// with segments either side of it fits in that.

const (
	phaseVideoStep = 3600 // 25 fps on a 90 kHz clock
	phaseAudioStep = 1920 // one 1024-sample AAC frame at 48 kHz, on a 90 kHz clock
	phaseSegment   = 50   // video frames per 2 s segment at 25 fps — the default d
)

// phaseStream is a two-leg ladder — one rendition whose IDRs are on the grid and
// one whose random access points can be placed anywhere relative to it — plus the
// audio track a channel needs beside them.
//
// Two video legs and not one, because with one the defect is unreachable: the
// anchor is snapped from whichever GOP-start IDR arrived first (ADR-0002), so a
// lone rendition defines the phase it is then measured against and is aligned by
// construction. v1080 holds a clean 2 s cadence and is what the anchor lands on;
// v720 is the leg a second encoder produced.
//
// cadence is deliberately shorter than a segment: the cadence is locked on two
// agreeing intervals, and a stream whose IDRs are two seconds apart spends its
// first two segments establishing the one number checkSegmentStart requires before
// it will judge anything at all. Ten frames is 0.4 s, which divides d exactly, so
// checkGOP is satisfied and the lock is in hand well inside the first segment.
type phaseStream struct {
	frames int // video frames, 25 per second

	// cadence and phase place the random access points: every cadence frames,
	// starting at frame phase. A phase that is not a multiple of phaseSegment is a
	// rendition whose IDRs hold their interval and land between the grid's
	// boundaries, which is the defect this file is about.
	cadence, phase int

	// reconfigure is the frame at which both video legs restate their parameter
	// sets under a different resolution, minting a second Configuration, or -1 for
	// a stream that keeps one throughout. Both legs together, because a ladder-wide
	// change that only one leg has signalled is a reconfiguration still being
	// assembled (see pendingReconfigure) and does not commit until the segment
	// after it.
	reconfigure int

	// desync is the frame whose random-access flag is cleared, or -1. It is the
	// single-observation case: one segment opens on a non-sync sample and every
	// other one is correct, which is what a lost IDR looks like.
	desync int
}

func (s phaseStream) units(base time.Time) []api.MediaUnit {
	var units []api.MediaUnit

	for frame := range s.frames {
		pts := int64(frame) * phaseVideoStep
		arrival := base.Add(time.Duration(pts) * time.Second / 90000)

		anchor := api.MediaUnit{
			TrackID:      "v1080",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrival,
			RandomAccess: frame%phaseSegment == 0,
		}
		off := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrival,
			RandomAccess: frame >= s.phase && (frame-s.phase)%s.cadence == 0,
		}
		if frame == s.desync {
			off.RandomAccess = false
		}
		switch frame {
		case 0:
			anchor.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
			off.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		case s.reconfigure:
			anchor.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
			off.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
		}
		units = append(units, anchor, off)
	}

	for frame := range int(int64(s.frames) * phaseVideoStep / phaseAudioStep) {
		pts := int64(frame) * phaseAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool { return units[i].ArrivalTS.Before(units[j].ArrivalTS) })
	return units
}

// drainPhase runs one phaseStream through a real Sink and returns what Drain
// returned, which is the whole subject of this file.
func drainPhase(t *testing.T, stream phaseStream) error {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	options := sinkOptions(store.NewMemory(store.Options{}), events, sinkEpoch)
	options.Tracks = []trackSpec{
		{id: "v1080", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 6_000_000},
		{id: "v720", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 3_000_000},
		{id: "a-main", kind: kindOf("audio"), timescale: timing.AudioTimescale, bandwidth: 128_000},
	}
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range stream.units(sinkEpoch) {
			select {
			case <-t.Context().Done():
				return
			case in <- unit:
			}
		}
	}()
	return sink.Drain(t.Context(), in, nil)
}

// TestOneSegmentOpeningOffASyncSampleDoesNotFailTheChannel is #58's class, minus
// the reconfiguration: a channel whose encoder is correctly configured loses one
// IDR, so one segment opens on a non-sync sample and every other one is right.
//
// Before this, that single observation was a permanent defect: the supervisor read
// hub.ErrPermanentDefect, returned, and the channel was STOPPED with
// restarts_total 0 until someone noticed. What it actually is is one segment a
// switching client cannot enter, which is a rendition-level miss ADR-0012 already
// says to continue degraded through.
func TestOneSegmentOpeningOffASyncSampleDoesNotFailTheChannel(t *testing.T) {
	t.Parallel()
	// IDRs on the grid's boundaries throughout, except at frame 50 — the first
	// segment start this check is in a position to judge, since frame 0's is the
	// channel's own join. Every start after it is correct.
	err := drainPhase(t, phaseStream{
		frames:      phaseSegment * 5,
		cadence:     10,
		phase:       0,
		reconfigure: -1,
		desync:      phaseSegment,
	})
	if err != nil {
		t.Fatalf("one segment opened off a sync sample and the channel was taken off air: %v", err)
	}
}

// TestANewConfigurationsFirstSegmentStartIsAJoin is #58 itself.
//
// A Configuration boundary is a join: the grid, the anchor and the handover are
// all the new Configuration's (ADR-0004), and the first segment opened under it
// lands wherever the anchor put it — exactly like the resumption after an input
// loss that checkSegmentStart has always exempted. It was not exempt because
// segmentOpened and sapChecked were per Sink rather than per Configuration and
// nothing cleared them, so the first consecutive pair under a Configuration one
// second old was judged as the channel's opening contract.
//
// The stream carries exactly sapMissesForDefect misaligned segment starts after
// the reconfiguration commits. With the boundary counted as the join it is, the
// first of them is exempt and the run stops one short; without it, the run
// completes and the channel is taken off air over a Configuration that had not
// produced enough evidence to be judged at all.
func TestANewConfigurationsFirstSegmentStartIsAJoin(t *testing.T) {
	t.Parallel()
	// The reconfiguration lands on a segment boundary, which is where a real one
	// lands: parameter sets ride on an IDR and an aligned encoder puts its IDRs on
	// the grid. That is the boundary at which "the immediate successor of the last
	// segment this track opened" stops meaning anything — the number either side
	// of it is counted on a different grid.
	err := drainPhase(t, phaseStream{
		frames:      phaseSegment * (1 + sapMissesForDefect),
		cadence:     10,
		phase:       3, // never a multiple of 50, so no segment start is a sync sample
		reconfigure: phaseSegment,
		desync:      -1,
	})
	if err != nil {
		t.Fatalf("a Configuration %d segments old was judged by the previous one's "+
			"segment-start contract: %v", sapMissesForDefect, err)
	}
}

// TestAPersistentlyMisalignedChannelStillFailsPermanently is the negative case,
// and it matters more than either half of the fix: making a P0 detector patient
// must not make it silent.
//
// The same stream as above, one segment longer, so the run of consecutive
// misaligned segment starts completes on the far side of the reconfiguration. The
// channel must reach the same permanent defect with the same reason it reached
// before any of this changed.
func TestAPersistentlyMisalignedChannelStillFailsPermanently(t *testing.T) {
	t.Parallel()
	err := drainPhase(t, phaseStream{
		frames:      phaseSegment * (2 + sapMissesForDefect),
		cadence:     10,
		phase:       3,
		reconfigure: phaseSegment,
		desync:      -1,
	})
	if err == nil {
		t.Fatal("a rendition whose IDRs land between the grid's boundaries for " +
			"every segment ran; the MPD asserts startWithSAP=\"1\" over bytes that do not")
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want it to carry hub.ErrPermanentDefect", err)
	}
	for _, want := range []string{"track v720", "does not begin on a random access point"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not carry %q", err.Error(), want)
		}
	}
}

// TestThreeMisalignedSegmentStartsStopTheChannelAndTwoDoNot holds the count
// itself, as a literal. The tests above size their streams as
// sapMissesForDefect plus a constant, so raising the constant lengthens every
// stream with it and all of them stay green (KBP4: 3 -> 6 survived). defect.go's
// derivation is the source of the 3: a burst spanning a segment boundary costs
// two segment starts and no more, so two are one disturbance and three are the
// first count that cannot be.
//
// The first segment start is the channel's own join and is not judged, so a
// stream of n+1 segments carries n misaligned starts that are. phase 3 is never
// a multiple of 50, so every start after the first is off a sync sample, and
// there is no reconfiguration and no desync.
func TestThreeMisalignedSegmentStartsStopTheChannelAndTwoDoNot(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		misaligned int
		stops      bool
	}{
		{2, false},
		{3, true},
	} {
		err := drainPhase(t, phaseStream{
			frames:      phaseSegment * (1 + row.misaligned),
			cadence:     10,
			phase:       3,
			reconfigure: -1,
			desync:      -1,
		})
		switch {
		case row.stops && !errors.Is(err, hub.ErrPermanentDefect):
			t.Errorf("%d consecutive misaligned segment starts: Drain returned %v, want a permanent defect", row.misaligned, err)
		case !row.stops && err != nil:
			t.Errorf("%d consecutive misaligned segment starts took the channel off air: %v", row.misaligned, err)
		}
	}
}
