package channel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A channel's failure reason when its segment duration does not fit (dev-744). With
// no frame rate declared the loader cannot refuse d, so the channel fails at its
// stage's bound and the reason is the only place the operator learns which
// segmentDuration to type. One test covers a d whose audio restatement at 48000
// is not whole, one a d that holds no whole frames, and one a d whose positions
// begin at no whole nanosecond (dev-1239); each reason must name its own refusal and
// not the others'. internal/timing's wholeticks_test.go and grid_test.go cover
// the refusals themselves.

// TestAChannelWhoseSegmentAudioCannotHoldFailsNamingTheTimescale is dev-744's runtime
// floor: a channel that declares no frame rate, a d of 2.1021 s, and a feed at
// 30000/1001 fps.
//
// 2.1021 s is 63 frames at that rate, so the grid holds whole frames and NewGrid
// builds it, but 63 is not a multiple of 5 and the audio track's restatement of it
// at 48000 is not whole — the grid the stream names is refused, every unit is
// held, and the stage gives up at its bound. The loader cannot have refused this d
// (the rate is undeclared), so the channel's failure reason is the only place the
// operator learns which segmentDuration to type. It used to open with "the feed
// carries no video", which is false — the feed is nothing but video here — and
// sends the operator to the encoder rather than to the document.
func TestAChannelWhoseSegmentAudioCannotHoldFailsNamingTheTimescale(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(options *SinkOptions) {
		options.Tracks = declaredFixtureTracks()
		options.SegmentDuration = 2102100 * time.Microsecond
	})

	const step = 3003 // 30000/1001 fps on a 90 kHz clock
	units := make([]api.MediaUnit, 0, timing.DefaultMaxHeld+1)
	for frame := range timing.DefaultMaxHeld + 1 {
		pts := int64(frame) * step
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    sinkEpoch.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%63 == 0,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		}
		units = append(units, unit)
	}
	run.feedUnits(units)
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want hub.ErrPermanentDefect: a channel that cannot be packaged "+
			"must fail rather than stop", err)
	}
	reason := err.Error()
	if strings.Contains(reason, "no video") {
		t.Errorf("the reason %q says the feed carries no video, and the feed is all video", reason)
	}
	for _, want := range []string{"48000", "segmentDuration", "use 2.002s"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the reason %q does not mention %q, so it does not name the audio-timescale refusal",
				reason, want)
		}
	}
	t.Logf("reason: %s", reason)
}

// TestAChannelWhoseSegmentHoldsNoWholeFramesFailsNamingTheFrames is the twin of
// the test above for NewGrid's other refusal (dev-744): a d of 2.1 s against a feed at
// 30000/1001 fps is 62.937 frames, so the grid is refused for its frames before
// any track's timescale is asked. The reason must not blame a track's timescale,
// which is the other refusal's cause.
func TestAChannelWhoseSegmentHoldsNoWholeFramesFailsNamingTheFrames(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(options *SinkOptions) {
		options.Tracks = declaredFixtureTracks()
		options.SegmentDuration = 2100 * time.Millisecond
	})

	const step = 3003 // 30000/1001 fps on a 90 kHz clock
	units := make([]api.MediaUnit, 0, timing.DefaultMaxHeld+1)
	for frame := range timing.DefaultMaxHeld + 1 {
		pts := int64(frame) * step
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    sinkEpoch.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%60 == 0,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		}
		units = append(units, unit)
	}
	run.feedUnits(units)
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want hub.ErrPermanentDefect", err)
	}
	reason := err.Error()
	if strings.Contains(reason, "timescale") {
		t.Errorf("the reason %q blames a track's timescale for a d that holds no whole frames", reason)
	}
	for _, want := range []string{"segmentDuration", "not a whole number of frames"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the reason %q does not mention %q, so it does not name the whole-frames refusal",
				reason, want)
		}
	}
	t.Logf("reason: %s", reason)
}

// TestAChannelWhoseSegmentStartsOffAWholeNanosecondFailsNamingTheNanoseconds is
// the third twin, for NewGrid's refusal of dev-1239: a d typed as 2.083334 s floors
// to 500000 ticks, which against a feed at 24 fps is 50 whole frames and whole at
// 48000, but no multiple of three ticks, so most positions begin at no whole
// nanosecond and the grid is refused. The d holds whole frames and whole audio
// ticks, so a reason that names either sends the operator to check what is
// already right.
func TestAChannelWhoseSegmentStartsOffAWholeNanosecondFailsNamingTheNanoseconds(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(options *SinkOptions) {
		options.Tracks = declaredFixtureTracks()
		options.SegmentDuration = 2083334 * time.Microsecond
	})

	const step = 3750 // 24 fps on a 90 kHz clock
	units := make([]api.MediaUnit, 0, timing.DefaultMaxHeld+1)
	for frame := range timing.DefaultMaxHeld + 1 {
		pts := int64(frame) * step
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    sinkEpoch.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%50 == 0,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		}
		units = append(units, unit)
	}
	// Bounded, unlike feedUnits and stop: a grid that is not refused is a channel
	// on air, which stops reading its input once it is paced ahead of a clock this
	// test never moves, so the refusal's absence would otherwise hang the package
	// rather than fail this test.
	fed := make(chan struct{})
	go func() {
		defer close(fed)
		for _, unit := range units {
			select {
			case run.in <- unit:
			case <-t.Context().Done():
				return
			}
		}
	}()
	var err error
	stopped := false
	deadline := time.After(testsupport.WaitCap(t))
	select {
	case <-fed:
		close(run.said)
		close(run.in)
		select {
		case err = <-run.drained:
			stopped = true
		case <-deadline:
		}
	case err = <-run.drained:
		stopped = true
	case <-deadline:
	}
	if !stopped {
		t.Fatalf("the sink had not stopped before the test's deadline after the feed began: the grid was built, " +
			"so this d was not refused")
	}

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want hub.ErrPermanentDefect", err)
	}
	reason := err.Error()
	for _, wrong := range []string{"frames", "48000"} {
		if strings.Contains(reason, wrong) {
			t.Errorf("the reason %q mentions %q, and this d is whole in frames and at 48000", reason, wrong)
		}
	}
	for _, want := range []string{"segmentDuration", "not a whole number of nanoseconds", "use 2.125s"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the reason %q does not mention %q, so it does not name the nanoseconds refusal",
				reason, want)
		}
	}
	t.Logf("reason: %s", reason)
}
