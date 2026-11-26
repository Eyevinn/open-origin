package monitor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The console's trends (operator console FR-6, MON-16): a channel's named
// series, answered by the Prometheus server at prometheus.url. The node keeps no
// history of its own: Prometheus already scrapes it, so a trend is a query.
//
// A trend is the channel as Prometheus sees it, across every node it scrapes
// that runs the channel: the node does not know which scrape target is itself
// (lead decision, #1510). So no template adds nodes together. A gauge is the
// highest node's, and so is a counter's rate, which a redundant pair both
// count.

// seriesTemplate is one series' PromQL: its metric, whether it is a gauge, and
// the aggregation around the channel's expression at %s.
type seriesTemplate struct {
	metric string
	gauge  bool
	shape  string
}

// seriesTemplates are the series the channel route answers, by name (user
// decisions, #1510 and #1550's visual spec §8), in the spec's five groups:
// output, input, timing, pipeline, and storage and retention. The browser names
// them and never writes PromQL.
//
// open_origin_ingest_bitrate_bps is a reading held until the next window closes,
// not a counter (its help text), so it is plotted as it is, with no rate().
// Re-anchors and spill packs are a rate per minute rather than an increase over
// the rate's range, so the axis means the same at every span. A pull input's
// counters are summed over the objects and inputs of one node before the
// highest node is taken, so a line is a reason or an outcome.
var seriesTemplates = map[string]seriesTemplate{
	"freshness": {"open_origin_segment_freshness_seconds", true, `max by (track) (%s)`},
	"produced":  {"open_origin_segments_produced_total", false, `max by (track) (%s)`},
	"missed":    {"open_origin_segments_missed_deadline_total", false, `max by (track) (%s)`},
	"filled":    {"open_origin_segments_filled_total", false, `max by (track) (%s)`},
	"refused":   {"open_origin_segments_refused_total", false, `max by (track) (%s)`},
	"missing":   {"open_origin_track_missing", true, `max by (track) (%s)`},

	"bitrate":      {"open_origin_ingest_bitrate_bps", true, `max by (input) (%s)`},
	"datagrams":    {"open_origin_ingest_datagrams_per_second", true, `max by (input) (%s)`},
	"jitter":       {"open_origin_ingest_jitter_seconds", true, `max by (input) (%s)`},
	"muxdelayp95":  {"open_origin_ingest_mux_delay_seconds_bucket", false, `max by (input) (histogram_quantile(0.95, sum by (instance, input, le) (%s)))`},
	"reordered":    {"open_origin_ingest_reordered_packets_total", false, `max by (input) (%s)`},
	"srtlatency":   {"open_origin_ingest_srt_latency_seconds", true, `max by (input) (%s)`},
	"srtrtt":       {"open_origin_ingest_srt_rtt_seconds", true, `max by (input) (%s)`},
	"oneway":       {"open_origin_ingest_oneway_latency_seconds", true, `max by (input) (%s)`},
	"pullfailures": {"open_origin_pull_fetch_failures_total", false, `max by (reason) (sum without (input, object) (%s))`},
	"pullhedges":   {"open_origin_pull_hedges_total", false, `max by (outcome) (sum without (input, object) (%s))`},
	"active":       {"open_origin_input_active", true, `max by (input) (%s)`},

	"reanchors":    {"open_origin_reanchors_total", false, `60 * max by (cause) (%s)`},
	"avdrift":      {"open_origin_av_drift_seconds", true, `max(%s)`},
	"trackoffset":  {"open_origin_track_offset_seconds", true, `max by (track) (%s)`},
	"unanchorable": {"open_origin_units_unanchorable_total", false, `max by (track) (sum without (reason) (%s))`},
	"implausible":  {"open_origin_pts_implausible_total", false, `max by (track) (%s)`},
	"clockskew":    {"open_origin_ingest_clock_skew_seconds", true, `max by (track) (%s)`},

	"dropped": {"open_origin_dropped_units_total", false, `max by (edge) (sum without (track) (%s))`},
	"queue":   {"open_origin_queue_depth", true, `max by (edge) (%s)`},

	"resident":          {"open_origin_partition_resident_segments", true, `max by (track) (%s)`},
	"evictions":         {"open_origin_partition_evictions_total", false, `max by (track) (%s)`},
	"spillpacks":        {"open_origin_spill_packs_total", false, `60 * max by (track) (%s)`},
	"spillrefused":      {"open_origin_spill_packs_refused_total", false, `60 * max by (track) (%s)`},
	"spillreadfailures": {"open_origin_spill_read_failures_total", false, `max by (track) (%s)`},
	"spillbytes":        {"open_origin_spill_resident_bytes", true, `max by (track) (%s)`},
	"timeshift":         {"open_origin_time_shift_depth_seconds", true, `max(%s)`},
}

