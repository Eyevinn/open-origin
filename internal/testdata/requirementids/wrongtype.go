// Package wrongtype declares notRequirements, but its initializer is a
// function call rather than a []string composite literal. A grep for the
// identifier would find it; the AST extractor must not, because a value the
// extractor cannot read cannot be compared, and comparing it as if it were
// empty would be the same vacuous pass the other fixtures in this directory
// guard against.
package wrongtype

func buildExclusions() []string { return []string{"ADR", "RFC"} }

var notRequirements = buildExclusions()
