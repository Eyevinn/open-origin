package testinventory

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// This file tests the scanner against two different kinds of input, and the
// split is the thing to understand before adding to it. The fixture-tree tests
// point Scan at a small committed tree under testdata/inventory/ that was
// written to be wrong in exactly one way, so a failure names the rule that
// broke. The real-tree tests point Scan at the actual module and assert
// snapshots of it — the duplicate-basename set, the testdata exclusion, the
// cross-package references — so the scanner cannot drift from the tree it
// exists to describe. Fixture trees prove the rules; the real tree proves the
// rules still describe this repository.
//
// A real-tree snapshot costs one edit whenever the tree legitimately grows, and
// that is the point rather than the price: the edit is where someone decides
// whether a new duplicate basename or a new cross-package fixture read was
// intended. This file crossing the 500-line threshold and being told to write
// this header is the same mechanism reporting on itself.

// moduleRoot is where the real-tree tests below point Scan. It is two levels up
// from this package because this package lives at internal/testinventory, the
// same depth-from-root reasoning internal/fuzztargets_test.go's moduleRoot
// constant states for its own walk.
const moduleRoot = "../.."

// TestTheWalkFindsTheRealTreeWithoutError is the "the walk isn't broken, not the
// tree" check every AST meta-test in this module makes before asserting
// anything more specific: without it, Scan could degrade to "finds nothing" and
// every test below would vacuously pass.
func TestTheWalkFindsTheRealTreeWithoutError(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}
	if len(inv.Packages) < 20 {
		t.Fatalf("found %d packages, want at least 20; the walk is broken, not the tree", len(inv.Packages))
	}
}

// TestTheRealTreeExcludesTestdataFromTheWalk is design decision 1: **/testdata/**
// never reaches Scan through the module-wide walk, so
// internal/testdata/fuzzenum/lookalikes_test.go and
// internal/testdata/fixtureclaims/lookalikes_test.go — fixture trees for other
// checkers, not tests of the product — must not appear as a tenth duplicate
// basename group.
func TestTheRealTreeExcludesTestdataFromTheWalk(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}
	for _, pkg := range inv.Packages {
		if strings.Contains(pkg.Path, "testdata") {
			t.Errorf("Scan reported %s, a path under testdata; the walk must skip it", pkg.Path)
		}
	}
	for _, d := range inv.Duplicates {
		if d.Basename == "lookalikes_test.go" {
			t.Errorf("lookalikes_test.go was reported as a duplicate basename; "+
				"its two copies live under internal/testdata/ and are out of scope: %v", d.Packages)
		}
	}
}

