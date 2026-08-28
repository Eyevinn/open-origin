// Package internal_test holds the charter rule: every package under internal/
// states, in its own doc.go, what it owns, what it must not own, which
// requirements and decisions govern it, and which CONTEXT.md words apply where
// its identifiers get chosen.
//
// The rule exists because the alternative is a codebase map that lives only in
// REQUIREMENTS.md. A charter beside the code answers "where does this go?" with
// `go doc` and puts the *avoid* lists at the boundary where a name is picked —
// but only if it cannot be skipped, which is what this test is for. A new
// package cannot appear without one.
package internal_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The four things a charter must say. They are matched as literal markers rather
// than inferred, because a rule a reader cannot check by eye is a rule that gets
// argued with instead of followed.
const (
	ownsMarker       = "owns"
	mustNotOwnMarker = "does not own"
	governedMarker   = "Governed by:"
	vocabularyMarker = "Vocabulary (CONTEXT.md):"
)

// requirementID matches a corpus requirement ID — ARC-1, DEMUX-10, NFR-13.
// notRequirements are the families that match the same shape without being one:
// naming the decision that governs a package is welcome, but a charter that
// cites only ADRs has not said which requirements it answers to.
//
// The same split is made in pkg/api/freeze_test.go and pkg/api/gen.go, for the
// same reason; internal/requirementids_test.go checks by AST that all three
// agree, so this is a checked property and not just a comment that says so.
var (
	requirementID   = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,7})-\d{1,4}\b`)
	notRequirements = []string{"ADR", "AES", "CEA", "CTA", "EN", "ISO", "RFC", "SCTE"}
)

// sketchPackages is the module layout the Architecture Sketch fixed
// (REQUIREMENTS.md, "Proposed module / package layout"). It is listed here so
// that a package going missing is a test failure and not a slow discovery: the
// point of creating all of them in M0 is that the map is complete.
//
// internal/config, internal/testgolden, internal/testinventory and
// internal/testsupport are deliberately absent. The sketch puts configuration
// in cmd/ and knows nothing of a test harness; all four are later additions —
// the technical design's, and the M1 test-improvements plan's — and all four are
// covered by the charter walk below like every other package. Absent from this
// list means "the sketch did not fix it", never "exempt from a charter".
var sketchPackages = []string{
	"ads", "crypto", "dash", "demux", "gen", "ha", "hls", "hub", "ingest",
	"media", "monitor", "moq", "output", "packager", "store", "subs",
	"timeline", "timing", "transcode",
}

func TestEveryPackageStatesItsCharter(t *testing.T) {
	dirs, err := packageDirs(".")
	if err != nil {
		t.Fatalf("walking internal/: %v", err)
	}
	if len(dirs) < len(sketchPackages) {
		t.Fatalf("found %d packages under internal/, fewer than the %d the Architecture Sketch fixes",
			len(dirs), len(sketchPackages))
	}

	for _, dir := range dirs {
		t.Run(dir, func(t *testing.T) {
			violations, err := charterViolations(dir)
			if err != nil {
				t.Fatalf("checking %s: %v", dir, err)
			}
			for _, v := range violations {
				t.Error(v)
			}
		})
	}
}

// TestEveryPackageInTheArchitectureSketchExists is the other half of the map.
// The charter walk proves that what exists is documented; this proves that what
// the corpus fixed exists. Without it, deleting a charter-only package would be
// a silently passing change.
func TestEveryPackageInTheArchitectureSketchExists(t *testing.T) {
	for _, name := range sketchPackages {
		if _, err := os.Stat(filepath.Join(name, "doc.go")); err != nil {
			t.Errorf("internal/%s has no doc.go: the Architecture Sketch fixes this package (%v)", name, err)
		}
	}
}

// TestTheCharterRuleRejectsEachWayOfBreakingIt runs the checker over fixture
// packages that break the convention one way each. A rule with no failing case
// is a rule nobody has checked: without these, charterViolations could degrade
// to "reports nothing, ever" and the walk above would still pass.
func TestTheCharterRuleRejectsEachWayOfBreakingIt(t *testing.T) {
	cases := []struct {
		fixture string
		want    string
	}{
		{"compliant", ""},
		{"no-doc-go", "has no doc.go"},
		{"no-package-comment", "doc.go has no package comment"},
		{"charter-outside-doc-go", "charter.go also carries a package comment"},
		{"no-owns", `does not say what it "owns"`},
		{"no-must-not-own", `does not say what it "does not own"`},
		{"no-governed-by", `has no "Governed by:"`},
		{"governed-only-by-adr", `names no requirement ID under "Governed by:"`},
		{"no-vocabulary", `has no "Vocabulary (CONTEXT.md):"`},
	}

	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			violations, err := charterViolations(filepath.Join("testdata", "charter", c.fixture))
			if err != nil {
				t.Fatalf("checking the fixture: %v", err)
			}
			switch {
			case c.want == "":
				for _, v := range violations {
					t.Errorf("the compliant fixture was reported: %s", v)
				}
			case len(violations) == 0:
				t.Errorf("the rule accepted a package that %s", c.want)
			default:
				if !slices.ContainsFunc(violations, func(v string) bool {
					return strings.Contains(v, c.want)
				}) {
					t.Errorf("no violation mentions %q; got:\n  %s", c.want, strings.Join(violations, "\n  "))
				}
			}
		})
	}
}

// packageDirs lists the directories under root that hold a Go package, in the
// order a reader would look for them. A directory counts when it has a
// non-test .go file, which is what excludes internal/ itself — this file is the
// only Go in it — and testdata, which the go tool ignores and which holds this
// rule's own fixtures.
func packageDirs(root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == "testdata" {
			return filepath.SkipDir
		}
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
				dirs = append(dirs, path)
				break
			}
		}
		return nil
	})
	slices.Sort(dirs)
	return dirs, err
}

// charterViolations reports every way the package in dir fails the convention.
// It returns all of them rather than the first, so one run tells a contributor
// everything their new package still owes.
func charterViolations(dir string) ([]string, error) {
	fset := token.NewFileSet()
	pkgFiles, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var (
		violations []string
		charter    string
		haveDocGo  bool
	)
	for _, e := range pkgFiles {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		if excludedFromEveryBuild(file) {
			// A generator that sits beside what it feeds is pkg/api/gen.go's
			// pattern, and an ignored file is in no package's build — so its own
			// doc comment is not part of any charter and `go doc` never shows it
			// beside one. Excluding it here is what lets a package own its
			// fixture-generation tool without the tool's usage notes reading as a
			// second charter.
			continue
		}
		switch {
		case name == "doc.go":
			haveDocGo = true
			if file.Doc == nil {
				violations = append(violations, dir+": doc.go has no package comment")
				continue
			}
			charter = commentText(file.Doc)
		case file.Doc != nil:
			// The charter is a file, not a habit. Splitting it across the package
			// leaves a reader guessing which paragraph is normative, and `go doc`
			// concatenating them in file order is not a document anyone wrote.
			violations = append(violations,
				dir+": "+name+" also carries a package comment; the charter belongs in doc.go alone")
		}
	}

	if !haveDocGo {
		return append(violations, dir+": has no doc.go stating the package charter"), nil
	}
	if charter == "" {
		return violations, nil
	}

	if !strings.Contains(charter, ownsMarker) {
		violations = append(violations, dir+`: the charter does not say what it "owns"`)
	}
	if !strings.Contains(charter, mustNotOwnMarker) {
		violations = append(violations, dir+`: the charter does not say what it "does not own"`)
	}
	if !strings.Contains(charter, vocabularyMarker) {
		violations = append(violations, dir+`: the charter has no "`+vocabularyMarker+`" paragraph`)
	}
	switch governs := paragraphAfter(charter, governedMarker); {
	case governs == "":
		violations = append(violations, dir+`: the charter has no "`+governedMarker+`" paragraph`)
	case !namesRequirement(governs):
		violations = append(violations,
			dir+`: the charter names no requirement ID under "`+governedMarker+`" (an ADR is the decision, not the obligation)`)
	}
	return violations, nil
}

// excludedFromEveryBuild reports whether a file carries the `ignore` build
// constraint, which is the conventional way to say "this file is a program that
// lives here but is not part of this package".
func excludedFromEveryBuild(file *ast.File) bool {
	for _, group := range file.Comments {
		if group.Pos() > file.Package {
			// Build constraints precede the package clause; anything after it is
			// ordinary prose.
			break
		}
		for _, comment := range group.List {
			if strings.TrimSpace(strings.TrimPrefix(comment.Text, "//go:build")) == "ignore" &&
				strings.HasPrefix(comment.Text, "//go:build") {
				return true
			}
		}
	}
	return false
}

// commentText renders a doc comment without its markers, so the checker reads
// what a reader of `go doc` reads.
func commentText(doc *ast.CommentGroup) string { return doc.Text() }

// paragraphAfter returns the text from marker to the end of its paragraph, so a
// requirement ID mentioned elsewhere in the charter cannot stand in for a
// governing one.
func paragraphAfter(text, marker string) string {
	_, rest, found := strings.Cut(text, marker)
	if !found {
		return ""
	}
	if end := strings.Index(rest, "\n\n"); end >= 0 {
		rest = rest[:end]
	}
	return rest
}

func namesRequirement(text string) bool {
	for _, m := range requirementID.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(notRequirements, m[1]) {
			return true
		}
	}
	return false
}
