package channel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The start grace has two clocks, and this is the one the arrival stamps cannot
// provide.
//
// startPolicy's verdict is measured between arrival stamps, which is right while
// media is arriving: it makes "a declared track never described itself" a fact
// about the stream rather than about how this process happened to be scheduled.
// But it is unreachable in the case that matters most. A channel where *no* input
// arrives produces nothing to measure, so no unit ever gets as far as being asked
// whether the grace expired, and before this the channel waited forever on a
// mistyped address behind a bound counted in units that were never coming.

// silentSink is a Sink over the two-track fixture whose input is a channel nobody
// ever writes to, driven by a clock the test moves by hand.
func silentSink(t *testing.T) (*Sink, *timing.ScriptedClock, chan api.MediaUnit) {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	clock := timing.NewScriptedClock(sinkEpoch)
	options := sinkOptions(segments, events, sinkEpoch)
	options.Clock = clock

	return NewSink(options), clock, make(chan api.MediaUnit)
}

// TestAChannelWhereNothingArrivesReachesItsStartVerdict is the residual Phase 3
// carried and Phase 4 was assigned: the strict policy has to reject the channel by
// name even though there is no media to measure the grace against.
func TestAChannelWhereNothingArrivesReachesItsStartVerdict(t *testing.T) {
	t.Parallel()
	sink, clock, in := silentSink(t)

	drained := make(chan error, 1)
	go func() { drained <- sink.Drain(t.Context(), in, nil) }()

	// Past the grace, in the deadline poll's own steps. The poll runs twice a
	// segment, so this crosses it several times over — a verdict reached on the
	// first tick past the grace and one reached on the tenth are the same verdict,
	// and asserting on which tick it was would be asserting on the cadence.
	waitForVerdict(t, clock, drained, 30*time.Second)

	err := <-drained
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v, want it to carry hub.ErrPermanentDefect so the supervisor "+
			"fails the channel by name instead of retrying an address that is not there", err)
	}

	// Every declared track is named, with its input and its address, because those
	// are the configuration paths the operator edits.
	for _, want := range []string{"v720", "a-main", "no input at"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not mention %q", err, want)
		}
	}
}

// TestASilentChannelIsNotFailedBeforeItsGrace: the deadline is a grace, not a
// timeout. A mux whose PSI cadence is slow, or a feed that starts a few seconds
// after the process does, must not be rejected for being slower than one poll.
func TestASilentChannelIsNotFailedBeforeItsGrace(t *testing.T) {
	t.Parallel()
	sink, clock, in := silentSink(t)

	drained := make(chan error, 1)
	go func() { drained <- sink.Drain(t.Context(), in, nil) }()

	// The fixture's d is two seconds, so the derived grace is ten. Four is
	// comfortably inside it and still several deadline polls.
	//
	// The verdict is judged once each poll is over rather than after a fixed
	// wait, which is what stops the assertion passing for the harness's reason:
	// a sink that had not yet reached the poll would not have failed the channel
	// either (#20).
	for range 4 {
		clock.Advance(time.Second)
		if !awaitPoll(clock, drained, tickBarrier) {
			t.Fatalf("the sink did not finish the poll at %s inside %s of real time",
				clock.Now(), tickBarrier)
		}
		if len(drained) > 0 {
			t.Fatalf("Drain returned %v inside the start grace", <-drained)
		}
	}

	// Closing the input ends the run the ordinary way, which is what a channel
	// being stopped looks like — not a defect.
	close(in)
	if err := <-drained; err != nil {
		t.Errorf("Drain returned %v for a channel that was stopped before its grace expired", err)
	}
}

// TestTheDegradedPolicyStillRejectsAChannelWithNoInputAtAll: the degraded policy
// is about serving a thinner ladder, not an empty one. A Configuration is a track
// set, and a channel that described none of its tracks has none — so the strict
// rejection applies whatever the policy says, and the wall-clock deadline must
// reach the same conclusion the arrival-measured path does.
func TestTheDegradedPolicyStillRejectsAChannelWithNoInputAtAll(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	clock := timing.NewScriptedClock(sinkEpoch)
	options := sinkOptions(segments, events, sinkEpoch)
	options.Clock = clock
	options.StartPolicy = startPolicyDegraded
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	drained := make(chan error, 1)
	go func() { drained <- sink.Drain(t.Context(), in, nil) }()

	waitForVerdict(t, clock, drained, 30*time.Second)

	if err := <-drained; !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v under the degraded policy, want hub.ErrPermanentDefect: "+
			"a channel that described no track at all is not a thinner ladder", err)
	}
}

// waitForVerdict advances the clock a second at a time until Drain has finished or
// the budget runs out, so the test neither sleeps for a real grace nor races the
// deadline poll's own goroutine.
//
// It never receives from drained — the caller is the one that judges the result,
// and a helper that took it would leave every caller asserting on a zero error.
// The buffered channel's length is the readable form of "has it finished".
//
// The barrier between an advance and the verdict it expects from it is
// awaitPoll's, not a sleep, for the reason #20 spells out: a duration chosen
// against an untraced build is a guess, and the fact wanted here — the poll is
// over — is observable.
func waitForVerdict(t *testing.T, clock *timing.ScriptedClock, drained <-chan error, budget time.Duration) {
	t.Helper()

	for elapsed := time.Duration(0); elapsed < budget; elapsed += time.Second {
		clock.Advance(time.Second)
		if !awaitPoll(clock, drained, tickBarrier) {
			t.Fatalf("the sink did not finish the poll at %s inside %s of real time",
				clock.Now(), tickBarrier)
		}
		if len(drained) > 0 {
			return
		}
	}
	t.Fatalf("no start verdict inside %s of scripted time", budget)
}
