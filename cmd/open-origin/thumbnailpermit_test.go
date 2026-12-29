package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"
)

// The thumbnail stage's decode permit as serve wires it (dev-1005, MON-4): one
// decoder, and so one permit per channel, for a channel's /preview.jpg and its
// tiles (dev-1604). It is read off serve's source, as burst_test.go reads the burst.

// TestTheThumbnailStageDecodesWithTheNodesOnePreviewer is F7's node half
// (dev-1005): the decoder serve hands the thumbnail stage is the one /preview.jpg
// answers from, so a tile decode waits for its channel's held /preview.jpg
// decode and a channel has one decode permit (MON-4). internal/preview's permit
// test proves the permit is one per channel of a decoder; what makes it one per
// channel of the node is that serve builds one decoder, and that is a value in
// source, read here as burst_test.go reads the burst: a second newPreviewer for
// the stage still sets every field wiring_test.go asks for, and still decodes
// every tile.
func TestTheThumbnailStageDecodesWithTheNodesOnePreviewer(t *testing.T) {
	fset := token.NewFileSet()
	names, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatalf("listing the package: %v", err)
	}
	var files []*ast.File
	var serve *ast.FuncDecl
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parsing %s: %v", name, err)
		}
		files = append(files, file)
		for _, decl := range file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "serve" {
				serve = fn
			}
		}
	}
	if serve == nil || serve.Body == nil {
		t.Fatal("the package has no func serve, so nothing here reads the node's decoder")
	}
	info := &types.Info{Defs: map[*ast.Ident]types.Object{}, Uses: map[*ast.Ident]types.Object{}}
	_, _ = (&types.Config{Importer: unimported{}, Error: func(error) {}}).Check("main", fset, files, info)

	// The decoder: the one variable serve binds from newPreviewer, and the only
	// newPreviewer serve calls.
	var previewer types.Object
	calls := 0
	ast.Inspect(serve.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if name, ok := n.Fun.(*ast.Ident); ok && name.Name == "newPreviewer" {
				calls++
			}
		case *ast.AssignStmt:
			for i, rhs := range n.Rhs {
				call, ok := rhs.(*ast.CallExpr)
				if name, isIdent := n.Lhs[i].(*ast.Ident); ok && isIdent && types.ExprString(call.Fun) == "newPreviewer" {
					previewer = info.Defs[name]
				}
			}
		}
		return true
	})
	if calls != 1 || previewer == nil {
		t.Fatalf("serve calls newPreviewer %d times (bound to %v), want once: two decoders are two permits", calls, previewer)
	}

	// Who holds it: the stage's tiles and /preview.jpg.
	for _, want := range []struct{ literal, field string }{
		{"channel.Options", "Thumbnails"},
		{"monitor.Options", "Preview"},
	} {
		found := false
		ast.Inspect(serve.Body, func(n ast.Node) bool {
			literal, ok := n.(*ast.CompositeLit)
			if !ok || literal.Type == nil || types.ExprString(literal.Type) != want.literal {
				return true
			}
			for _, element := range literal.Elts {
				kv, ok := element.(*ast.KeyValueExpr)
				if key, isIdent := kv.Key.(*ast.Ident); !ok || !isIdent || key.Name != want.field {
					continue
				}
				found = true
				if value, ok := ast.Unparen(kv.Value).(*ast.Ident); !ok || info.Uses[value] != previewer {
					t.Errorf("serve's %s.%s is %s, want the node's one decoder %s",
						want.literal, want.field, types.ExprString(kv.Value), previewer.Name())
				}
			}
			return true
		})
		if !found {
			t.Errorf("serve builds no %s with a %s, so nothing here reads who decodes for it", want.literal, want.field)
		}
	}
}
