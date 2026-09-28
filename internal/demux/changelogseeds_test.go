package demux

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheFuzzTargetsSeedEveryMp4ffChangelogShape pins, by name, the seeds
// m3-codecs-hdr FR-10 put into the fuzzers: "changelog shapes seeded into the
// fuzzers". The mp4ff v0.56.0 changelog bounded four allocations in malformed
// parameter sets, and the bump (#100) carried mp4ff's own regression vector for
// each into the three targets that read parameter sets off a transport stream:
// the two elementary-stream targets in internal/demux/es and FuzzSessionFeed
// here. Each is an inline f.Add, so dropping one leaves every test green and
// the corpus a shape short. It is the check
// internal/ingest's TestTheFragmentCorpusCarriesEveryAllocationShapeTheBumpBounded
// is for the CMAF-Ingest corpus, over inline seeds rather than corpus files.
//
// Both packages are read from here because the rule is one clause over both,
// and because package demux already restates the es vectors for the same
// reason (a test file cannot import another package's fixtures). A vector is
// seeded when its variable is an argument, at any depth, of an f.Add call in
// the named target's body.
func TestTheFuzzTargetsSeedEveryMp4ffChangelogShape(t *testing.T) {
	t.Parallel()

	for _, target := range []struct {
		dir, name string
		seeds     []string
	}{
		{"es", "FuzzAVCAccessUnit", []string{"sliceGroupsPPS", "refFrameCycleSPS"}},
		{"es", "FuzzHEVCAccessUnit", []string{"layerSetsVPS", "hrdParametersVPS"}},
		{".", "FuzzSessionFeed", []string{"sliceGroupsPPS", "refFrameCycleSPS", "hrdParametersVPS"}},
	} {
		body := fuzzTargetBody(t, target.dir, target.name)
		seeded := map[string]bool{}
		ast.Inspect(body, func(node ast.Node) bool {
			call, isCall := node.(*ast.CallExpr)
			if !isCall {
				return true
			}
			if selector, isSelector := call.Fun.(*ast.SelectorExpr); !isSelector || selector.Sel.Name != "Add" {
				return true
			}
			for _, argument := range call.Args {
				ast.Inspect(argument, func(inner ast.Node) bool {
					if identifier, isIdentifier := inner.(*ast.Ident); isIdentifier {
						seeded[identifier.Name] = true
					}
					return true
				})
			}
			return true
		})
		for _, seed := range target.seeds {
			if !seeded[seed] {
				t.Errorf("%s no longer seeds %s, one of the mp4ff v0.56.0 changelog shapes (m3-codecs-hdr FR-10);\n"+
					"  put the f.Add back, or move the shape in this list in the same commit", target.name, seed)
			}
		}
	}
}

// fuzzTargetBody finds the named function among dir's test files, so a target
// moving between files is not a failure and a target renamed away is one.
func fuzzTargetBody(t *testing.T, dir, name string) *ast.BlockStmt {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	fileSet := token.NewFileSet()
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), "_test.go") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		parsed, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", path, err)
		}
		for _, declaration := range parsed.Decls {
			if function, isFunction := declaration.(*ast.FuncDecl); isFunction && function.Name.Name == name {
				return function.Body
			}
		}
	}
	t.Fatalf("no fuzz target %s among %s's test files", name, dir)
	return nil
}
