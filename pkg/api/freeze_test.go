package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testgolden"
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
	stabilityMarker  = "Stability:"
	frozenValue      = "frozen"
	provisionalValue = "provisional"
	tracedBy         = "Designed against:"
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
		{"provisional", ""},
		{"undocumented", `Undocumented has no doc comment`},
		{"no-stability", `Unmarked does not declare "Stability:"`},
		{"unknown-stability", `Experimental declares Stability: experimental`},
		{"frozen-without-trace", `Frozen has no "Designed against:"`},
		{"frozen-traced-only-by-adr", `Frozen names no requirement ID under "Designed against:"`},
		{"provisional-without-trace", `Provisional has no "Designed against:"`},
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

// TestTheFrozenSignaturesArePinned is the half of the freeze the markers above
// cannot hold: that a frozen type's shape does not move. A doc comment that
// says "frozen" survives an added, removed or retyped field, and a changed
// method set, of the type it sits on — #422's probe added a field to SlateSpan
// and every gate passed. So the shape itself is rendered from the source and
// compared with a committed pin: every field with its type and tag, every
// interface method with its signature, and every method declared on the type.
//
// A deliberate change is still possible, and costs exactly one visible thing:
// the pin is regenerated and committed in the same commit as the change, so the
// break shows up in review and in the git history of pkg/api (NFR-11).
func TestTheFrozenSignaturesArePinned(t *testing.T) {
	pin, err := frozenSignatures(".")
	if err != nil {
		t.Fatalf("rendering pkg/api's frozen signatures: %v", err)
	}
	testgolden.Assert(t, "signatures", pin)
	if t.Failed() {
		t.Error("a frozen pkg/api signature changed, which is a breaking change to the contract set (NFR-11).\n" +
			"If it is not deliberate, undo it. If it is, regenerate the pin and commit it with the change:\n" +
			"  make golden PKG=./pkg/api RUN=TestTheFrozenSignaturesArePinned")
	}
}

// TestAProvisionalTypeIsOutsideThePin holds the other half of the provisional
// rule: a provisional type may change without regenerating the pin, so it must
// not be in it. The fixture's frozen type is checked too, or an empty pin would
// pass.
func TestAProvisionalTypeIsOutsideThePin(t *testing.T) {
	pin, err := frozenSignatures(filepath.Join("testdata", "provisional"))
	if err != nil {
		t.Fatalf("rendering the fixture's frozen signatures: %v", err)
	}
	if !strings.Contains(string(pin), "type Frozen struct") {
		t.Errorf("the fixture's frozen type is not pinned:\n%s", pin)
	}
	if strings.Contains(string(pin), "Provisional") {
		t.Errorf("a provisional type is pinned, so changing it would fail TestTheFrozenSignaturesArePinned:\n%s", pin)
	}
}

// TestTheFreezePageCountsOnlyFrozenTypes runs gen.go over the same fixture: a
// provisional type is listed in a section of its own, and neither the frozen
// total, the frozen tables nor the load coverage names it.
func TestTheFreezePageCountsOnlyFrozenTypes(t *testing.T) {
	out := filepath.Join(t.TempDir(), "interface-freeze.md")
	cmd := exec.Command("go", "run", "gen.go", "-dir", filepath.Join("testdata", "provisional"), "-out", out)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go run gen.go: %v\n%s", err, output)
	}
	page, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("reading the generated page: %v", err)
	}

	if !strings.Contains(string(page), "**1 frozen · 1 provisional**") {
		t.Errorf("the page does not count the fixture's frozen and provisional types apart:\n%s", page)
	}
	sections := map[string]string{}
	for _, section := range strings.Split(string(page), "\n## ")[1:] {
		heading, body, _ := strings.Cut(section, "\n")
		sections[heading] = body
	}
	if !strings.Contains(sections["Provisional types"], "[`Provisional`]") {
		t.Errorf("the provisional type is not listed under \"Provisional types\":\n%s", page)
	}
	if !strings.Contains(sections["Frozen values"], "[`Frozen`]") {
		t.Errorf("the fixture's frozen type is not under \"Frozen values\", so the test proves nothing:\n%s", page)
	}
	for _, heading := range []string{"Frozen seams", "Frozen values", "Downstream load coverage"} {
		body, ok := sections[heading]
		if !ok {
			t.Errorf("the page has no %q section", heading)
		}
		if strings.Contains(body, "`Provisional`") {
			t.Errorf("%q lists the provisional type:\n%s", heading, body)
		}
	}
}

