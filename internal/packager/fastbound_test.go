package packager

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestAFastClocksBoundReanchorCountsBothSegmentsItCosts is #654, through the
// paced timing stage and this package together, across a segment's worth of
// snap phases. A +900 ppm clock reaches the offset bound (#609) about 37
// minutes in, and by the re-anchoring IDR's arrival the closed Interval has
// already published into the position that arrival falls in. The new anchor
// is snapped down into it, so the packager cuts that position short and drops
// the new Interval's first GOP for it — a segment of media that was counted on
// no series. The decision was to count it, not to move the snap (user,
// 2026-10-04).
//
// So every unit the stage emitted and the packager did not write is counted
// on the packager's edge, every unit the stage did not emit before the end is
// counted on timing-reanchor, and the two together are at most two segments.
func TestAFastClocksBoundReanchorCountsBothSegmentsItCosts(t *testing.T) {
	for _, shift := range []time.Duration{0, 400 * time.Millisecond, 800 * time.Millisecond,
		1200 * time.Millisecond, 1600 * time.Millisecond, 1900 * time.Millisecond} {
		t.Run(shift.String(), func(t *testing.T) { fastClockAcrossTheBound(t, shift) })
	}
}

func fastClockAcrossTheBound(t *testing.T, shift time.Duration) {
	const (
		ppm     = 900.0
		frames  = 25 * 2400 // one bound re-anchor at +900 ppm, and a quarter of an hour past it
		step    = 3600      // 25 fps at 90 kHz
		segment = 50        // frames in a 2 s position
	)
	epoch := time.Date(2026, time.August, 14, 11, 0, 0, 600_000_000, time.UTC)
	wallPerFrame := float64(step) * float64(time.Second) / float64(timing.MPEG2TSTimescale) / (1 + ppm/1e6)
	units := make([]api.MediaUnit, 0, frames)
	for f := range frames {
		dts := int64(f) * step
		units = append(units, api.MediaUnit{
			TrackID: "v720", PTS: dts, DTS: dts,
			ArrivalTS:    epoch.Add(shift + time.Duration(float64(f)*wallPerFrame)),
			RandomAccess: f%segment == 0,
			Payload:      []byte{0, 0, 0, 1, 0x65, byte(f)},
		})
	}

	staged := &stageDrops{}
	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, timing.StageOptions{
		SegmentDuration: 2 * timing.VideoTimescale, Timescale: timing.VideoTimescale,
		ChunkDuration: 500 * time.Millisecond, AvailabilityStart: timing.Epoch(),
		Tracks:        map[api.TrackID]timing.Track{"v720": {Timescale: timing.VideoTimescale, Video: true}},
		PaceToArrival: true,
		Report:        staged,
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		defer close(in)
		for _, u := range units {
			in <- u
		}
	}()
	written, report := newRecordingWriter(), &recordingReporter{}
	media, err := New(Options{Writer: written, Tracks: []TrackSpec{videoSpec()}, Report: report,
		Clock: frozenClock{at: epoch}, GOPPolicy: PolicyShort, Concealed: written})
	if err != nil {
		t.Fatal(err)
	}

	emitted, boundaries := 0, 0
	var last int64
	for gu := range out {
		emitted++
		last = max(last, gu.Unit.DTS)
		if gu.Boundary {
			boundaries++
		}
		if err := media.Push(gu); err != nil {
			t.Fatal(err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatal(err)
	}
	if boundaries != 1 {
		t.Fatalf("the fixture opened %d Intervals; it is built to cross the bound once", boundaries)
	}

	samples := 0
	for _, position := range written.completed("v720") {
		body, _ := written.segment("v720", position)
		samples += len(allSamples(t, body))
	}
	cut := emitted - samples
	if cut == 0 {
		t.Fatal("the packager wrote every unit the stage emitted, so the re-anchored truncation is untested")
	}
	if got := report.dropped[StageEdge]; got != cut {
		t.Errorf("the packager wrote %d of the %d units the stage emitted and counted %d on %q",
			samples, emitted, got, StageEdge)
	}
	// What the stage did not emit before the end of the feed, where a stream's
	// end drops the pacer's tail on an edge of its own.
	held := 0
	for _, unit := range units {
		if unit.DTS < last {
			held++
		}
	}
	reanchored := held - (emitted - 1)
	if got := staged.dropped[timing.ReanchorEdge]; got != reanchored {
		t.Errorf("the stage did not emit %d units before the end and counted %d on %q",
			reanchored, got, timing.ReanchorEdge)
	}
	if total := cut + staged.dropped[timing.ReanchorEdge]; total > 2*segment {
		t.Errorf("a fast clock's bound re-anchor cost %d units, past two segments (%d)", total, 2*segment)
	}
}

// stageDrops is the slice of timing.Reporter this test reads: what the stage
// counted on each dropped-units edge.
type stageDrops struct{ dropped map[string]int }

func (d *stageDrops) Dropped(edge string, n int) {
	if d.dropped == nil {
		d.dropped = map[string]int{}
	}
	d.dropped[edge] += n
}

func (*stageDrops) PTSImplausible(api.TrackID, int64)          {}
func (*stageDrops) UnitsUnanchorable(api.TrackID, int64)       {}
func (*stageDrops) IngestClockSkew(api.TrackID, time.Duration) {}
func (*stageDrops) IngestClockSkewPPM(api.TrackID, float64)    {}
func (*stageDrops) SkewWindowRestarted(api.TrackID)            {}
func (*stageDrops) AVDrift(time.Duration)                      {}
