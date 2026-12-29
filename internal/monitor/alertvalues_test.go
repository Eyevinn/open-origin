package monitor

import (
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"cuelang.org/go/cue/cuecontext"
	cueyaml "cuelang.org/go/encoding/yaml"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/dash"
	"github.com/Eyevinn/open-origin/internal/hls"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// SH1 (dev-1713). TestEveryAlertExpressionNamesAMetricTheRegistryExports holds a
// rule's series names and labelnames_test.go its label names; neither holds the
// value a matcher selects. Rename state="FILLER" at the emitter and the rule
// matches an empty vector forever, which reads as healthy. The promtool inputs
// in deploy/alerts_test.yaml are written by hand and would go on feeding the old
// value, so they cannot catch it either. This file holds both to the value sets
// the emitters themselves read.

const alertTestsPath = "../../deploy/alerts_test.yaml"

// emittedLabelValues is, per family and label, the set the emitter draws its
// values from. Every entry reads the emitter's own list or constants; one that
// cannot is named in notHeldLabels instead, and a selected (family, label) pair
// in neither place is a red, so a new selector has to say which it is.
func emittedLabelValues() map[string]map[string][]string {
	var states, lifecycles, edges, causes, reasons, protocols, les, codes []string
	for _, s := range AllChannelStates() {
		states = append(states, string(s))
	}
	for _, l := range hub.Lifecycles() {
		lifecycles = append(lifecycles, string(l))
	}
	edges = append(edges, AllEdges()...)
	for _, c := range timing.ReanchorCauses() {
		causes = append(causes, string(c))
	}
	// open_origin_thumbnail_failures_total exports these four plus queue and no_idr,
	// which internal/channel keeps unexported and cannot hand to this package (it
	// imports it). So a thumbnail selector on queue or no_idr is a red here.
	for _, r := range []preview.Reason{preview.ReasonBudget, preview.ReasonPanic, preview.ReasonDecode, preview.ReasonUnsupported} {
		reasons = append(reasons, string(r))
	}
	// The origin labels a manifest with its registry key and every other request
	// with "" (internal/output/origin.go); two of the keys it restates unexported
	// are internal/hls's and internal/dash's, read here at their source.
	for _, p := range []api.Protocol{api.ProtocolDASH, api.ProtocolHLS, hls.ProtocolMedia, dash.ProtocolTimeline, ""} {
		protocols = append(protocols, string(p))
	}
	// Prometheus writes a bucket bound with %g, and every histogram has +Inf.
	for _, b := range ResidualBuckets {
		les = append(les, strconv.FormatFloat(b, 'g', -1, 64))
	}
	les = append(les, "+Inf")
	// code is strconv.Itoa of whatever status a handler wrote (prometheus.go),
	// so its reach is every HTTP status.
	for status := 100; status <= 599; status++ {
		codes = append(codes, strconv.Itoa(status))
	}
	kinds := []string{string(KindManifest), string(KindInit), string(KindMedia), string(KindImage), string(KindProgrammes)}

	return map[string]map[string][]string{
		"open_origin_channel_state":                   {"state": states},
		"open_origin_channel_state_time_seconds":      {"state": states},
		"open_origin_channel_lifecycle":               {"lifecycle": lifecycles},
		"open_origin_dropped_units_total":             {"edge": edges},
		"open_origin_channel_anchor_nondeterministic": {"source": config.SupportedAnchorSources},
		"open_origin_reanchors_total":                 {"cause": causes},
		"open_origin_units_unanchorable_total":        {"reason": {unanchorableOffMap, unanchorableGOPOffGrid}},
		"open_origin_preview_failures_total":          {"reason": reasons},
		"open_origin_thumbnail_failures_total":        {"reason": reasons},
		"open_origin_ingest_pts_residual_seconds":     {"side": residualSides[:], "le": les},
		"open_origin_delivery_requests_total":         {"kind": kinds, "protocol": protocols, "code": codes},
		"open_origin_control_requests_total":          {"code": codes},
	}
}

// notHeldLabels have no set the node can be read for: an operator's channel and
// track names, the scrape target's job and instance (Prometheus adds them; up is
// Prometheus's own series), and listener, whose values are package main's.
var notHeldLabels = map[string]bool{"channel": true, "track": true, "job": true, "instance": true, "listener": true}

// selectorPattern is one `family{matchers}`; matcherPattern one matcher in it.
var (
	selectorPattern = regexp.MustCompile(`([a-zA-Z_:][a-zA-Z0-9_:]*)\{([^}]*)\}`)
	matcherPattern  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"([^"]*)"`)
)

type labelMatch struct{ family, label, op, value string }

