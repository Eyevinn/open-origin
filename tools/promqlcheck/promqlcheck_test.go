// Package promqlcheck reads the queries the node's series routes send with
// Prometheus's own parser (MON-16, dev-1645).
//
// It is in the tools' module and not in internal/monitor because the parser
// brings the Prometheus module and what that requires, none of it the node's.
// internal/monitor writes the queries, and the labels the registry exports on
// every metric they name, to the golden this reads
// (TestEverySeriesQueryIsInThePromQLChecksGolden), so a template that changes
// turns that test red until the golden, and with it this check, has followed.
package promqlcheck

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/prometheus/prometheus/promql/parser"
)

const goldenPath = "../../internal/monitor/testdata/TestEverySeriesQueryIsInThePromQLChecksGolden/queries.golden"

// TestEverySeriesTemplateParsesAndGroupsByLabelsItsMetricCarries: Prometheus
// refuses a template it cannot parse and the series answers only its error, and
// a by or without label its metric does not carry folds every line into one or
// drops nothing, with nothing red either way (dev-1645). Every query parses, and
// every label it groups by, drops or matches on is one its metric carries.
func TestEverySeriesTemplateParsesAndGroupsByLabelsItsMetricCarries(t *testing.T) {
	body, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Queries []struct{ Route, Name, Step, Query string }
		Labels  map[string][]string
	}
	if err := json.Unmarshal(body, &golden); err != nil {
		t.Fatalf("%s: %v", goldenPath, err)
	}
	if len(golden.Queries) == 0 {
		t.Fatalf("%s names no query, so this checked nothing", goldenPath)
	}
	carries := func(metric, label string) bool { return slices.Contains(golden.Labels[metric], label) }
	for _, q := range golden.Queries {
		expr, err := parser.NewParser(parser.Options{}).ParseExpr(q.Query)
		if err != nil {
			t.Errorf("the %s route's %q does not parse: %v\n%s", q.Route, q.Name, err, q.Query)
			continue
		}
		parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
			switch node := node.(type) {
			case *parser.AggregateExpr:
				parser.Inspect(node.Expr, func(inner parser.Node, _ []parser.Node) error {
					if selector, ok := inner.(*parser.VectorSelector); ok {
						for _, label := range node.Grouping {
							if !carries(selector.Name, label) {
								t.Errorf("the %s route's %q groups %s by %s, which it does not carry\n%s",
									q.Route, q.Name, selector.Name, label, q.Query)
							}
						}
					}
					return nil
				})
			case *parser.VectorSelector:
				for _, matcher := range node.LabelMatchers {
					if matcher.Name != "__name__" && !carries(node.Name, matcher.Name) {
						t.Errorf("the %s route's %q matches %s on %s, which it does not carry\n%s",
							q.Route, q.Name, node.Name, matcher.Name, q.Query)
					}
				}
			}
			return nil
		})
	}
}
