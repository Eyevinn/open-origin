package timing

import (
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
)

// Concern: audio leading its video at start (dev-1465, dev-1109's start case): it
// loses nothing and sits on its video's map.

// TestAudioLeadingItsVideoAtStartLosesNothingAndSitsOnIt is dev-1109 at start
// (dev-1465): AAC from the video's encoder, arriving 1.5, 2 or 2.5 s before the
// video of the same instant, at d = 2 s. Before any track is re-anchored,
// anomalous judges an audio track with nothing placed on that map up
// to one segment plus DriftTolerance ahead, as it judges it behind: the snap
// that leaves the reference up to a segment behind its arrival leaves the
// audio that far ahead of its own. Judged on DriftTolerance alone, the run was
// held, given a map of its own (dev-233), lost about its lead of audio and sat
// that far off its picture for the whole run.
func TestAudioLeadingItsVideoAtStartLosesNothingAndSitsOnIt(t *testing.T) {
	t.Parallel()
	shapes := 0
	for _, f := range timingshapes.Named() {
		if !strings.HasPrefix(f.Name, "dev-1465 ") {
			continue
		}
		shapes++
		t.Run(f.Name, func(t *testing.T) {
			r := runOracle(t, f)
			for _, gap := range lipSyncHolds(t, r) {
				t.Error(gap)
			}
			sent, placed := 0, 0
			for _, u := range r.units {
				if u.TrackID == timingshapes.Audio {
					sent++
				}
			}
			for _, gu := range r.placed {
				if gu.Unit.TrackID == timingshapes.Audio {
					placed++
				}
			}
			if placed != sent {
				t.Errorf("placed %d of %d audio units", placed, sent)
			}
		})
	}
	if shapes != 9 {
		t.Fatalf("%d dev-1465 named shapes, want 9", shapes)
	}
}
