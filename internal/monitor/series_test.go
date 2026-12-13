package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/prometheus/promql/parser"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The series route (operator console FR-6, MON-16, #1510) against a fake
// Prometheus behind a path prefix: the template each name sends, the step and
// rate range it derives from the span and the scrape interval the samples
// show, the points it answers and the gaps it leaves, and the sentence each
// refusal answers. The all-series golden is also the body trends.test.mjs
// draws.

// everySeries names every series the route answers, in the order of #1550's
// visual spec §8.
const everySeries = "name=freshness&name=produced&name=missed&name=filled&name=refused&name=missing" +
	"&name=bitrate&name=datagrams&name=jitter&name=muxdelayp95&name=reordered&name=srtlatency&name=srtrtt&name=oneway&name=pullfailures&name=pullhedges&name=active" +
	"&name=reanchors&name=avdrift&name=trackoffset&name=unanchorable&name=implausible&name=clockskew" +
	"&name=dropped&name=queue" +
	"&name=resident&name=evictions&name=spillpacks&name=spillrefused&name=spillreadfailures&name=spillbytes&name=timeshift"

// fakePrometheus answers Prometheus's query and query_range under /prom/ and
// records each call it was sent.
type fakePrometheus struct {
	server *httptest.Server
	mu     sync.Mutex
	calls  []*url.URL
	// scrape is the matrix /api/v1/query answers. A query_range for freshness
	// answers freshnessLines and any other an empty matrix, unless rangeAnswer
	// is set, which every query_range then answers with rangeStatus.
	scrape      string
	freshness   string
	answers     map[string]string // a query_range's answer by a metric its query names, before freshness
	rangeStatus int
	rangeAnswer string
	// rangeDelay holds each query_range answer back.
	rangeDelay time.Duration
	// deadlines is how far ahead of each call its context's deadline was.
	deadlines []time.Duration
}

// stateSamples is one open_origin_channel_state series sampled every interval,
// three samples ending at end.
func stateSamples(state string, end time.Time, interval time.Duration) string {
	values := make([]string, 3)
	for i := range values {
		at := end.Add(time.Duration(i-2) * interval)
		values[i] = fmt.Sprintf(`[%s,"0"]`, strconv.FormatFloat(float64(at.UnixMilli())/1000, 'f', -1, 64))
	}
	return fmt.Sprintf(`{"metric":{"__name__":"open_origin_channel_state","state":%q},"values":[%s]}`,
		state, strings.Join(values, ","))
}

func matrix(lines ...string) string {
	return `{"status":"success","data":{"resultType":"matrix","result":[` + strings.Join(lines, ",") + `]}}`
}

// freshnessLines are two tracks over the hour before nodeNow at a 15 s step:
// v720 has no value at from+45s, Prometheus writes NaN at from+75s, and a-en
// stops after from+15s.
func freshnessLines(from time.Time) string {
	at := func(seconds int) string {
		return strconv.FormatInt(from.Add(time.Duration(seconds)*time.Second).Unix(), 10)
	}
	return matrix(
		`{"metric":{"track":"v720"},"values":[[`+at(0)+`,"1.5"],[`+at(15)+`,"2"],[`+at(30)+`,"0.5"],[`+at(60)+`,"1"],[`+at(75)+`,"NaN"],[`+at(90)+`,"3.25"]]}`,
		`{"metric":{"track":"a-en"},"values":[[`+at(0)+`,"0.25"],[`+at(15)+`,"0.75"]]}`,
	)
}

