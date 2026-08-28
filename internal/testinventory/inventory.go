package testinventory

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// Tier is the deterministic classification a test file falls into.
type Tier int

const (
	// MirrorFile's basename matches a production file in the same package
	// (foo_test.go beside foo.go). A header is required only once the file
	// reaches mirrorHeaderThreshold lines.
	MirrorFile Tier = iota
	// ConcernFile has at least one runnable Test/Fuzz/Benchmark function but no
	// matching production file. A header is always required.
	ConcernFile
	// HelperOnly is neither: shared setup with no test function of its own. A
	// header is always required.
	HelperOnly
)

func (t Tier) String() string {
	switch t {
	case MirrorFile:
		return "mirror"
	case ConcernFile:
		return "concern"
	case HelperOnly:
		return "helper-only"
	default:
		return "unknown"
	}
}

// mirrorHeaderThreshold is the line count at or above which a mirror file needs
// a header of its own, closing the internal/store/memory_test.go gap without
// forcing boilerplate into every small mirror test.
const mirrorHeaderThreshold = 500

// TestFile is one _test.go file as the walk read it.
type TestFile struct {
	Path                string // relative to the scanned root, slash-separated
	Base                string // basename, e.g. "memory_test.go"
	Tier                Tier
	Lines               int
	HasHeader           bool
	HeaderFirstSentence string   // "" when HasHeader is false
	BuildTags           []string // raw //go:build expressions, in file order
	TestFuncs           []string
	FuzzFuncs           []string
	BenchFuncs          []string

	// header is the full standalone comment block's text, kept unexported
	// because only Violations (in this package) needs to search it for a
	// sibling's package path; a caller outside the package gets the first
	// sentence and the ready-made violation text instead of raw prose to
	// re-derive rules from.
	header string
}

// HeaderRequiredByTierOrSize is the first half of the header rule: always for
// concern and helper-only files, and for a mirror file only once it reaches the
// documented threshold. Duplicate-basename membership adds the second half,
// applied in Violations because it needs the whole Inventory to know a file's
// siblings.
func (f TestFile) HeaderRequiredByTierOrSize() bool {
	return f.Tier != MirrorFile || f.Lines >= mirrorHeaderThreshold
}

// TestdataRef is one string literal, read from the AST and never from a
// comment, that names a path under another package's testdata directory.
type TestdataRef struct {
	File    string // the file the literal was read from, relative to root
	Literal string // the literal's own text
	Target  string // the package directory the literal resolves into
}

// Package is one directory that carries at least one _test.go file.
type Package struct {
	Path         string // relative to the scanned root, slash-separated
	Files        []TestFile
	TestdataRefs []TestdataRef // read from every .go file in the directory, test or production
}

// DuplicateGroup is one _test.go basename shared by more than one package.
type DuplicateGroup struct {
	Basename string
	Packages []string // sorted package paths
}

// Inventory is the whole of one Scan.
type Inventory struct {
	Packages   []Package // sorted by Path
	Duplicates []DuplicateGroup
}

// Scan walks root for every directory carrying at least one _test.go file,
// skipping testdata and hidden directories, and reports the Inventory those
// directories describe.
//
// root is read literally: Scan never widens or narrows what it is given, which
// is what lets a caller point it at a fixture tree under this package's own
// testdata/ without that tree also being reachable from a module-wide walk (see
// doc.go).
func Scan(root string) (Inventory, error) {
	dirs, err := packageDirs(root)
	if err != nil {
		return Inventory{}, err
	}

	var packages []Package
	basenameOwners := map[string][]string{}
	for _, dir := range dirs {
		pkg, err := scanPackage(root, dir)
		if err != nil {
			return Inventory{}, err
		}
		packages = append(packages, pkg)
		for _, f := range pkg.Files {
			basenameOwners[f.Base] = append(basenameOwners[f.Base], pkg.Path)
		}
	}
	slices.SortFunc(packages, func(a, b Package) int { return strings.Compare(a.Path, b.Path) })

	var duplicates []DuplicateGroup
	for base, owners := range basenameOwners {
		if len(owners) < 2 {
			continue
		}
		slices.Sort(owners)
		duplicates = append(duplicates, DuplicateGroup{Basename: base, Packages: owners})
	}
	slices.SortFunc(duplicates, func(a, b DuplicateGroup) int { return strings.Compare(a.Basename, b.Basename) })

	return Inventory{Packages: packages, Duplicates: duplicates}, nil
}

