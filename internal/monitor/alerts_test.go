package monitor

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"cuelang.org/go/cue/cuecontext"
	cueyaml "cuelang.org/go/encoding/yaml"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// MON-15's rules file is the one artefact in this repository whose correctness
// is entirely a question of names matching. A rule whose expression names a
// series this node stopped exporting does not fail, does not warn, and does not
// fire — it evaluates to an empty vector forever, which looks exactly like
// health. That is the failure mode this file exists to make impossible.
//
// So the check is deliberately not "the rules file mentions the metrics we
// expect". A hand-kept list of expected names is the thing that goes stale, and
// a test built on one would go stale in the same commit as the alarm it was
// protecting. Instead every fluxpackr_* identifier is lifted out of every
// expression and resolved against a registry built here, now, from the same
// collectors the control listener mounts. Rename a series and this test names
// the rule that still asks for the old one.
//
// The YAML is read with cuelang.org/go/encoding/yaml rather than a YAML library
// of its own: cue is already a direct dependency, it is what the config plane
// parses operator documents with, and one decoder in the tree is one decoder to
// be surprised by.

const (
	alertsPath  = "../../deploy/alerts.yaml"
	runbookPath = "../../docs/runbook.md"
)

// rulesFile is the subset of Prometheus's rule-file schema this test reads. It
// is deliberately not the whole schema: `labels`, `interval` and the templating
// in `summary` are Prometheus's business, and a decoder that insisted on knowing
// about them would fail on the next field Prometheus adds.
type rulesFile struct {
	Groups []struct {
		Name  string `json:"name"`
		Rules []struct {
			Alert       string            `json:"alert"`
			Record      string            `json:"record"`
			Expr        string            `json:"expr"`
			Annotations map[string]string `json:"annotations"`
		} `json:"rules"`
	} `json:"groups"`
}

// metricNamePattern is what a fluxpackr series looks like inside an expression.
// It matches identifiers only — a label *value* like job="fluxpackr" has no
// underscore after the prefix and is not one.
var metricNamePattern = regexp.MustCompile(`fluxpackr_[a-z0-9_]+`)

// exprLinePattern counts the expressions in the raw bytes, which is the guard on
// the decoder itself. A parser that silently read half the file would pass every
// assertion below by having nothing to check. The optional dash is there because
// `- expr:` as a list item's first key is legal YAML and would otherwise be
// counted as no expression at all — the guard has to be at least as tolerant as
// the decoder it is guarding.
var exprLinePattern = regexp.MustCompile(`(?m)^\s*-?\s*expr:`)

// suffixes Prometheus appends to a histogram's own family name. An expression
// may legitimately name fluxpackr_delivery_request_duration_milliseconds_bucket;
// the registry exports the family without the suffix.
var histogramSuffixes = []string{"_bucket", "_sum", "_count"}

func TestEveryAlertExpressionNamesAMetricTheRegistryExports(t *testing.T) {
	rules := loadRules(t)
	exported := exportedMetricNames(t)

	seen := 0
	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			for _, name := range metricNamePattern.FindAllString(rule.Expr, -1) {
				seen++
				if _, ok := exported[resolveFamily(name, exported)]; !ok {
					t.Errorf("%s in group %q names %s, which no collector exports.\n"+
						"Either the series was renamed and this rule is now disarmed, or the rule has a typo.\n"+
						"exported: %s",
						ruleName(rule.Alert, rule.Record), group.Name, name, strings.Join(sortedKeys(exported), " "))
				}
			}
		}
	}

	// A run that resolved nothing proves nothing. The floor is not a count of
	// the rules we happen to have today — that would be the stale list again —
	// only that the extraction did any work at all.
	if seen == 0 {
		t.Fatalf("no fluxpackr_* identifier was extracted from %s; the expression reader is broken", alertsPath)
	}
}

// TestEveryRuleCarriesARunbookAnchorThatResolves: MON-15 asks for thresholds
// with reasons, and a reason nobody can reach from the page is a reason nobody
// reads. The annotation is checked against the runbook's actual headings rather
// than merely for being present, because a section that gets retitled is exactly
// as silent a failure as a metric that gets renamed.
func TestEveryRuleCarriesARunbookAnchorThatResolves(t *testing.T) {
	rules := loadRules(t)
	anchors := runbookAnchors(t)

	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			if rule.Record != "" {
				// A recording rule computes an SLI; it pages nobody, so there is
				// no operator standing in front of it needing a section.
				continue
			}
			url := rule.Annotations["runbook_url"]
			if url == "" {
				t.Errorf("%s in group %q has no runbook_url annotation", ruleName(rule.Alert, rule.Record), group.Name)
				continue
			}
			file, fragment, ok := strings.Cut(url, "#")
			if !ok || file != "docs/runbook.md" {
				t.Errorf("%s: runbook_url %q is not docs/runbook.md#<section>", rule.Alert, url)
				continue
			}
			if !anchors[fragment] {
				t.Errorf("%s: runbook_url points at #%s, which is not a heading in %s.\nheadings: %s",
					rule.Alert, fragment, runbookPath, strings.Join(sortedSet(anchors), " "))
			}
		}
	}
}