// frozenSignatures renders the shape of every frozen type in the package at dir,
// one member per line, with every comment and parameter name left out: those
// can change without breaking a caller, and a pin that moved with them would be
// regenerated by reflex.
func frozenSignatures(dir string) ([]byte, error) {
	fset := token.NewFileSet()
	files, err := parsePackage(fset, dir)
	if err != nil {
		return nil, err
	}

	var order []string
	shapes := map[string][]string{}
	methods := map[string][]string{}
	for _, file := range files {
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.GenDecl:
				if decl.Tok != token.TYPE {
					continue
				}
				for _, spec := range decl.Specs {
					typeSpec, ok := spec.(*ast.TypeSpec)
					if !ok || !typeSpec.Name.IsExported() || !isFrozen(typeDoc(decl, typeSpec)) {
						continue
					}
					order = append(order, typeSpec.Name.Name)
					shapes[typeSpec.Name.Name] = shape(typeSpec)
				}
			case *ast.FuncDecl:
				if decl.Recv == nil || len(decl.Recv.List) != 1 {
					continue
				}
				recv := decl.Recv.List[0].Type
				base := recv
				if star, ok := base.(*ast.StarExpr); ok {
					base = star.X
				}
				if ident, ok := base.(*ast.Ident); ok {
					methods[ident.Name] = append(methods[ident.Name], fmt.Sprintf("func (%s) %s%s",
						types.ExprString(recv), decl.Name.Name, signature(decl.Type)))
				}
			}
		}
	}

	var out strings.Builder
	for _, name := range order {
		slices.Sort(methods[name])
		fmt.Fprintf(&out, "%s\n", shapes[name][0])
		for _, member := range slices.Concat(shapes[name][1:], methods[name]) {
			fmt.Fprintf(&out, "\t%s\n", member)
		}
		out.WriteString("\n")
	}
	return []byte(out.String()), nil
}

// shape is a type's header line followed by its fields or interface members, in
// declaration order.
func shape(spec *ast.TypeSpec) []string {
	header := "type " + spec.Name.Name
	if spec.TypeParams != nil {
		header += "[" + fieldTypes(spec.TypeParams) + "]"
	}
	if spec.Assign.IsValid() {
		header += " ="
	}

	switch typed := spec.Type.(type) {
	case *ast.StructType:
		lines := []string{header + " struct"}
		for _, field := range typed.Fields.List {
			member := types.ExprString(field.Type)
			if field.Tag != nil {
				member += " " + field.Tag.Value
			}
			if len(field.Names) == 0 {
				lines = append(lines, member) // embedded
			}
			for _, name := range field.Names {
				lines = append(lines, name.Name+" "+member)
			}
		}
		return lines
	case *ast.InterfaceType:
		lines := []string{header + " interface"}
		for _, field := range typed.Methods.List {
			if len(field.Names) == 0 {
				lines = append(lines, types.ExprString(field.Type)) // embedded
				continue
			}
			for _, name := range field.Names {
				lines = append(lines, name.Name+signature(field.Type.(*ast.FuncType)))
			}
		}
		return lines
	case *ast.FuncType:
		return []string{header + " func" + signature(typed)}
	default:
		return []string{header + " " + types.ExprString(spec.Type)}
	}
}

// signature renders a function type's parameters and results as types only.
func signature(fn *ast.FuncType) string {
	sig := "(" + fieldTypes(fn.Params) + ")"
	switch results := fieldTypes(fn.Results); {
	case results == "":
	case strings.Contains(results, ", "):
		sig += " (" + results + ")"
	default:
		sig += " " + results
	}
	return sig
}

// fieldTypes lists a field list's types, one per name, without the names.
func fieldTypes(list *ast.FieldList) string {
	if list == nil {
		return ""
	}
	var parts []string
	for _, field := range list.List {
		for range max(1, len(field.Names)) {
			parts = append(parts, types.ExprString(field.Type))
		}
	}
	return strings.Join(parts, ", ")
}

// isFrozen reports whether a doc comment declares Stability: frozen. A
// provisional type is not, so it is outside the pin and may change without
// regenerating it.
func isFrozen(doc string) bool {
	declared, ok := sectionAfter(doc, stabilityMarker)
	return ok && strings.Fields(declared)[0] == frozenValue
}

// typeDoc is a type's doc comment. A lone type declaration carries it on the
// GenDecl; one inside a type ( ... ) block carries it on the TypeSpec.
func typeDoc(gen *ast.GenDecl, spec *ast.TypeSpec) string {
	doc := spec.Doc
	if doc == nil && len(gen.Specs) == 1 {
		doc = gen.Doc
	}
	return doc.Text()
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
				"`go get github.com/Eyevinn/open-origin/pkg/api` pulls no transitive dependency (NFR-10)",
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
				if problem := checkStability(typeSpec.Name.Name, typeDoc(gen, typeSpec)); problem != "" {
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
			"  every type in pkg/api is frozen or provisional, with a %q trace", name, tracedBy)
	}

	declared, ok := sectionAfter(doc, stabilityMarker)
	if !ok {
		return fmt.Sprintf("exported type %s does not declare %q;\n"+
			"  add \"Stability: frozen\" to its doc comment (NFR-11)", name, stabilityMarker)
	}

	switch value := strings.Fields(declared)[0]; value {
	case frozenValue, provisionalValue:
		trace, ok := sectionAfter(doc, tracedBy)
		if !ok {
			return fmt.Sprintf("%s type %s has no %q paragraph;\n"+
				"  a %s type records which downstream requirements its shape was tested against",
				value, name, tracedBy, value)
		}
		if !namesRequirement(trace) {
			return fmt.Sprintf("%s type %s names no requirement ID under %q;\n"+
				"  cite the loads it was designed against (OUT-4, MEDIA-1, ARC-1, ...); ADR references alone\n"+
				"  say which decision produced it, not which load it survives",
				value, name, tracedBy)
		}
	default:
		return fmt.Sprintf("exported type %s declares Stability: %s;\n"+
			"  the values are %q and %q, the second for a type a later milestone may still reshape (NFR-11)",
			name, value, frozenValue, provisionalValue)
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
