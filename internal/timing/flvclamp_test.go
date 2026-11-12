package timing

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Concern: a unit on its track's last placed decode time on the FLV door
// (#1786). GStreamer's flvmux clamps a late buffer's DTS up to the last one it
// wrote on any stream, so after a re-publish consecutive AAC frames, and once a
// video P-frame, go out on one millisecond stamp. On that door the stage places
// them, as before #1715, and counts them apart from pts_implausible; on every
// other door #1715's refusal stands. This file proves placement at the stage
// only: the packager still cannot write two samples at one decode time, and
// drops an audio repeat and ends a video repeat's position early
// (internal/packager fragment.go), as it did before #1715.

// flvRepeats is the number of units the clamp sequences below put on their
// track's previous decode time: run-05's audio one, run-15's thirteen, and
// run-32's video P-frame.
const flvRepeats = 1 + 13 + 1

// flvClampedPublish is a 20 s publish on the eRTMP door's millisecond clock,
// v720 at 25 fps on 20 + 40n ms (GOP 50) and AAC at 48 kHz on ⌊64n/3⌋ ms,
// with three sequences flvmux wrote after a re-publish, verbatim from the
// #1786 investigation's decoded FLV tags (ptsimpl-gstreamer-report.md), each
// shifted to a point where the lattices line up as they did there:
//
//   - head run-05, audio: 170 192 | 220 260 260 277 298 340 | 341, frames
//     10 to 15 of the run on the video tags just written;
//   - head run-15, audio: 256 | 333 333 413 413 413 413 493 493 493 493 493
//     533 534 613 613 693 693 693 693 693 704 726, up to five frames on one
//     stamp;
//   - base run-32, video: 2487 2527 2567 2645 2688 2688, the last a P-frame
//     on the audio tag's stamp written just before it.
//
// Every frame is distinct and none is lost: the next unclamped frame lands back
// on its lattice. Each unit arrives at its stamp or its true time, whichever is
// later, as flvmux writes it once the stamp is due. scale multiplies every
// timestamp, so the same shape can be sent on a 90 kHz door.
func flvClampedPublish(scale int64) []api.MediaUnit {
	const (
		videoFrames = 500
		audioFrames = 937
		run05       = 480 // 10 240 ms: a multiple of 64 ms and of 40 ms after the video's 20
		run15       = 600 // 12 800 ms
		run32       = 410 // v720's 16 420 ms, mid-GOP
	)
	audio := map[int]int64{}
	for k, rel := range []int64{220, 260, 260, 277, 298, 340} {
		audio[run05+10+k] = 10240 + rel
	}
	for k, rel := range []int64{333, 333, 413, 413, 413, 413, 493, 493, 493, 493, 493,
		533, 534, 613, 613, 693, 693, 693, 693, 693, 704, 726} {
		audio[run15+13+k] = 12800 + rel
	}
	video := map[int]int64{}
	for k, rel := range []int64{0, 40, 80, 158, 201, 201} {
		video[run32+k] = 16420 + rel
	}

	var units []api.MediaUnit
	add := func(track api.TrackID, n int, at int64, stamps map[int]int64, ra bool) {
		stamp, clamped := stamps[n]
		if !clamped {
			stamp = at
		}
		arrival := stageEpoch.Add(time.Duration(max(at, stamp)) * time.Millisecond)
		units = append(units, api.MediaUnit{TrackID: track, PTS: stamp * scale, DTS: stamp * scale,
			RandomAccess: ra, ArrivalTS: arrival})
	}
	for n := range videoFrames {
		add("v720", n, 20+40*int64(n), video, n%50 == 0)
	}
	for n := range audioFrames {
		add("a-main", n, int64(n)*64/3, audio, true)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// TestAnFLVClampedRepeatIsPlacedAndCountedApart is the user's decision on
// #1786 (2026-11-10, "Place on FLV door"): on the eRTMP door a unit on its
// track's last placed decode time is placed, not refused, counted on a reason
// of its own and not pts_implausible, and breaks no invariant, B1 repeat
// included. Refused, run-32's P-frame left every picture after it to the next
// IDR decoding from a reference the packager never wrote. The same shape on a
// 90 kHz door keeps #1715's refusal. It asserts the stage's output, not the
// packager's (see the file's header).
func TestAnFLVClampedRepeatIsPlacedAndCountedApart(t *testing.T) {
	t.Parallel()
	for _, door := range []struct {
		name      string
		timescale int64
		placed    bool
	}{
		{"ertmp", FLVTimescale, true},
		{"ts", MPEG2TSTimescale, false},
	} {
		for _, paced := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/paced=%t", door.name, paced), func(t *testing.T) {
				units := flvClampedPublish(door.timescale / FLVTimescale)
				report := &recordingReporter{}
				options := twoTracks()
				options.Classification = ladderPolicy()
				options.SourceTimescale = door.timescale
				options.PaceToArrival = paced
				options.Report = report

				placed := runStage(t, units, options)

				repeats, refused := flvRepeats, 0
				if !door.placed {
					repeats, refused = 0, flvRepeats
				}
				// The channel's first anchor leaves the audio ahead of the
				// first IDR behind, on StageEdge (#658).
				left := report.dropped[StageEdge]
				if got := len(placed); got != len(units)-left-refused {
					t.Errorf("%d of the publish's %d units placed, %d left before the first anchor, want %d",
						got, len(units), left, len(units)-left-refused)
				}
				if got := len(report.implausible); got != refused {
					t.Errorf("%d units counted on pts_implausible, want %d", got, refused)
				}
				if got := report.repeated["a-main"] + report.repeated["v720"]; got != repeats {
					t.Errorf("%d units counted as repeated decode times (a-main %d, v720 %d), want %d",
						got, report.repeated["a-main"], report.repeated["v720"], repeats)
				}
				if door.placed {
					if got := report.repeated["v720"]; got != 1 {
						t.Errorf("v720's clamped P-frame counted %d times, want placed and counted once", got)
					}
				}
				if broken := invariantsOf(options, units); len(broken) != 0 {
					t.Errorf("invariants broken: %v", broken)
				}
			})
		}
	}
}

func (r *recordingReporter) DTSRepeated(track api.TrackID) {
	if r.repeated == nil {
		r.repeated = map[api.TrackID]int{}
	}
	r.repeated[track]++
}
