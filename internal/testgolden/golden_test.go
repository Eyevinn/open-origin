package testgolden

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The harness has to be trusted before anything asserts through it, so its own
// failure paths are tested here against a recording double: a missing fixture, a
// text mismatch, a binary mismatch, and the -update-rewrites-then-fails rule.

func TestAssertMatchesCommittedGolden(t *testing.T) {
	Assert(t, "hello", []byte("hello, grid\n"))
}

func TestGoldenPathFollowsTheConvention(t *testing.T) {
	want := filepath.Join("testdata", "TestGoldenPathFollowsTheConvention", "streams.golden")
	if got := GoldenPath(t, "streams"); got != want {
		t.Errorf("GoldenPath = %q, want %q", got, want)
	}
}

func TestMissingGoldenIsFatalAndNamesUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.golden")

	f := runFake(func(ft *fakeT) { assertFile(ft, path, []byte("anything")) })

	if !f.failed {
		t.Fatal("a missing golden passed silently")
	}
	if !strings.Contains(f.fatal, "missing golden") || !strings.Contains(f.fatal, "-update") {
		t.Errorf("missing-golden message does not say what to do:\n%s", f.fatal)
	}
	if len(f.errors) != 0 {
		t.Errorf("missing golden should be fatal, not a soft error: %v", f.errors)
	}
}

func TestMismatchRendersUnifiedDiff(t *testing.T) {
	path := writeTemp(t, "config.golden", "listeners:\n  control: 8080\n  public: 8081\n  drain: 30s\n")

	f := runFake(func(ft *fakeT) {
		assertFile(ft, path, []byte("listeners:\n  control: 8080\n  public: 9090\n  drain: 30s\n"))
	})

	if !f.failed {
		t.Fatal("a text mismatch passed")
	}
	diff := strings.Join(f.errors, "\n")
	for _, want := range []string{"first difference at line 3", "-  public: 8081", "+  public: 9090", "  control: 8080"} {
		if !strings.Contains(diff, want) {
			t.Errorf("diff does not contain %q:\n%s", want, diff)
		}
	}
	// The unchanged first line is context, not a change.
	if strings.Contains(diff, "-listeners:") {
		t.Errorf("unchanged line reported as changed:\n%s", diff)
	}
}

func TestMismatchDiffShowsBothSidesOfTheFirstDifference(t *testing.T) {
	path := writeTemp(t, "trace.golden", "a\nb\nc\n")

	f := runFake(func(ft *fakeT) { assertFile(ft, path, []byte("a\nc\nd\n")) })

	diff := strings.Join(f.errors, "\n")
	if !strings.Contains(diff, "-b") {
		t.Errorf("the golden's line not marked:\n%s", diff)
	}
	if !strings.Contains(diff, "+c") {
		t.Errorf("the output's line not marked:\n%s", diff)
	}
}

func TestMismatchRendersHexdumpForBinaryContent(t *testing.T) {
	want := []byte{0x00, 0x00, 0x00, 0x18, 'f', 't', 'y', 'p', 'c', 'm', 'f', 'c', 0xff, 0xfe, 0x00, 0x01}
	got := append([]byte(nil), want...)
	got[13] = 0x7f
	path := filepath.Join(t.TempDir(), "init.golden")
	if err := os.WriteFile(path, want, 0o644); err != nil {
		t.Fatal(err)
	}

	f := runFake(func(ft *fakeT) { assertFile(ft, path, got) })

	if !f.failed {
		t.Fatal("a binary mismatch passed")
	}
	out := strings.Join(f.errors, "\n")
	for _, substr := range []string{"binary mismatch", "offset 13", "ftypcmfc", "00000000"} {
		if !strings.Contains(out, substr) {
			t.Errorf("hexdump does not contain %q:\n%s", substr, out)
		}
	}
	if strings.Contains(out, "first difference at line") {
		t.Errorf("binary content rendered as a text diff:\n%s", out)
	}
}

func TestUpdateRewritesTheGoldenAndFailsTheRun(t *testing.T) {
	path := writeTemp(t, "streams.golden", "stale\n")
	withUpdate(t, true)

	f := runFake(func(ft *fakeT) { assertFile(ft, path, []byte("fresh\n")) })

	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != "fresh\n" {
		t.Errorf("golden not rewritten: %q", written)
	}
	if !f.failed {
		t.Fatal("-update produced a passing run; a run that rewrites its own expectations must fail")
	}
	if !strings.Contains(strings.Join(f.errors, "\n"), "-update") {
		t.Errorf("failure message does not explain why the run failed: %v", f.errors)
	}
}

