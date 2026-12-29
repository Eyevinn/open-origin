package packager

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: GEN-8's head judgement on a whole-millisecond clock at d = 5.005 s
// (dev-1737): a position's head is judged against the mean step, so a first frame
// lawfully past d·N is not recorded concealed, and a first frame lost on an exact
// clock still is.

// d = 5.005 s is 150 frames at 30000/1001 and 234 + 39/64 AAC frames: the first
// frame of a position sits 0 to 63/64 of a frame (21.000 ms) past d·N, on a
// period of 64 positions. On whole-millisecond stamps (1 ms = 48 ticks) the frame
// is 21.333 ms, so the first step measured is 21 ms or 22 ms by phase.
const (
	msSegmentTicks = 240240 // 5.005 s at 48 kHz
	msPositions    = 140
)

// packageMillisecondAudio runs audio-only AAC stamped by stamp(frame) in ticks,
// dropping the frames drop selects, and returns the writer and the positions
// that completed.
func packageMillisecondAudio(t *testing.T, stamp func(frame int64) int64, drop func(frame int64) bool) (*recordingWriter, []int64) {
	t.Helper()

	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   1201200,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 30000, Den: 1001},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("grid: %v", err)
	}
	track, err := grid.Track(timing.AudioTimescale)
	if err != nil {
		t.Fatalf("track: %v", err)
	}
	anchor := timing.Anchor{PTS: 0, Timescale: timing.AudioTimescale, At: timing.Epoch()}

	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Concealed: written,
		GOPPolicy: PolicyShort,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for frame := int64(0); stamp(frame) < msPositions*msSegmentTicks; frame++ {
		if drop != nil && drop(frame) {
			continue
		}
		pts := stamp(frame)
		if err := media.Push(timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID: "a-main", Payload: payload(0x01, 96), PTS: pts, DTS: pts,
				ArrivalTS: packagerEpoch, RandomAccess: true,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: track.Segment(anchor.GridTime(grid, pts, timing.AudioTimescale)),
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	return written, written.completed("a-main")
}

// TestAMillisecondClockedFeedAtD5005IsNotConcealedByAnUnlostHead is dev-1737: GEN-8
// judged a head against the first step measured, 21 ms of a 21.333 ms frame, so
// every position whose first frame lawfully sat 21 ms past d·N was recorded
// concealed ("pad", shortfall 21 ms) with nothing lost. A head is judged against
// the mean step now.
func TestAMillisecondClockedFeedAtD5005IsNotConcealedByAnUnlostHead(t *testing.T) {
	// Whole-millisecond stamps of a 1024-tick frame, floored: 0, 21, 42, 64, ...
	floorMs := func(frame int64) int64 { return frame * 1024 / 48 * 48 }
	written, completed := packageMillisecondAudio(t, floorMs, nil)
	if len(completed) < msPositions-2 {
		t.Fatalf("completed %d positions of %d", len(completed), msPositions)
	}
	for _, row := range written.concealedOn("a-main") {
		t.Errorf("position %d was recorded concealed (shortfall %v) on a lawful feed; its first frame"+
			" is at most 21.000 ms past d·N, which is within one frame", row.Position, row.Shortfall)
	}
}

// TestALostFirstFrameOnAnExactClockIsStillAHead pins what must not move: with
// exact stamps the mean is the frame, and a position whose first frame was lost
// is a row. Position 64 is phase 0: d·64 is a whole number of AAC frames, so the
// head left is exactly one frame, the boundary of the `>=`.
func TestALostFirstFrameOnAnExactClockIsStillAHead(t *testing.T) {
	exact := func(frame int64) int64 { return frame * 1024 }
	// The frame that opens position 64, exactly on d·64.
	const lost = 64 * msSegmentTicks / 1024
	written, _ := packageMillisecondAudio(t, exact, func(frame int64) bool { return frame == lost })
	rows := written.concealedOn("a-main")
	if len(rows) != 1 || rows[0].Position != 64 {
		t.Fatalf("rows %+v, want exactly one, for position 64", rows)
	}
}
