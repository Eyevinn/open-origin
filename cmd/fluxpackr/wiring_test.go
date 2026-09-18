package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// This file is the composition root's guard on itself, and it exists because
// the hermetic gate did not describe the root at all.
//
// The exposure was measured before it was chosen (#188). At a480f5c, serve and
// the helpers it calls assemble **78 option fields across 12 structs**. Each
// one was dropped in turn and the whole suite re-run: 9 were caught by a test,
// 4 by nothing but an unused-variable compile error — which is not a guard but
// the accident that the local had no second reader, and goes away the day it
// gets one — and **65 by nothing at all**. `Describe: channel.DescribeInputs`,
// the line #166 added so /api/streams reports what a channel actually ingests,
// was one of the 65, and removing it is still what filed this issue.
//
// The nine that were covered all came from the two places an earlier instance
// of this same class had already forced open: newOrigin, extracted for #15, and
// the three contribution doors, extracted so their credentials could be tested.
// That is the argument against closing this by decomposing further. Two rounds
// of decomposition, each written to close a real defect, bought coverage of
// nine fields out of seventy-eight, and left holes inside the very helpers they
// created (OriginOptions.Window, SRTDoorOptions.Declares). A third round would
// buy a third handful and rot at the same rate, because a value assertion has
// to be written once per field and rewritten whenever the field's meaning moves.
//
// So this is a **completeness** guard rather than a value guard, and it is the
// third shape the issue named. It asserts that the root sets every field of
// every option struct it builds — not that it sets them correctly. That is a
// weaker claim about each field and a much stronger claim about the set: it
// covers all 78 at once, it covers a 79th the day someone adds a field to
// hub.Options and forgets the root, and it needs no edit when a field's value
// changes. What it deliberately does not do is guess at meaning; the fields it
// cannot require are listed in deliberatelyZero with the reason, so an
// exception is a sentence a reviewer reads rather than a silence.
//
// The list of structs is discovered from the source rather than written down,
// so a new `something.Options` wired at the root is covered the moment it is
// wired. mustBeWired below is the guard against that discovery quietly finding
// nothing.

// fluxpackrModule is the prefix that separates this repository's option structs
// from the standard library's. slog.HandlerOptions is assembled at the root too
// and is none of this test's business: what the gate cannot see is our own
// wiring, not Go's.
const fluxpackrModule = "github.com/Eyevinn/fluxpackr/"

// alsoWired names the wiring-shaped literals the root builds that do not carry
// the Options suffix. They are written down because the suffix rule is what
// keeps this test from also demanding every field of every value type the root
// ever constructs — store.Retention, output.SlateSource, ingest.ERTMPKey — most
// of which are deliberately partial and none of which are wiring.
//
//   - supervision is the drain's half of the root: eleven fields, none of them
//     covered by anything before this test, and a dropped one is a phase of
//     NFR-13's shutdown that silently does not run.
//   - preview.Budget, ingest.Limits and ingest.CMAFIngestAuth are option
//     structs nested inside the three above them; a field lost there is lost
//     exactly as quietly.
var alsoWired = map[string]bool{
	"supervision":           true,
	"preview.Budget":        true,
	"ingest.Limits":         true,
	"ingest.CMAFIngestAuth": true,
}

// mustBeWired is the vacuity guard. Discovery is what makes this test outlive
// the shape of serve.go, and discovery that silently finds nothing is a green
// test that asserts nothing — the exact failure mode this file was written
// about. These are the structs whose absence means the walk stopped working,
// not that the root stopped building them.
var mustBeWired = []string{
	"hub.Options",
	"channel.Options",
	"monitor.Options",
	"output.BindOptions",
	"output.OriginOptions",
	"store.Options",
	"preview.Options",
	"supervision",
}

// deliberatelyZero are the fields the root is not required to set, each with the
// reason. An entry is a claim and is checked as one: a field named here that the
// root does set, or that no longer exists, fails this test too, so the list
// cannot quietly grow stale around a field that came back.
var deliberatelyZero = map[string]string{
	"ingest.SRTDoorOptions.Latency": "no document can reach it: #SRTListener declares no latency, " +
		"so the door runs on gosrt's own 120 ms default. #Address.latency is a different knob — " +
		"it tunes a caller-mode input's dial, not this listener.",
	"ingest.ERTMPDoorOptions.Routes": "nil is the node's own rendezvous table, which is what the " +
		"root wants; only a test supplies one.",
	"ingest.CMAFIngestOptions.FragmentBudget": "zero is internal/ingest's own defaultFragmentBudget; " +
		"no document declares a per-fragment budget.",
	"ingest.CMAFIngestAuth.Credential": "assigned on the next statement, and only when the document " +
		"names a credentialRef — a door in mode \"none\" has no credential to carry.",
}

