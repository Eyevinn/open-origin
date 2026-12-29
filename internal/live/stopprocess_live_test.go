//go:build live

package live

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is one assertion about the harness rather than about the product,
// and it is here because the harness defect it pins cost a lane fourteen
// minutes and was worked around rather than fixed (#183).
//
// `stopProcess` used to signal, and then kill, *the child*. A child that has
// exec'd a child of its own is then two problems: the grandchild goes on
// running, and it goes on holding the stdout pipe it inherited — which is what
// os/exec's copying goroutine is waiting on, so `cmd.Wait()` never returns and
// `stopProcess`'s final `<-p.done` waits for something that cannot happen. The
// CMAF-Ingest pair lane met it on a `go run` poster and built its poster
// instead (tfdtpair_live_test.go); nothing else in the suite kills a process
// that starts one, which is why it survived a milestone.
//
// `go run` and not a shell, because the two differ in the half this asserts: a
// shell's *background* job has SIGINT set to ignore (POSIX, job control off),
// so a shell fixture can only ever reach the kill, while a `go run` grandchild
// takes the interrupt and goes — which is what says the group was signalled and
// not merely killed. The program is written here rather than borrowed so that
// nothing about this assertion depends on what a feed sender does.
//
// stopProcessGrace is stopProcess's own wait before it escalates from the
// signal to the kill. The bound below is against that number: a tree the signal
// reached never reaches it.
const stopProcessGrace = 3 * time.Second

func TestStoppingAProcessStopsTheTreeItStarted(t *testing.T) {
	t.Parallel()

	source := filepath.Join(t.TempDir(), "grandchild.go")
	program := "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\t\"time\"\n)\n\n" +
		"func main() {\n\tfmt.Println(os.Getpid())\n\tfor {\n\t\ttime.Sleep(time.Second)\n\t}\n}\n"
	if err := os.WriteFile(source, []byte(program), 0o600); err != nil {
		t.Fatalf("writing the grandchild: %v", err)
	}

	// `go run` compiles this and then execs it as a child of itself, so the
	// process the harness holds is the compiler driver and the process that is
	// running is one below it.
	p := startProcess(t, "go run a program that does not stop", "go", "run", source)
	var grandchild int
	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		if line := strings.TrimSpace(processText(p)); line != "" {
			pid, err := strconv.Atoi(strings.Fields(line)[0])
			if err != nil {
				t.Fatalf("`go run` said %q rather than the program's pid", line)
			}
			grandchild = pid
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if grandchild == 0 {
		t.Fatalf("the program never announced its pid\n%s", processText(p))
	}
	t.Cleanup(func() { _ = syscall.Kill(grandchild, syscall.SIGKILL) })

	begun := time.Now()
	returned := make(chan struct{})
	go func() { stopProcess(p); close(returned) }()
	select {
	case <-returned:
	case <-time.After(30 * time.Second):
		// Not an Errorf: the goroutine above is blocked on a pipe the
		// grandchild holds, and the cleanup registered above is what lets it
		// finish. Reporting and going on would leave every later assertion in
		// this test reading a harness still stopping this one.
		t.Fatalf("stopProcess has not returned %s after being asked to stop a `go run`; it signalled the "+
			"compiler driver, the program below it kept the stdout pipe open, and cmd.Wait cannot "+
			"return (#183)", time.Since(begun).Round(time.Millisecond))
	}
	if elapsed := time.Since(begun); elapsed >= stopProcessGrace {
		t.Errorf("stopProcess took %s, reaching the %s grace it gives a tree before it kills it: a tree "+
			"that has to be killed is a tree the interrupt did not reach", elapsed, stopProcessGrace)
	}

	// The second half, and the one the first cannot stand in for: a stop that
	// returned while the program ran on would have left a feeder on the machine
	// for the next lane to contend with. Signal 0 is the ordinary way to ask
	// whether a pid is still there.
	if err := syscall.Kill(grandchild, 0); err == nil {
		t.Errorf("the program %d `go run` started is still running after stopProcess returned; what a "+
			"lane stops is the tree it started, not the one pid it was handed (#183)", grandchild)
	}
}
