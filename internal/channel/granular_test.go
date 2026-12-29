package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// dev-175 is what a segment-granular input costs two rules that were both written
// about a producer delivering many times a second, and this file is the delivery
// shape those rules had never been shown.
//
// It was found on a running node, not here: `make hostile-cmaf-ingest` measured
// a CMAF-Ingest channel on test/live/cmaf-ingest.cue.tmpl reporting 263
// state.change rows over four minutes — LIVE ↔ DEGRADED about once a second —
// while its encoder never disconnected, never missed a fragment and produced
// every position of the window. Both rules fire once per fragment and each
// masks the other, which is why the two assertions below are separate tests:
// fixing the silence clause alone left the flicker at half its rate, and the
// manual rig could only see that once the first one was gone.
//
// What makes it reproducible in process is that neither rule is about time
// passing in the ordinary sense. The relative one needs no clock at all, and the
// absolute one rides the sink's injected poll — so a scripted clock and a
// fixture reshaped into whole-segment deliveries say everything the four-minute
// lane says.

// TestASegmentGranularInputIsNotCalledSilentBetweenDeliveries is the absolute
// clause's half.
//
// A CMAF-Ingest track arrives a whole segment at a time, so its last accepted
// unit is up to a segment old with nothing wrong with it — and the threshold is
// d minus the poll interval, which is below d by construction. Every poll that
// landed between two fragments therefore declared the track silent, and the next
// fragment cleared it: one LIVE→DEGRADED→LIVE cycle per fragment, for as long as
// the channel ran.
func TestASegmentGranularInputIsNotCalledSilentBetweenDeliveries(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(o *SinkOptions) { o.SegmentGranular = true })
	run.feedPaced(inWholeSegments(ladderFixture(readFixture(t))))
	if err := run.stop(); err != nil {
		t.Fatalf("a segment-granular ladder's run ended with %v", err)
	}

	for _, state := range run.states.states {
		if state == monitor.ChannelDegraded {
			t.Errorf("a channel whose encoder delivered every fragment on time was called %s. "+
				"The whole sequence was %v and nothing was filled (%v): a producer that "+
				"delivers a whole segment at a time is silent between deliveries, and the "+
				"threshold has to be sized for that",
				monitor.ChannelDegraded, run.states.states, run.states.filled)
			break
		}
	}
	for _, flag := range run.states.missing {
		if flag.missing {
			t.Errorf("%s was reported missing on a channel that delivered every fragment; "+
				"the %d reports were %v", flag.track, len(run.states.missing), run.states.missing)
			break
		}
	}
}

// TestASegmentGranularDeliveryMayPutOneTrackAWholeSegmentAhead is the relative
// clause's half, and it is the one the rig found only after the first was fixed.
//
// Two tracks of one CMAF-Ingest channel are two independent objects on two
// independent POSTs (Interface 1 §6.2), paced by the encoder and not by each
// other, so one of them legitimately runs a delivery ahead. Its batch is pushed
// entire before the other's is pushed at all, and a batch is a whole segment —
// so for the milliseconds in between, the leading edge is two segments past the
// track that has not been pushed yet. missingLag is two, and two is what
// interleaving could never reach before this transport.
//
// It is asserted on the tracker rather than through a sink because the clause
// needs no clock: the flicker happens inside one batch's pushes and is over
// before any poll.
func TestASegmentGranularDeliveryMayPutOneTrackAWholeSegmentAhead(t *testing.T) {
	t.Parallel()
	for _, shape := range []struct {
		what     string
		granular bool
		want     bool
	}{
		{what: "an access-unit producer", granular: false, want: true},
		{what: "a segment-granular producer", granular: true, want: false},
	} {
		t.Run(shape.what, func(t *testing.T) {
			clock := timing.NewScriptedClock(sinkEpoch)
			report := &recordingStates{clk: clock}
			tracks := []trackSpec{
				{id: "v1", kind: kindOf("video"), timescale: timing.VideoTimescale},
				{id: "a1", kind: kindOf("audio"), timescale: timing.AudioTimescale},
			}
			p := newPresence(report, tracks, nil, nil, clock.Now(), shape.granular, 0, 0)

			// Both tracks on position 1, which is the pair in step.
			p.saw("v1", 1, clock.Now())
			p.saw("a1", 1, clock.Now())

			// The audio object for position 3 arrives and is pushed whole while
			// the video object for position 2 is still on the wire. This is the
			// instant the lane measured, once per fragment.
			p.saw("a1", 2, clock.Now())
			p.saw("a1", 3, clock.Now())

			if got := p.starving()["v1"]; got != shape.want {
				t.Errorf("with the leading edge two positions past the video track, %s "+
					"reported it missing=%v, want %v", shape.what, got, shape.want)
			}
			if got := (p.State() == monitor.ChannelDegraded); got != shape.want {
				t.Errorf("%s published DEGRADED=%v, want %v; the states were %v",
					shape.what, got, shape.want, report.states)
			}
		})
	}
}

// TestTheSilenceThresholdOnlyWidensForASegmentGranularInput pins both halves of
// the arithmetic, because the number is what every transport that is not
// CMAF-Ingest must not notice.
func TestTheSilenceThresholdOnlyWidensForASegmentGranularInput(t *testing.T) {
	t.Parallel()
	const segment, poll = 2 * time.Second, time.Second

	if got, want := starvationThreshold(segment, poll, false, 0), time.Second; got != want {
		t.Errorf("an access-unit producer's silence threshold is %s, want %s — "+
			"d minus the poll interval, unchanged", got, want)
	}
	if got, want := starvationThreshold(segment, poll, true, 0), 5*time.Second; got != want {
		t.Errorf("a segment-granular producer's silence threshold is %s, want %s — "+
			"missingLag deliveries on top of the same compensation", got, want)
	}
}

// inWholeSegments reshapes an access-unit fixture into the delivery a
// CMAF-Ingest encoder makes: every unit whose media falls in one grid position
// arrives at one instant, the instant that object is complete, and the audio
// track's object for a position is on the wire a delivery before the video
// renditions' are.
//
// The lead is the shape and not a detail. Each track is its own object on its
// own POST, and dev-175's lane measured its audio track a whole fragment ahead of
// its video for the length of the run — which is what the relative clause sees
// as a leading edge two positions past a healthy track.
func inWholeSegments(units []fixtureUnit) []fixtureUnit {
	batched := map[int][]fixtureUnit{}
	last := 0
	for _, unit := range units {
		at := int(unit.arrivalOffset / sinkSegment)
		// The instant the object is complete, which is the end of the media it
		// carries and not the beginning.
		unit.arrivalOffset = time.Duration(at+1) * sinkSegment
		batched[at] = append(batched[at], unit)
		if at > last {
			last = at
		}
	}

	out := make([]fixtureUnit, 0, len(units))
	for at := 0; at <= last; at++ {
		// Audio first, a delivery ahead: the object for this position goes out
		// with the video objects for the one before it.
		out = append(out, ofKind(batched[at], true)...)
		if at > 0 {
			out = append(out, ofKind(batched[at-1], false)...)
		}
	}
	return append(out, ofKind(batched[last], false)...)
}

// ofKind splits one delivery's units by track kind, audio or the video
// renditions.
func ofKind(units []fixtureUnit, audio bool) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if (unit.track == "a-main") == audio {
			out = append(out, unit)
		}
	}
	return out
}
