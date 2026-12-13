package timing

import (
	"regexp"
	"strconv"
	"testing"
	"time"

	"cuelang.org/go/cue/cuecontext"
	cueyaml "cuelang.org/go/encoding/yaml"
)

// clampAlertsPath is the rules file whose page alert is written against the
// plausibility clamp.
const clampAlertsPath = "../../deploy/alerts.yaml"

// nearClampExpr is the page alert's expression as the file writes it: a negative
// threshold in whole seconds, on the behind side only.
var nearClampExpr = regexp.MustCompile(`^open_origin_ingest_clock_skew_seconds\s*<\s*-(\d+)$`)

// TestTheNearClampAlertSitsAtHalfThePlausibilityClamp pins the number that
// OpenOriginIngestClockSkewNearClamp, runbook A16 and its summary call "half the
// clamp". The alert's `< -30` is the clamp's 60 s halved by hand, and nothing
// else ties the two: change defaultPlausibilityTolerance and the page alert
// would keep firing at a distance that is no longer halfway, or never fire
// before units are refused. The timing stage owns the clamp, so the test lives
// here and reads the file, which keeps the constant unexported.
func TestTheNearClampAlertSitsAtHalfThePlausibilityClamp(t *testing.T) {
	t.Parallel()

	file, err := cueyaml.Extract(clampAlertsPath, nil)
	if err != nil {
		t.Fatalf("reading %s as YAML: %v", clampAlertsPath, err)
	}
	value := cuecontext.New().BuildFile(file)
	if err := value.Err(); err != nil {
		t.Fatalf("building %s: %v", clampAlertsPath, err)
	}
	var rules struct {
		Groups []struct {
			Rules []struct {
				Alert string `json:"alert"`
				Expr  string `json:"expr"`
			} `json:"rules"`
		} `json:"groups"`
	}
	if err := value.Decode(&rules); err != nil {
		t.Fatalf("decoding %s: %v", clampAlertsPath, err)
	}

	const alert = "OpenOriginIngestClockSkewNearClamp"
	found := 0
	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			if rule.Alert != alert {
				continue
			}
			found++
			match := nearClampExpr.FindStringSubmatch(rule.Expr)
			if match == nil {
				t.Fatalf("%s's expression is %q; this test reads `open_origin_ingest_clock_skew_seconds < -N`",
					alert, rule.Expr)
			}
			seconds, err := strconv.Atoi(match[1])
			if err != nil {
				t.Fatalf("%s's threshold %q: %v", alert, match[1], err)
			}
			if got, want := time.Duration(seconds)*time.Second, defaultPlausibilityTolerance/2; got != want {
				t.Errorf("%s fires below -%d s; the plausibility clamp is %s, so half of it is %s",
					alert, seconds, defaultPlausibilityTolerance, want)
			}
		}
	}
	if found != 1 {
		t.Errorf("%s holds %d rules named %s, want 1", clampAlertsPath, found, alert)
	}
}