// Violations reports every way the tree in inv breaks the header and
// sibling-reference rules: a required header that is missing, and a duplicate
// basename's header that does not name one of its siblings. It returns every
// violation rather than the first, and the sibling-reference message names the
// exact missing package paths — the whole point of the rule is that its own
// violation tells a contributor precisely what to write.
func Violations(inv Inventory) []string {
	siblingsOf := map[string][]string{}
	for _, d := range inv.Duplicates {
		siblingsOf[d.Basename] = d.Packages
	}

	var problems []string
	for _, pkg := range inv.Packages {
		for _, f := range pkg.Files {
			siblings, isDuplicate := siblingsOf[f.Base]
			required := f.HeaderRequiredByTierOrSize() || isDuplicate

			if required && !f.HasHeader {
				problems = append(problems, fmt.Sprintf("%s: requires a header (%s) but has none",
					f.Path, headerReason(f, isDuplicate)))
				continue
			}
			if !isDuplicate || !f.HasHeader {
				continue
			}

			var missing []string
			for _, sibling := range siblings {
				if sibling == pkg.Path {
					continue
				}
				if !strings.Contains(f.header, sibling) {
					missing = append(missing, sibling)
				}
			}
			if len(missing) == 0 {
				continue
			}
			slices.Sort(missing)
			plural := ""
			if len(missing) > 1 {
				plural = "s"
			}
			problems = append(problems, fmt.Sprintf("%s: header does not name sibling%s %s (shared basename %s)",
				f.Path, plural, strings.Join(missing, ", "), f.Base))
		}
	}
	slices.Sort(problems)
	return problems
}

// headerReason names why a header is required, for the missing-header
// violation's own message.
func headerReason(f TestFile, isDuplicate bool) string {
	switch {
	case f.Tier == ConcernFile:
		return "concern file"
	case f.Tier == HelperOnly:
		return "helper-only file"
	case f.Lines >= mirrorHeaderThreshold:
		return fmt.Sprintf("mirror file, %d lines at or above the %d-line threshold", f.Lines, mirrorHeaderThreshold)
	case isDuplicate:
		return fmt.Sprintf("shares basename %s with another package", f.Base)
	default:
		return "required"
	}
}

// packageDirs lists every directory under root that holds at least one
// _test.go file, in the order a reader would look for them.
func packageDirs(root string) ([]string, error) {
	var dirs []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if d.Name() == "testdata" || (p != root && strings.HasPrefix(d.Name(), ".")) {
			return filepath.SkipDir
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if !e.IsDir() && strings.HasSuffix(e.Name(), "_test.go") {
				dirs = append(dirs, p)
				break
			}
		}
		return nil
	})
	slices.Sort(dirs)
	return dirs, err
}

// scanPackage reads every .go file in dir once, and reports both the
// package's _test.go files and the cross-package testdata references found in
// any .go file there — test or production, because the whole point of reading
// the AST rather than grepping is that a production file's prose comment about
// a fixture is not a reference and a production file's real dependency on one
// would be.
func scanPackage(root, dir string) (Package, error) {
	relDir, err := filepath.Rel(root, dir)
	if err != nil {
		return Package{}, err
	}
	relDir = filepath.ToSlash(relDir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return Package{}, err
	}

	var goFiles, testFiles []string
	production := map[string]bool{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") {
			continue
		}
		goFiles = append(goFiles, name)
		if strings.HasSuffix(name, "_test.go") {
			testFiles = append(testFiles, name)
		} else {
			production[name] = true
		}
	}
	slices.Sort(goFiles)
	slices.Sort(testFiles)

	fset := token.NewFileSet()
	parsed := map[string]*ast.File{}
	for _, name := range goFiles {
		file, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return Package{}, fmt.Errorf("parsing %s: %w", filepath.Join(dir, name), err)
		}
		parsed[name] = file
	}

	var refs []TestdataRef
	for _, name := range goFiles {
		refs = append(refs, testdataReferences(relDir, path.Join(relDir, name), parsed[name])...)
	}

	var files []TestFile
	for _, name := range testFiles {
		files = append(files, scanTestFile(fset, relDir, name, production, parsed[name]))
	}

	return Package{Path: relDir, Files: files, TestdataRefs: refs}, nil
}