// TestTheRootWiresEveryFieldOfEveryOptionStructItBuilds is #188.
//
// It reads the composition root's own source, finds every option struct it
// assembles, and requires the literal to name every field the struct declares.
// A field the root forgets is a dependency the running node does not get, and
// until this test there was nothing in `make check` that noticed.
func TestTheRootWiresEveryFieldOfEveryOptionStructItBuilds(t *testing.T) {
	literals := optionLiteralsAtTheRoot(t)

	seen := map[string]bool{}
	claimed := map[string]bool{}
	for _, literal := range literals {
		seen[literal.qualified] = true
		declared := fieldsOf(t, literal)

		for _, field := range declared {
			key := literal.qualified + "." + field
			value, set := literal.fields[field]
			switch {
			case set && isNilLiteral(value):
				// A field written as nil is a field dropped with a keystroke
				// left behind. It reads as wiring and is not, which is worse
				// than an absence — so it is refused by name here rather than
				// passing the completeness check it was written to satisfy.
				t.Errorf("%s: %s is wired to nil, which is the dropped field this test exists "+
					"to catch wearing the shape of a set one", literal.pos, key)
			case set && deliberatelyZero[key] != "":
				t.Errorf("%s: %s is listed in deliberatelyZero and the root sets it; "+
					"remove the entry, because the reason it names is no longer true", literal.pos, key)
			case !set && deliberatelyZero[key] == "":
				t.Errorf("%s: %s builds no %s — the node it starts runs without it, and nothing "+
					"else in `make check` would notice (#188). Wire it, or list it in "+
					"deliberatelyZero with the reason", literal.pos, literal.qualified, field)
			}
		}

		for _, field := range declared {
			claimed[literal.qualified+"."+field] = true
		}
	}

	for _, want := range mustBeWired {
		if !seen[want] {
			t.Errorf("the walk over this package found no %s literal. Either the root stopped "+
				"building one — in which case fix this list — or discovery broke and this test "+
				"is now asserting nothing", want)
		}
	}

	for key := range deliberatelyZero {
		if !claimed[key] {
			t.Errorf("deliberatelyZero names %s, which is not a field of any option struct the "+
				"root builds. A stale exception is an unguarded field wearing a reason", key)
		}
	}
}

// optionLiteral is one option struct assembled at the composition root.
type optionLiteral struct {
	// qualified is how the root spells the type — "hub.Options", or the bare
	// name for a type of this package.
	qualified string
	// dir is where the type is declared, relative to this package.
	dir string
	// name is the type's own name, as fieldsOf looks it up.
	name string
	// pos is the file:line of the literal, so a failure names the line to edit.
	pos string
	// fields are the keys the literal sets, valued by what it sets them to.
	fields map[string]ast.Expr
}

// optionLiteralsAtTheRoot walks this package's non-test source and returns every
// option struct literal in it.
//
// Non-test source only, and that is the whole point: a test that built its own
// hub.Options — which is every test that builds one — would otherwise satisfy
// this guard on the root's behalf, which is precisely how the gate came to be
// green over a root nothing exercised.
func optionLiteralsAtTheRoot(t *testing.T) []optionLiteral {
	t.Helper()

	fileSet := token.NewFileSet()
	var literals []optionLiteral
	for _, file := range parseNonTestFiles(t, fileSet, ".") {
		imports := importsOf(file)
		ast.Inspect(file, func(node ast.Node) bool {
			composite, ok := node.(*ast.CompositeLit)
			if !ok {
				return true
			}
			qualified, dir, name, ok := wiringType(composite.Type, imports)
			if !ok {
				return true
			}
			literals = append(literals, optionLiteral{
				qualified: qualified,
				dir:       dir,
				name:      name,
				pos:       fileSet.Position(composite.Pos()).String(),
				fields:    keyedFields(composite),
			})
			return true
		})
	}

	sort.Slice(literals, func(i, j int) bool { return literals[i].pos < literals[j].pos })
	return literals
}