// TestTheRealTreeHasTheKnownDuplicateBasenames is the whole-list comparison
// internal/fuzztargets_test.go's own comment argues for: ten basenames, not
// three, each with its exact sibling set. This is also the migration list
// docs/testing.md's later phase needs, read straight from the scanner instead
// of re-derived by hand.
//
// It is a snapshot, and a snapshot of a growing tree earns its keep only if it
// fails when the tree grows. It did: consolidating three copies of the
// goroutine settle-poll into internal/testsupport added a tenth group, and this
// test named it — new group, exact sibling set — before the generated document
// or any header was touched. The cost is one edit per new duplicate basename,
// and the edit is the moment someone decides whether the new sibling pair is
// intentional.
func TestTheRealTreeHasTheKnownDuplicateBasenames(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}

	want := map[string][]string{
		"bitrate_test.go":     {"internal/output", "internal/timeline"},
		"goroutines_test.go":  {"internal/hub", "internal/testsupport"},
		"ladder_test.go":      {"internal/channel", "internal/dash"},
		"null_test.go":        {"internal/demux", "internal/ingest", "internal/packager"},
		"pace_test.go":        {"internal/channel", "internal/timing"},
		"reanchor_test.go":    {"internal/channel", "internal/timing"},
		"reclaim_test.go":     {"cmd/fluxpackr", "internal/store"},
		"reconfigure_test.go": {"internal/channel", "internal/dash", "internal/hls", "internal/output"},
		"reorder_test.go":     {"internal/ingest", "internal/packager"},
		"retention_test.go":   {"internal/dash", "internal/hls", "internal/output", "internal/store"},
		"spill_test.go":       {"internal/config", "internal/store"},
	}

	got := map[string][]string{}
	for _, d := range inv.Duplicates {
		got[d.Basename] = d.Packages
	}

	if len(got) != len(want) {
		t.Errorf("found %d duplicate basenames, want %d: got %v", len(got), len(want), sortedKeys(got))
	}
	for basename, wantSiblings := range want {
		gotSiblings, ok := got[basename]
		if !ok {
			t.Errorf("%s was not reported as a duplicate basename", basename)
			continue
		}
		if !slices.Equal(gotSiblings, wantSiblings) {
			t.Errorf("%s siblings = %v, want %v", basename, gotSiblings, wantSiblings)
		}
	}
	for basename := range got {
		if _, ok := want[basename]; !ok {
			t.Errorf("%s was reported as a duplicate basename unexpectedly: %v", basename, got[basename])
		}
	}
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// TestTheRealTreeReportsLiveBuildTaggedFiles is §8.1's explicit success
// criterion: internal/live is full of //go:build live files, and they must
// appear in the inventory.
func TestTheRealTreeReportsLiveBuildTaggedFiles(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}

	var live Package
	found := false
	for _, pkg := range inv.Packages {
		if pkg.Path == "internal/live" {
			live = pkg
			found = true
			break
		}
	}
	if !found {
		t.Fatal("internal/live was not reported as a package")
	}

	tagged := map[string][]string{}
	for _, f := range live.Files {
		if len(f.BuildTags) > 0 {
			tagged[f.Base] = f.BuildTags
		}
	}
	if len(tagged) < 10 {
		t.Errorf("found %d build-tagged files under internal/live, want at least 10 (the tree has 12): %v",
			len(tagged), sortedKeys(tagged))
	}
	if tags, ok := tagged["smoke_live_test.go"]; !ok || !slices.Contains(tags, "live") {
		t.Errorf("smoke_live_test.go's build tags = %v, want to contain \"live\"", tags)
	}
	if tags, ok := tagged["macos_live_test.go"]; !ok || !slices.Contains(tags, "live && darwin") {
		t.Errorf("macos_live_test.go's build tags = %v, want to contain \"live && darwin\"", tags)
	}
}

// TestTheRealTreeFindsTheThreeChannelTestdataReferencesAndExcludesTheComment is
// the false-positive trap: four files mention channel/testdata, and only three
// are references. internal/packager/fragment.go:46 is production code
// mentioning a fixture in prose, inside a comment — reading string literals
// from the AST rather than grepping is what keeps it out.
func TestTheRealTreeFindsTheThreeChannelTestdataReferencesAndExcludesTheComment(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}

	type want struct {
		pkg, file, target string
	}
	wants := []want{
		{"internal/ingest", "internal/ingest/composite_test.go", "internal/channel"},
		{"internal/demux", "internal/demux/capture_test.go", "internal/channel"},
		{"internal/packager", "internal/packager/reorder_test.go", "internal/channel"},
	}

	for _, w := range wants {
		pkg := findPackage(inv, w.pkg)
		if pkg == nil {
			t.Errorf("%s was not reported as a package", w.pkg)
			continue
		}
		found := false
		for _, ref := range pkg.TestdataRefs {
			if ref.File == w.file && ref.Target == w.target {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: no testdata reference to %s found; refs = %v", w.file, w.target, pkg.TestdataRefs)
		}
	}

	packager := findPackage(inv, "internal/packager")
	if packager == nil {
		t.Fatal("internal/packager was not reported as a package")
	}
	for _, ref := range packager.TestdataRefs {
		if ref.File == "internal/packager/fragment.go" {
			t.Errorf("fragment.go:46's prose comment was reported as a testdata reference: %+v; "+
				"the scanner must read string literals from the AST, never comments", ref)
		}
	}
}

func findPackage(inv Inventory, path string) *Package {
	for i := range inv.Packages {
		if inv.Packages[i].Path == path {
			return &inv.Packages[i]
		}
	}
	return nil
}

