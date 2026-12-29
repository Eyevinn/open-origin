package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A signal can reach a node before its signal loop runs, and after the loop has
// returned into the drain (dev-772). The first two tests send them to this process
// for real: before the fix, a SIGHUP or SIGTERM delivered while serve was
// starting met Go's default and ended the test binary. The loop-level tests
// after them hand the loop what startWatch held, with no signal's timing.

// signalAtServing is serve's stdout: on the "open-origin serving" line, which serve
// prints after it has bound its listeners and before it starts its channels and
// its signal loop, it sends sig to this process and then holds serve there for
// settle, so startWatch reads the signal before the start goes on. It is a sleep
// because nothing a test can read says a goroutine has received from a channel;
// the SIGTERM test checks afterwards, by its line, that the start did see it, so
// a machine too slow to deliver it in time fails rather than passes.
type signalAtServing struct {
	sig  syscall.Signal
	once sync.Once
}

const settle = 250 * time.Millisecond

func (w *signalAtServing) Write(p []byte) (int, error) {
	if bytes.HasPrefix(p, []byte("open-origin serving")) {
		w.once.Do(func() {
			_ = syscall.Kill(os.Getpid(), w.sig)
			time.Sleep(settle)
		})
	}
	return len(p), nil
}

// serveInProcess runs serve on a document with channel b and two loopback
// listeners, with stdout as given, and returns its log and its result.
func serveInProcess(t *testing.T, stdout *signalAtServing) (*lockedLog, <-chan error) {
	t.Helper()
	log := &lockedLog{}
	flags := &serveFlags{
		configPath:  writeConfig(t, fmt.Sprintf(drainChannel, "2s")),
		controlAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t)),
		publicAddr:  fmt.Sprintf("127.0.0.1:%d", freePort(t)),
	}
	served := make(chan error, 1)
	go func() { served <- serve(stdout, log, flags) }()
	return log, served
}

// waitForLine waits for line in log until the test's deadline draws near.
func waitForLine(t testing.TB, log *lockedLog, line string) bool {
	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if strings.Contains(log.String(), line) {
			return true
		}
	}
	return false
}

// TestASIGHUPBeforeTheSignalLoopIsItsFirstReapply is dev-772's SIGHUP half, on the
// process: a reload sent while the node starts leaves it up, answered with
// exactly one reapply.
func TestASIGHUPBeforeTheSignalLoopIsItsFirstReapply(t *testing.T) {
	log, served := serveInProcess(t, &signalAtServing{sig: syscall.SIGHUP})
	if !waitForLine(t, log, "configuration applied") {
		t.Errorf("no reapply within the wait cap after a SIGHUP sent before the signal loop:\n%s", log)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v\n%s", err, log)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("serve never returned after SIGTERM:\n%s", log)
	}
	if applied := strings.Count(log.String(), "configuration applied"); applied != 1 {
		t.Errorf("a SIGHUP before the signal loop led to %d reapplies, want 1:\n%s", applied, log)
	}
}