// openOriginNodes keeps a node-wide series to the targets that are open-origin
// nodes: every one exports open_origin_node_units_budget from its first scrape
// (nodeCollector), and the process_* and go_* series every Go program a
// Prometheus scrapes exports are not this node's.
const openOriginNodes = ` and on (instance) open_origin_node_units_budget`

// nodeSeriesTemplates are the series the node route answers, by name (user
// decision, #1550's visual spec §12), in its eight groups: capacity, delivery,
// control, ingest doors, preview, TLS, clock and process. The node cannot tell
// which scrape target is itself, so every one keeps the instance label: a line
// is one node's, and within a node a series is summed over what it does not
// name.
//
// units draws the budget beside the units used, each line named by its line
// label. The budget is a setting and not a reading: it moves only on a reload,
// so it is plotted as it is. A certificate's expiry is in days from each step.
var nodeSeriesTemplates = map[string]seriesTemplate{
	"units": {"open_origin_node_units_used", true, `label_replace(max by (instance) (%s), "line", "used", "", "")` +
		` or label_replace(max by (instance) (open_origin_node_units_budget), "line", "budget", "", "")`},

	"delivery":    {"open_origin_delivery_requests_total", false, `sum by (instance, code) (%s)`},
	"deliveryp95": {"open_origin_delivery_request_duration_milliseconds_bucket", false, `histogram_quantile(0.95, sum by (instance, kind, le) (%s))`},
	// The overview's delivery p95 sparkline: every request's, which the highest
	// kind's is not (lead decision, #1553).
	"deliveryp95all": {"open_origin_delivery_request_duration_milliseconds_bucket", false, `histogram_quantile(0.95, sum by (instance, le) (%s))`},
	"holds":          {"open_origin_delivery_manifest_holds_total", false, `sum by (instance, outcome) (%s)`},

	"control":    {"open_origin_control_requests_total", false, `sum by (instance, code) (%s)`},
	"controlp95": {"open_origin_control_request_duration_milliseconds_bucket", false, `histogram_quantile(0.95, sum by (instance, le) (%s))`},

	"refusals": {"open_origin_ingest_refusals_total", false, `sum by (instance, reason) (%s)`},

	"previews":        {"open_origin_preview_decodes_total", false, `sum by (instance) (%s)`},
	"previewfailures": {"open_origin_preview_failures_total", false, `sum by (instance, reason) (%s)`},
	"previewp95":      {"open_origin_preview_decode_duration_milliseconds_bucket", false, `histogram_quantile(0.95, sum by (instance, le) (%s))`},

	"tlsexpiry":   {"open_origin_tls_certificate_expiry_seconds", true, `max by (instance, listener) ((%s - time()) / 86400)`},
	"tlsrenewals": {"open_origin_tls_renewal_failures_total", false, `sum by (instance) (%s)`},

	"slew": {"open_origin_node_clock_slew_ppm", true, `max by (instance) (%s)`},

	"cpu":        {"process_cpu_seconds_total", false, `max by (instance) (%s)` + openOriginNodes},
	"rss":        {"process_resident_memory_bytes", true, `max by (instance) (%s)` + openOriginNodes},
	"goroutines": {"go_goroutines", true, `max by (instance) (%s)` + openOriginNodes},
}

// query fills the template for a selector: the quoted channel label's, or none
// for a node series. A counter is a rate over the larger of the step and four
// scrapes (lead decision, #1510): a range under two scrapes has no rate at all.
// A gauge at a step longer than the scrape is the highest sample in the step,
// so an outage shorter than the step is not stepped over (lead decision, #1510).
func (s seriesTemplate) query(selector string, step, scrape time.Duration) string {
	expression := s.metric + selector
	switch {
	case !s.gauge:
		expression = "rate(" + expression + "[" + promDuration(max(step, 4*scrape)) + "])"
	case step > scrape:
		expression = "max_over_time(" + expression + "[" + promDuration(step) + "])"
	}
	return fmt.Sprintf(s.shape, expression)
}