// scanTestFile classifies one _test.go file and reads out everything Scan
// reports about it.
func scanTestFile(fset *token.FileSet, pkgDir, name string, production map[string]bool, file *ast.File) TestFile {
	base := strings.TrimSuffix(name, "_test.go")
	testFuncs := topLevelFuncs(file, "Test", "T")
	fuzzFuncs := topLevelFuncs(file, "Fuzz", "F")
	benchFuncs := topLevelFuncs(file, "Benchmark", "B")

	tier := HelperOnly
	switch {
	case production[base+".go"]:
		tier = MirrorFile
	case len(testFuncs) > 0 || len(fuzzFuncs) > 0 || len(benchFuncs) > 0:
		tier = ConcernFile
	}

	header, hasHeader := fileHeader(file)

	tf := TestFile{
		Path:       path.Join(pkgDir, name),
		Base:       name,
		Tier:       tier,
		Lines:      fset.File(file.Pos()).LineCount(),
		HasHeader:  hasHeader,
		BuildTags:  buildTags(file),
		TestFuncs:  testFuncs,
		FuzzFuncs:  fuzzFuncs,
		BenchFuncs: benchFuncs,
		header:     header,
	}
	if hasHeader {
		tf.HeaderFirstSentence = firstSentence(header)
	}
	return tf
}

// fileHeader returns a file's header, checked in two places. The first is the
// first standalone comment block after the import block (or after the package
// clause, if there is none) and before the first declaration. "Standalone"
// excludes a comment already attached as some declaration's own doc comment —
// go/parser only makes that attachment when there is no blank line between
// the two, which is exactly the distinction between a file's header and an
// ordinary doc comment on its first declaration.
//
// The second is a doc comment immediately preceding the package clause
// itself — the canonical Go location go/parser records as file.Doc and go doc
// renders as the package's documentation. internal/charter_test.go carries
// its header there, explaining the charter rule the file enforces, and
// demanding a second block after the imports as well would force the
// boilerplate the 500-line mirror threshold exists to avoid. Package
// internal_test spans three files, and only one of them may carry this
// comment (go/parser attaches at most one file.Doc per package clause per
// file); the other two still fall through to the first location, and still
// owe their own header if neither is present — this function does not know
// or care which package a file belongs to, so it cannot special-case that.
func fileHeader(file *ast.File) (string, bool) {
	if header, ok := headerAfterImports(file); ok {
		return header, ok
	}
	if file.Doc != nil {
		return strings.TrimSpace(file.Doc.Text()), true
	}
	return "", false
}

// headerAfterImports is the first location fileHeader checks: see its
// comment for what "standalone" excludes and why a package doc comment is
// checked as a second, independent location rather than folded into this
// walk.
func headerAfterImports(file *ast.File) (string, bool) {
	importEnd := file.Name.End()
	firstDeclPos := token.NoPos
	for _, decl := range file.Decls {
		if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.IMPORT {
			if gen.End() > importEnd {
				importEnd = gen.End()
			}
			continue
		}
		firstDeclPos = decl.Pos()
		break
	}
	if firstDeclPos == token.NoPos {
		return "", false
	}

	attached := attachedDocs(file)
	for _, group := range file.Comments {
		if attached[group] {
			continue
		}
		if group.Pos() > importEnd && group.End() < firstDeclPos {
			return strings.TrimSpace(group.Text()), true
		}
	}
	return "", false
}

