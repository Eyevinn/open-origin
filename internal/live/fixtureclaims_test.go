package live

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The machine half of "fixtures carry claims", and the reason it is here is the
// reason config_test.go is: this is the untagged layer of internal/live, which
// is where a check that reads the whole repository rather than one package
// belongs. A gate that walked the tree from inside internal/packager would be
// asserting something about internal/channel from a package that has no
// business knowing it exists; internal/live imports no product code at all, has
// no production .go file, and already holds the other two-directional
// enumeration (TestEveryLiveTemplateRendersToAValidConfiguration, over the
// committed scenario templates). pkg/api's freeze test is the same shape at a
// different scope — a test whose subject is a document and the source that must
// agree with it.
//
// docs/internal/ffmpeg-references.md claimed a "fixture-claim Go AST/Python
// unittest gate" from the day the committed .txt registry was deleted, and
// there was none: the markers were review-enforced, and three of them
// (hevc-video, ac3-audio, eac3-multichannel-audio) had already lost their
// matrix rows without anything noticing. That is precisely the drift the
// sentence promised to prevent.
//
// The check is two-directional and one existence claim, because each catches a
// different way of drifting: a marker with no row is a claim nobody can read, a
// row with no marker is a claim nobody proves, and a row naming a test that no
// longer exists is a claim whose owner was renamed out from under it.

// claimMarker is the marker as it appears in Go and in Python: a line comment
// reading "Fixture claim: <id>." in either language's comment syntax.
var claimMarker = regexp.MustCompile(`Fixture claim: ([a-z0-9-]+)\.`)

// matrixRow reads one row of the fixture diversity matrix: the claim id, which
// is the first backticked token of the Claim column, the Capture or mutator
// column, and the proving test, which is the backticked name in the third.
var matrixRow = regexp.MustCompile("^\\| `([a-z0-9-]+)`[^|]*\\|([^|]*)\\| `([A-Za-z0-9_]+)` \\|")

// backticked is one backticked token, which is how the Capture or mutator
// column names a capture file.
var backticked = regexp.MustCompile("`([^`]+)`")

func TestEveryFixtureClaimHasAMatrixRowAndAProvingTest(t *testing.T) {
	root := repositoryRoot(t)
	markers, functions := claimsInTree(t, root)
	rows, _ := claimMatrix(t, root)

	for id, owner := range markers {
		if _, listed := rows[id]; !listed {
			t.Errorf("%q is claimed by %s and has no row in the fixture diversity matrix;\n"+
				"  a claim nobody can read is a claim nobody reviews", id, owner)
		}
	}
	for id, proving := range rows {
		if _, marked := markers[id]; !marked {
			t.Errorf("the matrix lists %q and no test in the tree carries its marker;\n"+
				"  `// Fixture claim: %s.` belongs on %s", id, id, proving)
		}
		if !slices.Contains(functions, proving) {
			t.Errorf("the matrix names %s as the proof of %q and no such test exists;\n"+
				"  a renamed test takes its claim with it", proving, id)
		}
	}
	if len(rows) == 0 || len(markers) == 0 {
		t.Fatalf("%d markers against %d rows; this gate found nothing to check",
			len(markers), len(rows))
	}
}

// TestEveryCommittedCaptureCarriesAFixtureClaim is the third direction, and the
// one m3-codecs-hdr's test-discipline clause (CX NFR-7) asks for: every new
// fixture shape gets a marker and a matrix row. The test above holds a marker
// and a row to each other, so a capture committed with neither passed it. This
// holds each committed capture to a row whose Capture or mutator column names
// it, and the test above then holds that row to a marker and a proving test.
//
// One capture is exempt, by path: internal/channel/testdata/capture.ts, the
// baseline ffmpeg-references.md's "The committed test capture" documents. It is
// the ordinary stream every claimed capture departs from (-bf 0, stereo, no
// damage), so it has no shape of its own to claim. When this gate was written it
// was the only capture no row named (#428).
func TestEveryCommittedCaptureCarriesAFixtureClaim(t *testing.T) {
	const baseline = "internal/channel/testdata/capture.ts"
	root := repositoryRoot(t)
	_, named := claimMatrix(t, root)
	captures := capturesInTree(t, root)

	if path, present := captures[filepath.Base(baseline)]; !present || relativeTo(root, path) != baseline {
		t.Errorf("the baseline capture %s this gate exempts is gone or moved; move or drop the exemption", baseline)
	}
	for name, path := range captures {
		if _, claimed := named[name]; !claimed && relativeTo(root, path) != baseline {
			t.Errorf("%s is a committed capture and no row of the fixture diversity matrix names it;\n"+
				"  a capture is committed for a shape, and the shape is a Fixture claim with a row and a marker",
				relativeTo(root, path))
		}
	}
	if len(captures) == 0 {
		t.Fatal("this gate found no committed capture to check")
	}
}