// TestASIGTERMBeforeTheSignalLoopDrainsAndExitsCleanly is dev-772's SIGTERM half, on
// the process: a stop sent while the node starts ends the start where it is (its
// channels never start), drains what exists, and returns nil, which runServe
// turns into exit 0.
func TestASIGTERMBeforeTheSignalLoopDrainsAndExitsCleanly(t *testing.T) {
	log, served := serveInProcess(t, &signalAtServing{sig: syscall.SIGTERM})
	select {
	case err := <-served:
		if err != nil {
			t.Fatalf("serve: %v, want nil (exit 0)\n%s", err, log)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("serve never returned after a SIGTERM sent before the signal loop:\n%s", log)
	}
	logged := log.String()
	for _, line := range []string{"the start was interrupted; draining what it had started",
		"readiness failing; draining", "drained"} {
		if !strings.Contains(logged, line) {
			t.Errorf("a SIGTERM before the signal loop logged no %q:\n%s", line, logged)
		}
	}
	if strings.Contains(logged, "channel trace") {
		t.Errorf("a start a SIGTERM had ended started its channels:\n%s", logged)
	}
	if strings.Contains(logged, "configuration applied") {
		t.Errorf("a SIGTERM before the signal loop reapplied:\n%s", logged)
	}
}

// TestALoopRunsTheReloadTheStartOwesItAsItsFirstReapply is the loop's half of
// the SIGHUP case: a SIGHUP startWatch held is one reapply, with no signal sent.
func TestALoopRunsTheReloadTheStartOwesItAsItsFirstReapply(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: reapplyDocument + fmt.Sprintf(drainChannel, "5s")})
	bindForDrain(t, node)
	node.supervision.reloadOwed = true

	signals := make(chan os.Signal, 1)
	looped := make(chan error, 1)
	go func() { looped <- node.supervision.loop(signals) }()
	reapplied := waitForLine(t, node.log, "configuration applied")
	signals <- syscall.SIGTERM
	select {
	case err := <-looped:
		if err != nil {
			t.Errorf("loop: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the loop never returned after SIGTERM:\n%s", node.log)
	}
	if applied := strings.Count(node.log.String(), "configuration applied"); !reapplied || applied != 1 {
		t.Errorf("a reload the start owed led to %d reapplies, want 1:\n%s", applied, node.log)
	}
}