// TestTheRuleReaderSeesEveryExpressionInTheFile is the decoder's own guard. The
// two tests above are only as strong as the set of rules they were handed, and a
// reader that quietly dropped a group would make both of them vacuous while
// staying green.
func TestTheRuleReaderSeesEveryExpressionInTheFile(t *testing.T) {
	raw, err := os.ReadFile(alertsPath)
	if err != nil {
		t.Fatalf("reading %s: %v", alertsPath, err)
	}

	rules := loadRules(t)
	decoded := 0
	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			if rule.Expr == "" {
				t.Errorf("a rule in group %q has no expression", group.Name)
			}
			decoded++
		}
	}

	if raw := len(exprLinePattern.FindAllIndex(raw, -1)); raw != decoded {
		t.Errorf("%s holds %d expressions and the reader decoded %d; the reader is dropping rules",
			alertsPath, raw, decoded)
	}
}

func loadRules(t *testing.T) rulesFile {
	t.Helper()

	file, err := cueyaml.Extract(alertsPath, nil)
	if err != nil {
		t.Fatalf("reading %s as YAML: %v", alertsPath, err)
	}

	value := cuecontext.New().BuildFile(file)
	if err := value.Err(); err != nil {
		t.Fatalf("building %s: %v", alertsPath, err)
	}

	var rules rulesFile
	if err := value.Decode(&rules); err != nil {
		t.Fatalf("decoding %s: %v", alertsPath, err)
	}
	if len(rules.Groups) == 0 {
		t.Fatalf("%s declares no rule groups", alertsPath)
	}
	return rules
}

// resolveFamily maps a name as written in an expression onto the family the
// registry exports: a histogram is scraped as _bucket/_sum/_count and gathered
// under the bare name.
func resolveFamily(name string, exported map[string]bool) string {
	if exported[name] {
		return name
	}
	for _, suffix := range histogramSuffixes {
		if base := strings.TrimSuffix(name, suffix); base != name && exported[base] {
			return base
		}
	}
	return name
}

