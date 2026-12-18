package monitor

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
)

// GET /api/node/series, the overview's node panel and all node trends (#1550's
// visual spec §12): the node route's templates, each kept per instance, and its
// refusals, on the channel route's terms that series_test.go asserts. Its
// fake Prometheus and helpers are series_test.go's.

// everyNodeSeries names every series the node route answers, in the order of
// #1550's visual spec §12.
const everyNodeSeries = "name=units&name=delivery&name=deliveryp95&name=deliveryp95all&name=holds&name=control&name=controlp95" +
	"&name=refusals&name=previews&name=previewfailures&name=previewp95&name=tlsexpiry&name=tlsrenewals" +
	"&name=slew&name=cpu&name=rss&name=goroutines"

func nodeSeriesTarget(query string) string { return "/api/node/series?" + query }

// TestTheNodeSeriesRouteKeepsEachInstance: the node route (#1550's visual spec
// §12) sends each name its template under the channel route's rules, keeps the
// instance label because the node cannot tell which scrape target is itself,
// limits the process and Go runtime series to open-origin nodes, and answers one
// line per instance and label. The golden is the body the console's node panel
// draws.
func TestTheNodeSeriesRouteKeepsEachInstance(t *testing.T) {
	const nodes = ` and on (instance) open_origin_node_units_budget`
	want := []string{
		`label_replace(max by (instance) (open_origin_node_units_used), "line", "used", "", "")` +
			` or label_replace(max by (instance) (open_origin_node_units_budget), "line", "budget", "", "")`,
		`sum by (instance, code) (rate(open_origin_delivery_requests_total[60s]))`,
		`histogram_quantile(0.95, sum by (instance, kind, le) (rate(open_origin_delivery_request_duration_milliseconds_bucket[60s])))`,
		`histogram_quantile(0.95, sum by (instance, le) (rate(open_origin_delivery_request_duration_milliseconds_bucket[60s])))`,
		`sum by (instance, outcome) (rate(open_origin_delivery_manifest_holds_total[60s]))`,
		`sum by (instance, code) (rate(open_origin_control_requests_total[60s]))`,
		`histogram_quantile(0.95, sum by (instance, le) (rate(open_origin_control_request_duration_milliseconds_bucket[60s])))`,
		`sum by (instance, reason) (rate(open_origin_ingest_refusals_total[60s]))`,
		`sum by (instance) (rate(open_origin_preview_decodes_total[60s]))`,
		`sum by (instance, reason) (rate(open_origin_preview_failures_total[60s]))`,
		`histogram_quantile(0.95, sum by (instance, le) (rate(open_origin_preview_decode_duration_milliseconds_bucket[60s])))`,
		`max by (instance, listener) ((open_origin_tls_certificate_expiry_seconds - time()) / 86400)`,
		`sum by (instance) (rate(open_origin_tls_renewal_failures_total[60s]))`,
		`max by (instance) (open_origin_node_clock_slew_ppm)`,
		`max by (instance) (rate(process_cpu_seconds_total[60s]))` + nodes,
		`max by (instance) (process_resident_memory_bytes)` + nodes,
		`max by (instance) (go_goroutines)` + nodes,
	}
	if len(want) != len(nodeSeriesTemplates) {
		t.Fatalf("the node route answers %d names; this test checks %d", len(nodeSeriesTemplates), len(want))
	}
	from := nodeNow.Add(-time.Hour)
	at := func(seconds int) string {
		return strconv.FormatInt(from.Add(time.Duration(seconds)*time.Second).Unix(), 10)
	}
	fake := newFakePrometheus(t)
	fake.answers = map[string]string{
		"open_origin_node_units_used": matrix(
			`{"metric":{"instance":"node-b:9090","line":"used"},"values":[[`+at(0)+`,"120"]]}`,
			`{"metric":{"instance":"node-a:9090","line":"budget"},"values":[[`+at(0)+`,"700"],[`+at(15)+`,"700"]]}`,
			`{"metric":{"instance":"node-a:9090","line":"used"},"values":[[`+at(0)+`,"340"],[`+at(15)+`,"NaN"]]}`),
		"open_origin_delivery_requests_total": matrix(
			`{"metric":{"instance":"node-a:9090","code":"503"},"values":[[`+at(0)+`,"0.5"]]}`,
			`{"metric":{"instance":"node-a:9090","code":"200"},"values":[[`+at(0)+`,"42"]]}`),
	}
	handler, _ := seriesHandler(t, fake.server.URL+"/prom/", fake.client(), "ch-a")

	response := do(t, handler, http.MethodGet, nodeSeriesTarget(everyNodeSeries+"&"+span(from, nodeNow)), nil)
	body := decodeSeries(t, response)
	testgolden.Assert(t, "node", response.Body.Bytes())

	calls := fake.sent()
	if len(calls) != 1+len(want) || calls[0].Query().Get("query") != `open_origin_node_units_budget[300s]` {
		t.Fatalf("one request sent %v, want the scrape interval's call on open_origin_node_units_budget and then one range per name", calls)
	}
	sent := ranged(calls)
	for i, query := range want {
		if params, found := sent[query]; !found || params.Get("step") != "15" {
			t.Errorf("%s was not sent at a 15 s step; sent %q", query, slices.Sorted(maps.Keys(sent)))
		}
		if got := body.Series[i]; got.Query != query || got.Error != "" {
			t.Errorf("series %d answers %+v, want the query %s", i, got, query)
		}
	}
	if body.Channel != "" || body.Step != 15 {
		t.Errorf("the answer is %+v, want no channel and a 15 s step", body)
	}
	// One line per instance and the label beside it, sorted by both.
	t0 := float64(from.Unix())
	if got, want := fmt.Sprint(body.Series[0].Lines), fmt.Sprint([]seriesLine{
		{Instance: "node-a:9090", Label: "budget", Points: [][2]float64{{t0, 700}, {t0 + 15, 700}}},
		{Instance: "node-a:9090", Label: "used", Points: [][2]float64{{t0, 340}}},
		{Instance: "node-b:9090", Label: "used", Points: [][2]float64{{t0, 120}}},
	}); got != want {
		t.Errorf("units answers %s, want %s", got, want)
	}

	// At 6 h the step is 90 s: a gauge is the highest sample in the step, and
	// the open-origin-only limit stays outside the aggregation.
	fake = newFakePrometheus(t)
	handler, _ = seriesHandler(t, fake.server.URL+"/prom/", fake.client(), "ch-a")
	decodeSeries(t, do(t, handler, http.MethodGet,
		nodeSeriesTarget("name=rss&name=cpu&"+span(nodeNow.Add(-6*time.Hour), nodeNow)), nil))
	sent = ranged(fake.sent())
	for _, query := range []string{
		`max by (instance) (max_over_time(process_resident_memory_bytes[90s]))` + nodes,
		`max by (instance) (rate(process_cpu_seconds_total[90s]))` + nodes,
	} {
		if _, found := sent[query]; !found {
			t.Errorf("%s was not sent; sent %q", query, slices.Sorted(maps.Keys(sent)))
		}
	}
}