// repositoryRoot is two directories up from this package, which is where the
// module and the docs live.
func repositoryRoot(t *testing.T) string {
	t.Helper()

	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("locating the repository root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("../.. is not the module root: %v", err)
	}
	return root
}

// claimsInTree walks the repository for markers and for every function name it
// passes, which is what the matrix's proving-test column is checked against.
//
// Go files are read through go/ast rather than by grep, so a marker is bound to
// the declaration it documents and a marker floating in a file that declares
// nothing is caught rather than counted. Python is read by line, which is all
// unittest's `def test_*` needs.
func claimsInTree(t *testing.T, root string) (map[string]string, []string) {
	t.Helper()

	markers, functions := map[string]string{}, []string{}
	fileSet := token.NewFileSet()

	walk := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "testdata" || name == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".go":
			parsed, err := parser.ParseFile(fileSet, path, nil, parser.ParseComments|parser.SkipObjectResolution)
			if err != nil {
				t.Errorf("parsing %s: %v", path, err)
				return nil
			}
			claimed := map[string]bool{}
			for _, declaration := range parsed.Decls {
				function, isFunction := declaration.(*ast.FuncDecl)
				if !isFunction {
					continue
				}
				functions = append(functions, function.Name.Name)
				if function.Doc == nil {
					continue
				}
				for _, found := range claimMarker.FindAllStringSubmatch(function.Doc.Text(), -1) {
					markers[found[1]] = function.Name.Name
					claimed[found[1]] = true
				}
			}
			for _, group := range parsed.Comments {
				for _, found := range claimMarker.FindAllStringSubmatch(group.Text(), -1) {
					if !claimed[found[1]] {
						t.Errorf("%s carries the marker for %q outside any test's doc comment;\n"+
							"  the marker names which test proves the claim", relativeTo(root, path), found[1])
					}
				}
			}
		case ".py":
			source, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			lines := strings.Split(string(source), "\n")
			var enclosing string
			for _, line := range lines {
				if trimmed := strings.TrimSpace(line); strings.HasPrefix(trimmed, "def ") {
					enclosing = strings.SplitN(strings.TrimPrefix(trimmed, "def "), "(", 2)[0]
					functions = append(functions, enclosing)
				}
				if found := claimMarker.FindStringSubmatch(line); found != nil {
					if enclosing == "" {
						t.Errorf("%s carries the marker for %q outside any test", relativeTo(root, path), found[1])
						continue
					}
					markers[found[1]] = enclosing
				}
			}
		}
		return nil
	}
	if err := filepath.WalkDir(root, walk); err != nil {
		t.Fatalf("walking the repository: %v", err)
	}
	return markers, functions
}

// claimMatrix reads the fixture diversity matrix out of the document that owns
// it, keyed by claim id and valued by the test the row names as its proof, and
// returns beside it every backticked name in the Capture or mutator column,
// valued by the claim whose row names it.
func claimMatrix(t *testing.T, root string) (map[string]string, map[string]string) {
	t.Helper()

	document := filepath.Join(root, "docs", "internal", "ffmpeg-references.md")
	source, err := os.ReadFile(document)
	if err != nil {
		t.Fatalf("reading the fixture diversity matrix: %v", err)
	}

	rows, named := map[string]string{}, map[string]string{}
	for _, line := range strings.Split(string(source), "\n") {
		if found := matrixRow.FindStringSubmatch(line); found != nil {
			if previous, duplicated := rows[found[1]]; duplicated {
				t.Errorf("the matrix lists %q twice, proved by %s and by %s", found[1], previous, found[3])
			}
			rows[found[1]] = found[3]
			for _, name := range backticked.FindAllStringSubmatch(found[2], -1) {
				named[filepath.Base(name[1])] = found[1]
			}
		}
	}
	return rows, named
}

// capturesInTree is every committed MPEG-TS capture: a .ts file in a testdata
// directory, which is where each one this repository derives its fixtures from
// lives (internal/channel/testdata, internal/demux/testdata). Keyed by base
// name, because that is how the matrix names them, and valued by the path.
func capturesInTree(t *testing.T, root string) map[string]string {
	t.Helper()

	captures := map[string]string{}
	walk := func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := entry.Name()
		if entry.IsDir() {
			if strings.HasPrefix(name, ".") && path != root || name == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		if filepath.Ext(name) == ".ts" && filepath.Base(filepath.Dir(path)) == "testdata" {
			if previous, duplicated := captures[name]; duplicated {
				t.Errorf("two captures share the name %s (%s and %s), and the matrix names a capture by its base name",
					name, relativeTo(root, previous), relativeTo(root, path))
			}
			captures[name] = path
		}
		return nil
	}
	if err := filepath.WalkDir(root, walk); err != nil {
		t.Fatalf("walking the repository: %v", err)
	}
	return captures
}

func relativeTo(root, path string) string {
	if relative, err := filepath.Rel(root, path); err == nil {
		return relative
	}
	return path
}