// exportedMetricNames builds the registry the control listener would build and
// drives every reporter method, so that a series which is absent until its first
// occurrence — freshness, filled, refused, evictions, packs — is present here.
// That absence rule is deliberate in collectors.go and it means an empty node
// exports about half this surface; a name-check against an empty node would call
// half the rules broken.
func exportedMetricNames(t *testing.T) map[string]bool {
	t.Helper()

	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	const channel api.ChannelID = "ch-a"
	const track api.TrackID = "v720"
	ref := api.TrackRef{Channel: channel, ConfigID: 1, Track: track}

	reporter := health.Channel(channel)
	reporter.SegmentProduced(track, 1, healthEpoch)
	reporter.SegmentRefused(track, 1, os.ErrInvalid)
	reporter.State(ChannelLive)
	reporter.TrackMissing(track, false)
	reporter.SegmentFilled(track, 1)
	reporter.FillerExceeded(false)
	reporter.Anchored("arrival-time", false)
	reporter.Dropped(EdgeIngestDemux, 1)
	reporter.QueueDepth(EdgeIngestDemux, 1)
	reporter.PTSImplausible(track, 1)
	reporter.UnitsUnanchorable(track, 1)
	reporter.SegmentMissed(track, 1)
	reporter.Reanchored(1)
	reporter.IngestClockSkew(track, time.Millisecond)
	reporter.AVDrift(time.Millisecond)
	reporter.IngestJitter("in-a", time.Millisecond)
	reporter.InputActive("in-a", true)
	reporter.Reordered("in-a", 1)
	reporter.FormatChanged(track, 1)

	health.PartitionEvicted(ref, 1, 1)
	health.Resident(ref, 1)
	health.TimeShiftDepth(channel, time.Minute)
	health.SpillResident(ref, 1)
	health.PackWritten(ref, 1, 1)
	health.PackRefused(ref, 1)

	states := fixedChannels{{
		ID:            channel,
		Lifecycle:     hub.LifecycleRunning,
		Restarts:      1,
		LastHeartbeat: healthEpoch,
		HeartbeatAge:  time.Second,
		Weight:        14,
	}}

	metrics := NewMetrics()
	metrics.RegisterHealth(health)
	metrics.RegisterPreview(previewWithOneFailure(t, clock))
	metrics.RegisterChannels(states)
	// The node gauges are registered here too, and that is what puts them under
	// both directions of this file's checks: a rule naming one of them resolves,
	// and shipping one without a rule or a runbook row fails
	// TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook. A collector left out
	// here would be a series this whole file is blind to, which is #67.
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("loading the built-in configuration: %v", err)
	}
	metrics.RegisterNode(states, config.NewStore(cfg))

	// #193's host-slew gauge, registered here for the reason the node gauges
	// are: a collector this helper does not build is a collector both directions
	// of this file are blind to. It needs a clock of its own and two scrapes,
	// because it samples on scrape and is absent until its samples span
	// nodeSlewMinimumSpan — so one throwaway gather, an advance, and the gather
	// at the end of this function is the second sample.
	slewing := timing.NewScriptedClock(healthEpoch)
	metrics.RegisterNodeClock(slewing)
	if _, err := metrics.Registry().Gather(); err != nil {
		t.Fatalf("the first scrape of the host-slew sampler: %v", err)
	}
	slewing.Advance(2 * nodeSlewMinimumSpan)

	// MON-8's two TLS series. The handshake is internal/output's and the
	// collector is this package's, and that split is what makes this line
	// possible: internal/output imports this package, so a collector declared
	// there could not be constructed here at all, and both directions of this
	// file's checks would be structurally blind to it — which is #67, the
	// failure they were written after. Both are vectors, so both need a child
	// before a gathered registry reports the family.
	series := metrics.RegisterTLS()
	series.Expires("public", healthEpoch)
	series.RenewalFailed("public")

	// The two request families have no series until something is served, and a
	// gathered registry only reports families that have children. One request
	// through each listener's middleware is what puts them there.
	served := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	for _, middleware := range []func(http.Handler) http.Handler{
		metrics.Delivery(clock, KindMedia, api.ProtocolDASH),
		metrics.middleware(clock),
	} {
		middleware(served).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	}

	families, err := metrics.Registry().Gather()
	if err != nil {
		t.Fatalf("gathering the registry: %v", err)
	}

	names := map[string]bool{}
	for _, family := range families {
		names[family.GetName()] = true
	}
	return names
}

// previewWithOneFailure builds MON-4's decoder and drives exactly one failure
// through it, for the reason the reporter methods above are driven: the failure
// counter is a vector, and a vector with no children is a family the registry
// does not report. An unsupported codec is the cheapest of the four reasons to
// stage — it is refused before the permit, so nothing is decoded and no budget
// is spent — and which reason lands is immaterial here, because the label set is
// closed and the family name is what these tests resolve.
func previewWithOneFailure(t *testing.T, clock timing.Clock) *preview.Decoder {
	t.Helper()

	cells := preview.NewCells()
	cells.For(previewProbeChannel).Put(api.CodecAV1, nil, []byte{0}, healthEpoch)

	decoder := preview.New(preview.Options{Cells: cells, Clock: clock})
	if _, err := decoder.JPEG(context.Background(), previewProbeChannel); err == nil {
		t.Fatal("an AV1 picture decoded on a node with no AV1 decoder; the failure counter was not fed")
	}
	return decoder
}

const previewProbeChannel api.ChannelID = "preview-probe"

// fixedChannels is a ChannelStates over a fixed snapshot.
type fixedChannels []hub.State

func (c fixedChannels) Snapshot() []hub.State { return c }

// runbookAnchors renders the runbook's headings the way a Markdown viewer links
// them: lowercased, punctuation dropped, spaces hyphenated.
func runbookAnchors(t *testing.T) map[string]bool {
	t.Helper()

	raw, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("reading %s: %v", runbookPath, err)
	}

	anchors := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		heading := strings.TrimLeft(line, "#")
		if heading == line || !strings.HasPrefix(heading, " ") {
			continue
		}
		anchors[anchorFor(strings.TrimSpace(heading))] = true
	}
	if len(anchors) == 0 {
		t.Fatalf("%s has no headings; the anchor reader is broken", runbookPath)
	}
	return anchors
}

func anchorFor(heading string) string {
	var out strings.Builder
	for _, r := range strings.ToLower(heading) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			out.WriteRune(r)
		case r == ' ':
			out.WriteRune('-')
		}
	}
	return out.String()
}

