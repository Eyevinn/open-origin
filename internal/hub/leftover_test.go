package hub

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A stop the reapply's deadline cut stays on the hub's books as a leftover
// (dev-771, dev-751), and a leftover never forgets a channel reinstalled under its
// id. cmd/open-origin's leftover_test.go (same basename) proves the
// transaction-level half: the edit is answered through a real http.Server, its
// plan naming the stop that did not finish.

// TestAStopTheReapplysDeadlineCutStaysOnTheBooks is dev-771, the hub-level half of
// dev-751: the stop stays on the books.
//
// A channel's write blocked on a stalled volume cannot hear a stop until the
// write returns. The stand-in here is ch-a's first sink, which ignores both stop
// requests until the test releases it. A reapply that restarts or removes ch-a
// then gives up on that stop at its deadline. Before dev-771 the hub dropped the
// old pipeline from its books there: Forget ran beside it, and the drain's Stop
// returned nil at once while it still ran. Now it is a leftover: the plan says
// the stop did not finish, Stop waits for it under the drain's context and
// names it if it does not end, and a removed channel is forgotten only once its
// pipeline has ended.
func TestAStopTheReapplysDeadlineCutStaysOnTheBooks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		next   string
		action ReconcileAction
	}{
		{"restart", `channels: "ch-a": heartbeatInterval: "30m"`, ReconcileRestart},
		{"removal", `channels: {}`, ReconcileStop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stall := make(chan struct{})
			var builds, stuck atomic.Int32
			stages := func(o StageOptions) (Source, Sink) {
				source, _ := NullStages(o)
				deaf := builds.Add(1) == 1
				sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
					if deaf {
						// A write in the kernel: neither the cancellation nor the
						// graceful request reaches it until the volume answers.
						stuck.Add(1)
						defer stuck.Add(-1)
						<-stall
						return nil
					}
					for {
						select {
						case <-ctx.Done():
							return nil
						case <-o.Graceful:
							return nil
						case <-events:
						case <-in:
						}
					}
				}
				return source, sink
			}

			var forgetMu sync.Mutex
			var forgotten []api.ChannelID
			var stuckAtForget []int32
			forgot := make(chan struct{}, 1)
			channels := New(Options{
				Stages: stages,
				Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
				Clock:  scriptedClock(),
				Logger: discardLogger(),
				Forget: func(id api.ChannelID) {
					forgetMu.Lock()
					forgotten = append(forgotten, id)
					stuckAtForget = append(stuckAtForget, stuck.Load())
					forgetMu.Unlock()
					forgot <- struct{}{}
				},
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			channels.Start(ctx)
			defer func() {
				select {
				case <-stall:
				default:
					close(stall)
				}
			}()

			reconcile, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
			plan := channels.Reconcile(reconcile, mustLoad(t, tc.next))
			release()

			if len(plan) != 1 || plan[0].Action != tc.action || !plan[0].Unfinished {
				t.Fatalf("the plan is %+v, want one %s of ch-a marked unfinished", plan, tc.action)
			}
			if !strings.HasSuffix(plan[0].Detail(), UnfinishedStop) {
				t.Errorf("the step reads %q, want it to say it %s", plan[0].Detail(), UnfinishedStop)
			}
			if got := stuck.Load(); got != 1 {
				t.Fatalf("%d old ch-a pipelines still running after the reapply, want the 1 it could not stop", got)
			}
			forgetMu.Lock()
			early := len(forgotten)
			forgetMu.Unlock()
			if early != 0 {
				t.Errorf("Forget ran %d times while ch-a's old pipeline was still running", early)
			}

			// The drain, with less time than the stall: it names the leftover.
			short, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
			err := channels.Stop(short)
			release()
			if err == nil || !strings.Contains(err.Error(), "channel ch-a "+UnfinishedStop) {
				t.Fatalf("Stop with ch-a's old pipeline still running = %v, want an error naming ch-a's unfinished stop", err)
			}

			// The drain again, and the volume answers while it waits: Stop
			// returns only once the leftover has ended.
			stopped := make(chan error, 1)
			go func() { stopped <- channels.Stop(t.Context()) }()
			select {
			case err := <-stopped:
				t.Fatalf("Stop returned %v while ch-a's old pipeline was still running", err)
			case <-time.After(100 * time.Millisecond):
			}
			close(stall)
			select {
			case err := <-stopped:
				if err != nil {
					t.Errorf("Stop after the leftover ended = %v, want nil", err)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("Stop did not return after ch-a's old pipeline ended")
			}
			if got := stuck.Load(); got != 0 {
				t.Errorf("Stop returned with %d old ch-a pipelines running", got)
			}

			if tc.action != ReconcileStop {
				return
			}
			select {
			case <-forgot:
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the removed ch-a was never forgotten after its old pipeline ended")
			}
			forgetMu.Lock()
			defer forgetMu.Unlock()
			if len(forgotten) != 1 || forgotten[0] != "ch-a" || stuckAtForget[0] != 0 {
				t.Errorf("Forget calls %v with %v old pipelines running at each, want one for ch-a after it ended",
					forgotten, stuckAtForget)
			}
		})
	}
}

