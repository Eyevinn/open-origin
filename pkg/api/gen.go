//go:build ignore

// Command gen renders docs/internal/interface-freeze.md from the doc comments in
// pkg/api. It is the publishing half of NFR-11's freeze discipline: freeze_test
// enforces that every exported type declares its stability, and this turns those
// declarations into one page a reviewer can read without opening the source.
//
// The table is generated rather than written so it cannot become a second source
// of truth. A hand-maintained one drifts the first time a signature changes
// without the doc being opened, which is the failure mode the whole convention
// exists to prevent; `make check` fails when the committed file no longer
// matches what the comments say.
//
// It lives behind a build tag rather than in a package of its own so that the
// generator sits beside what it reads — and so that pkg/api's stdlib-only rule
// is untouched by it: an ignored file is in no package's build, so nothing here
// can add an import to the contract set.
//
// Usage:
//
//	go run gen.go            # rewrite the table (what go:generate runs)
//	go run gen.go -check     # fail if the committed table is stale
package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/doc"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	stabilityMarker = "Stability:"
	tracedBy        = "Designed against:"

	frozen      = "frozen"
	provisional = "provisional"
)

// requirementID matches a corpus requirement ID, and notRequirements are the
// families that match the same shape without being one. ADR is excluded because
// naming the decision that produced an interface is not evidence about the load
// it survives; the rest are standards a trace legitimately cites in prose. This
// is the same rule freeze_test.go applies, and the two must agree — a trace that
// satisfies the gate has to appear in the table it publishes.
var (
	requirementID   = regexp.MustCompile(`\b([A-Z][A-Z0-9]{1,7})-\d{1,4}\b`)
	notRequirements = []string{"ADR", "AES", "CEA", "CTA", "EN", "ISO", "RFC", "SCTE"}
)

// loadList is NFR-11's downstream load list: the pressures the frozen seams were
// supposed to be designed against, and the requirement IDs each one is spelled
// as in the corpus. The labels and IDs are editorial; which contracts appear
// against them is derived from the doc comments, so a seam that stops citing a
// load drops out of this table on the next generation.
var loadList = []struct {
	Load         string
	Requirements []string
}{
	{"Low latency: chunk-granular publication and chunked transfer", []string{"OUT-3", "PKG-9", "PKG-10"}},
	{"Multi-period boundaries: ad breaks, key rotation, re-anchor", []string{"AD-3", "AD-10", "AD-12", "DRM-6", "TIME-8"}},
	{"Multi-track: ABR ladders and rendition grouping", []string{"PKG-7", "MEDIA-3"}},
	{"Segment removal under ring eviction", []string{"OUT-4", "ARC-2"}},
	{"HA fencing and byte-identical output", []string{"HA-3", "HA-4"}},
	{"Archive tiers, keys and harvest", []string{"ARC-1", "ARC-2"}},
	{"Manifest regenerability and the stateless view", []string{"ARC-3", "ARC-4"}},
	{"Ingest runtime events, not just startup errors", []string{"ING-8", "MEDIA-2"}},
	{"One normalized media model across every stage", []string{"MEDIA-1", "MEDIA-4"}},
	{"View-time determinism", []string{"OUT-6", "NFR-5"}},
}

// fileOrder is the order the detail sections appear in: the media model first,
// then the four seams in the order a byte travels through them, then the
// manifest function. Files not named here follow, alphabetically.
var fileOrder = []string{
	"media.go",
	"ingest.go",
	"output.go",
	"store.go",
	"timeline.go",
	"eventcodec.go",
	"timinglock.go",
	"manifest.go",
}

func main() {
	dir := flag.String("dir", ".", "the package directory to read")
	out := flag.String("out", filepath.Join("..", "..", "docs", "internal", "interface-freeze.md"),
		"the file to write")
	check := flag.Bool("check", false, "fail if the file on disk is not what would be written")
	flag.Parse()

	pkg, err := read(*dir)
	if err != nil {
		fail(err)
	}

	rendered := render(pkg)

	if *check {
		committed, readErr := os.ReadFile(*out)
		if readErr != nil {
			fail(fmt.Errorf("reading %s: %w", *out, readErr))
		}
		if !bytes.Equal(committed, rendered) {
			fail(fmt.Errorf("%s is not what pkg/api's doc comments say.\n"+
				"Run `make generate` and commit the result", *out))
		}
		return
	}

	if err := os.WriteFile(*out, rendered, 0o644); err != nil {
		fail(fmt.Errorf("writing %s: %w", *out, err))
	}
}

