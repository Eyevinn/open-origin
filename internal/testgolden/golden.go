package testgolden

import (
	"bytes"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// update is registered at package scope so any test binary that imports the
// harness accepts -update. It is intentionally not exported: nothing but this
// package decides what -update means.
var update = flag.Bool("update", false,
	"rewrite golden files from the current output, then fail the run")

const (
	// goldenExt is appended to the name passed to Assert.
	goldenExt = ".golden"

	// caseOutputFile and caseErrorFile are the two expectations a RunCases case
	// directory may carry. The names come from the config surface that is the
	// harness's first case-directory customer; a case declares which outcome it
	// expects by which of the two files it contains.
	caseOutputFile = "want-effective.txt"
	caseErrorFile  = "want-error.txt"
)

// tb is the subset of testing.TB the harness uses. It exists so the harness can
// test its own failure paths against a recording double; production callers pass
// a *testing.T.
type tb interface {
	Helper()
	Name() string
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
}

// Assert compares got against testdata/<TestName>/<name>.golden.
//
// A missing fixture is a fatal error naming -update rather than an implicit
// pass, so a golden that was never written cannot look like a golden that
// matched. A mismatch reports a rendered diff — unified text when both sides are
// valid UTF-8, an offset hexdump otherwise.
//
// Under -update the fixture is written and the test is failed.
func Assert(t *testing.T, name string, got []byte) {
	t.Helper()
	assertFile(t, GoldenPath(t, name), got)
}

// GoldenPath reports where Assert keeps the fixture called name. It is exported
// so a test that generates fixtures, or one that asserts on the layout itself,
// does not have to restate the convention.
func GoldenPath(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join("testdata", filepath.FromSlash(t.Name()), name+goldenExt)
}

// RunCases runs one subtest per directory under dir, feeding the case's single
// input file to run and asserting the outcome against the case's expectation:
//
//	<dir>/<case>/<input>            the one file whose name does not start with "want"
//	<dir>/<case>/want-effective.txt run returned output; compared byte for byte
//	<dir>/<case>/want-error.txt     run returned an error; its message is compared
//
// A case declares its expected outcome by which want-file it carries, so adding
// a case is adding a directory — no Go edit. Under -update the want-file follows
// the actual outcome (and a stale one for the other outcome is removed), then
// the run fails.
func RunCases(t *testing.T, dir string, run func(input []byte) (output []byte, err error)) {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("testgolden: reading case directory %s: %v", dir, err)
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	if len(names) == 0 {
		t.Fatalf("testgolden: no case directories under %s", dir)
	}
	slices.Sort(names)

	for _, name := range names {
		t.Run(name, func(t *testing.T) {
			runCase(t, filepath.Join(dir, name), run)
		})
	}
}

func runCase(t tb, caseDir string, run func(input []byte) ([]byte, error)) {
	t.Helper()

	inputPath, err := caseInput(caseDir)
	if err != nil {
		t.Fatalf("testgolden: %v", err)
	}
	input, err := os.ReadFile(inputPath)
	if err != nil {
		t.Fatalf("testgolden: reading case input %s: %v", inputPath, err)
	}

	outPath := filepath.Join(caseDir, caseOutputFile)
	errPath := filepath.Join(caseDir, caseErrorFile)

	output, runErr := run(input)

	if *update {
		// The fixtures follow reality; the run fails either way.
		if runErr != nil {
			removeStale(t, outPath)
			assertFile(t, errPath, errorBytes(runErr))
		} else {
			removeStale(t, errPath)
			assertFile(t, outPath, output)
		}
		return
	}

	wantsOutput := exists(outPath)
	wantsError := exists(errPath)

	switch {
	case wantsOutput && wantsError:
		t.Fatalf("testgolden: case %s carries both %s and %s; a case expects one outcome",
			caseDir, caseOutputFile, caseErrorFile)
	case !wantsOutput && !wantsError:
		t.Fatalf("testgolden: case %s carries neither %s nor %s\nre-run with -update to create the one matching the current outcome",
			caseDir, caseOutputFile, caseErrorFile)
	case wantsError:
		if runErr == nil {
			t.Fatalf("testgolden: case %s expects an error (%s) but the run succeeded with %d bytes of output",
				caseDir, caseErrorFile, len(output))
			return
		}
		assertFile(t, errPath, errorBytes(runErr))
	default:
		if runErr != nil {
			t.Fatalf("testgolden: case %s expects output (%s) but the run failed: %v",
				caseDir, caseOutputFile, runErr)
			return
		}
		assertFile(t, outPath, output)
	}
}

// caseInput finds the case's single input file: the one entry whose name does
// not start with "want". Ambiguity is an error rather than a guess.
func caseInput(caseDir string) (string, error) {
	entries, err := os.ReadDir(caseDir)
	if err != nil {
		return "", err
	}
	var found []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), "want") {
			continue
		}
		found = append(found, e.Name())
	}
	switch len(found) {
	case 1:
		return filepath.Join(caseDir, found[0]), nil
	case 0:
		return "", errors.New("case " + caseDir + " has no input file (every file starts with \"want\")")
	default:
		slices.Sort(found)
		return "", errors.New("case " + caseDir + " has several candidate input files: " + strings.Join(found, ", "))
	}
}

// assertFile is the one comparison in the harness. Assert and RunCases differ
// only in how they name the fixture.
func assertFile(t tb, path string, got []byte) {
	t.Helper()

	if *update {
		if err := writeGolden(path, got); err != nil {
			t.Fatalf("testgolden: writing %s: %v", path, err)
			return
		}
		// -update rewrites and then fails: a run that regenerated its own
		// expectations has proven nothing.
		t.Errorf("testgolden: %s rewritten by -update (%d bytes); review the diff and re-run without -update",
			path, len(got))
		return
	}

	want, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		t.Fatalf("testgolden: missing golden %s\nre-run with -update to create it from the current output, then review it before committing",
			path)
		return
	case err != nil:
		t.Fatalf("testgolden: reading %s: %v", path, err)
		return
	}

	if bytes.Equal(want, got) {
		return
	}
	t.Errorf("testgolden: %s does not match the current output\n%s", path, render(want, got))
}

func writeGolden(path string, got []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, got, 0o644)
}

func removeStale(t tb, path string) {
	t.Helper()
	if !exists(path) {
		return
	}
	if err := os.Remove(path); err != nil {
		t.Errorf("testgolden: removing stale %s: %v", path, err)
		return
	}
	t.Errorf("testgolden: removed stale %s — the case's outcome changed", path)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func errorBytes(err error) []byte {
	return []byte(err.Error() + "\n")
}
