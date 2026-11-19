//go:build live

package live

// Concern file: the harness's own sweep, which owes the next run an empty
// machine (#1940). Six feeders once outlived the runs that started them for two
// days and loaded every timing gate beside them.

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// sweepHelperPIDFile names the file a helper run writes its stand-in feeder's
// PID and its own to; set, it turns this test into that helper.
const sweepHelperPIDFile = "LIVE_SWEEP_HELPER_PIDFILE"

// Each arm runs this test binary again as a helper behind a shell standing in
// for cmd/go: the helper starts a stand-in feeder through startProcess and
// writes to its stdout as a -v run does, and the arm ends the run one way. What
// has to hold is the issue's: the feeder does not outlive the run, and the
// helper's stderr names the sweep that stopped it. The last two arms end the
// binary with no code of its own left to run, so only the watchdog can stop the
// feeder there (#2155).
func TestAFeederDoesNotOutliveTheRunThatStartedItHoweverTheRunEnds(t *testing.T) {
	if pidFile := os.Getenv(sweepHelperPIDFile); pidFile != "" {
		standIn := startProcess(t, "stand-in feeder", "sleep", "3600")
		pids := strconv.Itoa(standIn.cmd.Process.Pid) + " " + strconv.Itoa(os.Getpid())
		if err := os.WriteFile(pidFile+".tmp", []byte(pids), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(pidFile+".tmp", pidFile); err != nil {
			t.Fatal(err)
		}
		// The panic arm's cue: a goroutine's panic, which runs no cleanup.
		crash := make(chan os.Signal, 1)
		signal.Notify(crash, syscall.SIGUSR1)
		go func() { <-crash; panic("the panic arm's crash") }()
		for {
			_, _ = os.Stdout.WriteString("helper running\n")
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Parallel()
	// The deadline arm's timeout leaves the helper room to start and the sweep
	// its lead before the alarm; the cut arms' timeout is far past any cut, so
	// a deadline sweep in their stderr means the sweep the arm names never ran.
	short, long := 5*sweepGrace, 30*sweepGrace
	for _, arm := range []struct {
		name    string
		timeout time.Duration
		swept   string
		cut     func(t *testing.T, shell *exec.Cmd, helper int, stdout io.Closer)
	}{
		{"go test's deadline", short, "deadline", func(*testing.T, *exec.Cmd, int, io.Closer) {}},
		{"SIGINT", long, "interrupt", func(t *testing.T, _ *exec.Cmd, helper int, _ io.Closer) {
			if err := syscall.Kill(helper, syscall.SIGINT); err != nil {
				t.Fatal(err)
			}
		}},
		// cmd/go killed: its pipe closes with it, and the helper is reparented.
		{"SIGKILL of the parent", long, "parent exited", func(t *testing.T, shell *exec.Cmd, _ int, stdout io.Closer) {
			if err := shell.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			_ = stdout.Close()
		}},
		// A gate's whole process group killed, or the binary alone: the feeders
		// lead groups of their own, so neither reaches them.
		{"SIGKILL of the test binary", long, "test binary ended", func(t *testing.T, _ *exec.Cmd, helper int, _ io.Closer) {
			if err := syscall.Kill(helper, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
		}},
		{"a panic", long, "test binary ended", func(t *testing.T, _ *exec.Cmd, helper int, _ io.Closer) {
			if err := syscall.Kill(helper, syscall.SIGUSR1); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			dir := t.TempDir()
			pidFile := filepath.Join(dir, "pids")
			stdout, stdoutWriter, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			var stderr bytes.Buffer
			shell := exec.Command("sh", "-c", `"$0" "$@"; :`, binary,
				"-test.run=^"+t.Name()[:strings.IndexByte(t.Name(), '/')]+"$", "-test.v",
				"-test.timeout="+arm.timeout.String())
			shell.Env = append(os.Environ(), sweepHelperPIDFile+"="+pidFile)
			shell.Stdout, shell.Stderr = stdoutWriter, &stderr
			if err := shell.Start(); err != nil {
				t.Fatal(err)
			}
			_ = stdoutWriter.Close()
			go func() { _, _ = io.Copy(io.Discard, stdout) }()
			shellDone := make(chan struct{})
			go func() { _ = shell.Wait(); close(shellDone) }()
			t.Cleanup(func() { _ = shell.Process.Kill(); <-shellDone; _ = stdout.Close() })

			pids := waitForFile(t, pidFile)
			standIn, helper := pids[0], pids[1]
			t.Cleanup(func() {
				// Both PIDs are this arm's own: the stand-in leads its group.
				if alive(standIn) {
					_ = syscall.Kill(-standIn, syscall.SIGKILL)
				}
				if alive(helper) {
					_ = syscall.Kill(helper, syscall.SIGKILL)
				}
			})
			arm.cut(t, shell, helper, stdout)

			waitUntil(t, "the helper run to end", func() bool { return !alive(helper) })
			<-shellDone
			if alive(standIn) {
				t.Fatalf("the stand-in feeder (PID %d) outlived its run; the helper's stderr:\n%s", standIn, stderr.String())
			}
			if want := "live: " + arm.swept + " — stopped"; !strings.Contains(stderr.String(), want) {
				t.Fatalf("the helper's stderr does not say %q:\n%s", want, stderr.String())
			}
		})
	}
}

// A process that exits on its own, as the drain probe and buildThePoster's go
// build do, is never passed to stopProcess. Its PID is free once it is reaped,
// so a sweep or the watchdog still holding it would signal whatever group
// takes that number next (#2155, review 1).
func TestAProcessThatExitsOnItsOwnIsNoLongerTracked(t *testing.T) {
	t.Parallel()
	p := startProcess(t, "a process that exits on its own", "true")
	<-p.done
	startedProcesses.Lock()
	_, tracked := startedProcesses.open[p]
	startedProcesses.Unlock()
	if tracked {
		t.Fatalf("PID %d was reaped and is still tracked, so a sweep or the watchdog would signal its reused number", p.cmd.Process.Pid)
	}
}

// A reaped leader's group can outlive it, and the group is all the number names
// afterwards. The keeper joins the leader's group while the leader lives and
// holds it open past the leader's reaping, and the bystander joins it after:
// the kernel does not hand the number out while the group exists, so joining is
// the deterministic stand-in for a process that took it once the group had
// emptied. Both are this test's own children, reaped only by its cleanup, so a
// signal from the cleanup cannot reach a process that reused either's PID
// (AGENTS.md rule 6), whichever arm killed them.
func aReapedLeaderWithABystanderInItsGroup(t *testing.T) (*Process, *exec.Cmd) {
	t.Helper()
	p := startProcess(t, "a leader that is killed and leaves its group", "sleep", "60")
	joinGroup(t, "keeper", p.cmd.Process.Pid)
	// The leader ends only on this kill, so it is alive when the kill is sent.
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatalf("killing the leader %d: %v", p.cmd.Process.Pid, err)
	}
	<-p.done
	return p, joinGroup(t, "bystander", p.cmd.Process.Pid)
}

// joinGroup starts a sleep in group pgid that only the test's cleanup reaps.
func joinGroup(t *testing.T, name string, pgid int) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the %s in group %d: %v", name, pgid, err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

func TestStopProcessSignalsNothingOnceTheProcessIsReaped(t *testing.T) {
	t.Parallel()
	requireNoGroupSignal(t, "stopProcess", syscall.SIGINT, stopProcess)
}

// The guard sits in signalGroup, so the callers that do not go through
// stopProcess have it too: the outage lanes' freeze and kill, and the sweep's
// SIGKILL pass. SIGSTOP is read off the bystander's state, since a stopped
// process does not end.
func TestNoGroupSignalIsSentOnceTheLeaderIsReaped(t *testing.T) {
	t.Parallel()
	for name, sender := range map[string]struct {
		sig  syscall.Signal
		send func(*testing.T, *Process)
	}{
		"pauseProcess":      {syscall.SIGSTOP, func(t *testing.T, p *Process) { pauseProcess(t, p) }},
		"killFrozenProcess": {syscall.SIGKILL, killFrozenProcess},
		"the sweep's kill":  {syscall.SIGKILL, func(_ *testing.T, p *Process) { signalGroup(p, syscall.SIGKILL) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			requireNoGroupSignal(t, name, sender.sig, func(p *Process) { sender.send(t, p) })
		})
	}
}

// absenceWindows is how many times the positive arm's latency the negative arm
// waits: that latency is one sample of the observer's own (a ps and
// waitUntil's poll), and a sender that did signal sent its signal before the
// window opened.
const absenceWindows = 10

// requireNoGroupSignal holds both arms through one observer (developer guide
// §6). The positive arm sends sig, the one the sender would, straight to a
// reaped leader's group, past signalGroup's reap check, and times how long the
// bystander in it takes to show it. The negative arm has the named sender
// signal a second such group and finds nothing after absenceWindows of that
// latency. The window is read off the positive arm, not off sweepGrace, which
// is the sweep's wait between its SIGINT and its SIGKILL and bounds no signal's
// delivery.
func requireNoGroupSignal(t *testing.T, name string, sig syscall.Signal, send func(*Process)) {
	t.Helper()
	p, bystander := aReapedLeaderWithABystanderInItsGroup(t)
	sent := time.Now()
	if err := syscall.Kill(-p.cmd.Process.Pid, sig); err != nil {
		t.Fatalf("sending %v to group %d: %v", sig, p.cmd.Process.Pid, err)
	}
	waitUntil(t, "the bystander to show its group's "+sig.String(), func() bool {
		return bystanderSignalled(t, bystander) != ""
	})
	// A latency under one poll was seen at the first read, so it is known only
	// to within that poll.
	latency := time.Since(sent)
	window := absenceWindows * max(latency, waitUntilPoll)
	t.Logf("the positive arm's %v reached the bystander in %v; the negative arm waits %v", sig, latency, window)

	p, bystander = aReapedLeaderWithABystanderInItsGroup(t)
	send(p)
	time.Sleep(window)
	if seen := bystanderSignalled(t, bystander); seen != "" {
		t.Fatalf("%s signalled group %d after its leader was reaped: the bystander in it %s within %v",
			name, p.cmd.Process.Pid, seen, window)
	}
}

// bystanderSignalled is what the bystander shows of a signal to its group:
// "ended" once it is a zombie, "stopped" once it is stopped, and "" while it
// runs. Either mark stays: nothing resumes it, and only the cleanup reaps it.
func bystanderSignalled(t *testing.T, bystander *exec.Cmd) string {
	t.Helper()
	state, err := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(bystander.Process.Pid)).Output()
	if err != nil {
		t.Fatalf("reading the bystander's state: %v", err)
	}
	switch state := strings.TrimSpace(string(state)); {
	case strings.HasPrefix(state, "Z"):
		return "ended"
	case strings.HasPrefix(state, "T"):
		return "stopped"
	}
	return ""
}

func waitForFile(t *testing.T, path string) []int {
	t.Helper()
	var pids []int
	waitUntil(t, "the helper's PID file", func() bool {
		body, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range strings.Fields(string(body)) {
			pid, err := strconv.Atoi(field)
			if err != nil {
				t.Fatal(err)
			}
			pids = append(pids, pid)
		}
		return true
	})
	return pids
}

// alive reports whether a process exists. A zombie counts until it is reaped.
func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
