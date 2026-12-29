package channel

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
)

// dev-1289 is the relative clause's half of dev-1285. An hls-pull source whose EXTINF
// is k grid positions long delivers k positions at a time, and each rendition is
// fetched by its own follower, so one rendition legitimately runs a whole
// delivery ahead of another: k positions, not the one a CMAF-Ingest object is.
// A relative lag of three trips on that at k = 3 the moment the leading
// rendition's delivery lands, and makes a healthy channel DEGRADED once a
// delivery for as long as it runs.

// TestARenditionAWholePulledDeliveryAheadIsNotCalledMissing feeds the ladder in
// deliveries of k positions with the audio rendition one delivery ahead of the
// video renditions, which is granular_test.go's dev-175 shape at k segments per
// delivery, through a sink told the source's segment.
func TestARenditionAWholePulledDeliveryAheadIsNotCalledMissing(t *testing.T) {
	t.Parallel()
	for _, k := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("k=%d", k), func(t *testing.T) {
			run := startLadderWith(t, func(o *SinkOptions) {
				o.SegmentGranular = true
				o.SourceSegment = time.Duration(k) * sinkSegment
			})
			run.feedPaced(inDeliveriesAudioAhead(ladderFixture(readFixture(t)), k))
			if err := run.stop(); err != nil {
				t.Fatalf("a %d-segment-delivery ladder's run ended with %v", k, err)
			}
			for _, flag := range run.states.missing {
				if flag.missing {
					t.Errorf("%s was reported missing on a channel whose renditions each delivered "+
						"every %s segment, audio a delivery ahead; the %d reports were %v",
						flag.track, time.Duration(k)*sinkSegment, len(run.states.missing), run.states.missing)
					break
				}
			}
			for _, state := range run.states.states {
				if state == monitor.ChannelDegraded {
					t.Errorf("the channel went %s; the whole sequence was %v",
						monitor.ChannelDegraded, run.states.states)
					break
				}
			}
		})
	}
}

// TestTheRelativeLagOnlyWidensForAPulledDeliveryOfSeveralSegments pins the
// arithmetic, 2k + 1 (dev-1289), on the rows every other input must not notice: an
// access-unit producer keeps missingLag, and a segment-granular one whose
// source is not known or no longer than d keeps the 3 it had.
func TestTheRelativeLagOnlyWidensForAPulledDeliveryOfSeveralSegments(t *testing.T) {
	t.Parallel()
	const d = 2 * time.Second
	for _, row := range []struct {
		granular bool
		source   time.Duration
		want     int64
	}{
		{granular: false, source: 0, want: 2},
		{granular: false, source: 3 * d, want: 2},
		{granular: true, source: 0, want: 3},
		{granular: true, source: d, want: 3},
		{granular: true, source: 2 * d, want: 5},
		{granular: true, source: 3 * d, want: 7},
		{granular: true, source: 5 * d / 2, want: 7},
	} {
		p := newPresence(&recordingStates{}, nil, nil, nil, sinkEpoch, row.granular, d, row.source)
		if p.lag != row.want {
			t.Errorf("granular=%v with a %s source on a %s grid has a relative lag of %d, want %d",
				row.granular, row.source, d, p.lag, row.want)
		}
	}
}

// inDeliveriesAudioAhead is inWholeSegments for a delivery of k positions,
// with the audio rendition's follower a delivery ahead: at the instant the video
// renditions' delivery is complete, the audio delivery after it has already been
// pushed whole. It is early in time rather than video late, because a video
// rendition a whole 6 s delivery late is a channel that never starts inside its
// grace, which is not the shape dev-1289 is about.
func inDeliveriesAudioAhead(units []fixtureUnit, k int) []fixtureUnit {
	span := time.Duration(k) * sinkSegment
	batched := map[int][]fixtureUnit{}
	last := 0
	for _, unit := range units {
		at := int(unit.arrivalOffset / span)
		batched[at] = append(batched[at], unit)
		last = max(last, at)
	}
	stamped := func(units []fixtureUnit, at int) []fixtureUnit {
		out := make([]fixtureUnit, 0, len(units))
		for _, unit := range units {
			unit.arrivalOffset = time.Duration(at) * span
			out = append(out, unit)
		}
		return out
	}
	out := stamped(ofKind(batched[0], true), 1)
	for at := 1; at <= last+1; at++ {
		out = append(out, stamped(ofKind(batched[at], true), at)...)
		out = append(out, stamped(ofKind(batched[at-1], false), at)...)
	}
	return out
}
