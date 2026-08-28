package internal_test

import (
	"bufio"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// This file is the two-directional gate over fixture-claims.txt, the
// committed enumeration of which adversarial fixture property each test
// proves (mirroring fuzztargets_test.go's pattern for the fuzz-target list):
// every listed claim must resolve to exactly one `Fixture claim: <id>` doc
// comment in the source, and every such marker in the source must appear in
// the list exactly once. Either direction alone would let the corpus rot —
// a deleted test leaves a claim nobody proves, a deleted marker leaves a
// test nobody can trace back to the incident it exists for. The walk itself
// is checked against lookalikes under testdata/fixtureclaims/ (a method, a
// non-test function, a mismatched marker, a duplicated claim) so the AST
// matcher's own precision does not go untested.

const fixtureClaimsFile = "fixture-claims.txt"

type fixtureClaim struct {
	id, tier, pkg, test, defect, source string
}

func TestTheFixtureClaimEnumerationMatchesTheSource(t *testing.T) {
	listed, err := readFixtureClaims(fixtureClaimsFile)
	if err != nil {
		t.Fatalf("reading %s: %v", fixtureClaimsFile, err)
	}
	found, err := fixtureClaimsUnder("..")
	if err != nil {
		t.Fatalf("walking the module for fixture claims: %v", err)
	}
	for _, problem := range validateFixtureClaims(listed, found) {
		t.Error(problem)
	}
}

func TestTheFixtureClaimWalkRejectsLookalikesAndReportsDrift(t *testing.T) {
	found, err := fixtureClaimsUnder(filepath.Join("testdata", "fixtureclaims"))
	if err != nil {
		t.Fatalf("walking the fixture: %v", err)
	}
	listed := []fixtureClaim{
		{id: "source-duplicate", tier: "hermetic", pkg: ".", test: "TestDuplicateOne"},
		{id: "mismatched", tier: "other", pkg: ".", test: "TestMarkerDoesNotMatch"},
		{id: "repeated-marker", tier: "hermetic", pkg: ".", test: "TestMarkerRepeated"},
	}
	problems := strings.Join(validateFixtureClaims(listed, found), "\n")
	for _, want := range []string{
		"claim repeated-marker has 2 source markers",
		"duplicate source claim ID source-duplicate",
		"duplicate source marker on ./TestMarkerRepeated",
		"invalid tier",
		"marker different-name",
		"unlisted marker real",
	} {
		if !strings.Contains(problems, want) {
			t.Errorf("validation did not report %q:\n%s", want, problems)
		}
	}
	for _, rejected := range []string{"MethodLookalike", "HelperLookalike"} {
		for _, claim := range found {
			if claim.test == rejected {
				t.Errorf("the AST walk accepted non-test lookalike %s", rejected)
			}
		}
	}
}

func TestTheFixtureClaimInventoryRejectsDuplicateIDsAndTests(t *testing.T) {
	listed := []fixtureClaim{
		{id: "same-id", tier: "hermetic", pkg: "internal/a", test: "TestOne"},
		{id: "same-id", tier: "live", pkg: "internal/b", test: "TestTwo"},
		{id: "another-id", tier: "hermetic", pkg: "internal/a", test: "TestOne"},
	}
	problems := strings.Join(validateFixtureClaims(listed, nil), "\n")
	for _, want := range []string{"duplicate claim ID same-id", "duplicate fixture test internal/a TestOne"} {
		if !strings.Contains(problems, want) {
			t.Errorf("validation did not report %q:\n%s", want, problems)
		}
	}
}

func TestTheFixtureClaimInventoryMustBeSortedByID(t *testing.T) {
	const inventory = "z-last hermetic internal/z TestZ abc1234\na-first live internal/a TestA def5678\n"
	_, err := parseFixtureClaims(strings.NewReader(inventory))
	if err == nil || !strings.Contains(err.Error(), "sorted by claim ID") {
		t.Fatalf("parsing an unsorted inventory returned %v, want a sorted-by-ID error", err)
	}
}

func readFixtureClaims(path string) ([]fixtureClaim, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	claims, scanErr := parseFixtureClaims(file)
	if scanErr != nil {
		_ = file.Close()
		return nil, scanErr
	}
	if err := file.Close(); err != nil {
		return nil, err
	}
	return claims, nil
}

func parseFixtureClaims(reader io.Reader) ([]fixtureClaim, error) {
	var claims []fixtureClaim
	scanner := bufio.NewScanner(reader)
	for line := 1; scanner.Scan(); line++ {
		text := strings.TrimSpace(scanner.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) != 5 {
			return nil, fmt.Errorf("line %d has %d fields, want 5", line, len(fields))
		}
		claims = append(claims, fixtureClaim{id: fields[0], tier: fields[1], pkg: fields[2], test: fields[3], defect: fields[4]})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if !slices.IsSortedFunc(claims, func(a, b fixtureClaim) int {
		return strings.Compare(a.id, b.id)
	}) {
		return nil, errors.New("fixture claims must be sorted by claim ID")
	}
	return claims, nil
}

func fixtureClaimsUnder(root string) ([]fixtureClaim, error) {
	var claims []fixtureClaim
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && (entry.Name() == "testdata" || strings.HasPrefix(entry.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(entry.Name(), "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		pkg, err := filepath.Rel(root, filepath.Dir(path))
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !isTestFunction(fn) || fn.Doc == nil {
				continue
			}
			for _, line := range strings.Split(fn.Doc.Text(), "\n") {
				const prefix = "Fixture claim: "
				if strings.HasPrefix(line, prefix) {
					claims = append(claims, fixtureClaim{id: strings.TrimSuffix(strings.TrimPrefix(line, prefix), "."), pkg: filepath.ToSlash(pkg), test: fn.Name.Name, source: filepath.ToSlash(path)})
				}
			}
		}
		return nil
	})
	slices.SortFunc(claims, func(a, b fixtureClaim) int { return strings.Compare(a.id+" "+a.test, b.id+" "+b.test) })
	return claims, err
}

func isTestFunction(fn *ast.FuncDecl) bool {
	if fn.Recv != nil || !strings.HasPrefix(fn.Name.Name, "Test") || fn.Type.Params == nil || len(fn.Type.Params.List) != 1 {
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
	return ok && pkg.Name == "testing" && selector.Sel.Name == "T"
}

func validateFixtureClaims(listed, found []fixtureClaim) []string {
	var problems []string
	ids, tests := map[string]int{}, map[string]int{}
	for _, claim := range listed {
		ids[claim.id]++
		tests[claim.pkg+" "+claim.test]++
		if claim.tier != "hermetic" && claim.tier != "live" {
			problems = append(problems, fmt.Sprintf("claim %s has invalid tier %q", claim.id, claim.tier))
		}
		matches := 0
		for _, marker := range found {
			if marker.pkg == claim.pkg && marker.test == claim.test {
				matches++
				if marker.id != claim.id {
					problems = append(problems, fmt.Sprintf("%s marker %s does not match listed claim %s", marker.source, marker.id, claim.id))
				}
			}
		}
		switch matches {
		case 0:
			problems = append(problems, fmt.Sprintf("claim %s names missing test or marker %s/%s", claim.id, claim.pkg, claim.test))
		case 1:
		default:
			problems = append(problems, fmt.Sprintf("claim %s has %d source markers on %s/%s, want exactly 1", claim.id, matches, claim.pkg, claim.test))
		}
	}
	for id, count := range ids {
		if count > 1 {
			problems = append(problems, fmt.Sprintf("duplicate claim ID %s", id))
		}
	}
	for test, count := range tests {
		if count > 1 {
			problems = append(problems, fmt.Sprintf("duplicate fixture test %s", test))
		}
	}
	foundIDs, foundTests := map[string]int{}, map[string]int{}
	for _, marker := range found {
		foundIDs[marker.id]++
		foundTests[marker.pkg+"/"+marker.test]++
	}
	for id, count := range foundIDs {
		if count > 1 {
			problems = append(problems, fmt.Sprintf("duplicate source claim ID %s", id))
		}
	}
	for test, count := range foundTests {
		if count > 1 {
			problems = append(problems, fmt.Sprintf("duplicate source marker on %s", test))
		}
	}
	for _, marker := range found {
		listedMarker := false
		for _, claim := range listed {
			if claim.id == marker.id && claim.pkg == marker.pkg && claim.test == marker.test {
				listedMarker = true
			}
		}
		if !listedMarker {
			problems = append(problems, fmt.Sprintf("unlisted marker %s at %s in %s/%s", marker.id, marker.source, marker.pkg, marker.test))
		}
	}
	return problems
}