const (
	// seriesPoints is how many points a span is cut into: about one per two
	// pixels of a chart (user decision, #1510).
	seriesPoints = 240
	// seriesSpan is the span a request that names no from asks for, and
	// seriesSpanBound the longest it may ask for: the console's default and
	// its longest choice (lead decision, #1510).
	seriesSpan      = time.Hour
	seriesSpanBound = 24 * time.Hour
	// prometheusTimeout bounds every query of one request (user decision, #1510).
	prometheusTimeout = 5 * time.Second
	// scrapeLookback is how far back the route looks for the samples it learns
	// the scrape interval from: Prometheus's default lookback delta, past which
	// Prometheus itself takes a series for stale between two scrapes.
	scrapeLookback = 5 * time.Minute
)

// seriesResponse is GET /api/channels/{id}/series and GET /api/node/series: the
// span and step every named series was evaluated over, and each series in the
// order it was named. The node's answer names no channel. Error is the
// sentence saying why Prometheus answered no series at all, with no step and
// no series beside it.
type seriesResponse struct {
	Channel string        `json:"channel,omitempty"`
	From    string        `json:"from"`
	To      string        `json:"to"`
	Step    float64       `json:"step,omitempty"`
	Error   string        `json:"error,omitempty"`
	Series  []namedSeries `json:"series"`
}

// namedSeries is one series: the query sent, and either one line per label
// value or the sentence saying why Prometheus gave none.
type namedSeries struct {
	Name  string       `json:"name"`
	Query string       `json:"query"`
	Error string       `json:"error,omitempty"`
	Lines []seriesLine `json:"lines"`
}

// seriesLine is one label value's points, each [unix seconds, value]. A step
// Prometheus holds no value for has no point, which the chart draws as a gap.
// A node series' line also names its scrape target, instance, and its label is
// the other label the template keeps, "" when it keeps none.
type seriesLine struct {
	Instance string       `json:"instance,omitempty"`
	Label    string       `json:"label"`
	Points   [][2]float64 `json:"points"`
}

// seriesRoute is GET /api/channels/{id}/series?name=&name=…&from=&to=, a
// channel's named series from the Prometheus server at prometheus.url, queried
// through h.prometheus (operator console FR-6, MON-16).
//
// to defaults to now and from to seriesSpan before it, both RFC 3339, and a
// span over seriesSpanBound is a 400. The step is the span over seriesPoints,
// at least the scrape interval. Prometheus does not report its scrape interval
// in a query's answer, so the route learns it from the data, once per request
// (scrapeInterval). The console names every series in one request, so a
// Prometheus that never answers holds one of the browser's connections to this
// listener and not all of them.
//
// Every refusal is a sentence the console prints where the charts would be: no
// prometheus.url is a 404. A Prometheus that is unreachable or slow on the
// scrape-interval call, or has no samples of the channel, is a 200 whose error
// says so, as a range query Prometheus refuses, or does not answer within the
// bound, is that series' error in a 200, beside the others: a Prometheus
// outage is not a 5xx of the control listener, which A21 reads (user decision
// D1, #1602). A name is asked for once: a
// repeated one is a 400, so a request sends at most one query per series.
func (h *controlHandler) seriesRoute(w http.ResponseWriter, r *http.Request) {
	channel := api.ChannelID(chi.URLParam(r, "id"))
	if !h.runs(channel) {
		writeText(w, http.StatusNotFound, "series: this node does not run a channel called "+string(channel)+"\n")
		return
	}
	label := strconv.Quote(string(channel))
	h.series(w, r, seriesAsk{route: "series", templates: seriesTemplates, channel: string(channel),
		selector: "{channel=" + label + "}", scraped: "open_origin_channel_state{channel=" + label + "}",
		nothing: "as Prometheus sees channel " + label + ", no node running it is scraped, so there is nothing to chart"})
}

// nodeSeriesRoute is GET /api/node/series?name=&name=…&from=&to=, the node-wide
// series of every open-origin node the Prometheus at prometheus.url scrapes, one
// line per instance (#1550's visual spec §12). It answers on the channel
// route's terms: the same span, step, rate range, bound and refusals, with the
// scrape interval learned from open_origin_node_units_budget, which every node
// exports from its first scrape.
func (h *controlHandler) nodeSeriesRoute(w http.ResponseWriter, r *http.Request) {
	h.series(w, r, seriesAsk{route: "node series", templates: nodeSeriesTemplates,
		scraped: "open_origin_node_units_budget",
		nothing: "as Prometheus sees it, no open-origin node is scraped, so there is nothing to chart"})
}