// TestTheOversizedStoreMirrorCarriesItsHeader keeps the 500-line threshold
// exercised against the real tree rather than only against fixtures.
// internal/store/memory_test.go is why the threshold exists: 773 lines of
// mirror file that went straight from its import block to const ( with nothing
// explaining how its session, fencing, idempotency and live-reader groups
// relate. It carries a header now, so this test asserts the rule still bites on
// a real file of that shape — a threshold that no live file is above is a
// threshold nobody would notice breaking.
func TestTheOversizedStoreMirrorCarriesItsHeader(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}
	store := findPackage(inv, "internal/store")
	if store == nil {
		t.Fatal("internal/store was not reported as a package")
	}
	var memory *TestFile
	for i := range store.Files {
		if store.Files[i].Base == "memory_test.go" {
			memory = &store.Files[i]
		}
	}
	if memory == nil {
		t.Fatal("internal/store/memory_test.go was not reported")
	}
	if memory.Tier != MirrorFile {
		t.Errorf("memory_test.go tier = %s, want mirror (store/memory.go exists)", memory.Tier)
	}
	if memory.Lines < mirrorHeaderThreshold {
		t.Errorf("memory_test.go has %d lines, want at least %d", memory.Lines, mirrorHeaderThreshold)
	}
	if !memory.HasHeader {
		t.Error("memory_test.go has no header; a mirror file this far above the threshold is " +
			"exactly what the rule is for")
	}
}

// TestTheSuiteOwesNoHeaderOrSiblingReference is the rule's gate, and it is an
// ordinary Go test for the same reason internal/charter_test.go is one: it then
// runs inside make check without the Makefile having to know it exists, and it
// fails naming the file and the reason.
//
// This is deliberately not left to make test-inventory-check. That target
// compares the committed docs/test-inventory.md against a fresh scan, which is
// the right shape for staleness — it is api-freeze's shape — but it is the
// wrong shape for a convention: deleting a header would make the document
// stale, and the obvious way to make a stale document green again is to
// regenerate it, which would bless the deletion instead of rejecting it. A
// gate whose failure is resolved by re-recording the violation is the vacuous
// gate this repository already learned to distrust once (docs/verification-
// methods.md, method 2). So staleness and compliance are two mechanisms that
// fail for two reasons, and only this one can be silenced by fixing the file.
func TestTheSuiteOwesNoHeaderOrSiblingReference(t *testing.T) {
	inv, err := Scan(moduleRoot)
	if err != nil {
		t.Fatalf("scanning the module root: %v", err)
	}
	violations := Violations(inv)
	if len(violations) == 0 {
		return
	}
	files := "test files owe"
	if len(violations) == 1 {
		files = "test file owes"
	}
	t.Errorf("%d %s a header or a sibling reference; docs/testing.md states the convention:\n  %s",
		len(violations), files, strings.Join(violations, "\n  "))
}