func newFakePrometheus(t *testing.T) *fakePrometheus {
	t.Helper()
	fake := &fakePrometheus{
		scrape:    matrix(stateSamples("LIVE", nodeNow, 15*time.Second), stateSamples("FILLER", nodeNow, 15*time.Second)),
		freshness: freshnessLines(nodeNow.Add(-time.Hour)),
	}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.calls = append(fake.calls, r.URL)
		scrape, freshness, status, answer, delay := fake.scrape, fake.freshness, fake.rangeStatus, fake.rangeAnswer, fake.rangeDelay
		for metric, lines := range fake.answers {
			if strings.Contains(r.URL.Query().Get("query"), metric) && answer == "" {
				status, answer = http.StatusOK, lines
			}
		}
		fake.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/prom/api/v1/query":
			_, _ = w.Write([]byte(scrape))
		case "/prom/api/v1/query_range":
			time.Sleep(delay)
			switch {
			case answer != "":
				w.WriteHeader(status)
				_, _ = w.Write([]byte(answer))
			case strings.Contains(r.URL.Query().Get("query"), "freshness"):
				_, _ = w.Write([]byte(freshness))
			default:
				_, _ = w.Write([]byte(matrix()))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

// client is the server's client, recording each call's deadline.
func (f *fakePrometheus) client() *http.Client {
	transport := f.server.Client().Transport
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		ahead := time.Duration(-1)
		if deadline, bounded := r.Context().Deadline(); bounded {
			ahead = time.Until(deadline)
		}
		f.mu.Lock()
		f.deadlines = append(f.deadlines, ahead)
		f.mu.Unlock()
		return transport.RoundTrip(r)
	})}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (f *fakePrometheus) sent() []*url.URL {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*url.URL(nil), f.calls...)
}

// ranged is the query_range calls among calls, by the query each sent.
func ranged(calls []*url.URL) map[string]url.Values {
	out := map[string]url.Values{}
	for _, call := range calls {
		if strings.HasSuffix(call.Path, "/query_range") {
			out[call.Query().Get("query")] = call.Query()
		}
	}
	return out
}

// prometheusAt loads a configuration naming base as prometheus.url ("" names
// none), with extra configuration after it.
func prometheusAt(base, extra string) func(...config.Source) (*config.Config, error) {
	return func(sources ...config.Source) (*config.Config, error) {
		if base != "" {
			sources = append(sources, config.FromBytes("prometheus.cue", []byte(`prometheus: url: "`+base+`"`)))
		}
		if extra != "" {
			sources = append(sources, config.FromBytes("extra.cue", []byte(extra)))
		}
		return config.Load(sources...)
	}
}

// seriesHandler is the control handler running channel, with prometheus.url
// set to base ("" names none) and client as its Prometheus client.
func seriesHandler(t *testing.T, base string, client *http.Client, channel api.ChannelID) (http.Handler, dependencies) {
	t.Helper()
	return control(t, prometheusAt(base, ""), scripted{{ID: channel, Lifecycle: hub.LifecycleRunning, Since: pageEpoch}},
		func(o *Options) { o.Prometheus = client })
}

func seriesTarget(channel api.ChannelID, query string) string {
	return "/api/channels/" + url.PathEscape(string(channel)) + "/series?" + query
}

func span(from, to time.Time) string {
	return "from=" + from.Format(time.RFC3339) + "&to=" + to.Format(time.RFC3339)
}

func decodeSeries(t *testing.T, response *httptest.ResponseRecorder) seriesResponse {
	t.Helper()
	if response.Code != http.StatusOK {
		t.Fatalf("GET series = %d: %s", response.Code, response.Body)
	}
	var body seriesResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the series body: %v\n%s", err, response.Body)
	}
	return body
}

// noControl5xx fails t if handler's /metrics counts any 5xx in
// open_origin_control_requests_total, the series A21 reads.
func noControl5xx(t *testing.T, handler http.Handler) {
	t.Helper()
	for line := range strings.SplitSeq(do(t, handler, http.MethodGet, "/metrics", nil).Body.String(), "\n") {
		if strings.HasPrefix(line, `open_origin_control_requests_total{code="5`) {
			t.Errorf("the control listener counted %s, which raises A21", line)
		}
	}
}