// attachedDocs is the set of comment groups go/parser already bound to a
// declaration as its own doc comment.
func attachedDocs(file *ast.File) map[*ast.CommentGroup]bool {
	attached := map[*ast.CommentGroup]bool{}
	if file.Doc != nil {
		attached[file.Doc] = true
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			if d.Doc != nil {
				attached[d.Doc] = true
			}
			for _, spec := range d.Specs {
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if s.Doc != nil {
						attached[s.Doc] = true
					}
				case *ast.ValueSpec:
					if s.Doc != nil {
						attached[s.Doc] = true
					}
				}
			}
		case *ast.FuncDecl:
			if d.Doc != nil {
				attached[d.Doc] = true
			}
		}
	}
	return attached
}

// firstSentence is a header's leading sentence, on one line. "ends at ". " —
// not at every period, or an abbreviation or a requirement ID like "NFR-11."
// would truncate the line mid-thought (the same rule pkg/api/gen.go's summary
// applies to a type's doc comment).
func firstSentence(doc string) string {
	flat := strings.Join(strings.Fields(doc), " ")
	if end := strings.Index(flat, ". "); end >= 0 {
		return flat[:end+1]
	}
	return flat
}

// buildTags reads every //go:build directive preceding the package clause, in
// file order. internal/live is full of them (//go:build live, //go:build live
// && darwin) and Scan reporting them is what lets a live-tagged scenario
// appear in the inventory at all.
func buildTags(file *ast.File) []string {
	var tags []string
	for _, group := range file.Comments {
		if group.Pos() >= file.Package {
			continue
		}
		for _, c := range group.List {
			if strings.HasPrefix(c.Text, "//go:build") {
				tags = append(tags, strings.TrimSpace(strings.TrimPrefix(c.Text, "//go:build")))
			}
		}
	}
	return tags
}

// topLevelFuncs lists exported top-level functions named prefix+... whose
// single parameter is *testing.<paramType> — go test's own rule for what it
// runs, which is what excludes a method (fn.Recv != nil) and a same-named
// helper that merely looks like a target.
func topLevelFuncs(file *ast.File, prefix, paramType string) []string {
	var names []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Recv != nil {
			continue
		}
		if !strings.HasPrefix(fn.Name.Name, prefix) || !fn.Name.IsExported() {
			continue
		}
		if !hasSingleTestingParam(fn, paramType) {
			continue
		}
		names = append(names, fn.Name.Name)
	}
	return names
}

func hasSingleTestingParam(fn *ast.FuncDecl, paramType string) bool {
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
	return ok && pkg.Name == "testing" && selector.Sel.Name == paramType
}

// testdataReferences reads every string literal in file — from the AST, never
// from a comment, which is what keeps a production file's prose mention of a
// fixture (internal/packager/fragment.go's "internal/channel/testdata/
// capture-bframes.ts is the answer") from being reported as a dependency it
// does not have — and reports the ones that resolve into another package's
// testdata directory.
func testdataReferences(pkgDir, filePath string, file *ast.File) []TestdataRef {
	var refs []TestdataRef
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		value, err := strconv.Unquote(lit.Value)
		if err != nil || !strings.Contains(value, "testdata/") || !looksLikeAPath(value) {
			return true
		}
		target, ok := testdataOwner(path.Clean(path.Join(pkgDir, value)))
		if !ok || target == pkgDir {
			return true
		}
		refs = append(refs, TestdataRef{File: filePath, Literal: value, Target: target})
		return true
	})
	return refs
}

// looksLikeAPath rejects a string literal that merely contains the substring
// "testdata/" as prose rather than as a path — an error-message format string
// such as "...internal/testdata/ and are out of scope: %v" contains it too. A
// real relative path never carries whitespace, a %-verb, or a quote, so
// excluding those is enough to tell a path from a sentence that mentions one.
func looksLikeAPath(value string) bool {
	return !strings.ContainsAny(value, " \t\n%\"")
}

// testdataOwner returns the package directory that owns resolved's testdata
// segment: everything before the path component named "testdata".
func testdataOwner(resolved string) (string, bool) {
	parts := strings.Split(resolved, "/")
	for i, p := range parts {
		if p == "testdata" {
			return strings.Join(parts[:i], "/"), true
		}
	}
	return "", false
}
