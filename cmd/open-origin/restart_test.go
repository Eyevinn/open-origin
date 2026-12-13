package main

// Concern file: the console's Restart, the restarter in takeover.go (#2397):
// a press starts serve --takeover with the node's own arguments once, in a
// session of its own, and each press it cannot carry through is refused with
// the reason or the line the node logged.

import (
	"errors"
	"log/slog"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// successor is a fake start: it records each start's arguments, and the
// successor it starts runs until exit is sent its status.
type successor struct {
	args [][]string
	exit chan error
	err  error
}

func (s *successor) start(args []string) (func() error, int, error) {
	if s.err != nil {
		return nil, 0, s.err
	}
	s.args = append(s.args, args)
	return func() error { return <-s.exit }, 4242, nil
}

// pressable is a restarter on cfg that starts fakes, its hand-off socket not
// yet opened.
func pressable(t *testing.T, cfg *config.Config) (*restarter, *successor, *lockedLog) {
	t.Helper()
	logs := &lockedLog{}
	r := newRestarter(cfg, slog.New(slog.NewTextHandler(logs, nil)), timing.SystemClock{}, nil, nil)
	r.pid = 4141
	fake := &successor{exit: make(chan error, 1)}
	r.start = fake.start
	return r, fake, logs
}

// outcomeOf waits for the last press's outcome to be state.
func outcomeOf(t *testing.T, r *restarter, state string) *monitor.RestartOutcome {
	t.Helper()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		if last := r.Last(); last != nil && last.State == state {
			return last
		}
		if time.Now().After(deadline) {
			t.Fatalf("the last press's outcome is %+v, want %q", r.Last(), state)
		}
	}
}

// The console's Restart (#2397, criteria 1 and 2): a press starts serve
// --takeover with the node's own arguments and is taking-over; a second press
// while that successor runs is refused, starting nothing; and a successor that
// exits before it took the node over leaves the node running and the press
// refused with its exit status (user's O1).
func TestARestartStartsServeTakeoverWithTheNodesArgumentsOnce(t *testing.T) {
	r, fake, logs := pressable(t, handoffConfig(t, "news"))
	r.opened("")
	if r.Last() != nil {
		t.Fatalf("node.restart before any press = %+v, want absent", r.Last())
	}
	if err := r.Restart(); err != nil {
		t.Fatalf("a press = %v, want the successor started", err)
	}
	want := append(slices.Clone(os.Args[1:]), "--takeover")
	if len(fake.args) != 1 || !slices.Equal(fake.args[0], want) {
		t.Fatalf("started %q, want once %q", fake.args, want)
	}
	if last := r.Last(); last == nil || last.State != monitor.RestartTakingOver || last.Reason != "" {
		t.Errorf("after a press node.restart = %+v, want taking-over", last)
	}

	err := r.Restart()
	if !errors.Is(err, monitor.ErrRestartRefused) || !strings.Contains(err.Error(), "under way") {
		t.Errorf("a second press while the successor runs = %v, want refused as under way", err)
	}
	if len(fake.args) != 1 {
		t.Errorf("the second press started a successor: %q", fake.args)
	}
	if last := r.Last(); last.State != monitor.RestartTakingOver {
		t.Errorf("a refused second press replaced the takeover's outcome: %+v", last)
	}

	fake.exit <- errors.New("exit status 1")
	last := outcomeOf(t, r, monitor.RestartRefused)
	if !strings.Contains(last.Reason, "exited before it took this node over: exit status 1") {
		t.Errorf("a successor that exited is refused with %q, want its exit status", last.Reason)
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("the successor's exit was not logged as an ERROR:\n%s", logs)
	}
	if err := r.Restart(); err != nil {
		t.Errorf("a press once the successor exited = %v, want it started again", err)
	}
}