func TestTheSeriesRouteSendsEachNameItsTemplate(t *testing.T) {
	// Fleet-wide and never added across nodes (lead decision, #1510): the
	// gauges and every rate are the highest node's; dropped sums a node's
	// tracks per edge first, and a pull input's counters its objects and
	// inputs. At 1 h the step is the scrape, so a gauge is read as it is.
	want := []string{
		`max by (track) (open_origin_segment_freshness_seconds{channel="ch-a"})`,
		`max by (track) (rate(open_origin_segments_produced_total{channel="ch-a"}[60s]))`,
		`max by (track) (rate(open_origin_segments_missed_deadline_total{channel="ch-a"}[60s]))`,
		`max by (track) (rate(open_origin_segments_filled_total{channel="ch-a"}[60s]))`,
		`max by (track) (rate(open_origin_segments_refused_total{channel="ch-a"}[60s]))`,
		`max by (track) (open_origin_track_missing{channel="ch-a"})`,

		`max by (input) (open_origin_ingest_bitrate_bps{channel="ch-a"})`,
		`max by (input) (open_origin_ingest_datagrams_per_second{channel="ch-a"})`,
		`max by (input) (open_origin_ingest_jitter_seconds{channel="ch-a"})`,
		`max by (input) (histogram_quantile(0.95, sum by (instance, input, le) (rate(open_origin_ingest_mux_delay_seconds_bucket{channel="ch-a"}[60s]))))`,
		`max by (input) (rate(open_origin_ingest_reordered_packets_total{channel="ch-a"}[60s]))`,
		`max by (input) (open_origin_ingest_srt_latency_seconds{channel="ch-a"})`,
		`max by (input) (open_origin_ingest_srt_rtt_seconds{channel="ch-a"})`,
		`max by (input) (open_origin_ingest_oneway_latency_seconds{channel="ch-a"})`,
		`max by (reason) (sum without (input, object) (rate(open_origin_pull_fetch_failures_total{channel="ch-a"}[60s])))`,
		`max by (outcome) (sum without (input, object) (rate(open_origin_pull_hedges_total{channel="ch-a"}[60s])))`,
		`max by (input) (open_origin_input_active{channel="ch-a"})`,

		`60 * max by (cause) (rate(open_origin_reanchors_total{channel="ch-a"}[60s]))`,
		`max(open_origin_av_drift_seconds{channel="ch-a"})`,
		`max by (track) (open_origin_track_offset_seconds{channel="ch-a"})`,
		`max by (track) (sum without (reason) (rate(open_origin_units_unanchorable_total{channel="ch-a"}[60s])))`,
		`max by (track) (rate(open_origin_pts_implausible_total{channel="ch-a"}[60s]))`,
		`max by (track) (open_origin_ingest_clock_skew_seconds{channel="ch-a"})`,

		`max by (edge) (sum without (track) (rate(open_origin_dropped_units_total{channel="ch-a"}[60s])))`,
		`max by (edge) (open_origin_queue_depth{channel="ch-a"})`,

		`max by (track) (open_origin_partition_resident_segments{channel="ch-a"})`,
		`max by (track) (rate(open_origin_partition_evictions_total{channel="ch-a"}[60s]))`,
		`60 * max by (track) (rate(open_origin_spill_packs_total{channel="ch-a"}[60s]))`,
		`60 * max by (track) (rate(open_origin_spill_packs_refused_total{channel="ch-a"}[60s]))`,
		`max by (track) (rate(open_origin_spill_read_failures_total{channel="ch-a"}[60s]))`,
		`max by (track) (open_origin_spill_resident_bytes{channel="ch-a"})`,
		`max(open_origin_time_shift_depth_seconds{channel="ch-a"})`,
	}
	if len(want) != len(seriesTemplates) {
		t.Fatalf("the route answers %d names; this test checks %d", len(seriesTemplates), len(want))
	}
	fake := newFakePrometheus(t)
	handler, _ := seriesHandler(t, fake.server.URL+"/prom/", fake.client(), "ch-a")
	from := nodeNow.Add(-time.Hour)

	response := do(t, handler, http.MethodGet, seriesTarget("ch-a", everySeries+"&"+span(from, nodeNow)), nil)
	body := decodeSeries(t, response)
	testgolden.Assert(t, "every", response.Body.Bytes())

	// One scrape-interval call for the request, then one range per name.
	calls := fake.sent()
	if len(calls) != 1+len(want) || !strings.HasSuffix(calls[0].Path, "/api/v1/query") {
		t.Fatalf("one request sent %v, want the scrape interval's call first and then one range per name", calls)
	}
	if got := calls[0].Query(); got.Get("query") != `open_origin_channel_state{channel="ch-a"}[300s]` ||
		got.Get("time") != strconv.FormatInt(nodeNow.Unix(), 10) {
		t.Errorf("the scrape interval is learned with %v", got)
	}
	sent := ranged(calls)
	for i, query := range want {
		// 1 h over 240 points is 15 s, the samples' spacing.
		params, found := sent[query]
		if !found {
			t.Errorf("%s was not sent; sent %q", query, slices.Sorted(maps.Keys(sent)))
			continue
		}
		for param, value := range map[string]string{"start": strconv.FormatInt(from.Unix(), 10),
			"end": strconv.FormatInt(nodeNow.Unix(), 10), "step": "15"} {
			if got := params.Get(param); got != value {
				t.Errorf("%s sends %s=%q, want %q", query, param, got, value)
			}
		}
		if got := body.Series[i]; got.Query != query || got.Error != "" {
			t.Errorf("series %d answers %+v, want the query %s", i, got, query)
		}
	}
	if body.Step != 15 || body.Channel != "ch-a" {
		t.Errorf("the answer is %+v", body)
	}

	// The points as Prometheus wrote them, sorted by label, with no point where
	// it held none or wrote NaN; a series it holds nothing of has no lines.
	t0 := float64(from.Unix())
	wantLines := []seriesLine{
		{Label: "a-en", Points: [][2]float64{{t0, 0.25}, {t0 + 15, 0.75}}},
		{Label: "v720", Points: [][2]float64{{t0, 1.5}, {t0 + 15, 2}, {t0 + 30, 0.5}, {t0 + 60, 1}, {t0 + 90, 3.25}}},
	}
	if fmt.Sprint(body.Series[0].Lines) != fmt.Sprint(wantLines) {
		t.Errorf("freshness answers %v, want %v", body.Series[0].Lines, wantLines)
	}
	if bitrate := body.Series[6]; bitrate.Name != "bitrate" || len(bitrate.Lines) != 0 {
		t.Errorf("series 6 answers %+v, want bitrate with no lines", bitrate)
	}
}