// seriesAsk is what one of the two series routes asks of Prometheus.
type seriesAsk struct {
	route     string // the refusals' prefix
	templates map[string]seriesTemplate
	channel   string // the answer's channel; "" for the node
	selector  string // the label matcher each template's metric takes; "" for the node
	scraped   string // the series the scrape interval is learned from
	nothing   string // what fewer than two samples of scraped means
}

// series answers the named series of ask.templates, on the terms seriesRoute
// states.
func (h *controlHandler) series(w http.ResponseWriter, r *http.Request, ask seriesAsk) {
	names := r.URL.Query()["name"]
	if len(names) == 0 {
		writeText(w, http.StatusBadRequest, ask.route+": name a series\n")
		return
	}
	for i, name := range names {
		if _, listed := ask.templates[name]; !listed {
			writeText(w, http.StatusBadRequest, fmt.Sprintf("%s: %q is not a series this node answers\n", ask.route, name))
			return
		}
		if slices.Contains(names[:i], name) {
			writeText(w, http.StatusBadRequest, fmt.Sprintf("%s: %q is named more than once\n", ask.route, name))
			return
		}
	}
	from, to, refusal := h.seriesSpan(r)
	if refusal != "" {
		writeText(w, http.StatusBadRequest, ask.route+": "+refusal+"\n")
		return
	}
	// Read per request, so a reload repoints or removes it.
	cfg, _ := h.store.Current()
	if cfg == nil || cfg.Prometheus == nil {
		writeText(w, http.StatusNotFound, ask.route+": this node names no Prometheus server (prometheus.url), so it draws no trends\n")
		return
	}
	base, err := url.Parse(cfg.Prometheus.URL)
	if err != nil {
		// The loader refused any URL that does not parse (checkPrometheus).
		writeText(w, http.StatusInternalServerError, ask.route+": prometheus.url does not parse\n")
		return
	}
	// A writeTimeout shorter than the wait would cut the answer, the timeout's
	// sentence among them.
	if by, moves := h.transactions.afterWait(prometheusTimeout); moves {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(by))
	}

	ctx, cancel := context.WithTimeout(r.Context(), prometheusTimeout)
	defer cancel()
	client := h.prometheus
	if client == nil {
		client = http.DefaultClient
	}
	prometheus := prometheusAPI{client: client, base: base}
	failed := func(err error) string {
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("it did not answer within %s", prometheusTimeout)
		}
		return ask.route + ": Prometheus at " + base.Redacted() + ": " + err.Error()
	}

	scrape, err := prometheus.scrapeInterval(ctx, ask.scraped, to)
	if err == nil && scrape <= 0 {
		err = fmt.Errorf("it holds fewer than two samples of %s in the %s before %s: %s",
			ask.scraped, scrapeLookback, to.UTC().Format(time.RFC3339), ask.nothing)
	}
	body := seriesResponse{Channel: ask.channel, From: from.UTC().Format(time.RFC3339),
		To: to.UTC().Format(time.RFC3339), Series: []namedSeries{}}
	w.Header().Set("Cache-Control", "no-store")
	if err != nil {
		body.Error = failed(err)
		h.writeJSON(w, http.StatusOK, body)
		return
	}

	step := max(to.Sub(from)/seriesPoints, scrape)
	body.Step, body.Series = step.Seconds(), make([]namedSeries, len(names))
	var queries sync.WaitGroup
	for i, name := range names {
		answer := &body.Series[i]
		*answer = namedSeries{Name: name, Query: ask.templates[name].query(ask.selector, step, scrape)}
		queries.Go(func() {
			var err error
			if answer.Lines, err = prometheus.queryRange(ctx, answer.Query, from, to, step); err != nil {
				answer.Error = failed(err)
			}
		})
	}
	queries.Wait()
	h.writeJSON(w, http.StatusOK, body)
}

// seriesSpan reads the request's span, or the sentence refusing it.
func (h *controlHandler) seriesSpan(r *http.Request) (from, to time.Time, refusal string) {
	if to, refusal = instantParam(r, "to", h.clock.Now()); refusal != "" {
		return from, to, refusal
	}
	from, refusal = instantParam(r, "from", to.Add(-seriesSpan))
	return from, to, cmp.Or(refusal, spanRefusal(from, to, seriesSpanBound))
}

