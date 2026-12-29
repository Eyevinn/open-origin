package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// filledNow counts the tracks the generator feeds at this instant.
//
// It counts rather than holding the verdict, because fill.Tracks aliases the
// detector's own map: a verdict kept across a tick reports what the detector
// thinks now, not what it thought then. A test that compared two held verdicts
// would compare one map with itself and pass whatever the detector did.
func filledNow(run *lossRun, verdict fill) int {
	n := 0
	for _, id := range run.ids() {
		if verdict.Filled(id) {
			n++
		}
	}
	return n
}

// The two kinds the contribution transports add — a republish and a source
// switch — must reach this detector and change nothing.
//
// That is not an oversight to be tidied up later. Both are re-anchors, and a
// re-anchor is a fact about the timeline and not about whether media is
// arriving: the republished publisher is publishing, and the input the arbiter
// switched to is the one now feeding the channel. Reading either as a loss
// would put a live channel on slate at the exact instant it recovered, and
// reading either as a recovery would end a fill on the strength of a signal
// rather than on media, which is the rule this file exists to hold
// ("what ends a fill is media, sustained, and nothing else").
//
// Who does consume them: dev-157 for the republish, dev-162 for the switch, both in
// the sink's re-anchor path rather than here. This test is what keeps the
// interval between now and then from being an accident — a `default:` arm
// added to observe's switch, or a case folded in beside SourceLost, fails here
// by name.
func TestARepublishOrASwitchLeavesTheLossVerdictAlone(t *testing.T) {
	t.Parallel()
	for _, kind := range []api.SourceEventKind{api.SourceRepublished, api.SourceSwitched} {
		t.Run(string(kind), func(t *testing.T) {
			// A channel that is up and has been delivering: the state the
			// detector has the most to lose from.
			run := newLossRun(t, defaultPolicy())
			run.on(sinkSegment)
			verdict := run.evaluate()
			if got := filledNow(run, verdict); got != 0 {
				t.Fatalf("the run is already filling %d tracks before any event", got)
			}
			state := verdict.State

			run.detector.observe(api.SourceEvent{Kind: kind, At: run.clock.Now(), Detail: "a:b"})

			verdict = run.evaluate()
			if got, dead := filledNow(run, verdict), verdict.Dead; got != 0 || dead {
				t.Fatalf("%s filled %d tracks (dead=%v) on a live channel", kind, got, dead)
			}
			if verdict.State != state {
				t.Fatalf("%s moved the channel state to %s, was %s", kind, verdict.State, state)
			}

			// And the latch SourceLost sets is not cleared by one either: a
			// channel on filler stays on filler until media comes back.
			run.detector.observe(api.SourceEvent{Kind: api.SourceLost, At: run.clock.Now()})
			lost := filledNow(run, run.runFor(2*defaultPolicy().LossTimeout))
			if lost != len(run.ids()) {
				t.Fatalf("the transport latch filled %d of %d tracks", lost, len(run.ids()))
			}

			run.detector.observe(api.SourceEvent{Kind: kind, At: run.clock.Now()})
			run.clock.Advance(pollStep)
			if still := filledNow(run, run.evaluate()); still != lost {
				t.Fatalf("%s ended the fill on a signal rather than on media: %d tracks filled, was %d",
					kind, still, lost)
			}
		})
	}
}

// A kind this build has never heard of reaches observe too — a forward-compatible
// consumer is the rule the const block states — and it must be as inert as the
// two above. The edge still advances, because a message from a live source is
// proof that time is passing, and that is the whole of what an unrecognised
// event may do.
func TestAnUnrecognisedEventKindIsInertExceptForTheEdge(t *testing.T) {
	t.Parallel()
	run := newLossRun(t, defaultPolicy())
	run.on(sinkSegment)

	at := run.clock.Now().Add(time.Second)
	run.detector.observe(api.SourceEvent{Kind: api.SourceEventKind("from-a-later-milestone"), At: at})

	if run.detector.core.Edge() != at {
		t.Errorf("the detector's edge is %v, want the event's instant %v", run.detector.core.Edge(), at)
	}
	if filled := filledNow(run, run.evaluate()); filled != 0 {
		t.Errorf("an unrecognised event set the transport latch: %d tracks filled", filled)
	}
}
