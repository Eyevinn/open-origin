package testsupport

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Wiring is the completeness guard over one package's own composition: it reads
// that package's non-test source, finds every option struct the package
// assembles, and requires each literal to name every field the struct declares.
//
// It started life as cmd/open-origin/wiring_test.go, written for dev-188 after that
// issue measured the exposure: at the composition root, 78 option fields across
// 12 structs, 65 of them guarded by nothing at all. The argument for a
// completeness guard rather than a third round of decomposition is written up
// there and is not repeated here.
//
// What is this file's own subject is the reason the machinery moved: **the
// guard stopped one level too high.** dev-205 measured that too. internal/channel
// assembles wires one level below the root — the composite source, the sink,
// the anchoring stage, the packager and the writer — and nothing in `make
// check` described any of it. Dropping `Refusals: refusals` from
// internal/channel/stages.go, which is the path dev-191 made the two
// transport-stream doors' refusals reach ingest_refusals_total by, left the
// whole gate green. A guard whose reach is one package is a guard over one
// package's mistakes, and the class dev-188 named is not a property of the root:
// it is a property of every literal that is only ever built in production code.
//
// So the walk is a helper rather than a test, parameterised by the package it
// reads. It lives here for the reason everything else here does: more than one
// package needs it, and it can import nothing of this module's — go/ast, the
// filesystem and testing are the whole of its dependency set, so pointing it at
// a new package can never close an import cycle in that package's test binary.
//
// It checks presence, not value. `Clock: someOtherClock` passes; what it
// refuses is absence and the bare identifier nil. Its other limits are the ones
// dev-188 wrote down for the root's copy and they travel with the machinery: it
// sees composite literals only, so a field assigned after the literal is
// invisible to it; conditional construction and ordering are outside it; and it
// is a source-text guard, so it is only as true as the source it is pointed at
// — which is what MustBeWired is the tripwire for.
//
// An exception names the struct, and may name the literal. "pkg.Struct.Field"
// exempts a field in every literal of the struct the package builds, and that
// was the whole vocabulary until dev-212 pointed the walk at a third and fourth
// package and met a struct each builds at **two** sites with complementary
// shapes: internal/output's boundServer — bind sets `server` and not `accept`,
// bindDoor the reverse, which is the type's stated invariant — and
// internal/monitor's writableDocument, a document at two literals and a refusal
// at the other two. With no literal in the key the only expressible exception
// exempted each field in the literal that is supposed to set it, which cancels
// the guard while looking like one, so both types sat outside AlsoWired until
// dev-215 added the second form.
//
// That form is "pkg.Struct@owner", owner being the top-level declaration the
// literal is built in: a function or method by its bare name, a package-level
// variable by its own. It is the name a reader already has for the literal —
// "the one in bindDoor" — it survives every edit that moves the line, and it
// dies with a rename, so an exclusion cannot outlive the literal it was written
// for; file:line would have died with the next edit above it instead, and a
// moved line can land on a different literal. When one owner builds several
// literals of the type — monitor's install builds three writableDocuments, one
// per arm of a switch — each is "pkg.Struct@owner#N", N its place among them in
// source order, and the bare form names none of them, because "exempt it in
// every literal install builds" is the fail-open this form exists to close. An
// ordinal is a position and it fails closed like one. Every exception is
// checked from both sides — a field listed and set is red, a field unset and
// unlisted is red — so a literal that shifts onto another's number passes only
// if it sets exactly the same fields, in which case it is the same claim; the
// last number goes stale when a literal is deleted; and an owner that acquires
// a second literal turns its first key from @owner into @owner#1, which is the
// moment to re-read the first exception anyway. Keying by the fields a literal
// sets was the other candidate — it restates writableDocument's invariant word
// for word — and lost on legibility: a key that spells every field a literal
// does set is not a key anyone reads.
// The three facts the guard needs about where it is running were fields every
// call site set to the same values. They are constants now: a package under
// guard runs the check from its own directory, two levels below the module
// root, against this repository's own import prefix. A package at another
// depth would have to say so again — which is the trade this makes, and no
// caller has ever needed it.
const (
	// wiringDir is the package's source directory, relative to the working
	// directory of the test that runs the check.
	wiringDir = "."

	// wiringRoot is the module root, relative to that same working directory.
	// It is how an import path is turned back into a directory, so that the
	// field list is read out of the package that *declares* the struct rather
	// than out of the literal that sets it.
	wiringRoot = "../.."

	// wiringModule is the import-path prefix that separates this repository's
	// option structs from the standard library's. slog.HandlerOptions is
	// assembled in more than one of these packages and is none of this guard's
	// business: what a hermetic gate cannot see is our own wiring, not Go's.
	wiringModule = "github.com/Eyevinn/open-origin/"
)