func fail(err error) {
	fmt.Fprintf(os.Stderr, "interface-freeze: %v\n", err)
	os.Exit(1)
}

// entry is one exported declaration as the table describes it.
type entry struct {
	Name         string
	File         string
	Kind         string
	Stability    string
	Summary      string
	Trace        string
	Requirements []string
	pos          token.Pos
}

// pkgDoc is everything read out of the package.
type pkgDoc struct {
	Types     []entry
	Functions []entry
	Sentinels []entry
	Files     []string
}

// read parses the package's non-test files and hands the collation — which doc
// belongs to which declaration, grouped or lone — to go/doc, keeping only the
// table-building on this side.
func read(dir string) (pkgDoc, error) {
	dirEntries, err := os.ReadDir(dir) // already sorted by filename
	if err != nil {
		return pkgDoc{}, err
	}

	var pkg pkgDoc
	fset := token.NewFileSet()
	var files []*ast.File

	for _, e := range dirEntries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, parseErr := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.ParseComments)
		if parseErr != nil {
			return pkgDoc{}, parseErr
		}
		// The generator itself is in this directory and is in no package's build.
		if ignored(file) {
			continue
		}
		pkg.Files = append(pkg.Files, name)
		files = append(files, file)
	}

	docPkg, err := doc.NewFromFiles(fset, files, "github.com/Eyevinn/open-origin/pkg/api")
	if err != nil {
		return pkgDoc{}, err
	}

	fileOf := func(pos token.Pos) string { return filepath.Base(fset.Position(pos).Filename) }

	for _, typ := range docPkg.Types {
		spec, ok := typ.Decl.Specs[0].(*ast.TypeSpec)
		if !ok || !spec.Name.IsExported() {
			continue
		}
		described := describe(fileOf(spec.Pos()), typ.Name, kind(spec.Type), typ.Doc)
		described.pos = spec.Pos()
		pkg.Types = append(pkg.Types, described)

		// go/doc files a function returning T under T; the table lists it as the
		// package-level function it is.
		pkg.Functions = append(pkg.Functions, funcEntries(fileOf, typ.Funcs)...)
		pkg.Sentinels = append(pkg.Sentinels, sentinelEntries(fileOf, typ.Vars)...)
	}
	pkg.Functions = append(pkg.Functions, funcEntries(fileOf, docPkg.Funcs)...)
	pkg.Sentinels = append(pkg.Sentinels, sentinelEntries(fileOf, docPkg.Vars)...)

	byPosition := func(a, b entry) int {
		if c := byFileOrder(a.File, b.File); c != 0 {
			return c
		}
		return int(a.pos) - int(b.pos)
	}
	slices.SortFunc(pkg.Types, byPosition)
	slices.SortFunc(pkg.Functions, byPosition)
	slices.SortFunc(pkg.Sentinels, byPosition)
	slices.SortStableFunc(pkg.Files, byFileOrder)
	return pkg, nil
}

// funcEntries renders package-level functions as table rows.
func funcEntries(fileOf func(token.Pos) string, funcs []*doc.Func) []entry {
	var out []entry
	for _, fn := range funcs {
		if !token.IsExported(fn.Name) {
			continue
		}
		out = append(out, entry{
			Name:    fn.Name + strings.TrimPrefix(types.ExprString(fn.Decl.Type), "func"),
			File:    fileOf(fn.Decl.Pos()),
			Summary: summary(fn.Doc),
			pos:     fn.Decl.Pos(),
		})
	}
	return out
}

// sentinelEntries keeps the Err values: the part of a var block a caller matches on.
func sentinelEntries(fileOf func(token.Pos) string, vars []*doc.Value) []entry {
	var out []entry
	for _, value := range vars {
		for _, name := range value.Names {
			if !token.IsExported(name) || !strings.HasPrefix(name, "Err") {
				continue
			}
			out = append(out, entry{
				Name:    name,
				File:    fileOf(value.Decl.Pos()),
				Summary: summary(value.Doc),
				pos:     value.Decl.Pos(),
			})
		}
	}
	return out
}

