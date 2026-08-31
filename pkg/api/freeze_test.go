package api

import (
	"fmt"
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

// NFR-11's freeze discipline is a doc-comment convention, and a convention that
// rests on review attention is one a busy milestone loses. This file makes it
// structural: adding an exported type to pkg/api without declaring its stability
// fails the build.
//
// The checker is written against a directory rather than against this package so
// that it can be run over the fixture packages under testdata/, which is how the
// rule itself is tested. A rule with no failing case is a rule nobody has
// checked.

const (
	stabilityMarker = "Stability:"
	frozenValue     = "frozen"
	tracedBy        = "Designed against:"
)

// requirementID matches a corpus requirement ID — OUT-4, MEDIA-1, NFR-11 — and
// notRequirements are the families that match the same shape without being one.
// ADR is excluded because naming the decision that produced an interface is not
// the same as naming the downstream load it was designed against, and only the
// second one is evidence. The rest are standards a trace legitimately cites in
// prose: "SCTE-35 signalled on the single-period grid" is context, not a load.
//
// gen.go applies the same list, because the gate and the table it publishes
// cannot disagree about what counts as evidence.
var (
	requirementID   = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,7})-\d{1,4}\b`)
	notRequirements = []string{"ADR", "AES", "CEA", "CTA", "EN", "ISO", "RFC", "SCTE"}
)

func TestEveryExportedTypeDeclaresItsStability(t *testing.T) {
	violations, err := stabilityViolations(".")
	if err != nil {
		t.Fatalf("checking pkg/api: %v", err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

// TestTheFreezeRuleRejectsEachWayOfBreakingIt runs the checker over fixture
// packages that break the convention one way each. Without these the rule could
// silently degrade to "reports nothing, ever" and the real check above would
// still pass.
func TestTheFreezeRuleRejectsEachWayOfBreakingIt(t *testing.T) {
	cases := []struct {
		fixture string
		want    string
	}{
		{"compliant", ""},
		{"undocumented", `Undocumented has no doc comment`},
		{"no-stability", `Unmarked does not declare "Stability:"`},
		{"unknown-stability", `Experimental declares Stability: experimental`},
		{"frozen-without-trace", `Frozen has no "Designed against:"`},
		{"frozen-traced-only-by-adr", `Frozen names no requirement ID under "Designed against:"`},
	}

	for _, c := range cases {
		t.Run(c.fixture, func(t *testing.T) {
			violations, err := stabilityViolations(filepath.Join("testdata", c.fixture))
			if err != nil {
				t.Fatalf("checking the fixture: %v", err)
			}
			if c.want == "" {
				for _, v := range violations {
					t.Errorf("the compliant fixture was reported: %s", v)
				}
				return
			}
			if len(violations) != 1 {
				t.Fatalf("violations = %v, want exactly one containing %q", violations, c.want)
			}
			if !strings.Contains(violations[0], c.want) {
				t.Errorf("violation = %q, want it to contain %q", violations[0], c.want)
			}
		})
	}
}

// TestPkgAPIImportsOnlyTheStandardLibrary is the stdlib-only rule as a unit
// test. `make check` asserts the same property over the whole transitive graph
// with `go list -deps`; this one fails faster and says which file did it.
func TestPkgAPIImportsOnlyTheStandardLibrary(t *testing.T) {
	fset := token.NewFileSet()
	files, err := parsePackage(fset, ".")
	if err != nil {
		t.Fatalf("parsing pkg/api: %v", err)
	}

	for _, file := range files {
		for _, spec := range file.Imports {
			path := strings.Trim(spec.Path.Value, `"`)
			if isStandardLibrary(path) {
				continue
			}
			t.Errorf("%s imports %q; pkg/api compiles against the standard library only, so that\n"+
				"`go get github.com/Eyevinn/fluxpackr/pkg/api` pulls no transitive dependency (NFR-10)",
				fset.Position(spec.Pos()).Filename, path)
		}
	}
}

