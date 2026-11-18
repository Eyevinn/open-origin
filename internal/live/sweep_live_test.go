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

	"github.com/Eyevinn/fluxpackr/internal/testsupport"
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
// afterwards. The keeper below holds the leader's group open, and the bystander
// joins it: the kernel does not hand the number out while the group exists, so
// joining is the deterministic stand-in for a process that took it once the
// group had emptied.
func aReapedLeaderWithABystanderInItsGroup(t *testing.T) (*Process, *exec.Cmd, chan error) {
	t.Helper()
	p := startProcess(t, "a leader that exits and leaves its group", "sh", "-c",
		"sleep 60 </dev/null >/dev/null 2>&1 & echo $!")
	<-p.done
	keeper, err := strconv.Atoi(strings.TrimSpace(processText(p)))
	if err != nil {
		t.Fatalf("the leader did not print its keeper's PID: %q: %v", processText(p), err)
	}
	t.Cleanup(func() { _ = syscall.Kill(keeper, syscall.SIGKILL) })
	bystander := exec.Command("sleep", "60")
	bystander.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: p.cmd.Process.Pid}
	if err := bystander.Start(); err != nil {
		t.Fatalf("joining the reaped leader's group %d: %v", p.cmd.Process.Pid, err)
	}
	bystanderDone := make(chan error, 1)
	go func() { bystanderDone <- bystander.Wait() }()
	t.Cleanup(func() { _ = bystander.Process.Kill(); <-bystanderDone })
	return p, bystander, bystanderDone
}

func TestStopProcessSignalsNothingOnceTheProcessIsReaped(t *testing.T) {
	t.Parallel()
	p, _, bystanderDone := aReapedLeaderWithABystanderInItsGroup(t)

	stopProcess(p)

	select {
	case err := <-bystanderDone:
		bystanderDone <- err
		t.Fatalf("stopProcess signalled group %d after its leader was reaped, and the bystander in it ended: %v", p.cmd.Process.Pid, err)
	case <-time.After(500 * time.Millisecond):
	}
}

// The guard sits in signalGroup, so the callers that do not go through
// stopProcess have it too: the outage lanes' freeze and kill, and the sweep's
// SIGKILL pass. SIGSTOP is read off the bystander's state, since a stopped
// process does not end.
func TestNoGroupSignalIsSentOnceTheLeaderIsReaped(t *testing.T) {
	t.Parallel()
	for name, send := range map[string]func(*testing.T, *Process){
		"pauseProcess":      func(t *testing.T, p *Process) { pauseProcess(t, p) },
		"killFrozenProcess": killFrozenProcess,
		"the sweep's kill":  func(_ *testing.T, p *Process) { signalGroup(p, syscall.SIGKILL) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, bystander, bystanderDone := aReapedLeaderWithABystanderInItsGroup(t)

			send(t, p)

			select {
			case err := <-bystanderDone:
				bystanderDone <- err
				t.Fatalf("%s signalled group %d after its leader was reaped, and the bystander in it ended: %v", name, p.cmd.Process.Pid, err)
			case <-time.After(500 * time.Millisecond):
			}
			state, err := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(bystander.Process.Pid)).Output()
			if err != nil {
				t.Fatalf("reading the bystander's state: %v", err)
			}
			if strings.HasPrefix(strings.TrimSpace(string(state)), "T") {
				t.Fatalf("%s signalled group %d after its leader was reaped, and the bystander in it stopped", name, p.cmd.Process.Pid)
			}
		})
	}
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

func waitUntil(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// alive reports whether a process exists. A zombie counts until it is reaped.
func alive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
