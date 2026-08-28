// Package different declares a genuinely smaller exclusion vocabulary than
// canonicala.go and canonicalb.go, so the self-test has a pair the extractor
// must report as unequal, not merely a pair it must report as equal.
package different

var notRequirements = []string{"ADR", "RFC"}
