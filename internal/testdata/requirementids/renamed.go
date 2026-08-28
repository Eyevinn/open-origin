// Package renamed declares the exclusion list under a different identifier.
// A text search for "notRequirements" would miss this file entirely, which
// is the point: the extractor must fail loudly on the renamed variable
// instead of silently reporting an empty list.
package renamed

var notReqs = []string{"ADR", "RFC"}
