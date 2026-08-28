package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// This file is the AST gate that keeps fuzz-targets.txt — the enumeration
// the nightly fuzzing job iterates — equal to what the source actually
// declares, in both directions and as a whole-list comparison so order and
// duplication are covered by the same check as membership. It is the
// pattern internal/fixtureclaims_test.go's fixture-claim gate and
// internal/testinventory's own self-tests copy: a hand-maintained
// enumeration a CI job trusts blindly is a lane that silently stops covering
// the moment a target is added and the list is not, so the check lives here
// where a developer finds out before the push rather than in a workflow that
// holds no knowledge of its own.

// fuzzTargetsFile is the enumeration the nightly fuzzing job iterates, and
// moduleRoot is where this test looks for the targets it must enumerate. The
// file lives beside this test because this test is the only reason it can be
// trusted; the walk starts at the module root rather than at internal/ so a
// target added under pkg/ or cmd/ is caught by the same rule.
const (
	fuzzTargetsFile = "fuzz-targets.txt"
	moduleRoot      = ".."
)

// TestTheFuzzEnumerationIsWhatTheSourceDeclares fails when fuzz-targets.txt and
// the source disagree in either direction.
//
// It exists because the nightly job cannot discover its own matrix safely. A
// hand-written list of targets in a workflow rots the moment a ninth target
// lands, and a job that fuzzes eight of nine while reporting green is a lane
// that has quietly stopped covering — the exact failure `make check`'s other
// generated-file gates (api-freeze, the charter walk) exist to prevent. Putting
// the check here rather than in CI is the same argument api-freeze makes: a
// developer finds out before the push, and CI holds no knowledge they do not.
//
// The rule is deliberately whole-list rather than set-membership: the file is
// compared against the canonical rendering of the walk, so order and duplicates
// are covered by the same comparison the contents are.
func TestTheFuzzEnumerationIsWhatTheSourceDeclares(t *testing.T) {
	declared, err := fuzzTargetsUnder(moduleRoot)
	if err != nil {
		t.Fatalf("walking the module for fuzz targets: %v", err)
	}
	if len(declared) == 0 {
		t.Fatal("no fuzz targets found under the module root; the walk is broken, not the tree")
	}

	listed, err := readFuzzTargets(fuzzTargetsFile)
	if err != nil {
		t.Fatalf("reading %s: %v", fuzzTargetsFile, err)
	}

	if slices.Equal(listed, declared) {
		return
	}
	for _, line := range declared {
		if !slices.Contains(listed, line) {
			t.Errorf("%s does not list %q; the nightly job would not fuzz it", fuzzTargetsFile, line)
		}
	}
	for _, line := range listed {
		if !slices.Contains(declared, line) {
			t.Errorf("%s lists %q, which no longer exists; `make fuzz` on it would fail the nightly job",
				fuzzTargetsFile, line)
		}
	}
	t.Errorf("%s should read, in this order:\n%s", fuzzTargetsFile, strings.Join(declared, "\n"))
}

// TestTheFuzzWalkRejectsEachWayOfLookingLikeATarget runs the walk over a fixture
// package whose declarations resemble fuzz targets without being ones. Without
// it, fuzzTargetsUnder could degrade to "reports everything" or "reports
// nothing" and the check above would still pass on today's tree.
func TestTheFuzzWalkRejectsEachWayOfLookingLikeATarget(t *testing.T) {
	found, err := fuzzTargetsUnder(filepath.Join("testdata", "fuzzenum"))
	if err != nil {
		t.Fatalf("walking the fixture: %v", err)
	}
	want := []string{". FuzzTheRealThing"}
	if !slices.Equal(found, want) {
		t.Errorf("the walk found %v over the lookalike fixture, want %v", found, want)
	}
}

// fuzzTargetsUnder lists every fuzz target under root as "<package directory>
// <name>", in the order fuzz-targets.txt keeps them.
//
// A target is a top-level function in a _test.go file, named Fuzz*, taking one
// *testing.F. That is `go test`'s own rule, and matching it exactly is what
// makes this list the same set the toolchain would run — a looser rule (a name
// prefix) would enumerate helpers, and a stricter one would miss a target the
// toolchain does run.
func fuzzTargetsUnder(root string) ([]string, error) {
	var found []string

	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			// testdata is where this rule's own fixtures live and where the
			// corpora live; hidden directories are .git and the like. The go tool
			// ignores both, so a target in one is not a target.
			if path != root && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}

		file, err := parser.ParseFile(token.NewFileSet(), path, nil,
			parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		dir, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if ok && isFuzzTarget(fn) {
				found = append(found, filepath.ToSlash(dir)+" "+fn.Name.Name)
			}
		}
		return nil
	})
	slices.Sort(found)
	return found, err
}

// isFuzzTarget reports whether fn is what `go test -fuzz` would run.
func isFuzzTarget(fn *ast.FuncDecl) bool {
	if fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Fuzz") || !fn.Name.IsExported() {
		return false
	}
	if fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
		return false
	}
	pointer, ok := fn.Type.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	selector, ok := pointer.X.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && pkg.Name == "testing" && selector.Sel.Name == "F"
}

// readFuzzTargets reads the committed enumeration, dropping comments and blank
// lines — the two things a data file needs so it can explain itself.
func readFuzzTargets(path string) ([]string, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var lines []string
	for _, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	return lines, nil
}