// matchesIn lifts every matcher out of text, and fails if one sits outside a
// family{...} selector the pattern sees: a matcher it cannot attribute to a
// family would be skipped, which is the silence this file is against.
func matchesIn(t *testing.T, where, text string) []labelMatch {
	t.Helper()
	var out []labelMatch
	for _, sel := range selectorPattern.FindAllStringSubmatch(text, -1) {
		family := sel[1]
		for _, suffix := range histogramSuffixes {
			family = strings.TrimSuffix(family, suffix)
		}
		for _, m := range matcherPattern.FindAllStringSubmatch(sel[2], -1) {
			out = append(out, labelMatch{family, m[1], m[2], m[3]})
		}
	}
	if all := len(matcherPattern.FindAllString(text, -1)); all != len(out) {
		t.Errorf("%s: %d matchers in the text, %d inside a family{...} selector; the reader is dropping some:\n%s",
			where, all, len(out), text)
	}
	return out
}

// checkValue says what is wrong with one matcher against the emitter's set, or "".
// = and != name a value, which must be one the family emits: a != on a value
// never emitted excludes nothing. A regex must reach an emitted value, and an
// alternation of literals must reach one with each of them.
func checkValue(m labelMatch, sets map[string]map[string][]string) string {
	if notHeldLabels[m.label] {
		return ""
	}
	values, ok := sets[m.family][m.label]
	if !ok {
		return "no emitter set is held for this family and label; add one to emittedLabelValues or name the label in notHeldLabels"
	}
	emitted := map[string]bool{}
	for _, v := range values {
		emitted[v] = true
	}
	switch m.op {
	case "=", "!=":
		if !emitted[m.value] {
			return "the family never emits this value"
		}
	default:
		re, err := regexp.Compile("^(?:" + m.value + ")$")
		if err != nil {
			return "the regex does not compile: " + err.Error()
		}
		for _, alt := range strings.Split(m.value, "|") {
			if regexp.QuoteMeta(alt) != alt {
				return reach(re, values)
			}
			if !emitted[alt] {
				return "the alternative " + strconv.Quote(alt) + " is never emitted"
			}
		}
	}
	return ""
}

func reach(re *regexp.Regexp, values []string) string {
	for _, v := range values {
		if re.MatchString(v) {
			return ""
		}
	}
	return "the regex matches no value the family emits"
}

func TestEveryAlertSelectorValueIsOneItsFamilyEmits(t *testing.T) {
	sets := emittedLabelValues()
	seen := 0
	for _, group := range loadRules(t).Groups {
		for _, rule := range group.Rules {
			name := ruleName(rule.Alert, rule.Record)
			for _, m := range matchesIn(t, name, rule.Expr) {
				seen++
				if why := checkValue(m, sets); why != "" {
					t.Errorf("%s selects %s{%s%s%q}: %s.\nemitted: %s",
						name, m.family, m.label, m.op, m.value, why, emittedText(sets, m))
				}
			}
		}
	}
	if seen == 0 {
		t.Fatalf("no label matcher was read from %s; the reader is broken", alertsPath)
	}
}

func TestEveryPromtoolInputValueIsOneItsFamilyEmits(t *testing.T) {
	sets := emittedLabelValues()
	seen := 0
	for i, series := range promtoolInputSeries(t) {
		for _, m := range matchesIn(t, series, series) {
			seen++
			if why := checkValue(m, sets); why != "" {
				t.Errorf("%s input series %d, %s: %s=%q: %s.\nemitted: %s",
					alertTestsPath, i, series, m.label, m.value, why, emittedText(sets, m))
			}
		}
	}
	if seen == 0 {
		t.Fatalf("no labelled series was read from %s; the reader is broken", alertTestsPath)
	}
}

// promtoolInputSeries is every input_series' series string, decoded with the
// rules file's decoder and counted against the raw text for the reason
// TestTheRuleReaderSeesEveryExpressionInTheFile counts expressions.
func promtoolInputSeries(t *testing.T) []string {
	t.Helper()
	file, err := cueyaml.Extract(alertTestsPath, nil)
	if err != nil {
		t.Fatalf("reading %s as YAML: %v", alertTestsPath, err)
	}
	var tests struct {
		Tests []struct {
			InputSeries []struct {
				Series string `json:"series"`
			} `json:"input_series"`
		} `json:"tests"`
	}
	if err := cuecontext.New().BuildFile(file).Decode(&tests); err != nil {
		t.Fatalf("decoding %s: %v", alertTestsPath, err)
	}
	var out []string
	for _, test := range tests.Tests {
		for _, in := range test.InputSeries {
			out = append(out, in.Series)
		}
	}
	raw, err := os.ReadFile(alertTestsPath)
	if err != nil {
		t.Fatalf("reading %s: %v", alertTestsPath, err)
	}
	if n := len(seriesLinePattern.FindAllIndex(raw, -1)); n != len(out) {
		t.Fatalf("%s holds %d input series and the reader decoded %d; the reader is dropping some", alertTestsPath, n, len(out))
	}
	return out
}

var seriesLinePattern = regexp.MustCompile(`(?m)^\s*-?\s*series:`)

func emittedText(sets map[string]map[string][]string, m labelMatch) string {
	values := append([]string(nil), sets[m.family][m.label]...)
	sort.Strings(values)
	if len(values) > 12 {
		return strings.Join(values[:12], " ") + " …"
	}
	return strings.Join(values, " ")
}
