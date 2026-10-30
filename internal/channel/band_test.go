package channel

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Concern: the band a non-reference leg must keep to (#1262), seen through the
// channel's sink and packager. Its basename is shared with
// internal/timing/band_test.go, which proves the stage's refusal and recovery
// rules; this file proves only that a refused leg stays off the air, not the
// channel.

// TestALegOutsideTheBandStaysOffTheAirNotTheChannel is #1262's band through the
// sink and the packager, on the ladder fixture (40 ms frames, d = 2 s, v1080 the
// reference as the first video track declared): a leg is outside the band when
// its keyframes are more than half a frame early or a frame or more late, and is
// refused there, counted on A26, while the channel stays on air (decisions O3,
// and 1 and 2 of 2026-10-28 on PR #1449 as revised on the issue the same day).
//
// The early edge is the cut rule's half frame because the packager moves a
// position's presentation by at most that much (decision 28's lip-sync bound):
// a keyframe placed in the position after it from further than that presents
// before d·N, and openSegment refused the position with a TIME-4 error that is
// not permanent, so the supervisor restarted the channel until its restart
// storm failed it. The stage alone cannot see that, so these rows run the sink.
//
// A rendition off the grid from its first segment is not judged by the band: the
// sink's PKG-6 check stops the channel on it (decision 1).
func TestALegOutsideTheBandStaysOffTheAirNotTheChannel(t *testing.T) {
	const fixtureClock = 90 // ticks per millisecond
	for _, tc := range []struct {
		name      string
		track     api.TrackID
		ms        int64 // how far track's units are restamped
		midRun    bool  // from the second pass of the capture, else from its start
		permanent bool  // the channel stops on PKG-6
		refused   []api.TrackID
	}{
		{"v540 15 ms early mid-run, inside", "v540", -15, true, false, nil},
		{"v540 30 ms early mid-run, outside", "v540", -30, true, false, []api.TrackID{"v540"}},
		// Its packager drop, 49, is 48 from the GEN-8 hole the fixture's
		// mid-GOP step leaves one frame after a keyframe (the same at base)
		// and 1 from the departure, so the position bound below cannot see
		// the late count: the lane and the timing band_test assert
		// ⌊offset / frame⌋.
		{"v540 45 ms late mid-run, outside", "v540", 45, true, false, []api.TrackID{"v540"}},
		{"v1080, the reference, 30 ms late mid-run: its siblings 30 ms early", "v1080", 30, true, false,
			[]api.TrackID{"v540", "v720"}},
		{"v540 30 ms early from its start: PKG-6", "v540", -30, false, true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units := repeated(ladderFixture(readFixture(t)), 4)
			var cut time.Duration
			var frame int64
			for i, last := 0, int64(-1); i < len(units); i++ {
				cut = max(cut, units[i].arrivalOffset)
				if units[i].track == tc.track {
					if last >= 0 && frame == 0 {
						frame = units[i].pts - last
					}
					last = units[i].pts
				}
			}
			cut /= 4
			for i := range units {
				if units[i].track == tc.track && (!tc.midRun || units[i].arrivalOffset > cut) {
					units[i].pts += tc.ms * fixtureClock
					units[i].dts += tc.ms * fixtureClock
				}
			}
			options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
			options.Tracks = ladderTracks()
			report := &bandReport{Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a")}
			options.Report = report

			err := drainFixture(t, options, units)
			if tc.permanent {
				if !errors.Is(err, hub.ErrPermanentDefect) {
					t.Fatalf("Drain returned %v, want PKG-6's hub.ErrPermanentDefect", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Drain returned %v, want the channel on air: a leg outside the band is refused, "+
					"never a position the packager cannot open", err)
			}
			// A refused rendition is media the channel is not producing on a
			// declared track, so the channel reads DEGRADED (the user guide's
			// alignment row); one inside the band never does.
			if got := slices.Contains(report.states, monitor.ChannelDegraded); got != (len(tc.refused) > 0) {
				t.Errorf("the channel went through %v, want DEGRADED: %t", report.states, len(tc.refused) > 0)
			}
			positionFrames := int(options.SegmentDuration.Milliseconds() * fixtureClock / frame)
			for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
				want := 0
				for _, id := range tc.refused {
					if id == track {
						want = 1
					}
				}
				if got := report.refused[track]; (got > 0) != (want > 0) {
					t.Errorf("%s: %d units refused on A26, want refused: %t", track, got, want > 0)
				}
				// A refused leg's departure is shown by a keyframe that does not
				// open its position, and what it placed before that keyframe the
				// packager drops once: at most one position of it. A leg not
				// refused loses nothing to the packager.
				if got, bound := report.dropped[track], want*positionFrames; got > bound {
					t.Errorf("%s: the packager dropped %d units, want at most %d", track, got, bound)
				}
			}
		})
	}
}

// bandReport counts each track's units refused outside the band (A26) and
// dropped by the packager, keeps every channel state reported, and delegates
// every method to a real reporter.
type bandReport struct {
	monitor.Reporter

	refused, dropped map[api.TrackID]int
	states           []api.ChannelState
}

func (r *bandReport) State(state api.ChannelState) {
	r.states = append(r.states, state)
	r.Reporter.State(state)
}

func (r *bandReport) UnitsUnanchorable(track api.TrackID, seg int64) {
	if r.refused == nil {
		r.refused = map[api.TrackID]int{}
	}
	r.refused[track]++
	r.Reporter.UnitsUnanchorable(track, seg)
}

func (r *bandReport) DroppedOn(edge monitor.Edge, track api.TrackID, n int) {
	if edge == monitor.EdgePackager {
		if r.dropped == nil {
			r.dropped = map[api.TrackID]int{}
		}
		r.dropped[track] += n
	}
	r.Reporter.DroppedOn(edge, track, n)
}
