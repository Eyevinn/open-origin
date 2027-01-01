package hub

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-785 (dev-748): a channel that fails or stops and stays configured used to hold
// its store window, its packs and its quota share until an operator re-admitted
// it, because only a reapply's stop or reject marked a channel for dev-568's
// release. The hub now tells Options.Release when such a channel's pipeline
// ends, and only then: never for a channel a reapply stopped, never while
// another pipeline under the id is still running, and never in the drain.
//
// internal/store's release_test.go (same basename) is a different release: a
// namespace a newer Configuration took over from is released once the window has
// passed it (dev-498, dev-525).

// releases records Options.Release and Options.Forget calls.
type releases struct {
	mu        sync.Mutex
	released  []api.ChannelID
	forgotten []api.ChannelID
	first     chan struct{}
	once      sync.Once
}

func newReleases() *releases { return &releases{first: make(chan struct{})} }

func (r *releases) release(id api.ChannelID) {
	r.mu.Lock()
	r.released = append(r.released, id)
	r.mu.Unlock()
	r.once.Do(func() { close(r.first) })
}

func (r *releases) forget(id api.ChannelID) {
	r.mu.Lock()
	r.forgotten = append(r.forgotten, id)
	r.mu.Unlock()
}

func (r *releases) counts() (released, forgotten []api.ChannelID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]api.ChannelID(nil), r.released...), append([]api.ChannelID(nil), r.forgotten...)
}

func TestAChannelThatEndsWhileConfiguredIsReleased(t *testing.T) {
	ended := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		// The source closed and every stage followed it down.
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error { return nil }
	}
	for _, tc := range []struct {
		name   string
		stages Stages
		want   Lifecycle
	}{
		{"failed", defectiveStages, LifecycleFailed},
		{"source closed", ended, LifecycleStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := newReleases()
			channels := New(Options{
				Stages:  tc.stages,
				Config:  mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
				Clock:   scriptedClock(),
				Logger:  discardLogger(),
				Forget:  calls.forget,
				Release: calls.release,
			})
			channels.Start(t.Context())
			select {
			case <-calls.first:
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatalf("ch-a ended %s and was never released", tc.want)
			}
			stopHub(t, channels)

			if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != tc.want {
				t.Errorf("the hub holds %+v, want ch-a %s", states, tc.want)
			}
			released, forgotten := calls.counts()
			if len(released) != 1 || released[0] != "ch-a" {
				t.Errorf("Release calls %v, want one for ch-a", released)
			}
			if len(forgotten) != 0 {
				t.Errorf("Forget calls %v for a channel that is still configured: its health and preview are gone",
					forgotten)
			}
		})
	}
}

// TestADrainedChannelIsNotReleased: the drain's channels end because the node
// is going away, and the process exits long before a window passes. A release
// there would only hand the drain's seal to the removed-channel sweeper, which
// seals a marked channel's open packs on its next tick: ahead of the drain's
// own count, and inside a channels-phase overrun that is meant to leave them
// footerless (dev-785).
func TestADrainedChannelIsNotReleased(t *testing.T) {
	calls := newReleases()
	channels := New(Options{
		Stages:  NullStages,
		Config:  mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:   scriptedClock(),
		Logger:  discardLogger(),
		Forget:  calls.forget,
		Release: calls.release,
	})
	channels.Start(t.Context())
	// Stop returns once ch-a's pipeline has ended, so its end has run.
	stopHub(t, channels)

	if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != LifecycleStopped {
		t.Errorf("the hub holds %+v, want ch-a stopped", states)
	}
	if released, forgotten := calls.counts(); len(released) != 0 || len(forgotten) != 0 {
		t.Errorf("the drain released %v and forgot %v, want neither", released, forgotten)
	}
}