// TestALeftoverDoesNotForgetTheChannelReinstalledUnderItsID (dev-771): a removed
// channel's leftover forgets the id when its pipeline ends, and that runs
// outside the control plane's lock: a reapply that adds the channel back can
// install and start it at any moment. If the look ("is the id back?") and the
// Forget are apart, a reapply landing between them has its new channel's health,
// preview cell and store namespaces erased. The hook puts that reapply at the
// last moment the code leaves open before the Forget.
func TestALeftoverDoesNotForgetTheChannelReinstalledUnderItsID(t *testing.T) {
	stall := make(chan struct{})
	var builds atomic.Int32
	stages := func(o StageOptions) (Source, Sink) {
		source, _ := NullStages(o)
		deaf := builds.Add(1) == 1
		sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			if deaf {
				<-stall
				return nil
			}
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-o.Graceful:
					return nil
				case <-events:
				case <-in:
				}
			}
		}
		return source, sink
	}

	var forgotten atomic.Int32
	settled := &lineSignal{want: []byte("channel finished stopping"), seen: make(chan struct{})}
	channels := New(Options{
		Stages: stages,
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: slog.New(slog.NewTextHandler(settled, nil)),
		Forget: func(api.ChannelID) { forgotten.Add(1) },
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	cut, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
	plan := channels.Reconcile(cut, mustLoad(t, `channels: {}`))
	release()
	if len(plan) != 1 || plan[0].Action != ReconcileStop || !plan[0].Unfinished {
		t.Fatalf("the plan is %+v, want one unfinished stop of ch-a", plan)
	}

	// Set before the stall is released, and so before the leftover goroutine
	// can read it: the sink's return, done's close and that read are ordered.
	channels.betweenLeftoverEndAndForget = func() {
		readd := channels.Reconcile(t.Context(), mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`))
		if len(readd) != 1 || readd[0].Action != ReconcileStart {
			t.Errorf("the re-add's plan is %+v, want one start of ch-a", readd)
		}
	}
	close(stall)
	select {
	case <-settled.seen:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-a's leftover never finished")
	}

	if got := forgotten.Load(); got != 0 {
		t.Errorf("Forget ran %d times for ch-a after a reapply had re-installed it; "+
			"the new channel's health, preview and store state are gone", got)
	}
	if states := channels.Snapshot(); len(states) != 1 || states[0].Lifecycle != LifecycleRunning {
		t.Errorf("the hub holds %+v, want the re-installed ch-a running", states)
	}
	stopHub(t, channels)
}

// lineSignal is a log writer that closes seen at the first record carrying want.
// A text handler writes each record in one call.
type lineSignal struct {
	want []byte
	once sync.Once
	seen chan struct{}
}

func (s *lineSignal) Write(p []byte) (int, error) {
	if bytes.Contains(p, s.want) {
		s.once.Do(func() { close(s.seen) })
	}
	return len(p), nil
}

// TestARestartsReplacementWaitsForTheLeftoverOrOneDrainDeadline (dev-971): a
// restart whose stop the reapply's deadline cut used to install and start its
// replacement at once, beside the old pipeline still running. Every standalone
// writer holds term 0, so the old one's IntervalClosed row was appended after
// the replacement had read the timeline, and the replacement's Period started
// before positions the old one had listed (dev-611, dev-724). The replacement now
// starts when the leftover ends, or one drain deadline later if it has not, and
// then as it always did.
func TestARestartsReplacementWaitsForTheLeftoverOrOneDrainDeadline(t *testing.T) {
	for _, arm := range []string{"the leftover ends", "the bound passes"} {
		t.Run(arm, func(t *testing.T) {
			stall := make(chan struct{})
			var builds atomic.Int32
			stages := func(o StageOptions) (Source, Sink) {
				source, _ := NullStages(o)
				deaf := builds.Add(1) == 1
				sink := func(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
					if deaf {
						<-stall
						return nil
					}
					for {
						select {
						case <-ctx.Done():
							return nil
						case <-o.Graceful:
							return nil
						case <-events:
						case <-in:
						}
					}
				}
				return source, sink
			}
			clock := scriptedClock()
			channels := New(Options{
				Stages: stages,
				Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
				Clock:  clock,
				Logger: discardLogger(),
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			channels.Start(ctx)
			defer func() {
				select {
				case <-stall:
				default:
					close(stall)
				}
				_ = channels.Stop(t.Context())
			}()

			next := mustLoad(t, `channels: "ch-a": heartbeatInterval: "30m"`)
			bound := next.Listeners.DrainTimeout.Duration()
			reconcile, release := context.WithTimeout(t.Context(), 100*time.Millisecond)
			plan := channels.Reconcile(reconcile, next)
			release()
			if len(plan) != 1 || plan[0].Action != ReconcileRestart || !plan[0].Unfinished {
				t.Fatalf("the plan is %+v, want one restart of ch-a marked unfinished", plan)
			}
			if got := builds.Load(); got != 1 {
				t.Fatalf("the replacement was built (%d builds) while ch-a's old pipeline still ran", got)
			}

			if arm == "the leftover ends" {
				close(stall)
			} else {
				clock.Advance(bound - time.Second)
				// An absence, and no hub seam observes the wait's return, so a
				// wrongly early start gets 50 ms to show; correct code cannot fail
				// here, since the scripted ticker delivers nothing short of bound.
				time.Sleep(50 * time.Millisecond)
				if got := builds.Load(); got != 1 {
					t.Fatalf("the replacement started %s before the drain deadline's bound", time.Second)
				}
				clock.Advance(time.Second)
			}
			deadline := time.Now().Add(testsupport.WaitCap(t))
			for builds.Load() != 2 {
				if time.Now().After(deadline) {
					t.Fatalf("after %s the replacement never started (%d builds)", arm, builds.Load())
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}