// A node that cannot be taken over refuses a press with its reason and starts
// nothing (#2397, criteria 2, 3 and 5): no segdir, no hand-off socket, PID 1,
// and a successor that could not be started. Each is the last press's outcome,
// refused, with the reason the node logged.
func TestANodeThatCannotBeTakenOverRefusesAPressWithItsReason(t *testing.T) {
	noSegdir := handoffConfig(t, "news")
	noSegdir.Node.SegDir = ""
	tooLong := handoffConfig(t, "news")
	tooLong.Node.SegDir += "/" + strings.Repeat("s", 100)
	// The hand-off socket as serve opens it, or fails to.
	open := func(cfg *config.Config) func(*restarter, *successor) {
		return func(r *restarter, _ *successor) {
			serveHandoff(cfg, slog.New(slog.DiscardHandler), nil, timeline.New(), config.NewStore(cfg),
				timing.SystemClock{}, nil, nil, nil, nil, r)()
		}
	}
	for _, c := range []struct {
		name    string
		cfg     *config.Config
		tune    func(*restarter, *successor)
		refused bool
		reason  string
	}{
		{"no segdir", noSegdir, open(noSegdir), true, "no node.segdir"},
		{"no hand-off socket", tooLong, open(tooLong), true, "without its hand-off socket"},
		{"PID 1", handoffConfig(t, "news"), func(r *restarter, _ *successor) { r.opened(""); r.pid = 1 }, true, "PID 1"},
		{"start failed", handoffConfig(t, "news"), func(r *restarter, s *successor) {
			r.opened("")
			s.err = errors.New("fork/exec: no such file")
		}, false, "no such file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, fake, logs := pressable(t, c.cfg)
			c.tune(r, fake)
			err := r.Restart()
			if err == nil || errors.Is(err, monitor.ErrRestartRefused) != c.refused || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("a press = %v, want an error naming %q, refused %v", err, c.reason, c.refused)
			}
			if len(fake.args) != 0 {
				t.Errorf("a refused press started %q", fake.args)
			}
			if last := r.Last(); last == nil || last.State != monitor.RestartRefused || !strings.Contains(last.Reason, c.reason) {
				t.Errorf("node.restart = %+v, want refused naming %q", last, c.reason)
			}
			if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), c.reason) {
				t.Errorf("the refusal logged no ERROR naming %q:\n%s", c.reason, logs)
			}
		})
	}
}

// A press whose taker reached the hand-off socket and went away before the
// seal leaves the node running, and the press refused with the line the node
// logged as it ended the takeover (user's O1, #2397).
func TestAPressWhoseTakerGoesAwayIsRefusedWithTheLineTheNodeLogged(t *testing.T) {
	cfg := handoffConfig(t, "news")
	listeners, served := bindAnswering(t, cfg, "running")
	t.Cleanup(func() { stopServing(t, listeners, served) })
	r, fake, _ := pressable(t, cfg)
	t.Cleanup(serveHandoff(cfg, slog.New(slog.DiscardHandler), listeners, timeline.New(), config.NewStore(cfg),
		timing.SystemClock{}, nil, nil, newHeldTier(), make(chan answeredTakeover), r))
	if err := r.Restart(); err != nil {
		t.Fatalf("a press on a node whose hand-off socket is open = %v", err)
	}
	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	takerSockets()
	// takeOver returns once the offer has arrived, and the running node calls
	// hand, which begins, only after writing it: wait for began.
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !r.takingOver(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("a taker on the hand-off socket is not a takeover under way, so a configuration change is not refused (#2684)")
		}
	}
	taking.Close()
	last := outcomeOf(t, r, monitor.RestartRefused)
	if !strings.Contains(last.Reason, "went away before it sealed; this node runs on") {
		t.Errorf("node.restart's reason = %q, want the line the node logged", last.Reason)
	}
	if r.takingOver() {
		t.Error("a takeover taken back is still under way, so this node refuses configuration changes it runs on with (#2684)")
	}
	fake.exit <- errors.New("exit status 1") // the successor exits after; its outcome stays
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		r.mu.Lock()
		child := r.child
		r.mu.Unlock()
		if !child {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the successor's exit was never waited on")
		}
	}
	if got := r.Last(); got.Reason != last.Reason {
		t.Errorf("the successor's exit replaced the line the node logged: %q", got.Reason)
	}
}

// A press whose taker's gate never agrees within its bound is refused with the
// line the node logged as it refused the takeover, as every other "runs on"
// ending of the hand-off is (user's O1, #2397, review-2468 r1).
func TestAPressWhoseGateNeverAgreesIsRefusedWithTheLineTheNodeLogged(t *testing.T) {
	cfg := handoffConfig(t, "news")
	sameCutIn(cfg, 100*time.Millisecond)
	listeners, served := bindAnswering(t, cfg, "running")
	t.Cleanup(func() { stopServing(t, listeners, served) })
	r, fake, _ := pressable(t, cfg)
	tier := newHeldTier()
	t.Cleanup(serveHandoff(cfg, slog.New(slog.DiscardHandler), listeners, timeline.New(), config.NewStore(cfg),
		timing.SystemClock{}, nil, nil, tier, make(chan answeredTakeover), r))
	if err := r.Restart(); err != nil {
		t.Fatalf("a press on a node whose hand-off socket is open = %v", err)
	}
	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	<-tier.observed
	tier.packaged(newsTrack, 1, []byte("pack")) // the taker cuts nothing
	last := outcomeOf(t, r, monitor.RestartRefused)
	if !strings.Contains(last.Reason, "the takeover is refused before the seal; this node runs on") {
		t.Errorf("node.restart's reason = %q, want the line the node logged", last.Reason)
	}
	fake.exit <- errors.New("exit status 1")
}

