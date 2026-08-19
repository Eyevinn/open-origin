// Package fixture is a freeze-convention fixture: it lives under testdata/, so
// the Go tool never builds it, and the checker in freeze_test.go reads it as
// source. This one follows the convention and must produce no violations.
package fixture

// Frozen is a well-formed frozen type.
//
// Stability: frozen
//
// Designed against: OUT-4 (chunk-append + segment-complete), ADR-0004.
type Frozen struct{}

// Provisional is a well-formed provisional type.
//
// Stability: provisional
//
// Refactor budget: the TRANS milestone — the byte/raw-frame boundary is
// unresolved until a real backend exists.
type Provisional interface{ Do() }

// grouped declarations carry their doc on each spec.
type (
	// Grouped is declared inside a block, so its doc hangs off the spec rather
	// than off the declaration.
	//
	// Stability: frozen
	//
	// Designed against: ARC-1 (tiered store).
	Grouped string

	unexported string
)