func TestUpdateCreatesAMissingGolden(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "new.golden")
	withUpdate(t, true)

	f := runFake(func(ft *fakeT) { assertFile(ft, path, []byte("created\n")) })

	if !f.failed {
		t.Error("-update produced a passing run")
	}
	written, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("golden not created: %v", err)
	}
	if string(written) != "created\n" {
		t.Errorf("golden = %q, want %q", written, "created\n")
	}
}

func TestRunCasesRunsEveryCaseDirectory(t *testing.T) {
	RunCases(t, filepath.Join("testdata", "cases"), echoOrReject)
}

func TestRunCaseReportsAnUnexpectedError(t *testing.T) {
	dir := caseDir(t, map[string]string{
		"input.txt":    "!rejected\n",
		caseOutputFile: "ok: rejected\n",
	})

	f := runFake(func(ft *fakeT) { runCase(ft, dir, echoOrReject) })

	if !strings.Contains(f.fatal, "expects output") {
		t.Errorf("unexpected-error message = %q", f.fatal)
	}
}

func TestRunCaseReportsAnUnexpectedSuccess(t *testing.T) {
	dir := caseDir(t, map[string]string{
		"input.txt":   "accepted\n",
		caseErrorFile: "input rejected: accepted\n",
	})

	f := runFake(func(ft *fakeT) { runCase(ft, dir, echoOrReject) })

	if !strings.Contains(f.fatal, "expects an error") {
		t.Errorf("unexpected-success message = %q", f.fatal)
	}
}

func TestRunCaseRequiresExactlyOneExpectation(t *testing.T) {
	dir := caseDir(t, map[string]string{"input.txt": "accepted\n"})

	f := runFake(func(ft *fakeT) { runCase(ft, dir, echoOrReject) })

	if !strings.Contains(f.fatal, "neither") || !strings.Contains(f.fatal, "-update") {
		t.Errorf("no-expectation message = %q", f.fatal)
	}
}

func TestRunCaseUnderUpdateFollowsTheActualOutcome(t *testing.T) {
	dir := caseDir(t, map[string]string{
		"input.txt":    "!rejected\n",
		caseOutputFile: "ok: rejected\n", // now stale: the run errors
	})
	withUpdate(t, true)

	f := runFake(func(ft *fakeT) { runCase(ft, dir, echoOrReject) })

	if !f.failed {
		t.Error("-update produced a passing case")
	}
	if _, err := os.Stat(filepath.Join(dir, caseOutputFile)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stale %s survived -update (err = %v)", caseOutputFile, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, caseErrorFile))
	if err != nil {
		t.Fatalf("%s not written: %v", caseErrorFile, err)
	}
	if string(got) != "input rejected: rejected\n" {
		t.Errorf("%s = %q", caseErrorFile, got)
	}
}

func TestCaseInputIsUnambiguous(t *testing.T) {
	dir := caseDir(t, map[string]string{"a.cue": "", "b.cue": "", caseOutputFile: ""})

	if _, err := caseInput(dir); err == nil || !strings.Contains(err.Error(), "several candidate") {
		t.Errorf("two inputs: err = %v, want a several-candidates error", err)
	}

	empty := caseDir(t, map[string]string{caseOutputFile: ""})
	if _, err := caseInput(empty); err == nil || !strings.Contains(err.Error(), "no input file") {
		t.Errorf("no input: err = %v, want a no-input error", err)
	}
}

// echoOrReject is the case runner the RunCases tests exercise: a line starting
// with "!" is rejected, anything else is echoed.
func echoOrReject(input []byte) ([]byte, error) {
	s := strings.TrimSpace(string(input))
	if after, found := strings.CutPrefix(s, "!"); found {
		return nil, fmt.Errorf("input rejected: %s", after)
	}
	return []byte("ok: " + s + "\n"), nil
}

// --- doubles and fixtures -------------------------------------------------

var errFatal = errors.New("testgolden: fake Fatalf")

type fakeT struct {
	errors []string
	fatal  string
	failed bool
}

func (f *fakeT) Helper()      {}
func (f *fakeT) Name() string { return "fakeT" }

func (f *fakeT) Errorf(format string, args ...any) {
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
	f.failed = true
}

func (f *fakeT) Fatalf(format string, args ...any) {
	f.fatal = fmt.Sprintf(format, args...)
	f.failed = true
	panic(errFatal)
}

// runFake runs fn against a recording double, absorbing the Fatalf unwind the
// way testing.T's own goroutine exit would.
func runFake(fn func(t *fakeT)) (f *fakeT) {
	f = &fakeT{}
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		if err, ok := r.(error); !ok || !errors.Is(err, errFatal) {
			panic(r)
		}
	}()
	fn(f)
	return f
}

func withUpdate(t *testing.T, on bool) {
	t.Helper()
	prev := *update
	*update = on
	t.Cleanup(func() { *update = prev })
}

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func caseDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