// TestEverySeriesTemplateNamesAMetricTheRegistryExports: a template whose
// metric was renamed answers no point, and the console hides a sparkline or a
// chart with none (#1550 sitting), so the trend would vanish with nothing red.
// As alerts_test.go holds the alert rules, every metric a channel or node
// template names, as its metric or inside its shape, is one the registry
// exports.
func TestEverySeriesTemplateNamesAMetricTheRegistryExports(t *testing.T) {
	exported := exportedMetricNames(t)
	for route, templates := range map[string]map[string]seriesTemplate{"series": seriesTemplates, "node series": nodeSeriesTemplates} {
		for name, template := range templates {
			for _, metric := range append([]string{template.metric}, metricNamePattern.FindAllString(template.shape, -1)...) {
				if !exported[resolveFamily(metric, exported)] {
					t.Errorf("the %s route's %q names %s, which no collector exports", route, name, metric)
				}
			}
		}
	}
}

// TestEverySeriesTemplateParsesAndGroupsByLabelsItsMetricCarries: Prometheus
// refuses a template it cannot parse and the series answers only its error, and
// a by or without label its metric does not carry folds every line into one or
// drops nothing, with nothing red either way (#1645). Every channel and node
// template, as a counter's rate and as a gauge both plain and at a step past
// the scrape, parses with Prometheus's own parser, and every label it groups
// by, drops or matches on is one the registry exports on that metric, or the
// target labels a scrape adds, or a histogram bucket's le.
func TestEverySeriesTemplateParsesAndGroupsByLabelsItsMetricCarries(t *testing.T) {
	families := exportedFamilies(t)
	exported, carried := map[string]bool{}, map[string]map[string]bool{}
	for _, family := range families {
		exported[family.GetName()] = true
		carried[family.GetName()] = map[string]bool{"instance": true, "job": true}
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				carried[family.GetName()][pair.GetName()] = true
			}
		}
	}
	carries := func(metric, label string) bool {
		return carried[resolveFamily(metric, exported)][label] || label == "le" && strings.HasSuffix(metric, "_bucket")
	}
	for route, ask := range map[string]struct {
		templates map[string]seriesTemplate
		selector  string
	}{"series": {seriesTemplates, `{channel="ch-a"}`}, "node series": {nodeSeriesTemplates, ""}} {
		for name, template := range ask.templates {
			for _, step := range []time.Duration{15 * time.Second, time.Minute} {
				query := template.query(ask.selector, step, 15*time.Second)
				expr, err := parser.NewParser(parser.Options{}).ParseExpr(query)
				if err != nil {
					t.Errorf("the %s route's %q does not parse: %v\n%s", route, name, err, query)
					continue
				}
				parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
					aggregate, grouping := node.(*parser.AggregateExpr)
					selector, matching := node.(*parser.VectorSelector)
					switch {
					case grouping:
						parser.Inspect(aggregate.Expr, func(inner parser.Node, _ []parser.Node) error {
							if selector, ok := inner.(*parser.VectorSelector); ok {
								for _, label := range aggregate.Grouping {
									if !carries(selector.Name, label) {
										t.Errorf("the %s route's %q groups %s by %s, which it does not carry\n%s", route, name, selector.Name, label, query)
									}
								}
							}
							return nil
						})
					case matching:
						for _, matcher := range selector.LabelMatchers {
							if matcher.Name != "__name__" && !carries(selector.Name, matcher.Name) {
								t.Errorf("the %s route's %q matches %s on %s, which it does not carry\n%s", route, name, selector.Name, matcher.Name, query)
							}
						}
					}
					return nil
				})
			}
		}
	}
}