// TestAReapplysStopIsNotARelease: a reapply's stop or reject is Forget's, and a
// restart's replacement opens its own write session, so neither is a release.
func TestAReapplysStopIsNotARelease(t *testing.T) {
	for _, tc := range []struct {
		name   string
		next   string
		action ReconcileAction
	}{
		{"restart", `channels: "ch-a": heartbeatInterval: "30m"`, ReconcileRestart},
		{"removal", `channels: {}`, ReconcileStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := newReleases()
			channels := New(Options{
				Stages:  NullStages,
				Config:  mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
				Clock:   scriptedClock(),
				Logger:  discardLogger(),
				Forget:  calls.forget,
				Release: calls.release,
			})
			channels.Start(t.Context())
			plan := channels.Reconcile(t.Context(), mustLoad(t, tc.next))
			if len(plan) != 1 || plan[0].Action != tc.action || plan[0].Unfinished {
				t.Fatalf("the plan is %+v, want one finished %s of ch-a", plan, tc.action)
			}
			// The old channel's end ran before its stop returned.
			if released, _ := calls.counts(); len(released) != 0 {
				t.Errorf("Release calls %v after a reapply's %s of ch-a, want none", released, tc.action)
			}
			stopHub(t, channels)
		})
	}
}

// TestALeftoverEndingAfterItsReplacementStartedIsNotARelease (dev-785): a restart
// whose stop the deadline cut leaves the old pipeline running beside its
// replacement. If its end marked the id, the mark would land after the
// replacement had opened its write session, and SweepRemoved would seal the
// replacement's open pack under it (dev-586).
func TestALeftoverEndingAfterItsReplacementStartedIsNotARelease(t *testing.T) {
	stall := make(chan struct{})
	channels, calls, settled := leftoverHub(t, stall, func(o StageOptions) (Source, Sink) { return NullStages(o) })

	cut, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
	plan := channels.Reconcile(cut, mustLoad(t, `channels: "ch-a": heartbeatInterval: "30m"`))
	release()
	if len(plan) != 1 || plan[0].Action != ReconcileRestart || !plan[0].Unfinished {
		t.Fatalf("the plan is %+v, want one unfinished restart of ch-a", plan)
	}
	startBesideTheLeftover(t, channels)
	awaitWired(t, channels)
	close(stall)
	select {
	case <-settled.seen:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-a's leftover never finished")
	}

	if released, _ := calls.counts(); len(released) != 0 {
		t.Errorf("Release calls %v when ch-a's leftover ended beside its running replacement, want none: "+
			"the store would seal the replacement's open pack", released)
	}
	if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != LifecycleRunning {
		t.Errorf("the hub holds %+v, want the replacement ch-a running", states)
	}
	stopHub(t, channels)
}

// TestAChannelThatFailsBesideALeftoverIsReleasedWhenTheLeftoverEnds: the
// replacement fails while the old pipeline is still stuck in its write. Nothing
// is released while that one runs, and the id is released when it ends.
func TestAChannelThatFailsBesideALeftoverIsReleasedWhenTheLeftoverEnds(t *testing.T) {
	stall := make(chan struct{})
	channels, calls, settled := leftoverHub(t, stall, defectiveStages)

	cut, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
	plan := channels.Reconcile(cut, mustLoad(t, `channels: "ch-a": heartbeatInterval: "30m"`))
	release()
	if len(plan) != 1 || plan[0].Action != ReconcileRestart || !plan[0].Unfinished {
		t.Fatalf("the plan is %+v, want one unfinished restart of ch-a", plan)
	}
	startBesideTheLeftover(t, channels)

	// The leftover has ended and is still on the books: the replacement's end
	// has run by the time its done closes.
	channels.betweenLeftoverEndAndForget = func() {
		channels.mu.RLock()
		replacement := channels.channels["ch-a"]
		channels.mu.RUnlock()
		select {
		case <-replacement.ended():
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("ch-a's replacement never ended")
		}
		if released, _ := calls.counts(); len(released) != 0 {
			t.Errorf("Release calls %v while ch-a's old pipeline was still running, want none", released)
		}
	}
	close(stall)
	select {
	case <-settled.seen:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-a's leftover never finished")
	}

	if released, _ := calls.counts(); len(released) != 1 || released[0] != "ch-a" {
		t.Errorf("Release calls %v once the leftover beside the failed ch-a ended, want one for ch-a", released)
	}
	if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != LifecycleFailed {
		t.Errorf("the hub holds %+v, want ch-a failed", states)
	}
	stopHub(t, channels)
}

