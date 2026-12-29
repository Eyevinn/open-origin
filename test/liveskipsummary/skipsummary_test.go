// Package liveskipsummary tests the Makefile's LIVE_WITH_SKIP_SUMMARY recipe
// (dev-1621, dev-1549-5) by driving it itself: a throwaway makefile includes the
// repository Makefile and calls the recipe on a stub that prints a fixture in
// place of `go test`, so no ffmpeg and no node is needed.
package liveskipsummary

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fixture is `go test -v` output: one pass, one skip with a two-line reason,
// and one lane that ran, skipped and then logged a teardown sweep line from its
// cleanup, which the summary passes over.
const fixture = `=== RUN   TestPasses
    passes_live_test.go:10: a line of a passing lane
--- PASS: TestPasses (0.10s)
=== RUN   TestMultiLine
    multi_live_test.go:20: first line of the reason
        and its continuation
--- SKIP: TestMultiLine (0.00s)
=== RUN   TestSweep
    sweep_live_test.go:30: needs a thing that is absent
    quiet_live_test.go:345: teardown sweep: channel c1 failed, declared by this scenario: x
--- SKIP: TestSweep (0.20s)
FAIL
`

const noSkips = `=== RUN   TestPasses
    passes_live_test.go:10: a line of a passing lane
--- PASS: TestPasses (0.10s)
PASS
`

// run drives the recipe on a stub printing out and exiting with code, and
// returns the combined output and the recipe's exit status. make itself exits
// 2 for any failed recipe and reports the recipe's status as "Error N", so that
// is read from its message; the status is 0 when make exits 0.
func run(t *testing.T, out string, code string) (string, int) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not found")
	}
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	fix := write("fixture.txt", out)
	stub := write("stub.sh", "cat '"+fix+"'\nexit "+code+"\n")
	mk := write("stub.mk", "include "+filepath.Join(root, "Makefile")+"\n"+
		"stub:\n\t$(call LIVE_WITH_SKIP_SUMMARY,sh '"+stub+"')\n")
	args := []string{"-s", "-C", root, "-f", mk, "stub"}
	if sh := os.Getenv("LIVESKIPSUMMARY_SHELL"); sh != "" { // run under dash or bash
		args = append(args, "SHELL="+sh)
	}
	cmd := exec.Command("make", args...)
	// Under `make test` this runs inside a make: its flags and level would
	// change what make prints ("make[1]:").
	cmd.Env = []string{"TMPDIR=" + dir}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "MAKEFLAGS=") && !strings.HasPrefix(kv, "MAKELEVEL=") &&
			!strings.HasPrefix(kv, "MFLAGS=") && !strings.HasPrefix(kv, "TMPDIR=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	b, err := cmd.CombinedOutput()
	status := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		if ee.ExitCode() != 2 {
			// A recipe killed by a signal lands here too.
			t.Fatalf("make exit %d, want 0 or 2:\n%s", ee.ExitCode(), b)
		}
		// make 3.81 prints "[stub] Error N", make 4.x "[file:line: stub] Error N".
		_, n, ok := strings.Cut(string(b)[strings.LastIndex(string(b), "] Error ")+1:], "Error ")
		if !ok || !strings.Contains(string(b), "make: *** [") {
			t.Fatalf("no make error line:\n%s", b)
		}
		if status, err = strconv.Atoi(strings.TrimSpace(n)); err != nil {
			t.Fatal(err)
		}
	}
	return string(b), status
}

func TestSkipsListedWithReasonAndSweepPassedOver(t *testing.T) {
	got, _ := run(t, fixture, "1")
	_, summary, ok := strings.Cut(got, "FAIL\nmake stub: ")
	if !ok {
		t.Fatalf("no summary after the run's output:\n%s", got)
	}
	summary, _, _ = strings.Cut(summary, "make: ***")
	want := "2 skipped\n" +
		"  TestMultiLine: multi_live_test.go:20: first line of the reason and its continuation\n" +
		"  TestSweep: sweep_live_test.go:30: needs a thing that is absent\n"
	if summary != want {
		t.Errorf("summary = %q, want %q", summary, want)
	}
}

func TestExitStatusIsTheCommands(t *testing.T) {
	for _, code := range []string{"1", "0", "7"} {
		for name, out := range map[string]string{"skips": fixture, "none": noSkips} {
			if _, status := run(t, out, code); code != strconv.Itoa(status) {
				t.Errorf("%s, command exit %s: make exit %d", name, code, status)
			}
		}
	}
}

func TestNoSummaryWithNoSkips(t *testing.T) {
	got, _ := run(t, noSkips, "0")
	if strings.Contains(got, "skipped") || strings.Contains(got, "make stub:") {
		t.Errorf("summary printed with no skips:\n%s", got)
	}
	if !strings.HasSuffix(got, "PASS\n") {
		t.Errorf("output does not end with the run's own last line:\n%s", got)
	}
}