func ruleName(alert, record string) string {
	if alert != "" {
		return "alert " + alert
	}
	return "recording rule " + record
}

func sortedKeys(set map[string]bool) []string { return sortedSet(set) }

func sortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook is the assertion in the
// other direction, and it is the one this file was missing.
//
// The three tests above all start from the rules file: they can prove that every
// expression names a real series, and they are structurally blind to a series
// that no expression names. That is not a hypothetical gap. MON-4's three preview
// families shipped in #32 and reached a running node with no rule, no
// "deliberately not alarmed" row and no runbook section, and nothing here
// noticed for a whole epic (#67). An absent rule and a rule that cannot fire look
// identical from a dashboard, which is the confusion sections 7 and 8 of the
// runbook exist to prevent — so the check is that every family has been *decided
// about*, in one of the three places a decision is recorded.
//
// It deliberately does not ask that every family be alarmed. Most should not be;
// the runbook argues each one. It asks only that the name appear somewhere a
// reader would look, so that shipping a series without deciding what it is for
// costs a red gate rather than a quiet one.
func TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook(t *testing.T) {
	rules := loadRules(t)

	named := map[string]bool{}
	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			for _, name := range metricNamePattern.FindAllString(rule.Expr, -1) {
				named[name] = true
			}
			named[rule.Record] = true
		}
	}

	runbook, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("reading %s: %v", runbookPath, err)
	}
	for _, name := range metricNamePattern.FindAllString(string(runbook), -1) {
		named[name] = true
	}

	for _, family := range sortedKeys(exportedMetricNames(t)) {
		// The Go and process collectors come with client_golang and are the
		// runtime's series, not decisions this project made. Prometheus's own
		// documentation is their runbook.
		if !strings.HasPrefix(family, "fluxpackr_") || named[family] {
			continue
		}
		// A histogram is written in prose and in expressions under any of its
		// three scrape suffixes; the registry gathers it under the bare name.
		suffixed := false
		for _, suffix := range histogramSuffixes {
			suffixed = suffixed || named[family+suffix]
		}
		if suffixed {
			continue
		}
		t.Errorf("%s is exported by a collector and named by no rule expression, no recording rule "+
			"and nowhere in %s.\nEither alarm it, or give it a row in section 7 saying why it is "+
			"watched and not alarmed, or a row in section 8 saying it cannot fire yet.", family, runbookPath)
	}
}

// alertHeadingPattern is an A-section heading in the runbook: "### A21 control
// listener errors". Sections 7 and 8 are tables of series and conditions, not
// A-sections, and are deliberately not matched.
var alertHeadingPattern = regexp.MustCompile(`(?m)^### (A[0-9]+) [^\n]*`)

// TestEveryRunbookAlertSectionHasARuleThatPointsAtIt is the converse of
// TestEveryRuleCarriesARunbookAnchorThatResolves, and it exists because the
// mutation round on the test above found the hole it fills: deleting a rule from
// alerts.yaml while leaving its runbook section in place was invisible to every
// check here, because the section's own promql block still names the series and
// the family therefore still looked "decided about".
//
// That is the failure this file keeps meeting from a new direction. A rule and
// its section are one artefact split across two files, and every check that
// reads only one of the two ends up asserting that half of it is self-consistent.
// So the pair is asserted in both directions: no rule without a section, and no
// section without a rule.
func TestEveryRunbookAlertSectionHasARuleThatPointsAtIt(t *testing.T) {
	raw, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("reading %s: %v", runbookPath, err)
	}

	targeted := map[string]bool{}
	for _, group := range loadRules(t).Groups {
		for _, rule := range group.Rules {
			if _, fragment, ok := strings.Cut(rule.Annotations["runbook_url"], "#"); ok {
				targeted[fragment] = true
			}
		}
	}

	headings := alertHeadingPattern.FindAllStringSubmatch(string(raw), -1)
	if len(headings) == 0 {
		t.Fatalf("no ### A<n> heading was found in %s; the heading reader is broken", runbookPath)
	}
	for _, heading := range headings {
		if anchor := anchorFor(strings.TrimSpace(strings.TrimLeft(heading[0], "#"))); !targeted[anchor] {
			t.Errorf("%s documents %s, and no rule in %s carries runbook_url ...#%s.\n"+
				"Either the rule was deleted and this section is now describing an alarm that "+
				"cannot fire, or the section is new and its rule was never written.",
				runbookPath, heading[1], alertsPath, anchor)
		}
	}
}
