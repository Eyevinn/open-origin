package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheTrackOffsetGaugeReadsWhereTheNodePutEachTrackAgainstItsReference is
// dev-2356 on an arrival-time anchor: open_origin_track_offset_seconds reads how far
// each track's map places its timestamps from where the reference's places
// them, later positive, so the reference reads 0 and a track the node moved
// off its reference reads the move, with no arrival noise.
//
// The pulled rows are dev-2355's fixture. Each track's last unit is read against
// its own PTS, as a sample match of source against output reads it, and the
// gauge must equal the audio's reading less the video's: 0 where the audio
// stays on its video (dev-2355's fix; reverted, the audio took the lateness or
// the lost segment as a map of its own and the gauge read it), and the step
// where the audio follows a video whose timestamps stepped on their own. The
// last row is an audio track whose timestamps stepped alone, 26276 ticks back:
// its own map puts it back where it was, 0.29196 s later than its video's map
// puts the same timestamp.
func TestTheTrackOffsetGaugeReadsWhereTheNodePutEachTrackAgainstItsReference(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name            string
		frame           int64
		perSeg          int
		lost, audioLost map[int]time.Duration
		step            int64
		onVideo         bool // the audio stays on its video, so reads 0 (dev-2355's fix)
	}{
		{"nhk, one segment given up, back 11.567 s late", 3003, 180, map[int]time.Duration{20: 11567 * time.Millisecond}, nil, 0, true},
		{"npo1, two breaks 28 s apart", 3600, 100,
			map[int]time.Duration{20: 3707500 * time.Microsecond, 27: 3707500 * time.Microsecond}, map[int]time.Duration{20: 0}, 0, true},
		{"nhk, the video steps 8.008 s", 3003, 180, nil, nil, 240 * 3003, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			d := time.Duration(int64(row.perSeg)*row.frame) * time.Second / 90000
			options := twoTracks()
			options.SegmentDuration = int64(row.perSeg) * row.frame * VideoTimescale / 90000
			options.PaceToArrival = true
			options.NoTSFraming = true
			options.Classification = api.ClassificationPolicy{DriftTolerance: d / 2, Debounce: 8, JudgeFrames: 1}
			report := &recordingReporter{}
			options.Report = report

			units := pulledFeed(60, row.perSeg, row.frame, row.lost, row.audioLost)
			for i := range units {
				if units[i].TrackID == "v720" && units[i].DTS >= 21*int64(row.perSeg)*row.frame {
					units[i].PTS += row.step
					units[i].DTS += row.step
				}
			}
			placed := runStage(t, units, options)

			offset := map[api.TrackID]time.Duration{}
			for _, unit := range placed {
				timescale := int64(VideoTimescale)
				if unit.Unit.TrackID == "a-main" {
					timescale = AudioTimescale
				}
				grid, err := unit.Grid.Track(timescale)
				if err != nil {
					t.Fatalf("Track: %v", err)
				}
				offset[unit.Unit.TrackID] = ticksDuration(unit.Anchor.GridTime(unit.Grid, unit.Unit.PTS, grid.Timescale), grid.Timescale) -
					time.Duration(unit.Unit.PTS)*time.Second/90000
			}
			if got, ok := report.offsets["v720"]; !ok || got != 0 {
				t.Errorf("the reference reads %v (reported %t), want 0", got, ok)
			}
			want := offset["a-main"] - offset["v720"]
			t.Logf("the audio reads %v against its video", report.offsets["a-main"])
			if got, ok := report.offsets["a-main"]; !ok || (got-want).Abs() > time.Millisecond {
				t.Errorf("the audio reads %v (reported %t), want %v: where its output sits against its video's", got, ok, want)
			}
			if got := report.offsets["a-main"]; row.onVideo && got.Abs() > time.Millisecond {
				t.Errorf("the audio reads %v, want 0: it stays on its video (dev-2355's fix)", got)
			}
		})
	}

	t.Run("an audio track stepped alone takes a map of its own", func(t *testing.T) {
		t.Parallel()
		f := timingshapes.Feed{
			Name: "dev-1470's example, then the audio alone as far from frame 350", Family: "named",
			Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true,
			GOP: 50, Segment: 2 * time.Second, Frames: 500, Phase: 1858 * time.Millisecond,
			Legs:  []timingshapes.Leg{{ID: timingshapes.V720, Stepped: true}},
			Audio: true, StepAt: 147, Step: -26276, StepAudio: true,
		}
		r := oracleRun{feed: f, options: oracleOptions(t, f), units: f.Units(), report: &recordingReporter{}}
		var from int64
		for _, u := range r.units {
			if u.TrackID == timingshapes.V720 && u.Frame == 350 {
				from = u.PTS
			}
		}
		for i := range r.units {
			if u := &r.units[i]; u.TrackID == timingshapes.Audio && u.PTS >= from {
				u.PTS += f.Step
				u.DTS += f.Step
			}
		}
		r.options.Report = r.report
		s, err := newStage(r.options)
		if err != nil {
			t.Fatal(err)
		}
		out := make(chan GridUnit, 4*len(r.units)+16)
		for _, u := range r.units {
			if !s.forward(t.Context(), u.MediaUnit, out) {
				break
			}
		}
		s.flush(t.Context(), out)
		if got := r.report.offsets[timingshapes.V720]; got != 0 {
			t.Errorf("the reference reads %v, want 0", got)
		}
		want := -ticksDuration(f.Step, MPEG2TSTimescale)
		if got := r.report.offsets[timingshapes.Audio]; (got - want).Abs() > time.Millisecond {
			t.Errorf("the audio reads %v, want %v: its own map's move off its video's", got, want)
		}
	})
}

// TestAnInheritedTimelineReportsNoTrackOffset is dev-2356's absence: on an
// inherited timeline (hls-pull PDT, CMAF-Ingest tfdt) every track is placed at
// its own timestamp over d and no map moves a track off its reference, so the
// stage reports no track offset. On hls-program-date-time the ingest reports
// the gauge instead (hlspull.go); on cmaf-ingest-tfdt nothing else does, so the
// gauge is absent, as the runbook says. The units are placed: IngestClockSkew,
// reported on every placement, reads both tracks.
func TestAnInheritedTimelineReportsNoTrackOffset(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	options := inheritedOptions()
	options.Report = report

	feedStage(t, options, inheritedFeed(3))
	if len(report.clockSkew) != 2 {
		t.Fatalf("IngestClockSkew was reported for %d tracks, want both: the units were not placed", len(report.clockSkew))
	}
	if len(report.offsets) != 0 {
		t.Errorf("an inherited-timeline stage reported track offsets %v; the gauge is absent there", report.offsets)
	}
}