// ignored reports whether a file is excluded from the build, which is how this
// generator excludes itself without knowing its own name.
func ignored(file *ast.File) bool {
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if strings.HasPrefix(comment.Text, "//go:build ignore") {
				return true
			}
		}
	}
	return false
}

// describe turns one type's doc comment into its row.
func describe(file, name, kind, doc string) entry {
	described := entry{Name: name, File: file, Kind: kind, Summary: summary(doc)}

	if declared, ok := paragraph(doc, stabilityMarker); ok {
		described.Stability = strings.Fields(declared)[0]
	}
	if trace, ok := paragraph(doc, tracedBy); ok {
		described.Trace = trace
		described.Requirements = requirements(trace)
	}
	return described
}

// kind names what a type declaration declares, so a reader can tell a seam from
// the values it exchanges without opening the source.
func kind(expr ast.Expr) string {
	switch typed := expr.(type) {
	case *ast.InterfaceType:
		return "interface"
	case *ast.StructType:
		return "struct"
	case *ast.FuncType:
		return "func type"
	case *ast.Ident:
		return typed.Name
	default:
		return "type"
	}
}

// summary is a declaration's first sentence, on one line. The doc comments in
// this package lead with what the type is, so the first sentence is the row.
func summary(doc string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(doc), "\n\n")
	flat := strings.Join(strings.Fields(first), " ")

	// A sentence ends at ". " — not at every period, or "ADR-0004." and
	// "e.g." would truncate the line mid-thought.
	if end := strings.Index(flat, ". "); end >= 0 {
		return flat[:end+1]
	}
	return flat
}

// paragraph returns the marker's paragraph, flattened to one line and stripped
// of the marker itself.
func paragraph(doc, marker string) (string, bool) {
	for _, block := range strings.Split(strings.TrimSpace(doc), "\n\n") {
		flat := strings.Join(strings.Fields(block), " ")
		if !strings.HasPrefix(flat, marker) {
			continue
		}
		text := strings.TrimSpace(strings.TrimPrefix(flat, marker))
		if text == "" {
			return "", false
		}
		return text, true
	}
	return "", false
}

// requirements lists the requirement IDs a trace cites, in first-mention order
// and without repeats.
func requirements(trace string) []string {
	var ids []string
	for _, match := range requirementID.FindAllStringSubmatch(trace, -1) {
		if slices.Contains(notRequirements, match[1]) || slices.Contains(ids, match[0]) {
			continue
		}
		ids = append(ids, match[0])
	}
	return ids
}

func byFileOrder(a, b string) int {
	ai, bi := slices.Index(fileOrder, a), slices.Index(fileOrder, b)
	switch {
	case ai >= 0 && bi >= 0:
		return ai - bi
	case ai >= 0:
		return -1
	case bi >= 0:
		return 1
	default:
		return strings.Compare(a, b)
	}
}

// render writes the page. Nothing here is time- or environment-dependent: the
// same doc comments produce the same bytes, which is what lets `make check`
// compare against the committed file.
func render(pkg pkgDoc) []byte {
	var out strings.Builder

	preamble(&out, pkg)
	frozenTables(&out, pkg)
	provisionalTable(&out, pkg)
	coverage(&out, pkg)
	functions(&out, pkg)
	details(&out, pkg)

	return []byte(out.String())
}