// TestEveryChannelSeriesIsTheHighestNodes is MON-16's "each line is the highest
// node's, never a sum across nodes": the node cannot tell which scrape target
// is itself (#1510), so every channel template's outermost aggregation is a max
// that drops the instance, and whatever it sums inside keeps it. A pooled
// quantile, a sum by labels without the instance, draws a line no node saw.
func TestEveryChannelSeriesIsTheHighestNodes(t *testing.T) {
	for name, template := range seriesTemplates {
		if !strings.HasPrefix(strings.TrimPrefix(template.shape, "60 * "), "max") {
			t.Errorf("the series route's %q is %s: its outermost aggregation is not the highest node's", name, template.shape)
		}
		for _, by := range regexp.MustCompile(`sum by \(([^)]*)\)`).FindAllStringSubmatch(template.shape, -1) {
			if !slices.Contains(strings.Split(by[1], ", "), "instance") {
				t.Errorf("the series route's %q sums by (%s), which adds nodes together", name, by[1])
			}
		}
	}
}

// TestTheSeriesStepAndRangeFollowTheSpanAndTheScrape: the step is the span over
// 240 points, at least the scrape interval the samples show; a rate's range is
// the larger of the step and four scrapes; and a gauge at a step longer than
// the scrape is the highest sample in the step (lead decisions, #1510). With no
// from and to the span is the hour before the node's now.
func TestTheSeriesStepAndRangeFollowTheSpanAndTheScrape(t *testing.T) {
	for _, c := range []struct {
		span, scrape time.Duration
		named        bool
		step, rate   string
		gauge        string
	}{
		{time.Hour, 15 * time.Second, false, "15", "60s", "open_origin_segment_freshness_seconds{channel=\"ch-a\"}"},
		{15 * time.Minute, 15 * time.Second, true, "15", "60s", "open_origin_segment_freshness_seconds{channel=\"ch-a\"}"},
		{6 * time.Hour, 15 * time.Second, true, "90", "90s", "max_over_time(open_origin_segment_freshness_seconds{channel=\"ch-a\"}[90s])"},
		{24 * time.Hour, 15 * time.Second, true, "360", "360s", "max_over_time(open_origin_segment_freshness_seconds{channel=\"ch-a\"}[360s])"},
		{time.Hour, time.Minute, true, "60", "240s", "open_origin_segment_freshness_seconds{channel=\"ch-a\"}"},
		{time.Hour, 1500 * time.Millisecond, true, "15", "15s", "max_over_time(open_origin_segment_freshness_seconds{channel=\"ch-a\"}[15s])"},
	} {
		t.Run(fmt.Sprintf("%s at %s", c.span, c.scrape), func(t *testing.T) {
			fake := newFakePrometheus(t)
			fake.scrape = matrix(stateSamples("LIVE", nodeNow, c.scrape))
			handler, _ := seriesHandler(t, fake.server.URL+"/prom", fake.client(), "ch-a")
			query := "name=filled&name=freshness"
			if c.named {
				query += "&" + span(nodeNow.Add(-c.span), nodeNow)
			}
			decodeSeries(t, do(t, handler, http.MethodGet, seriesTarget("ch-a", query), nil))
			sent := ranged(fake.sent())
			rate := `max by (track) (rate(open_origin_segments_filled_total{channel="ch-a"}[` + c.rate + `]))`
			gauge := `max by (track) (` + c.gauge + `)`
			for _, query := range []string{rate, gauge} {
				params, found := sent[query]
				if !found {
					t.Errorf("%s was not sent; sent %v", query, sent)
					continue
				}
				if got, want := params.Get("start"), strconv.FormatInt(nodeNow.Add(-c.span).Unix(), 10); got != want {
					t.Errorf("start = %s, want %s", got, want)
				}
				if got := params.Get("step"); got != c.step {
					t.Errorf("step = %s, want %s", got, c.step)
				}
			}
		})
	}
}

