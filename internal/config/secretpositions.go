package config

import "strings"

// SecretRefPositions is every #SecretRef position the compiled schema has, as a
// dotted path with "*" for a name the operator chooses (a channel, a template,
// an input) — the list dev-613's redaction is held against, from the same walk.
//
// It is exported for the composition root's guard (dev-641): a node reads some of
// these at start and refuses to start over one it cannot read, and a running
// node has to refuse a generation over the same ones, so cmd/open-origin's test
// classifies every position this returns. A #SecretRef added to the schema
// appears here and fails that test until someone says what a start and a live
// generation do with it; one added past the walk's bound fails
// TestTheSchemaWalkReachesEveryValueOfConfig until the bound is raised.
func SecretRefPositions() []string {
	var out []string
	for _, position := range secretRefPositions() {
		out = append(out, strings.Join(position, "."))
	}
	return out
}