// A press whose taker sealed and then never answered within the drain timeout
// (a taker alive but wedged) is refused with the line the node logged as it
// ended the takeover, as every other "runs on" ending is (user's O1, #2397,
// #2331).
func TestAPressWhoseTakerNeverAnswersTheSealIsRefusedWithTheLineTheNodeLogged(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Listeners.DrainTimeout = config.Duration(50 * time.Millisecond)
	// The configured input is not the one carrying, so the gate has no track
	// to compare and agrees once the taker's version is in (#2313).
	health := monitor.NewHealth(timing.SystemClock{})
	health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
	listeners, served := bindAnswering(t, cfg, "running")
	t.Cleanup(func() { stopServing(t, listeners, served) })
	r, fake, _ := pressable(t, cfg)
	t.Cleanup(serveHandoff(cfg, slog.New(slog.DiscardHandler), listeners, timeline.New(), config.NewStore(cfg),
		timing.SystemClock{}, health, nil, newHeldTier(), make(chan answeredTakeover), r))
	if err := r.Restart(); err != nil {
		t.Fatalf("a press on a node whose hand-off socket is open = %v", err)
	}
	stoppedTaker(t, cfg) // reads nothing, and never answers
	last := outcomeOf(t, r, monitor.RestartRefused)
	if !strings.Contains(last.Reason, "did not answer within the drain timeout after the seal; this node ends the "+
		"takeover, takes its writer terms back and runs on") {
		t.Errorf("node.restart's reason = %q, want the line the node logged", last.Reason)
	}
	fake.exit <- errors.New("exit status 1")
}

// A successor's arguments are the node's with --takeover added once: a
// successor's own press does not add a second (review-2468 r1).
func TestASuccessorsArgumentsHoldTakeoverOnce(t *testing.T) {
	for _, args := range [][]string{{"serve", "-config", "a.cue"}, {"serve", "-config", "a.cue", "--takeover"}} {
		got := takeoverArgs(args)
		if n := strings.Count(strings.Join(got, " "), "--takeover"); n != 1 || !slices.Equal(got[:3], args[:3]) {
			t.Errorf("takeoverArgs(%q) = %q, want the arguments with --takeover once", args, got)
		}
	}
}

// The start a press makes runs this binary in a session of its own, so the
// successor outlives whatever ends this node's process group (#2397).
func TestARestartStartsThisBinaryInASessionOfItsOwn(t *testing.T) {
	r := newRestarter(handoffConfig(t, "news"), slog.New(slog.DiscardHandler), timing.SystemClock{}, nil, nil)
	// This test binary, asked to run no test, in place of serve --takeover.
	wait, pid, err := r.start([]string{"-test.run=^$", "-test.timeout=10s"})
	if err != nil {
		t.Fatalf("starting this binary: %v", err)
	}
	group, groupErr := syscall.Getpgid(pid)
	if err := wait(); err != nil {
		t.Fatalf("the started binary exited %v", err)
	}
	if groupErr != nil || group != pid {
		t.Errorf("the successor is in process group %d (%v), want its own session's %d", group, groupErr, pid)
	}
}

// A press while a taker no press started is on the hand-off socket (an
// operator's own serve --takeover) is refused as under way and starts nothing:
// a successor would meet a segdir already held, and node.restart would read
// taking-over for a takeover the press did not start (SM15.F6).
func TestAPressBesideATakerNoPressStartedIsRefused(t *testing.T) {
	r, fake, _ := pressable(t, handoffConfig(t, "news"))
	r.opened("")
	r.began()

	err := r.Restart()
	if !errors.Is(err, monitor.ErrRestartRefused) || !strings.Contains(err.Error(), "under way") {
		t.Errorf("a press beside a taker on the socket = %v, want refused as under way", err)
	}
	if len(fake.args) != 0 {
		t.Errorf("the press started a successor beside the taker: %q", fake.args)
	}
	if last := r.Last(); last != nil {
		t.Errorf("node.restart = %+v after a refused press beside a takeover it did not start, want absent", last)
	}
}

// A press's successor that exits while it is on the hand-off socket leaves the
// outcome to the hand-off's end: taking-over until then, and the line the
// hand-off logs as it ends after, not the successor's exit status (SM15.M3).
func TestASuccessorThatExitsMidHandOffLeavesTheOutcomeToTheHandOff(t *testing.T) {
	r, fake, _ := pressable(t, handoffConfig(t, "news"))
	r.opened("")
	if err := r.Restart(); err != nil {
		t.Fatalf("a press = %v, want the successor started", err)
	}
	r.began()
	fake.exit <- errors.New("exit status 1")
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		r.mu.Lock()
		child := r.child
		r.mu.Unlock()
		if !child {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the successor's exit was never waited on")
		}
	}
	if last := r.Last(); last == nil || last.State != monitor.RestartTakingOver {
		t.Fatalf("node.restart = %+v once the successor exited mid hand-off, want taking-over", last)
	}
	const line = "the taker went away before it sealed; this node runs on"
	r.ranOn(line)
	if last := r.Last(); last.State != monitor.RestartRefused || last.Reason != line {
		t.Errorf("node.restart = %+v after the hand-off ended, want refused with %q", last, line)
	}
}