// promDuration writes d as a PromQL duration.
func promDuration(d time.Duration) string {
	if d%time.Second == 0 {
		return fmt.Sprintf("%ds", d/time.Second)
	}
	return fmt.Sprintf("%dms", d.Milliseconds())
}

// prometheusAPI is the two calls of Prometheus's HTTP API the route makes, under
// the server's base URL, a path prefix kept.
type prometheusAPI struct {
	client *http.Client
	base   *url.URL
}

// scrapeInterval learns how often Prometheus scrapes from the samples it holds
// of scraped: per series, the smallest spacing between two samples, and the
// largest of those over the series, so a range spans four scrapes of the
// slowest node scraped. The channel route asks open_origin_channel_state, which
// every node exports for every channel it runs and every state, and the node
// route open_origin_node_units_budget. Zero is fewer than two samples in
// scrapeLookback.
func (p prometheusAPI) scrapeInterval(ctx context.Context, scraped string, at time.Time) (time.Duration, error) {
	query := scraped + "[" + promDuration(scrapeLookback) + "]"
	lines, err := p.get(ctx, "api/v1/query", url.Values{"query": {query}, "time": {unixSeconds(at)}})
	var scrape time.Duration
	for _, line := range lines {
		spacing := time.Duration(math.MaxInt64)
		for i := 1; i < len(line.Values); i++ {
			if d := line.Values[i].at().Sub(line.Values[i-1].at()); d > 0 {
				spacing = min(spacing, d)
			}
		}
		if spacing < math.MaxInt64 {
			scrape = max(scrape, spacing)
		}
	}
	return scrape, err
}

// queryRange evaluates query over [from, to] at step. A value Prometheus
// writes as NaN or an infinity is no point, as JSON has no such number.
func (p prometheusAPI) queryRange(ctx context.Context, query string, from, to time.Time, step time.Duration) ([]seriesLine, error) {
	lines, err := p.get(ctx, "api/v1/query_range", url.Values{"query": {query},
		"start": {unixSeconds(from)}, "end": {unixSeconds(to)}, "step": {strconv.FormatFloat(step.Seconds(), 'f', -1, 64)}})
	series := make([]seriesLine, 0, len(lines))
	for _, line := range lines {
		out := seriesLine{Instance: line.Metric["instance"], Points: make([][2]float64, 0, len(line.Values))}
		// Each template aggregates by one label besides instance, or none, so a
		// line carries that one.
		for name, value := range line.Metric {
			if name != "instance" {
				out.Label = value
			}
		}
		for _, sample := range line.Values {
			if v, err := strconv.ParseFloat(sample.Value(), 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
				out.Points = append(out.Points, [2]float64{sample.Time(), v})
			}
		}
		series = append(series, out)
	}
	slices.SortFunc(series, func(a, b seriesLine) int {
		return cmp.Or(strings.Compare(a.Instance, b.Instance), strings.Compare(a.Label, b.Label))
	})
	return series, err
}

// promSample is one [unix seconds, "value"] pair as Prometheus writes it.
type promSample [2]any

func (s promSample) Time() float64 { t, _ := s[0].(float64); return t }

func (s promSample) Value() string { v, _ := s[1].(string); return v }

func (s promSample) at() time.Time { return time.UnixMilli(int64(math.Round(s.Time() * 1000))) }

type promLine struct {
	Metric map[string]string `json:"metric"`
	Values []promSample      `json:"values"`
}

// get makes one call and reads its matrix, or the reason it has none.
func (p prometheusAPI) get(ctx context.Context, path string, query url.Values) ([]promLine, error) {
	endpoint := p.base.JoinPath(path)
	endpoint.RawQuery = query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return nil, err
	}
	response, err := p.client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var cause *url.Error
		if errors.As(err, &cause) {
			err = cause.Err
		}
		return nil, fmt.Errorf("it could not be reached: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	var answer struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string     `json:"resultType"`
			Result     []promLine `json:"result"`
		} `json:"data"`
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("it answered %s with no Prometheus API body", response.Status)
	}
	switch {
	case answer.Status != "success":
		return nil, fmt.Errorf("it refused the query (%s): %s", response.Status, answer.Error)
	case answer.Data.ResultType != "matrix":
		return nil, fmt.Errorf("it answered a %s where a matrix was asked for", answer.Data.ResultType)
	}
	return answer.Data.Result, nil
}

func unixSeconds(at time.Time) string {
	return strconv.FormatFloat(float64(at.UnixMilli())/1000, 'f', -1, 64)
}
