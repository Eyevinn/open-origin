package channel

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASlatePositionHandsOverToAReorderedFeedWithoutOverlap is dev-297, on the shape
// the sender matrix measured on SRT with tsduck's libx264 feed: an encoder
// restart that the transport reports as a closed connection, on a stream with
// B-frames.
//
// SourceLost fills at once, so the clock's position between the cut and the
// return is slate, and the returning feed opens the next one. The anchor pins the
// returning IDR's presentation time to d·N and the IDR decodes two frames before
// it (has_b_frames=2). While the packager wrote that decode time as the tfdt, the
// live position began at d·N minus the reorder delay, and the slate position
// before it, laid PTS == DTS, decodes up to d·N exactly: the two overlapped by
// 19,200 ticks at 25 fps, the reading dev-271's assertion made on every one of
// thirteen runs. Since dev-304 every live position's tfdt is d·N (TIME-3), so the
// seam meets with no shift on either side. UDP never showed it, because a
// connectionless restart reports nothing, fills nothing and hands the old run's
// tail straight to the new one.
//
// The assertion is dev-271's (internal/live's requireOnePositionOfMedia), made
// between every pair of adjacent stored positions of every video track. The cut
// lands inside a position and the feed comes back 6.4 s later with its
// timestamps back at zero, so the positions between are slate and the return
// re-anchors, as tsduck's restart from the start of its file does.
func TestASlatePositionHandsOverToAReorderedFeedWithoutOverlap(t *testing.T) {
	t.Parallel()
	const (
		cut  = 4130 * time.Millisecond
		back = 10540 * time.Millisecond
	)

	units := ladderFixture(leadingVideo(readFixtureFile(t, "testdata/units-bframes.fixture")))
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}

	run := startFilledLadder(t)
	run.feed(before)
	run.starve(cut - cut%pollStep)
	run.say(api.SourceLost)
	run.starve(back - cut + cut%pollStep - pollStep)
	run.feed(restartedAfter(units, back))
	run.starve(fillHysteresis + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		filled := run.states.filled[track]
		stored := run.segments.SegmentNumbers(ladderRef(track))
		handover := false
		for _, seg := range filled {
			handover = handover || (slices.Contains(stored, seg+1) && !slices.Contains(filled, seg+1))
		}
		if !handover {
			t.Fatalf("track %s: no filled position is followed by a live one (filled %v, stored %v), "+
				"so this measures nothing", track, filled, stored)
		}

		type span struct{ first, end, frame uint64 }
		spans := map[int64]span{}
		for _, seg := range stored {
			samples := storedSamples(t, run, track, seg)
			first, last := samples[0], samples[len(samples)-1]
			spans[seg] = span{first.DecodeTime, last.DecodeTime + uint64(last.Dur), uint64(first.Dur)}
			// And the slate still presents where the grid says it does: what
			// moves is its decode timeline, never its presentation.
			start := seg * ladderGrid().SegmentDuration
			presents := int64(first.DecodeTime) + int64(first.CompositionTimeOffset)
			if slices.Contains(filled, seg) && presents != start {
				t.Errorf("track %s: filled position %d presents from %d, want its grid start %d",
					track, seg, presents, start)
			}
		}
		for _, seg := range stored {
			this, next := spans[seg], spans[seg+1]
			if next.frame != 0 && this.end > next.first+this.frame/2 {
				t.Errorf("track %s: position %d (filled %t) decodes to %d, past position %d's first "+
					"sample at %d: %d ticks of media are decoded twice (dev-297)", track, seg,
					slices.Contains(filled, seg), this.end, seg+1, next.first, this.end-next.first)
			}
		}
	}
}

// leadingVideo drops the audio a capture carries ahead of its first video unit.
//
// The anchor pins the first IDR to a grid boundary, so that audio maps below the
// Interval it would open and the stage drops it (internal/timing's place). A unit
// the stage drops never reaches the sink, and the harness's barrier waits for the
// sink to have placed every unit it was fed. The parameter sets a dropped unit
// carried move to the next unit of its track, as the stage's own drop does.
func leadingVideo(units []fixtureUnit) []fixtureUnit {
	for i, unit := range units {
		if unit.track == "v720" {
			carried := map[api.TrackID]*api.ParamSets{}
			for _, u := range units[:i] {
				if u.paramSets != nil {
					carried[u.track] = u.paramSets
				}
			}
			var out []fixtureUnit
			for _, u := range units[i:] {
				if u.track != "v720" && u.pts < unit.pts {
					if u.paramSets != nil {
						carried[u.track] = u.paramSets
					}
					continue
				}
				if sets, waiting := carried[u.track]; waiting && u.paramSets == nil {
					u.paramSets = sets
					delete(carried, u.track)
				}
				out = append(out, u)
			}
			return out
		}
	}
	return units
}

// storedSamples reads one stored video position's samples in decode order.
func storedSamples(t *testing.T, run *starvedRun, track api.TrackID, seg int64) []mp4.FullSample {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(readSegment(t, run, track, seg)))
	if err != nil || len(parsed.Segments) != 1 {
		t.Fatalf("track %s position %d does not parse as one segment: %v", track, seg, err)
	}
	var samples []mp4.FullSample
	for _, fragment := range parsed.Segments[0].Fragments {
		got, err := fragment.GetFullSamples(nil)
		if err != nil {
			t.Fatalf("track %s position %d: reading its samples: %v", track, seg, err)
		}
		samples = append(samples, got...)
	}
	if len(samples) == 0 {
		t.Fatalf("track %s position %d holds no samples", track, seg)
	}
	return samples
}