func preamble(out *strings.Builder, pkg pkgDoc) {
	frozenCount, provisionalCount, undeclared := counts(pkg)

	out.WriteString("# The interface freeze\n\n" +
		"Generated from the doc comments in `pkg/api` by `go generate ./pkg/api`.\n" +
		"Do not edit it: run `make generate` and commit the result.\n\n" +
		"This is open-origin's contract set — every type that crosses a component boundary, and\n" +
		"the only surface an external adapter compiles against. It imports the standard library\n" +
		"and nothing else, so `go get github.com/Eyevinn/open-origin/pkg/api` pulls no transitive\n" +
		"dependency.\n\n" +
		"Every type here declares its stability, and `pkg/api/freeze_test.go` fails the build if\n" +
		"one does not. A **frozen** type is designed against the full downstream load rather than\n" +
		"against the happy path. A **provisional** one is a type a later milestone may still\n" +
		"reshape, which NFR-11 allows when it is marked; it is listed in a section of its own and\n" +
		"not counted in the frozen total. Both name the requirements their shape was tested\n" +
		"against, and that list is the evidence: it is reproduced in full further down.\n\n" +
		"What the freeze protects is the shape rather than the spelling. NFR-11 (P1) asks that\n" +
		"these contracts be designed against the full downstream set, so the milestone failure it\n" +
		"names is a frozen type that stops covering the load its trace cites — not an identifier\n" +
		"that changed. The gate a rename meets is\n" +
		"`pkg/api/testdata/TestTheFrozenSignaturesArePinned/signatures.golden`, which pins every\n" +
		"frozen type's name, fields and methods: a rename fails `TestTheFrozenSignaturesArePinned`,\n" +
		"and the golden is regenerated deliberately in the same commit. A provisional type is not\n" +
		"pinned, so it is outside that gate. While nothing outside this repository compiles against\n" +
		"`pkg/api`, a rename is a compile error in the same build plus that regenerated golden,\n" +
		"and costs nothing further; once an external adapter exists it breaks a build this\n" +
		"repository cannot see, and the rule tightens from that day.\n" +
		"**This document is not the rename gate**: it is regenerated from the doc comments, so a\n" +
		"renamed type moves both sides of the comparison `make api-freeze` performs, and that check\n" +
		"stays green.\n\n")

	fmt.Fprintf(out, "**%d frozen", frozenCount)
	if provisionalCount > 0 {
		fmt.Fprintf(out, " · %d provisional", provisionalCount)
	}
	if undeclared > 0 {
		fmt.Fprintf(out, " · %d undeclared", undeclared)
	}
	out.WriteString("**\n")
}

func counts(pkg pkgDoc) (frozenCount, provisionalCount, undeclared int) {
	for _, described := range pkg.Types {
		switch described.Stability {
		case frozen:
			frozenCount++
		case provisional:
			provisionalCount++
		default:
			undeclared++
		}
	}
	return frozenCount, provisionalCount, undeclared
}

// frozenTables lists the frozen surface in two parts, because "which seams are
// frozen" and "which values do they exchange" are different questions and the
// first one has four load-bearing answers.
func frozenTables(out *strings.Builder, pkg pkgDoc) {
	seams := selected(pkg.Types, func(e entry) bool { return e.Stability == frozen && e.Kind == "interface" })
	values := selected(pkg.Types, func(e entry) bool { return e.Stability == frozen && e.Kind != "interface" })

	out.WriteString("\n## Frozen seams\n\n" +
		"The behaviour contracts: an implementation of one of these can live outside this\n" +
		"repository. NFR-11 names four load-bearing ones — the ingest contract, the writer, the\n" +
		"store, and the timeline — and each appears here with the companions it hands out: a\n" +
		"write session, a segment writer, an appender. A companion is part of\n" +
		"its seam's contract rather than a fifth freeze, which is why it carries the same trace.\n\n")
	table(out, "Seam", seams)

	out.WriteString("\n## Frozen values\n\n" +
		"What the seams exchange. These are frozen for the same reason the seams are: a changed\n" +
		"field is a changed call, and a value that crosses a frozen boundary is part of it.\n\n")
	table(out, "Type", values)
}

// provisionalTable lists the types outside the freeze. The section is written
// when it is empty too, so the page states the rule whether or not anything is
// using it.
func provisionalTable(out *strings.Builder, pkg pkgDoc) {
	entries := selected(pkg.Types, func(e entry) bool { return e.Stability == provisional })

	out.WriteString("\n## Provisional types\n\n" +
		"Types a later milestone may still reshape. Each carries a trace as a frozen type does,\n" +
		"but none is counted in the frozen total, pinned in `signatures.golden` or covered by the\n" +
		"rename gate, so changing one regenerates nothing. Freezing one changes its marker and\n" +
		"regenerates the pin in the same commit.\n\n")
	if len(entries) == 0 {
		out.WriteString("None: every type in `pkg/api` is frozen.\n")
		return
	}
	table(out, "Type", entries)
}