// TestTheSeriesRouteSendsNothingForAnUnlistedName: the browser names a series
// and never writes PromQL, a span over 24 h is refused naming the bound, and a
// channel id is a quoted label value whatever it holds.
func TestTheSeriesRouteSendsNothingForAnUnlistedName(t *testing.T) {
	fake := newFakePrometheus(t)
	handler, _ := seriesHandler(t, fake.server.URL+"/prom", fake.client(), "ch-a")
	for _, name := range []string{"", "up", "freshness)", `open_origin_segment_freshness_seconds{channel="ch-a"}`} {
		for _, query := range []string{"name=" + url.QueryEscape(name), "name=freshness&name=" + url.QueryEscape(name)} {
			response := do(t, handler, http.MethodGet, seriesTarget("ch-a", query), nil)
			if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "is not a series this node answers") {
				t.Errorf("%s = %d %q, want a 400 naming it", query, response.Code, response.Body)
			}
		}
	}
	for query, sentence := range map[string]string{
		"": "name a series",
		// One query per series a request names, so a repeat cannot fan one
		// request out into any number of them (#1540 review B3).
		"name=freshness&name=bitrate&name=freshness": `"freshness" is named more than once`,
		"name=freshness&from=yesterday":              "from is not an RFC 3339 instant: yesterday",
		"name=freshness&" + span(nodeNow, nodeNow):   "from must be before to",
		"name=freshness&" + span(nodeNow.Add(-24*time.Hour-time.Second), nodeNow): "the span from 2026-08-13T10:59:59Z to " +
			"2026-08-14T11:00:00Z is longer than the 24h0m0s bound; ask for at most 24h0m0s",
	} {
		response := do(t, handler, http.MethodGet, seriesTarget("ch-a", query), nil)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), sentence) {
			t.Errorf("%q = %d %q, want a 400 saying %q", query, response.Code, response.Body, sentence)
		}
	}
	if response := do(t, handler, http.MethodGet, seriesTarget("ch-b", "name=freshness"), nil); response.Code != http.StatusNotFound {
		t.Errorf("a channel this node does not run = %d %q, want a 404", response.Code, response.Body)
	}
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("a refused request sent Prometheus %v", sent)
	}
	decodeSeries(t, do(t, handler, http.MethodGet,
		seriesTarget("ch-a", "name=freshness&"+span(nodeNow.Add(-24*time.Hour), nodeNow)), nil))

	const hostile = `ch"} or vector(1) or up{x="\`
	fake = newFakePrometheus(t)
	handler, _ = seriesHandler(t, fake.server.URL+"/prom", fake.client(), hostile)
	decodeSeries(t, do(t, handler, http.MethodGet, seriesTarget(hostile, "name=freshness"), nil))
	const label = `{channel="ch\"} or vector(1) or up{x=\"\\"}`
	for i, want := range []string{"open_origin_channel_state" + label + "[300s]",
		"max by (track) (open_origin_segment_freshness_seconds" + label + ")"} {
		if got := fake.sent()[i].Query().Get("query"); got != want {
			t.Errorf("channel %q is sent as %q, want %q", hostile, got, want)
		}
	}
}

// TestTheSeriesRouteReadsPrometheusURLPerRequest: a reload that repoints
// prometheus.url is the next request's server, and one that removes it is the
// next request's 404.
func TestTheSeriesRouteReadsPrometheusURLPerRequest(t *testing.T) {
	first, second := newFakePrometheus(t), newFakePrometheus(t)
	handler, deps := seriesHandler(t, first.server.URL+"/prom", http.DefaultClient, "ch-a")
	decodeSeries(t, do(t, handler, http.MethodGet, seriesTarget("ch-a", "name=freshness"), nil))

	reload := func(base string) {
		t.Helper()
		next, err := prometheusAt(base, "")()
		if err != nil {
			t.Fatal(err)
		}
		deps.Store.Swap(next)
	}
	reload(second.server.URL + "/prom")
	decodeSeries(t, do(t, handler, http.MethodGet, seriesTarget("ch-a", "name=freshness"), nil))
	if len(first.sent()) != 2 || len(second.sent()) != 2 {
		t.Errorf("before and after the reload the servers were sent %d and %d calls, want 2 each",
			len(first.sent()), len(second.sent()))
	}
	reload("")
	if response := do(t, handler, http.MethodGet, seriesTarget("ch-a", "name=freshness"), nil); response.Code != http.StatusNotFound {
		t.Errorf("with prometheus.url removed = %d %q, want a 404", response.Code, response.Body)
	}
}

// TestTheSeriesAnswerOutlivesAShortWriteTimeout: the control listener's
// writeTimeout runs from when the request was read, so one shorter than
// Prometheus's answer would cut the route's (#1540 review N8).
func TestTheSeriesAnswerOutlivesAShortWriteTimeout(t *testing.T) {
	const write = 200 * time.Millisecond
	fake := newFakePrometheus(t)
	fake.rangeDelay = 2 * write
	handler, _ := control(t, prometheusAt(fake.server.URL+"/prom", `listeners: control: writeTimeout: "200ms"`),
		scripted{{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch}},
		func(o *Options) { o.Prometheus = fake.client() })
	server := httptest.NewUnstartedServer(handler)
	server.Config.WriteTimeout = write
	server.Start()
	t.Cleanup(server.Close)

	response, err := http.Get(server.URL + seriesTarget("ch-a", "name=freshness"))
	if err != nil {
		t.Fatalf("the answer was cut: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil || response.StatusCode != http.StatusOK {
		t.Fatalf("GET = %d %q (%v), want the 200", response.StatusCode, body, err)
	}
}

// TestTheSeriesRouteAnswersWhyThereIsNoTrend: each way Prometheus cannot
// answer is a sentence the console prints where the charts would be, and every
// call is bounded at 5 s whatever the client. An unreachable, slow or young
// Prometheus is a 200 carrying the sentence, so the control listener counts no
// 5xx for it and an open console does not raise A21 (user decision D1, #1602).
func TestTheSeriesRouteAnswersWhyThereIsNoTrend(t *testing.T) {
	get := func(t *testing.T, handler http.Handler, ctx context.Context) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(ctx, http.MethodGet, seriesTarget("ch-a", "name=freshness"), nil)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		return recorder
	}
	expect := func(t *testing.T, response *httptest.ResponseRecorder, status int, sentence string) {
		t.Helper()
		if response.Code != status || !strings.Contains(response.Body.String(), sentence) {
			t.Errorf("= %d %q, want %d saying %q", response.Code, response.Body, status, sentence)
		}
	}
	outage := func(t *testing.T, handler http.Handler, ctx context.Context, sentence string) {
		t.Helper()
		if body := decodeSeries(t, get(t, handler, ctx)); !strings.Contains(body.Error, sentence) || len(body.Series) != 0 || body.Step != 0 {
			t.Errorf("the answer is %+v, want no series and the error %q", body, sentence)
		}
		noControl5xx(t, handler)
	}
	serving := func(t *testing.T, base string, client *http.Client) http.Handler {
		t.Helper()
		handler, _ := seriesHandler(t, base, client, "ch-a")
		return handler
	}

	t.Run("no prometheus.url", func(t *testing.T) {
		fake := newFakePrometheus(t)
		expect(t, get(t, serving(t, "", fake.client()), context.Background()),
			http.StatusNotFound, "this node names no Prometheus server (prometheus.url), so it draws no trends")
		if len(fake.sent()) != 0 {
			t.Errorf("with no prometheus.url the route sent %v", fake.sent())
		}
	})
	t.Run("unreachable", func(t *testing.T) {
		fake := newFakePrometheus(t)
		base := fake.server.URL + "/prom"
		fake.server.Close()
		outage(t, serving(t, base, nil), context.Background(), "series: Prometheus at "+base+": it could not be reached: ")
	})
	t.Run("slow", func(t *testing.T) {
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		t.Cleanup(slow.Close)
		t.Cleanup(func() { close(release) })
		// The request's own deadline stands in for the 5 s, so the test does
		// not wait it out; the bound itself is asserted below.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		outage(t, serving(t, slow.URL, nil), ctx, "it did not answer within 5s")
	})
	t.Run("a refused query is that series' error", func(t *testing.T) {
		fake := newFakePrometheus(t)
		fake.rangeStatus, fake.rangeAnswer = http.StatusBadRequest,
			`{"status":"error","errorType":"bad_data","error":"1:1: parse error: unexpected end of input"}`
		body := decodeSeries(t, get(t, serving(t, fake.server.URL+"/prom", fake.client()), context.Background()))
		if want := "series: Prometheus at " + fake.server.URL + "/prom: it refused the query (400 Bad Request): " +
			"1:1: parse error: unexpected end of input"; len(body.Series) != 1 || body.Series[0].Error != want {
			t.Errorf("the answer is %+v, want the series' error %q", body.Series, want)
		}
	})
	t.Run("not a Prometheus", func(t *testing.T) {
		fake := newFakePrometheus(t)
		outage(t, serving(t, fake.server.URL+"/elsewhere", fake.client()), context.Background(),
			"it answered 404 Not Found with no Prometheus API body")
	})
	t.Run("no node running the channel is scraped", func(t *testing.T) {
		fake := newFakePrometheus(t)
		fake.scrape = matrix()
		outage(t, serving(t, fake.server.URL+"/prom", fake.client()), context.Background(),
			`it holds fewer than two samples of open_origin_channel_state{channel="ch-a"} in the 5m0s `+
				`before 2026-08-14T11:00:00Z: as Prometheus sees channel "ch-a", no node running it is scraped, so there is nothing to chart`)
		if calls := fake.sent(); len(calls) != 1 {
			t.Errorf("with no scrape interval the route sent %d calls, want the one that found none", len(calls))
		}
	})
	// A series of one sample has no spacing, so it says nothing of the scrape
	// (#1644): the interval is the other series' 15 s, not the sentinel no
	// spacing is, which would overflow the step.
	t.Run("a series of one sample is no spacing", func(t *testing.T) {
		fake := newFakePrometheus(t)
		fake.scrape = matrix(stateSamples("LIVE", nodeNow, 15*time.Second),
			fmt.Sprintf(`{"metric":{"__name__":"open_origin_channel_state","state":"FILLER"},"values":[[%d,"1"]]}`, nodeNow.Unix()))
		body := decodeSeries(t, get(t, serving(t, fake.server.URL+"/prom", fake.client()), context.Background()))
		if body.Error != "" || body.Step != 15 {
			t.Errorf("the answer's step is %v (error %q), want the 15 s scrape interval", body.Step, body.Error)
		}
		for query, params := range ranged(fake.sent()) {
			if got := params.Get("step"); got != "15" {
				t.Errorf("%s was sent at step %s, want 15", query, got)
			}
		}
	})
	t.Run("every call is bounded", func(t *testing.T) {
		fake := newFakePrometheus(t)
		decodeSeries(t, get(t, serving(t, fake.server.URL+"/prom", fake.client()), context.Background()))
		// The bound is user decision #1510's 5 s, written out here and not taken
		// from prometheusTimeout: a constant moved to 6 s or 3 s agrees with
		// itself. The deadline is set when the request starts, so a call's is
		// ahead by a little under the whole 5 s, never by 4 s or less.
		for _, ahead := range fake.deadlines {
			if ahead <= 4*time.Second || ahead > 5*time.Second {
				t.Errorf("a call's deadline is %s ahead, want in (4s, 5s]", ahead)
			}
		}
		if len(fake.deadlines) != 2 {
			t.Errorf("%d calls recorded a deadline, want 2", len(fake.deadlines))
		}
	})
}