// TestALoopDrainsAStartThatWasInterrupted is the loop's half of the SIGTERM case:
// a SIGTERM startWatch held is a drain at once, named as an interrupted start.
func TestALoopDrainsAStartThatWasInterrupted(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: reapplyDocument + fmt.Sprintf(drainChannel, "5s")})
	bindForDrain(t, node)
	node.supervision.interrupted = syscall.SIGTERM

	signals := make(chan os.Signal, 1)
	looped := make(chan error, 1)
	go func() { looped <- node.supervision.loop(signals) }()
	select {
	case err := <-looped:
		if err != nil {
			t.Errorf("loop: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Errorf("the loop never drained after it began on an interrupted start:\n%s", node.log)
		signals <- syscall.SIGTERM
		<-looped
	}
	logged := node.log.String()
	for _, line := range []string{"the start was interrupted; draining what it had started", "drained"} {
		if !strings.Contains(logged, line) {
			t.Errorf("an interrupted start logged no %q:\n%s", line, logged)
		}
	}
}

// heldSealer is a disk tier whose seal of the open packs waits for release, so a
// drain can be held at a point where it has the transaction lock no longer and
// its deadline is not spent.
type heldSealer struct {
	entered, release chan struct{}
	once             sync.Once
}

func (s *heldSealer) Put(api.TrackRef, int64, []byte) error { return nil }

func (s *heldSealer) SealBound(floor time.Duration) (time.Duration, time.Duration, int) {
	return floor, 0, 0
}

func (s *heldSealer) CommitOpenPacks(ctx context.Context) (int, error) {
	s.once.Do(func() { close(s.entered) })
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	return 0, nil
}

// TestASIGHUPDuringTheDrainIsRefusedWithALine is dev-772's drain half: once the loop
// has returned into the drain, a SIGHUP is logged as refused in dev-606's sentence,
// rather than left unread in the channel.
func TestASIGHUPDuringTheDrainIsRefusedWithALine(t *testing.T) {
	node := newReapplyNode(t, reapplyRig{document: reapplyDocument + fmt.Sprintf(drainChannel, "5s")})
	bindForDrain(t, node)
	sealer := &heldSealer{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(sealer.release) })
	t.Cleanup(release)
	node.supervision.spill = sealer

	signals := make(chan os.Signal, 1)
	looped := make(chan error, 1)
	go func() { looped <- node.supervision.loop(signals) }()
	signals <- syscall.SIGTERM
	select {
	case <-sealer.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the drain never reached the seal:\n%s", node.log)
	}

	signals <- syscall.SIGHUP
	refused := waitForLine(t, node.log, "reload refused: this node is draining")
	release()
	select {
	case err := <-looped:
		if err != nil {
			t.Errorf("drain: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("the drain never finished:\n%s", node.log)
	}
	logged := node.log.String()
	if !refused {
		t.Errorf("a SIGHUP during the drain logged no refusal:\n%s", logged)
	}
	if strings.Contains(logged, "configuration applied") {
		t.Errorf("a SIGHUP during the drain applied a generation:\n%s", logged)
	}
}

// slowReclaimer is a disk tier whose reclaim of a previous run's packs does not
// return until release.
type slowReclaimer struct{ release chan struct{} }

func (r *slowReclaimer) Put(api.TrackRef, int64, []byte) error { return nil }

func (r *slowReclaimer) ReclaimPreviousRunsKeeping(_, _ []api.ChannelID) (store.Reclamation, error) {
	<-r.release
	return store.Reclamation{}, nil
}

// TestAStartStoppedDuringTheReclaimEndsThere is where a signalled start ends
// (dev-772): after the reclaim, before anything binds, with readiness failed from
// the signal; and a reclaim that outlasts the drain deadline is waited out to
// that deadline on the node's clock and not past it (dev-1433).
func TestAStartStoppedDuringTheReclaimEndsThere(t *testing.T) {
	const deadline = 200 * time.Millisecond
	cfg := drainOnly(t, deadline)
	for _, tc := range []struct {
		name   string
		signal os.Signal
		tier   store.WriteThrough
		ends   bool
		line   string
		waits  bool
	}{
		{name: "not signalled", tier: nil, ends: false},
		{name: "SIGTERM, RAM-only", signal: syscall.SIGTERM, ends: true,
			line: "the start was interrupted before anything was serving"},
		{name: "SIGINT, reclaim past the deadline", signal: syscall.SIGINT, ends: true,
			tier: &slowReclaimer{release: make(chan struct{})},
			line: "did not finish inside the drain deadline", waits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &lockedLog{}
			logger := slog.New(slog.NewTextHandler(log, nil))
			signals := make(chan os.Signal, 1)
			readiness := &monitor.Readiness{}
			w := watchStart(signals, readiness)
			defer w.end()
			if tc.signal != nil {
				signals <- tc.signal
				<-w.stopped
			}
			clock := timing.NewScriptedClock(time.Unix(0, 0))
			answered := make(chan bool, 1)
			go func() { answered <- w.reclaim(logger, tc.tier, cfg, clock) }()
			limit := time.Now().Add(testsupport.WaitCap(t))
			if tc.waits {
				for clock.Tickers() == 0 {
					select {
					case <-answered:
						t.Fatal("the reclaim returned without arming its drain deadline on the node's clock")
					case <-time.After(time.Millisecond):
					}
					if time.Now().After(limit) {
						t.Fatal("the reclaim never armed its drain deadline on the node's clock")
					}
				}
				clock.Advance(deadline - time.Nanosecond)
				select {
				case <-answered:
					t.Fatalf("the reclaim returned %s into a %s drain deadline", deadline-time.Nanosecond, deadline)
				default:
				}
				clock.Advance(time.Nanosecond)
			}
			var ends bool
			select {
			case ends = <-answered:
			case <-time.After(time.Until(limit)):
				t.Fatalf("the reclaim had not returned once its %s drain deadline passed on the node's clock", deadline)
			}
			if slow, ok := tc.tier.(*slowReclaimer); ok {
				close(slow.release)
			}
			if ends != tc.ends {
				t.Fatalf("reclaim ended the start = %v, want %v:\n%s", ends, tc.ends, log)
			}
			if readiness.Ready() == tc.ends {
				t.Errorf("readiness ready = %v after a start that ended = %v", readiness.Ready(), tc.ends)
			}
			if !strings.Contains(log.String(), tc.line) {
				t.Errorf("no %q:\n%s", tc.line, log)
			}
		})
	}
}