// wiringType decides whether a composite literal's type is one of the root's
// option structs, and says where it is declared.
func wiringType(expr ast.Expr, imports map[string]string) (qualified, dir, name string, ok bool) {
	switch typed := expr.(type) {
	case *ast.SelectorExpr:
		pkg, isIdent := typed.X.(*ast.Ident)
		if !isIdent {
			return "", "", "", false
		}
		path, imported := imports[pkg.Name]
		if !imported || !strings.HasPrefix(path, fluxpackrModule) {
			return "", "", "", false
		}
		qualified = pkg.Name + "." + typed.Sel.Name
		if !strings.HasSuffix(typed.Sel.Name, "Options") && !alsoWired[qualified] {
			return "", "", "", false
		}
		dir = filepath.Join("..", "..", strings.TrimPrefix(path, fluxpackrModule))
		return qualified, dir, typed.Sel.Name, true

	case *ast.Ident:
		if !alsoWired[typed.Name] {
			return "", "", "", false
		}
		return typed.Name, ".", typed.Name, true
	}
	return "", "", "", false
}

// importsOf maps the names a file spells its imports by to their paths, so a
// selector can be resolved without loading the packages themselves.
func importsOf(file *ast.File) map[string]string {
	imports := map[string]string{}
	for _, spec := range file.Imports {
		path := strings.Trim(spec.Path.Value, `"`)
		name := path[strings.LastIndex(path, "/")+1:]
		if spec.Name != nil {
			name = spec.Name.Name
		}
		imports[name] = path
	}
	return imports
}

// keyedFields returns what the literal sets. Every option literal in this
// repository is keyed; an unkeyed one would set fields positionally and is
// refused by the caller's completeness check anyway, having named none.
func keyedFields(composite *ast.CompositeLit) map[string]ast.Expr {
	fields := map[string]ast.Expr{}
	for _, element := range composite.Elts {
		pair, ok := element.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := pair.Key.(*ast.Ident); ok {
			fields[key.Name] = pair.Value
		}
	}
	return fields
}

// fieldsOf reads the struct's declared fields out of the package that declares
// them — the other half of the comparison, and the half that makes this guard
// notice a field nobody here has heard of yet.
//
// A field another package could not set is skipped: an unexported field of an
// imported struct is that package's own business. A type of this package (the
// supervision struct) has no such exemption, because every field of it is
// reachable from here.
func fieldsOf(t *testing.T, literal optionLiteral) []string {
	t.Helper()

	local := literal.dir == "."
	for _, file := range parseNonTestFiles(t, token.NewFileSet(), literal.dir) {
		structure := structNamed(file, literal.name)
		if structure == nil {
			continue
		}
		var fields []string
		for _, field := range structure.Fields.List {
			for _, name := range field.Names {
				if !local && !name.IsExported() {
					continue
				}
				fields = append(fields, name.Name)
			}
		}
		return fields
	}

	t.Fatalf("no declaration of %s under %s", literal.qualified, literal.dir)
	return nil
}

// structNamed finds one struct declaration in a file.
func structNamed(file *ast.File, name string) *ast.StructType {
	var found *ast.StructType
	ast.Inspect(file, func(node ast.Node) bool {
		spec, ok := node.(*ast.TypeSpec)
		if !ok || spec.Name.Name != name {
			return true
		}
		if structure, ok := spec.Type.(*ast.StructType); ok {
			found = structure
		}
		return false
	})
	return found
}

// isNilLiteral says whether an expression is the bare identifier nil.
func isNilLiteral(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

// parseNonTestFiles parses a directory's production source.
//
// It is written out rather than reached for because go/parser's own ParseDir is
// deprecated, and because the filter matters: _test.go is excluded everywhere,
// including from the root's own walk, so a test that builds its own option
// struct can never stand in for the root that does not.
func parseNonTestFiles(t *testing.T, fileSet *token.FileSet, dir string) []*ast.File {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}

	var files []*ast.File
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing %s: %v", filepath.Join(dir, name), err)
		}
		files = append(files, file)
	}
	return files
}