type Wiring struct {
	// AlsoWired names the wiring-shaped literals the package builds that do not
	// carry the Options suffix, qualified as the source spells them. The suffix
	// rule is what keeps the guard from also demanding every field of every
	// value type a package constructs, most of which are deliberately partial
	// and none of which are wiring; this is the list of exceptions to it.
	AlsoWired map[string]bool

	// NotWiring is the inverse of AlsoWired: the types the Options suffix
	// catches that are not wiring, each with the reason.
	//
	// The suffix is a heuristic and it cuts both ways. At the composition root
	// it only under-reached, and dev-188's alsoWired is that half. A level down it
	// over-reaches: internal/channel builds a slate.Options, which is not a set
	// of dependencies at all but the appearance an operator authored — a value
	// type whose own doc says every field's zero value is the default the
	// schema states, so a caller with nothing to say passes Options{}. It is
	// store.Retention and output.SlateSource wearing a name the rule reads as
	// wiring, and a completeness rule over it would demand that every channel
	// state a text scale and a quantiser.
	//
	// Checked like the rest: an entry naming a type the package does not build
	// fails, so an exclusion cannot outlive the literal it was written for.
	NotWiring map[string]string

	// MustBeWired is the vacuity guard. Discovery is what makes this outlive
	// the shape of the file it reads, and discovery that silently finds nothing
	// is a green test asserting nothing — the exact failure mode the guard
	// exists to name. These are the structs whose absence means the walk
	// stopped working, not that the package stopped building them.
	MustBeWired []string

	// DeliberatelyZero are the fields the package is not required to set, each
	// with the reason, keyed "pkg.Struct.Field" for every literal of the struct
	// or "pkg.Struct@owner.Field" for one of them (the header says how a literal
	// is named). An entry is a claim and is checked as one: a field named here
	// that the literal does set, or that no longer exists, fails too, so the
	// list cannot quietly grow stale around a field that came back.
	DeliberatelyZero map[string]string

	// ZeroValue are the structs of which the package builds a *wholly* empty
	// literal on purpose, keyed "pkg.Struct" or "pkg.Struct@owner" with the
	// reason.
	//
	// It is a second list rather than thirteen DeliberatelyZero entries because
	// it is a different claim about a different literal. A literal that names no
	// field at all is the type's zero value being passed to something that does
	// not read it — internal/channel hands `ingest.CompositeOptions{}` to
	// ingest.Describe, which builds a source only to ask it what it is and never
	// starts it — and that is not an assembly with holes in it. Naming the
	// fields instead would exempt them everywhere, including in the literal
	// beside it that *is* the channel's source.
	//
	// Checked like every other exception here: an entry naming a struct this
	// package builds no empty literal of fails, so the escape hatch cannot
	// outlive the line it was opened for. A non-empty literal of the same type
	// is untouched by it.
	ZeroValue map[string]string
}