func table(out *strings.Builder, heading string, entries []entry) {
	fmt.Fprintf(out, "| %s | Kind | Designed against |\n|---|---|---|\n", heading)
	for _, described := range entries {
		fmt.Fprintf(out, "| [`%s`](#%s) | %s | %s |\n",
			described.Name, anchor(described.Name), described.Kind,
			strings.Join(described.Requirements, ", "))
	}
}

// coverage inverts the traces: for each of NFR-11's downstream loads, which
// frozen contracts claim to have been designed against it. A load with no
// contracts against it is the interesting row — it says the freeze covered
// something else.
func coverage(out *strings.Builder, pkg pkgDoc) {
	out.WriteString("\n## Downstream load coverage\n\n" +
		"NFR-11's bet is that these interfaces survive the loads that arrive in M1 through the\n" +
		"HA milestone. This table is that bet, inverted: each load, and the frozen contracts\n" +
		"whose traces name it. It is derived from the same doc comments, so a contract that\n" +
		"stops citing a load leaves this table on the next generation, and a load with no\n" +
		"contracts against it says the freeze covered something else.\n\n" +
		"| Downstream load | Requirements | Seams designed against it | Values |\n|---|---|---|---|\n")

	for _, load := range loadList {
		var seams, values []string
		for _, described := range pkg.Types {
			if described.Stability != frozen || !citesAny(described.Requirements, load.Requirements) {
				continue
			}
			if described.Kind == "interface" {
				seams = append(seams, "`"+described.Name+"`")
			} else {
				values = append(values, "`"+described.Name+"`")
			}
		}

		fmt.Fprintf(out, "| %s | %s | %s | %s |\n", load.Load, strings.Join(load.Requirements, ", "),
			listOrNone(seams), listOrNone(values))
	}
}

func citesAny(cited, wanted []string) bool {
	for _, id := range wanted {
		if slices.Contains(cited, id) {
			return true
		}
	}
	return false
}

func listOrNone(names []string) string {
	if len(names) == 0 {
		return "**none**"
	}
	return strings.Join(names, ", ")
}

func functions(out *strings.Builder, pkg pkgDoc) {
	out.WriteString("\n## Functions and sentinels\n\n" +
		"The package's own behaviour: the event codec every timeline backend uses instead of\n" +
		"writing a discriminated unmarshaler, the manifest dispatcher, the Timing-lock\n" +
		"projection, and the errors a caller matches on.\n\n| Name | Summary |\n|---|---|\n")

	for _, described := range pkg.Functions {
		fmt.Fprintf(out, "| `%s` | %s |\n", described.Name, cell(described.Summary))
	}
	for _, described := range pkg.Sentinels {
		fmt.Fprintf(out, "| `%s` | %s |\n", described.Name, cell(described.Summary))
	}
}

// details is the part a reviewer reads end to end: every type, what it is, and
// the whole of its trace — so the page can be defended against the load list
// without opening the TDD.
func details(out *strings.Builder, pkg pkgDoc) {
	out.WriteString("\n## Every contract, in detail\n")

	for _, file := range pkg.Files {
		entries := selected(pkg.Types, func(e entry) bool { return e.File == file })
		if len(entries) == 0 {
			continue
		}

		fmt.Fprintf(out, "\n### %s\n", file)
		for _, described := range entries {
			fmt.Fprintf(out, "\n#### %s\n\n_%s, %s._ %s\n",
				described.Name, described.Kind, posture(described.Stability), described.Summary)

			if described.Trace != "" {
				fmt.Fprintf(out, "\n**Designed against:** %s\n", described.Trace)
			}
		}
	}
}

func posture(stability string) string {
	if stability == "" {
		return "**stability undeclared**"
	}
	return stability
}

// anchor is GitHub's heading anchor for a detail section.
func anchor(name string) string { return strings.ToLower(name) }

// cell makes a string safe to sit in a table cell.
func cell(text string) string { return strings.ReplaceAll(text, "|", "\\|") }

func selected(entries []entry, keep func(entry) bool) []entry {
	var kept []entry
	for _, described := range entries {
		if keep(described) {
			kept = append(kept, described)
		}
	}
	return kept
}
