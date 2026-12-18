package hls

import (
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestNeitherManifestRendererCanReachTheStore pins the second half of CX FR-8
// (m3-codecs-hdr): VIDEO-RANGE here and the DASH CICP triplet are "derived from
// timeline facts, never from the store". The store keeps the init, and
// api.SegmentStore.ReadInit exists so a stateless view can read one back, so a
// renderer that wanted colour could take it off the stored colr box rather than
// off api.ManifestInput. Nothing would notice that until an init and its
// timeline disagreed.
//
// Both renderers are checked from here because the rule is one rule over the
// pair, and the two packages never import each other. For each, it walks the
// in-module import graph of its non-test files, as go/build selects them, and
// refuses internal/store anywhere in it; and it refuses the renderer's own
// non-test files naming api.SegmentStore or api.SegmentWriteSession, the seam a
// store could arrive through without an import.
func TestNeitherManifestRendererCanReachTheStore(t *testing.T) {
	t.Parallel()

	const module = "github.com/Eyevinn/open-origin/"
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("locating the repository root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("../.. is not the module root: %v", err)
	}

	for _, renderer := range []string{"internal/hls", "internal/dash"} {
		// Breadth-first over in-module imports, remembering who brought each
		// one in so a failure names the path rather than only the end of it.
		via := map[string]string{renderer: ""}
		queue := []string{renderer}
		for len(queue) > 0 {
			current := queue[0]
			queue = queue[1:]
			pkg, err := build.ImportDir(filepath.Join(root, current), 0)
			if err != nil {
				t.Fatalf("reading %s's imports: %v", current, err)
			}
			for _, imported := range pkg.Imports {
				local, inModule := strings.CutPrefix(imported, module)
				if !inModule {
					continue
				}
				if _, seen := via[local]; seen {
					continue
				}
				via[local] = current
				queue = append(queue, local)
			}
		}
		if _, reached := via["internal/store"]; reached {
			chain := []string{}
			for at := "internal/store"; at != ""; at = via[at] {
				chain = append([]string{at}, chain...)
			}
			t.Errorf("%s reaches internal/store (%s);\n"+
				"  a manifest's colour signalling is derived from timeline facts, never from the store (CX FR-8)",
				renderer, strings.Join(chain, " -> "))
		}

		pkg, err := build.ImportDir(filepath.Join(root, renderer), 0)
		if err != nil {
			t.Fatalf("reading %s: %v", renderer, err)
		}
		fileSet := token.NewFileSet()
		for _, name := range pkg.GoFiles {
			path := filepath.Join(root, renderer, name)
			parsed, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parsing %s: %v", path, err)
			}
			ast.Inspect(parsed, func(node ast.Node) bool {
				selector, isSelector := node.(*ast.SelectorExpr)
				if !isSelector {
					return true
				}
				if qualifier, isIdent := selector.X.(*ast.Ident); isIdent && qualifier.Name == "api" &&
					(selector.Sel.Name == "SegmentStore" || selector.Sel.Name == "SegmentWriteSession") {
					t.Errorf("%s names api.%s; a renderer is a pure function of api.ManifestInput (CX FR-8)",
						fileSet.Position(selector.Pos()), selector.Sel.Name)
				}
				return true
			})
		}
	}
}