// TestTheHeaderAndSiblingRuleRejectsEachWayOfBreakingIt runs Violations over
// fixture trees that each break the convention one way: a file with no header
// at all (both a concern file and an oversized mirror file), a package doc
// comment that satisfies only the one file carrying it, a duplicate basename
// whose header omits a sibling, and — proven by what it does *not* report —
// the false-positive trap using the real fragment.go/reorder_test.go shape as
// its own fixture rather than inventing one.
func TestTheHeaderAndSiblingRuleRejectsEachWayOfBreakingIt(t *testing.T) {
	t.Run("no-header", func(t *testing.T) {
		inv := scanFixture(t, "no-header")
		violations := Violations(inv)

		wantConcern := "concernpkg/concern_test.go: requires a header (concern file) but has none"
		wantMirror := "mirrorpkg/big_test.go: requires a header (mirror file, "
		if !slices.Contains(violations, wantConcern) {
			t.Errorf("violations did not contain %q; got:\n  %s", wantConcern, strings.Join(violations, "\n  "))
		}
		if !slices.ContainsFunc(violations, func(v string) bool { return strings.HasPrefix(v, wantMirror) }) {
			t.Errorf("violations did not contain a message starting %q; got:\n  %s",
				wantMirror, strings.Join(violations, "\n  "))
		}
		if len(violations) != 2 {
			t.Errorf("got %d violations, want exactly 2: %v", len(violations), violations)
		}
	})

	// package-doc-header mirrors the real internal_test shape: alpha_test.go,
	// beta_test.go and gamma_test.go all declare "package widgets", the same
	// way internal/charter_test.go, internal/fixtureclaims_test.go and
	// internal/fuzztargets_test.go all declare "package internal_test". Only
	// alpha_test.go carries the package doc comment; go/parser attaches it to
	// at most one file, so beta and gamma must still owe their own header —
	// this is the property that keeps the rule honest rather than a loophole
	// that lets one header cover a whole package.
	t.Run("package-doc-header", func(t *testing.T) {
		inv := scanFixture(t, "package-doc-header")
		violations := Violations(inv)

		widgets := findPackage(inv, "widgets")
		if widgets == nil {
			t.Fatal("widgets was not reported as a package")
		}
		var alpha, beta, gamma *TestFile
		for i := range widgets.Files {
			switch widgets.Files[i].Base {
			case "alpha_test.go":
				alpha = &widgets.Files[i]
			case "beta_test.go":
				beta = &widgets.Files[i]
			case "gamma_test.go":
				gamma = &widgets.Files[i]
			}
		}
		if alpha == nil || beta == nil || gamma == nil {
			t.Fatalf("did not find all three files: alpha=%v beta=%v gamma=%v", alpha, beta, gamma)
		}
		if !alpha.HasHeader {
			t.Error("alpha_test.go was reported as having no header; its package doc comment must satisfy the rule")
		}
		wantSentence := `Package widgets holds three files that all declare "package widgets",` +
			" mirroring the real internal_test shape."
		if alpha.HeaderFirstSentence != wantSentence {
			t.Errorf("alpha_test.go header first sentence = %q, want %q", alpha.HeaderFirstSentence, wantSentence)
		}
		if beta.HasHeader {
			t.Error("beta_test.go was reported as having a header; alpha's package doc must not satisfy it too")
		}
		if gamma.HasHeader {
			t.Error("gamma_test.go was reported as having a header; alpha's package doc must not satisfy it too")
		}

		wantBeta := "widgets/beta_test.go: requires a header (concern file) but has none"
		wantGamma := "widgets/gamma_test.go: requires a header (concern file) but has none"
		if !slices.Contains(violations, wantBeta) {
			t.Errorf("violations did not contain %q; got:\n  %s", wantBeta, strings.Join(violations, "\n  "))
		}
		if !slices.Contains(violations, wantGamma) {
			t.Errorf("violations did not contain %q; got:\n  %s", wantGamma, strings.Join(violations, "\n  "))
		}
		if len(violations) != 2 {
			t.Errorf("got %d violations, want exactly 2 (alpha's package doc must clear its own header): %v",
				len(violations), violations)
		}
	})

	t.Run("no-sibling-reference", func(t *testing.T) {
		inv := scanFixture(t, "no-sibling-reference")
		violations := Violations(inv)

		want := "alpha/shared_test.go: header does not name sibling beta (shared basename shared_test.go)"
		if !slices.Contains(violations, want) {
			t.Errorf("violations did not contain %q; got:\n  %s", want, strings.Join(violations, "\n  "))
		}
		if len(violations) != 1 {
			t.Errorf("got %d violations, want exactly 1 (beta's header does name alpha): %v", len(violations), violations)
		}
	})

	t.Run("false-reference", func(t *testing.T) {
		inv := scanFixture(t, "false-reference")
		violations := Violations(inv)
		if len(violations) != 0 {
			t.Errorf("got %d violations, want 0: %v", len(violations), violations)
		}

		thispkg := findPackage(inv, "thispkg")
		if thispkg == nil {
			t.Fatal("thispkg was not reported as a package")
		}
		if len(thispkg.TestdataRefs) != 1 {
			t.Fatalf("got %d testdata references, want exactly 1: %+v", len(thispkg.TestdataRefs), thispkg.TestdataRefs)
		}
		ref := thispkg.TestdataRefs[0]
		if ref.File != "thispkg/real_test.go" || ref.Target != "otherpkg" {
			t.Errorf("reference = %+v, want File=thispkg/real_test.go Target=otherpkg", ref)
		}
		for _, ref := range thispkg.TestdataRefs {
			if ref.File == "thispkg/prod.go" {
				t.Errorf("prod.go's comment was reported as a reference: %+v", ref)
			}
		}
	})

	t.Run("compliant", func(t *testing.T) {
		inv := scanFixture(t, "compliant")
		violations := Violations(inv)
		if len(violations) != 0 {
			t.Errorf("the compliant fixture was reported non-compliant: %v", violations)
		}

		alpha := findPackage(inv, "alpha")
		if alpha == nil {
			t.Fatal("alpha was not reported as a package")
		}
		var helper, thing *TestFile
		for i := range alpha.Files {
			switch alpha.Files[i].Base {
			case "helper_test.go":
				helper = &alpha.Files[i]
			case "thing_test.go":
				thing = &alpha.Files[i]
			}
		}
		if helper == nil {
			t.Fatal("alpha/helper_test.go was not reported")
		}
		if helper.Tier != HelperOnly {
			t.Errorf("helper_test.go tier = %s, want helper-only", helper.Tier)
		}
		if len(helper.TestFuncs) != 0 {
			t.Errorf("helper_test.go TestFuncs = %v, want none: the method and the unexported "+
				"lookalike must both be excluded", helper.TestFuncs)
		}
		if thing == nil {
			t.Fatal("alpha/thing_test.go was not reported")
		}
		if thing.Tier != MirrorFile {
			t.Errorf("thing_test.go tier = %s, want mirror", thing.Tier)
		}

		beta := findPackage(inv, "beta")
		if beta == nil {
			t.Fatal("beta was not reported as a package")
		}
		var fixture *TestFile
		for i := range beta.Files {
			if beta.Files[i].Base == "fixture_test.go" {
				fixture = &beta.Files[i]
			}
		}
		if fixture == nil {
			t.Fatal("beta/fixture_test.go was not reported")
		}
		// Built by concatenation, not as one literal, so this assertion's own
		// expected value does not itself look like a cross-package testdata
		// reference when this file is scanned as part of the real tree.
		wantLiteral := "../alpha/testdata" + "/sample.fixture"
		wantRef := TestdataRef{File: "beta/fixture_test.go", Literal: wantLiteral, Target: "alpha"}
		if !slices.Contains(beta.TestdataRefs, wantRef) {
			t.Errorf("beta's testdata references = %+v, want to contain %+v", beta.TestdataRefs, wantRef)
		}
		if len(beta.TestdataRefs) != 1 {
			t.Errorf("beta's testdata references = %+v, want exactly 1 (the decoy prose must not be counted)",
				beta.TestdataRefs)
		}

		gamma := findPackage(inv, "gamma")
		if gamma == nil {
			t.Fatal("gamma was not reported as a package")
		}
		var liveFile *TestFile
		for i := range gamma.Files {
			if gamma.Files[i].Base == "live_test.go" {
				liveFile = &gamma.Files[i]
			}
		}
		if liveFile == nil {
			t.Fatal("gamma/live_test.go was not reported")
		}
		if !slices.Contains(liveFile.BuildTags, "live") {
			t.Errorf("live_test.go build tags = %v, want to contain \"live\"", liveFile.BuildTags)
		}
	})
}

// scanFixture points Scan at one of this package's own fixture trees. It is
// never reachable from the module-wide walk above — root is always this
// package's own testdata/inventory/<case>, passed explicitly — which is what
// design decision 1 requires: a fixture tree is only in scope when a test
// points the scanner at it directly.
func scanFixture(t *testing.T, name string) Inventory {
	t.Helper()
	inv, err := Scan(filepath.Join("testdata", "inventory", name))
	if err != nil {
		t.Fatalf("scanning the %s fixture: %v", name, err)
	}
	return inv
}