// Check runs the guard.
func (w Wiring) Check(t *testing.T) {
	t.Helper()

	literals := w.literals(t)

	seen := map[string]bool{}
	claimed := map[string]bool{}
	empty := map[string]bool{}
	for _, literal := range literals {
		seen[literal.qualified] = true
		if w.NotWiring[literal.qualified] != "" {
			continue
		}
		if len(literal.fields) == 0 && listed(w.ZeroValue, literal.site, literal.qualified) != "" {
			empty[literal.site], empty[literal.qualified] = true, true
			continue
		}
		declared := w.fieldsOf(t, literal)

		for _, field := range declared {
			key := literal.qualified + "." + field
			site := literal.site + "." + field
			value, set := literal.fields[field]
			exception := listed(w.DeliberatelyZero, site, key)
			switch {
			case set && isNilLiteral(value):
				// A field written as nil is a field dropped with a keystroke
				// left behind. It reads as wiring and is not, which is worse
				// than an absence — so it is refused by name here rather than
				// passing the completeness check it was written to satisfy.
				t.Errorf("%s: %s is wired to nil, which is the dropped field this test exists "+
					"to catch wearing the shape of a set one", literal.at, key)
			case set && exception != "":
				t.Errorf("%s: %s is listed in deliberatelyZero and the source sets it; "+
					"remove the entry, because the reason it names is no longer true", literal.at, exception)
			case !set && exception == "":
				t.Errorf("%s: %s builds no %s — what it starts runs without it, and nothing "+
					"else in `make check` would notice. Wire it, or list it in "+
					"deliberatelyZero with the reason, as %s for every literal or %s for this one",
					literal.at, literal.qualified, field, key, site)
			}
			claimed[key], claimed[site] = true, true
		}
	}

	for _, want := range w.MustBeWired {
		if !seen[want] {
			t.Errorf("the walk over %s found no %s literal. Either the package stopped "+
				"building one — in which case fix this list — or discovery broke and this test "+
				"is now asserting nothing", "this package", want)
		}
	}

	for key := range w.DeliberatelyZero {
		if !claimed[key] {
			t.Errorf("deliberatelyZero names %s, which is not a field of any option struct %s "+
				"builds. A stale exception is an unguarded field wearing a reason", key, "this package")
		}
	}

	for key := range w.NotWiring {
		if !seen[key] {
			t.Errorf("notWiring names %s, which %s builds no literal of. A stale exclusion is a "+
				"struct nobody is checking and nobody is reading about either", key, "this package")
		}
	}

	for key := range w.ZeroValue {
		if !empty[key] {
			t.Errorf("zeroValue names %s, of which %s builds no empty literal. A stale exception "+
				"is a whole struct wearing a reason it no longer has", key, "this package")
		}
	}
}

// listed returns the first of keys that the exception map has a reason for,
// or "" — so a lookup can try the literal's own key and then the struct's.
func listed(exceptions map[string]string, keys ...string) string {
	for _, key := range keys {
		if exceptions[key] != "" {
			return key
		}
	}
	return ""
}

// optionLiteral is one option struct assembled in the package under guard.
type optionLiteral struct {
	// qualified is how the source spells the type — "hub.Options", or the bare
	// name for a type of the package itself.
	qualified string
	// dir is where the type is declared, relative to the test's working
	// directory.
	dir string
	// name is the type's own name, as fieldsOf looks it up.
	name string
	// owner is the top-level declaration the literal is built in: a function
	// or method by its bare name, a package-level variable by its own.
	owner string
	// site is the key that names this literal and no other — "pkg.Struct@owner",
	// or "pkg.Struct@owner#N" when owner builds several (the header).
	site string
	// at is the file:line of the literal, so a failure names the line to edit.
	at token.Position
	// fields are the keys the literal sets, valued by what it sets them to.
	fields map[string]ast.Expr
}