// TestALeftoverEndingInsideTheDrainReleasesNothing (dev-900): the replacement
// fails beside a cut leftover, and the drain begins after the leftover's
// pipeline ended but before awaitLeftover settles its books. The release
// awaitLeftover owes the failed replacement falls inside the drain then, and a
// drain releases nothing: the check sits in releaseLocked, which both paths
// pass through, and not in channelEnded alone.
func TestALeftoverEndingInsideTheDrainReleasesNothing(t *testing.T) {
	stall := make(chan struct{})
	channels, calls, settled := leftoverHub(t, stall, defectiveStages)

	cut, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
	plan := channels.Reconcile(cut, mustLoad(t, `channels: "ch-a": heartbeatInterval: "30m"`))
	release()
	if len(plan) != 1 || plan[0].Action != ReconcileRestart || !plan[0].Unfinished {
		t.Fatalf("the plan is %+v, want one unfinished restart of ch-a", plan)
	}
	startBesideTheLeftover(t, channels)

	channels.betweenLeftoverEndAndForget = func() {
		channels.mu.RLock()
		replacement := channels.channels["ch-a"]
		channels.mu.RUnlock()
		select {
		case <-replacement.ended():
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("ch-a's replacement never ended")
		}
		// The drain, while the leftover is still on the books: its pipeline
		// has ended, so Stop does not wait on it.
		stop, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
		defer cancel()
		if err := channels.Stop(stop); err != nil {
			t.Errorf("Stop: %v", err)
		}
	}
	close(stall)
	select {
	case <-settled.seen:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-a's leftover never finished")
	}

	if released, forgotten := calls.counts(); len(released) != 0 || len(forgotten) != 0 {
		t.Errorf("the leftover that ended inside the drain released %v and forgot %v, want neither",
			released, forgotten)
	}
}

// startBesideTheLeftover passes the drain deadline a cut restart's replacement
// waits for its leftover at most (dev-971), and returns once the replacement has
// started beside the leftover still running: the shape these tests probe.
func startBesideTheLeftover(t *testing.T, channels *Hub) {
	t.Helper()
	channels.clk.(*timing.ScriptedClock).Advance(channels.cfg.Listeners.DrainTimeout.Duration())
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		channels.mu.RLock()
		started := channels.channels["ch-a"].ended() != nil
		channels.mu.RUnlock()
		if started {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("ch-a's replacement did not start at the drain deadline's bound")
		}
		time.Sleep(time.Millisecond)
	}
}

// awaitWired returns once ch-a has left admitted, the state a started channel is
// in until its stages are wired. Reconcile does not wait for that when a
// replacement starts beside its leftover.
func awaitWired(t *testing.T, channels *Hub) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		states := channels.Snapshot()
		if len(states) != 1 {
			t.Fatalf("the hub holds %+v, want ch-a alone", states)
		}
		if states[0].Lifecycle != LifecycleAdmitted {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("ch-a's replacement started and was never wired")
		}
		time.Sleep(time.Millisecond)
	}
}

// leftoverHub is a hub running ch-a whose first pipeline cannot hear a stop
// until stall closes, and whose later ones are built by next. settled is seen
// once a leftover has finished stopping.
func leftoverHub(t *testing.T, stall chan struct{}, next Stages) (*Hub, *releases, *lineSignal) {
	t.Helper()
	first := true
	var mu sync.Mutex
	stages := func(o StageOptions) (Source, Sink) {
		mu.Lock()
		deaf := first
		first = false
		mu.Unlock()
		if !deaf {
			return next(o)
		}
		source, _ := NullStages(o)
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			<-stall
			return nil
		}
	}
	calls := newReleases()
	settled := &lineSignal{want: []byte("channel finished stopping"), seen: make(chan struct{})}
	channels := New(Options{
		Stages:  stages,
		Config:  mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:   scriptedClock(),
		Logger:  slog.New(slog.NewTextHandler(settled, nil)),
		Forget:  calls.forget,
		Release: calls.release,
	})
	channels.Start(t.Context())
	t.Cleanup(func() {
		select {
		case <-stall:
		default:
			close(stall)
		}
	})
	return channels, calls, settled
}