// TestTheNodeSeriesRouteRefusesAsTheChannelRouteDoes: a name that is not a node
// series, a channel series among them, a repeated name and a span over the
// bound are each a 400 that sends Prometheus nothing; no open-origin node scraped
// is a 200 saying so, which the control listener counts as no 5xx (user
// decision D1, #1602).
func TestTheNodeSeriesRouteRefusesAsTheChannelRouteDoes(t *testing.T) {
	fake := newFakePrometheus(t)
	handler, _ := seriesHandler(t, fake.server.URL+"/prom", fake.client(), "ch-a")
	for query, sentence := range map[string]string{
		"":                           "node series: name a series",
		"name=freshness":             `node series: "freshness" is not a series this node answers`,
		"name=cpu&name=rss&name=cpu": `node series: "cpu" is named more than once`,
		"name=cpu&" + span(nodeNow.Add(-24*time.Hour-time.Second), nodeNow): "is longer than the 24h0m0s bound",
	} {
		response := do(t, handler, http.MethodGet, nodeSeriesTarget(query), nil)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), sentence) {
			t.Errorf("%q = %d %q, want a 400 saying %q", query, response.Code, response.Body, sentence)
		}
	}
	if sent := fake.sent(); len(sent) != 0 {
		t.Errorf("a refused request sent Prometheus %v", sent)
	}
	fake.scrape = matrix()
	body := decodeSeries(t, do(t, handler, http.MethodGet, nodeSeriesTarget("name=cpu"), nil))
	if want := `node series: Prometheus at ` + fake.server.URL + `/prom: it holds fewer than two samples of open_origin_node_units_budget ` +
		`in the 5m0s before 2026-08-14T11:00:00Z: as Prometheus sees it, no open-origin node is scraped, so there is nothing to chart`; body.Error != want ||
		len(body.Series) != 0 {
		t.Errorf("with no node scraped the answer is %+v, want no series and the error %q", body, want)
	}
	noControl5xx(t, handler)
}