// isStandardLibrary reports whether an import path is in the standard library.
// The test is the module-path one the Go tool itself uses: a first path element
// containing a dot is a domain, and a domain is somebody else's code.
func isStandardLibrary(path string) bool {
	first, _, _ := strings.Cut(path, "/")
	return !strings.Contains(first, ".")
}

// stabilityViolations reports one message per exported type in the package at
// dir that does not follow the convention. An empty result is a clean package.
func stabilityViolations(dir string) ([]string, error) {
	fset := token.NewFileSet()
	files, err := parsePackage(fset, dir)
	if err != nil {
		return nil, err
	}

	var violations []string
	for _, file := range files {
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.TYPE {
				continue
			}
			for _, spec := range gen.Specs {
				typeSpec, ok := spec.(*ast.TypeSpec)
				if !ok || !typeSpec.Name.IsExported() {
					continue
				}
				// A lone type declaration carries its doc on the GenDecl; one
				// inside a type ( ... ) block carries it on the TypeSpec.
				doc := typeSpec.Doc
				if doc == nil && len(gen.Specs) == 1 {
					doc = gen.Doc
				}
				if problem := checkStability(typeSpec.Name.Name, doc.Text()); problem != "" {
					violations = append(violations,
						fmt.Sprintf("%s: %s", fset.Position(typeSpec.Pos()), problem))
				}
			}
		}
	}
	return violations, nil
}

// checkStability returns the one thing wrong with a type's doc comment, or "".
func checkStability(name, doc string) string {
	if strings.TrimSpace(doc) == "" {
		return fmt.Sprintf("exported type %s has no doc comment, so it declares no stability;\n"+
			"  every type in pkg/api is frozen, with a %q trace", name, tracedBy)
	}

	declared, ok := sectionAfter(doc, stabilityMarker)
	if !ok {
		return fmt.Sprintf("exported type %s does not declare %q;\n"+
			"  add \"Stability: frozen\" to its doc comment (NFR-11)", name, stabilityMarker)
	}

	switch strings.Fields(declared)[0] {
	case frozenValue:
		trace, ok := sectionAfter(doc, tracedBy)
		if !ok {
			return fmt.Sprintf("frozen type %s has no %q paragraph;\n"+
				"  a frozen type records which downstream requirements its shape was tested against",
				name, tracedBy)
		}
		if !namesRequirement(trace) {
			return fmt.Sprintf("frozen type %s names no requirement ID under %q;\n"+
				"  cite the loads it was designed against (OUT-4, MEDIA-1, ARC-1, ...); ADR references alone\n"+
				"  say which decision produced it, not which load it survives",
				name, tracedBy)
		}
	default:
		return fmt.Sprintf("exported type %s declares Stability: %s;\n"+
			"  the only value is %q — a type whose shape is still moving does not belong in pkg/api",
			name, strings.Fields(declared)[0], frozenValue)
	}
	return ""
}

// sectionAfter returns the text following marker, to the end of the comment. The
// convention puts each marker's paragraph last-but-one at worst, so taking the
// rest of the comment is enough and needs no paragraph parser.
func sectionAfter(doc, marker string) (string, bool) {
	_, rest, found := strings.Cut(doc, marker)
	if !found || strings.TrimSpace(rest) == "" {
		return "", false
	}
	return rest, true
}

// namesRequirement reports whether text cites at least one requirement ID that
// is not an ADR reference.
func namesRequirement(text string) bool {
	for _, match := range requirementID.FindAllStringSubmatch(text, -1) {
		if !slices.Contains(notRequirements, match[1]) {
			return true
		}
	}
	return false
}

// parsePackage parses every non-test Go file in dir, in a stable order.
func parsePackage(fset *token.FileSet, dir string) ([]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	names := make([]string, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		names = append(names, name)
	}
	// os.ReadDir returns entries sorted by filename, so the order is stable.
	if len(names) == 0 {
		return nil, fmt.Errorf("no Go files under %s", dir)
	}

	files := make([]*ast.File, 0, len(names))
	for _, name := range names {
		file, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if parseErr != nil {
			return nil, parseErr
		}
		files = append(files, file)
	}
	return files, nil
}
