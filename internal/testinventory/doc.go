// Package testinventory owns the AST scan of the test suite that both this
// package's own self-tests and hack/testinventory.go's generator read from: for
// every package that carries at least one _test.go file, the tier each test file
// falls in (mirror, concern, or helper-only), that file's header and its first
// sentence, its sentence-named Test*/Fuzz*/Benchmark* functions, build tags such
// as live, cross-package string references into another package's testdata, and
// duplicate test basenames across packages together with which sibling package
// paths each one's header names and which it is still missing.
//
// It does not own the generated document itself. hack/testinventory.go renders
// docs/test-inventory.md from what Scan and Violations report, and it is a
// //go:build ignore program for the same reason pkg/api/gen.go is one: a file
// excluded from every build cannot leak a rendering dependency into a package
// that is imported for its scan alone. This package also does not own the
// layout convention's prose — mirror/concern/helper definitions, sentence-style
// naming, when header lore is load-bearing — which stays in docs/testing.md.
//
// **/testdata/** is out of scope for the walk both Scan and hack/testinventory.go
// perform. The go tool itself ignores a directory named testdata, and the trees
// under internal/testdata/ and under this package's own testdata/ are fixture
// trees for other checkers, or for this one, and not tests of the product — a
// walk that descended into them would report its own lookalike fixtures as
// duplicates of the ones internal/charter_test.go, internal/fixtureclaims_test.go
// and internal/fuzztargets_test.go already commit. Saying so here, once, is
// cheaper than discovering it through a failing gate; Scan therefore accepts a
// fixture tree only when a caller points it there directly, never through the
// module-wide walk.
//
// Governed by: NFR-5; the M1 test-improvements proposal
// (28-proposal-test-improvements.md, Phase 8).
//
// Vocabulary (CONTEXT.md): this package names no domain noun of its own —
// "mirror", "concern", "helper-only" and "header" describe the test suite's own
// layout, not a media concept, so no CONTEXT.md *avoid* list constrains them.
// Where a package path or an identifier it reports happens to name a governed
// word (an "Interval", a "Configuration"), it is reporting the source's own
// choice, never making one.
package testinventory