// literals walks the package's non-test source and returns every option struct
// literal in it.
//
// Non-test source only, and that is the whole point: a test that built its own
// hub.Options — which is every test that builds one — would otherwise satisfy
// this guard on production's behalf, which is precisely how the gate came to be
// green over wiring nothing exercised.
func (w Wiring) literals(t *testing.T) []optionLiteral {
	t.Helper()

	fileSet := token.NewFileSet()
	var found []optionLiteral
	for _, file := range parseNonTestFiles(t, fileSet, wiringDir) {
		imports := importsOf(file)
		for _, declaration := range declarationsOf(file) {
			ast.Inspect(declaration.node, func(node ast.Node) bool {
				composite, ok := node.(*ast.CompositeLit)
				if !ok {
					return true
				}
				qualified, dir, name, ok := w.wiringType(composite.Type, imports)
				if !ok {
					return true
				}
				found = append(found, optionLiteral{
					qualified: qualified,
					dir:       dir,
					name:      name,
					owner:     declaration.owner,
					at:        fileSet.Position(composite.Pos()),
					fields:    keyedFields(composite),
				})
				return true
			})
		}
	}

	slices.SortFunc(found, func(a, b optionLiteral) int {
		return cmp.Or(
			strings.Compare(a.at.Filename, b.at.Filename),
			cmp.Compare(a.at.Offset, b.at.Offset),
		)
	})
	return sited(found)
}

// declaration is one top-level declaration of a file, with the name a literal
// built inside it is addressed by.
type declaration struct {
	owner string
	node  ast.Node
}

// declarationsOf lists a file's functions, methods and package-level variables —
// the only places a literal can be built — each under its bare name. Two
// methods of one name on different receivers share an owner, which is what the
// ordinal is for.
func declarationsOf(file *ast.File) []declaration {
	var found []declaration
	for _, decl := range file.Decls {
		switch typed := decl.(type) {
		case *ast.FuncDecl:
			found = append(found, declaration{owner: typed.Name.Name, node: typed})
		case *ast.GenDecl:
			for _, spec := range typed.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok {
					found = append(found, declaration{owner: value.Names[0].Name, node: value})
				}
			}
		}
	}
	return found
}

// sited gives every literal, already in source order, the key that names it
// alone: "pkg.Struct@owner" when it is the only literal of its type the owner
// builds, "pkg.Struct@owner#N" when the owner builds several — and then the
// bare form names none of them (the header).
func sited(literals []optionLiteral) []optionLiteral {
	built := map[string]int{}
	for _, literal := range literals {
		built[literal.qualified+"@"+literal.owner]++
	}
	numbered := map[string]int{}
	for i := range literals {
		site := literals[i].qualified + "@" + literals[i].owner
		if built[site] > 1 {
			numbered[site]++
			site = fmt.Sprintf("%s#%d", site, numbered[site])
		}
		literals[i].site = site
	}
	return literals
}

// wiringType decides whether a composite literal's type is one of the package's
// option structs, and says where it is declared.
func (w Wiring) wiringType(expr ast.Expr, imports map[string]string) (qualified, dir, name string, ok bool) {
	switch typed := expr.(type) {
	case *ast.SelectorExpr:
		pkg, isIdent := typed.X.(*ast.Ident)
		if !isIdent {
			return "", "", "", false
		}
		path, imported := imports[pkg.Name]
		if !imported || !strings.HasPrefix(path, wiringModule) {
			return "", "", "", false
		}
		qualified = pkg.Name + "." + typed.Sel.Name
		if !strings.HasSuffix(typed.Sel.Name, "Options") && !w.AlsoWired[qualified] {
			return "", "", "", false
		}
		dir = filepath.Join(wiringRoot, strings.TrimPrefix(path, wiringModule))
		return qualified, dir, typed.Sel.Name, true

	case *ast.Ident:
		// A type of the package itself. The suffix rule applies here too — a
		// package that assembles its own SinkOptions is wiring it exactly as
		// the root wires someone else's — and AlsoWired is the same list of
		// exceptions to it.
		if !strings.HasSuffix(typed.Name, "Options") && !w.AlsoWired[typed.Name] {
			return "", "", "", false
		}
		return typed.Name, wiringDir, typed.Name, true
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
// notice a field nobody at the call site has heard of yet.
//
// A field another package could not set is skipped: an unexported field of an
// imported struct is that package's own business. A type of the package under
// guard has no such exemption, because every field of it is reachable from
// there.
func (w Wiring) fieldsOf(t *testing.T, literal optionLiteral) []string {
	t.Helper()

	local := literal.dir == wiringDir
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
// including from the guarded package's own walk, so a test that builds its own
// option struct can never stand in for the production code that does not.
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
