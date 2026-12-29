package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the A/V drift gauge over reordered video (dev-2116): it reads an
// audio offset, and not the video's reorder delay, as drift.

// TestTheAVDriftGaugeReadsAnAudioOffsetAndNotTheVideosReorderDelay is dev-2116:
// reordered video arrives in decode order, so its PTS runs ahead of its arrival
// by the frame's reorder delay (PTS - DTS) and its ingest clock skew carries it,
// while audio's does not. A gauge that differences the two skews read a synced
// 25 fps feed with four frames of reorder as 0.160 s of A/V drift, past
// OpenOriginAVDriftHigh's 0.1 s (deploy/alerts.yaml), and hid an audio offset of
// the same sign under it. The synced rows must read no drift whatever the depth;
// the offset rows must read the audio's offset, so A17 still fires on one.
//
// A synced feed is one a muxer interleaves by DTS: every unit arrives at its
// decode time on one clock, so audio (PTS == DTS) arrives at its PTS and video
// at its DTS. An audio offset moves the audio's PTS off its arrival, as
// TestAVDriftReportsTheReferenceTracksRelativeTimestampOffset does.
func TestTheAVDriftGaugeReadsAnAudioOffsetAndNotTheVideosReorderDelay(t *testing.T) {
	t.Parallel()
	const offset = 120 * time.Millisecond // past A17's 0.1 s, so the row is the alert's own
	rows := []struct {
		name    string
		reorder int64 // frames of PTS - DTS on every video unit; -1 is the B-pyramid fixture
		audio   time.Duration
	}{
		{"synced, no reorder", 0, 0},
		{"synced, reorder 2", 2, 0},
		{"synced, reorder 4", 4, 0},
		{"synced, b-pyramid", -1, 0},
		{"audio PTS +120 ms, reorder 4", 4, offset},
		{"audio PTS -120 ms, reorder 4", 4, -offset},
	}
	// Each skew is read to the tick its arrival rounds to on its own track, so
	// one tick of each is the tolerance, derived from the tracks.
	tolerance := time.Second/time.Duration(AudioTimescale) + time.Second/time.Duration(VideoTimescale)
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			const frames, gop = 50, 25
			var units []api.MediaUnit
			if row.reorder < 0 {
				units = reorderedVideoUnits(frames, gop)
			} else {
				for frame := range frames {
					unit := videoUnit(frame, frame%gop == 0)
					unit.PTS += row.reorder * videoStep
					units = append(units, unit)
				}
			}
			shift := int64(row.audio) * MPEG2TSTimescale / int64(time.Second)
			for frame := 0; int64(frame)*audioStep < int64(frames)*videoStep; frame++ {
				audio := audioUnit(frame)
				audio.PTS += shift
				audio.DTS = audio.PTS
				units = append(units, audio)
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

			report := &driftSeries{recordingReporter: &recordingReporter{}}
			options := twoTracks()
			options.Report = report
			runStage(t, units, options)

			if len(report.readings) == 0 {
				t.Fatalf("no A/V drift reading on a feed with both reference tracks placed")
			}
			want := row.audio.Abs()
			for i, got := range report.readings {
				if (got - want).Abs() > tolerance {
					t.Fatalf("A/V drift reading %d of %d = %s, want %s within %s: the gauge must read "+
						"the audio's offset from its video and not the video's reorder delay (PTS - DTS)",
						i+1, len(report.readings), got, want, tolerance)
				}
			}
		})
	}
}
