// trends.js is the console's trends (operator console FR-6, MON-16, dev-1510,
// drawn as dev-1550's visual spec §7, §8 and §12 have them): on the channel page,
// four sparklines and all trends, over GET /api/channels/{id}/series; on the
// overview, the node panel's four sparklines and all node trends, over
// GET /api/node/series. Both routes ask the Prometheus server at
// prometheus.url: the node keeps no history of its own.
//
// A channel chart is the channel as Prometheus sees it, across every node it
// scrapes that runs the channel, each line the highest of those nodes (lead
// decision, dev-1510). A node chart keeps one line per scraped node (instance):
// the node cannot tell which scrape target is itself.
//
// Everything but mount and mountNode is pure, answers in and HTML out, so
// trends.test.mjs runs it under Node with no DOM over the body the Go test
// records (internal/monitor/testdata/TestTheSeriesRouteSendsEachNameItsTemplate).
// Each chart is drawn by hand as inline SVG: there is no chart library.
import { clock, escape, keep, recall, short } from './overview.js';

// The spans the operator picks from, in seconds, and the default (user
// decision 8, dev-1550). The trends and the node panel share the choice.
export const SPANS = [['1m', 60], ['15m', 900], ['1h', 3600], ['12h', 43200]];
export const DEFAULT_SPAN = 900;

// The route's points per span (seriesPoints, internal/monitor/series.go).
const POINTS = 240;

// After a failed read the charts are asked again no sooner than this span's
// step: 1 h over the route's 240 points, the 15 s scrape dev-1510's decision is
// written against, so a Prometheus that fails is not asked every 3.75 s.
const RETRY_SPAN = 3600;

// SERIES is every channel series the route answers, by its name, in its group
// (§8): internal/monitor/series.go holds each one's PromQL, which a chart's
// caption shows on hover.
export const SERIES = [
  ['Output', 'freshness', 'segment freshness by track', 's'],
  ['Output', 'produced', 'segments produced by track', '/s'],
  ['Output', 'missed', 'missed deadlines by track', '/s'],
  ['Output', 'filled', 'filled segments by track', '/s'],
  ['Output', 'refused', 'refused segments by track', '/s'],
  ['Output', 'missing', 'tracks missing', ''],
  ['Input', 'bitrate', 'ingest bitrate by input', 'bit/s'],
  ['Input', 'datagrams', 'datagrams by input', '/s'],
  ['Input', 'jitter', 'jitter by input', 's'],
  ['Input', 'muxdelayp95', 'mux delay p95 by input', 's'],
  ['Input', 'reordered', 'reordered packets by input', '/s'],
  ['Input', 'srtlatency', 'SRT latency by input', 's'],
  ['Input', 'srtrtt', 'SRT round trip by input', 's'],
  ['Input', 'oneway', 'one-way latency by input', 's'],
  ['Input', 'pullfailures', 'pull fetch failures by reason', '/s'],
  ['Input', 'pullhedges', 'pull hedges by outcome', '/s'],
  ['Input', 'active', 'active input', ''],
  ['Timing', 'reanchors', 're-anchors by cause', '/min'],
  ['Timing', 'avdrift', 'A/V drift', 's'],
  ['Timing', 'trackoffset', 'track offset by track', 's'],
  ['Timing', 'unanchorable', 'unanchorable units by track', '/s'],
  ['Timing', 'implausible', 'implausible PTS by track', '/s'],
  ['Timing', 'clockskew', 'clock skew by track', 's'],
  ['Pipeline', 'dropped', 'dropped units by edge', '/s'],
  ['Pipeline', 'queue', 'queue depth by edge', 'units'],
  ['Storage and retention', 'resident', 'RAM ring segments by track', 'segments'],
  ['Storage and retention', 'evictions', 'ring evictions by track', '/s'],
  ['Storage and retention', 'spillpacks', 'spill packs written by track', '/min'],
  ['Storage and retention', 'spillrefused', 'spill packs refused by track', '/min'],
  ['Storage and retention', 'spillreadfailures', 'spill read failures by track', '/s'],
  ['Storage and retention', 'spillbytes', 'spill bytes by track', 'B'],
  ['Storage and retention', 'timeshift', 'time-shift depth', 's'],
].map(([group, name, title, unit]) => ({ group, name, title, unit }));

// NODE_SERIES is every series all node trends draw (§12). The node route
// answers one more, deliveryp95all, the p95 over every kind that the delivery
// p95 sparkline draws (lead decision on dev-1553).
export const NODE_SERIES = [
  ['Capacity', 'units', 'units used and budget', 'units'],
  ['Delivery', 'delivery', 'requests by code', '/s'],
  ['Delivery', 'deliveryp95', 'request p95 by kind', 'ms'],
  ['Delivery', 'holds', 'manifest holds by outcome', '/s'],
  ['Control', 'control', 'requests by code', '/s'],
  ['Control', 'controlp95', 'request p95', 'ms'],
  ['Ingest doors', 'refusals', 'refusals by reason', '/s'],
  ['Preview', 'previews', 'decodes', '/s'],
  ['Preview', 'previewfailures', 'failures by cause', '/s'],
  ['Preview', 'previewp95', 'decode p95', 'ms'],
  ['TLS', 'tlsexpiry', 'days to certificate expiry', 'days'],
  ['TLS', 'tlsrenewals', 'renewal failures', '/s'],
  ['Clock', 'slew', 'wall-clock slew', 'ppm'],
  ['Process', 'cpu', 'CPU', 'cores'],
  ['Process', 'rss', 'resident memory', 'B'],
  ['Process', 'goroutines', 'goroutines', ''],
].map(([group, name, title, unit]) => ({ group, name, title, unit }));

const newest = (line) => line.points[line.points.length - 1];
const lastValues = (lines) => lines.filter((l) => l.points.length).map((l) => newest(l)[1]);
const sum = (values) => values.reduce((a, b) => a + b, 0);

// SPARKS are the channel page's four sparklines (§7): the series each draws
// and how its value is read from the answers, by name.
export const SPARKS = [
  { name: 'freshness', label: 'segment freshness · stalest track', unit: 's', value: (a) => Math.max(...lastValues(a.freshness)) },
  { name: 'bitrate', label: 'ingest bitrate · active input', unit: 'bit/s', value: activeBitrate },
  // zero: the counter is absent until its first event, so no line is zero.
  { name: 'missed', label: 'missed deadlines · all tracks', unit: '/s', value: (a) => sum(lastValues(a.missed)), zero: true },
  // One line, every track's summed at each instant (dev-1550 sitting).
  {
    name: 'spillbytes', label: 'segdir · all tracks', unit: 'B', value: (a) => sum(lastValues(a.spillbytes)),
    lines: (a) => perInstance(a.spillbytes, sum).map((l) => ({ ...l, label: 'all tracks' })),
  },
];

// activeBitrate is the bitrate of the input the active series marks 1; with no
// active line (no redundant group) the only input's, and with several inputs
// and no active line the highest.
export function activeBitrate(answers) {
  const lines = (answers.bitrate ?? []).filter((l) => l.points.length);
  const active = (answers.active ?? []).find((l) => l.points.length && newest(l)[1] === 1);
  const chosen = active && lines.find((l) => l.label === active.label);
  if (chosen) return newest(chosen)[1];
  return lines.length === 1 ? newest(lines[0])[1] : Math.max(...lastValues(lines));
}

// NODE_SPARKS are the node panel's four sparklines (§12), each a line per
// instance read from the node route's series, and its value the highest
// instance's newest point.
export const NODE_SPARKS = [
  {
    name: 'units', unit: 'units',
    label: (a) => {
      const budget = lastValues(a.units.filter((l) => l.label === 'budget'));
      return budget.length ? `units used · of ${amount(Math.max(...budget), '')} budget` : 'units used';
    },
    lines: (a) => a.units.filter((l) => l.label !== 'budget'),
  },
  { name: 'delivery', unit: '/s', label: () => 'delivery 5xx', lines: (a) => perInstance(a.delivery.filter((l) => /^5/.test(l.label)), sum), zero: true },
  { name: 'deliveryp95all', unit: 'ms', label: () => 'delivery p95', lines: (a) => a.deliveryp95all },
  { name: 'cpu', unit: 'cores', label: () => 'CPU', lines: (a) => a.cpu },
];

// perInstance folds lines into one per instance, combining the values each
// instance's lines hold at the same instant.
export function perInstance(lines, combine) {
  const by = new Map();
  for (const line of lines) {
    const at = by.get(line.instance) ?? new Map();
    for (const [t, v] of line.points) at.set(t, [...(at.get(t) ?? []), v]);
    by.set(line.instance, at);
  }
  return [...by.entries()].map(([instance, at]) => ({
    instance, label: '', points: [...at.entries()].sort(([a], [b]) => a - b).map(([t, v]) => [t, combine(v)]),
  }));
}

const lineName = (line) => [line.instance, line.label].filter(Boolean).join(' ') || '(no label)';

// mount draws the channel page's trends (§7) and all trends (§8) into two
// panels of element, over the span the operator picked, ending at the node's
// own instant (/api/streams node.at, NFR-5), so a browser's clock never decides
// the span. It reads no /api/streams of its own: the function it returns
// carries update(body), which hands it each answer of the router's poll
// (app.js), and it draws once the first has come. It names every series it
// draws in one request: a Prometheus that
// never answers then holds one of the browser's few connections to this
// listener for the route's 5 s, and the page's /api/streams poll is not queued
// behind many (dev-1540 review B1).
export function mount(element, channel) {
  element.innerHTML = '<section class="panel slot-sparks"></section><section class="panel slot-alltrends" hidden></section>';
  const [sparks, all] = element.children;
  // Closed, the sparklines' series and active, which says whose bitrate to show.
  return poll(element, 'console.allTrends', (span, open) =>
    seriesURL(`/api/channels/${encodeURIComponent(channel)}/series`, open ? SERIES : [...SPARKS, { name: 'active' }], span),
  (span, body, open, failed) => {
    const answers = byName(body, SERIES);
    sparks.innerHTML = sparksPanel('Trends', span, failed, body, failed ? [] : SPARKS.map((spark) => sparkline(spark.label,
      spark.unit, drawn(answers, spark), () => spark.value(answers.lines))),
    `as Prometheus sees ${escape(channel)} · max over nodes`, open ? 'hide all trends' : 'all trends →');
    all.hidden = !open || !!failed;
    if (open && !failed) all.innerHTML = groups(`All trends · last ${label(span)}`, SERIES, answers, true);
  });
}

// mountNode draws the overview's node panel (§12) into element, as mount does.
export function mountNode(element) {
  return poll(element, 'console.nodeTrends', (span, open) =>
    seriesURL('/api/node/series', open ? [...NODE_SERIES, { name: 'deliveryp95all' }] : NODE_SPARKS, span),
  (span, body, open, failed) => {
    const answers = byName(body, [...NODE_SERIES, { name: 'deliveryp95all' }]);
    element.innerHTML = sparksPanel('Node', span, failed, body, failed ? [] : NODE_SPARKS.map((spark) => {
      const lines = drawn(answers, spark);
      return sparkline(spark.label(answers.lines), spark.unit, lines, () => Math.max(...lastValues(lines.lines)));
    }), 'as Prometheus sees every node it scrapes · one line per instance', open ? 'hide all node trends' : 'all node trends →') +
      (open && !failed ? groups('', NODE_SERIES, answers, false) : '');
  });
}

// drawn is the answer a spark draws: its series' own lines, or the ones its
// lines field makes of every answered series' lines. A zero spark with no
// point is a flat zero across the span (user decision, dev-1550 sitting): its
// counter has no series until its first event (a missed deadline, a 5xx).
export function drawn(answers, spark) {
  const answer = answers[spark.name];
  if (!answer || answer.error) return answer;
  const lines = spark.lines ? spark.lines(answers.lines) : answer.lines;
  if (spark.zero && !lines.some((l) => l.points.length)) {
    const [from, to] = [Date.parse(answer.from) / 1000, Date.parse(answer.to) / 1000];
    const points = Array.from({ length: Math.floor((to - from) / answer.step) + 1 }, (_, i) => [from + i * answer.step, 0]);
    return { ...answer, lines: [{ label: 'none counted', points }] };
  }
  return { ...answer, lines };
}

// poll redraws every answered step: draw(span, body, open, failed). A click on
// a span button picks the span (kept in console.span), and on the panel's
// toggle opens or closes the full set (kept in key). Each span ends at the
// node's instant of the newest /api/streams answer update was handed.
function poll(element, key, url, draw) {
  let span = recall('console.span', DEFAULT_SPAN, SPANS.map(([, s]) => s));
  let open = recall(key, false) === true;
  let mounted = true;
  let generation = 0;
  let timer;
  let at;
  async function refresh() {
    if (at === undefined) return;
    clearTimeout(timer);
    const mine = ++generation;
    let body;
    let failed;
    try {
      const answer = await read(url(span, open)(at));
      // A Prometheus unreachable, slow or holding too few samples is a 200
      // whose error says so (user decision D1, dev-1602).
      if (answer.error) throw new Error(answer.error);
      body = answer;
    } catch (err) {
      failed = err;
    }
    if (!mounted || mine !== generation) return;
    draw(span, body, open, failed);
    timer = setTimeout(refresh, nextDelay(span, body) * 1000);
  }
  function click(event) {
    const picked = Number(event.target.closest('[data-span]')?.dataset.span);
    if (picked && picked !== span) {
      span = picked;
      keep('console.span', span);
      refresh();
    }
    if (event.target.closest('[data-more]')) {
      event.preventDefault();
      open = !open;
      keep(key, open);
      refresh();
    }
  }
  element.addEventListener('click', click);
  const stop = () => {
    mounted = false;
    clearTimeout(timer);
    element.removeEventListener('click', click);
  };
  stop.update = (snapshot) => {
    const first = at === undefined;
    at = Date.parse(snapshot.node.at);
    if (first) refresh();
  };
  return stop;
}

// nextDelay is the seconds until the charts are asked again: one answered step
// later, as a sooner answer has no new point in it (lead decision, dev-1510), so
// at 1m once per scrape interval. Without an answer, no sooner than
// RETRY_SPAN's step.
export function nextDelay(span, body) {
  return body?.step ?? Math.max(span, RETRY_SPAN) / POINTS;
}

// seriesURL is a function of to (ms) asking route for every named series over
// the span seconds ending at to.
export function seriesURL(route, series, span) {
  const instant = (ms) => encodeURIComponent(new Date(ms).toISOString());
  return (to) => `${route}?` + series.map((s) => `name=${s.name}&`).join('') +
    `from=${instant(to - span * 1000)}&to=${instant(to)}`;
}

// byName pairs each series with its part of the route's answer: the body a
// chart draws, or the sentence saying why Prometheus gave none. Its lines
// field is every answered series' lines by name.
export function byName(body, list) {
  const out = { lines: {} };
  for (const series of list) {
    const answer = body?.series?.find((s) => s.name === series.name);
    out.lines[series.name] = [];
    if (!answer) continue;
    out[series.name] = answer.error
      ? { error: answer.error }
      : { from: body.from, to: body.to, step: body.step, query: answer.query, lines: answer.lines ?? [] };
    out.lines[series.name] = answer.lines ?? [];
  }
  return out;
}

async function read(url) {
  const response = await fetch(url, { cache: 'no-store' });
  if (!response.ok) {
    const err = new Error((await response.text()).trim() || `${url} answered ${response.status}`);
    err.status = response.status;
    throw err;
  }
  return response.json();
}

const label = (span) => SPANS.find(([, s]) => s === span)?.[0] ?? short(span);

// sparksPanel is a sparkline panel: its head and span picker, then the four
// sparklines and the footer, or the one box saying why there are none. A node
// with no prometheus.url (the route's 404) hides the link to the full set.
export function sparksPanel(title, span, failed, body, drawn, whose, more) {
  const picker = SPANS.map(([name, seconds]) =>
    `<button type="button" data-span="${seconds}" aria-pressed="${seconds === span}">${name}</button>`).join('');
  const head = `<div class="panel-head"><h2>${title}</h2><div class="seg" role="group" aria-label="span">${picker}</div></div>`;
  if (failed) {
    const none = failed.status === 404 && /prometheus\.url/.test(failed.message);
    return head + '<div class="side-explain">' + (none
      ? 'Trends need <code>prometheus.url</code>, and this node has none: the node keeps no history of its own.'
      : `${escape(failed.message)} Asked again in ${nextDelay(span)}s.`) + '</div>';
  }
  return `${head}<div class="sparks">${drawn.join('')}</div>` +
    `<div class="side-foot"><span class="muted">${whose} · 1 point per ${short(body.step)}</span>` +
    `<a href="#" data-more>${more}</a></div>`;
}

// sparkline is one sparkline (§7): its label and current value, and every line
// of answer drawn across [from, to] in the colour it has in the full chart,
// over a dashed zero. value() reads the current value from the answers. With
// no point over the span, as for an input the node does not meter, it is
// nothing, as all trends leave such a series out (dev-1550 sitting); a series' own
// error is its sentence in a dashed box under a muted dash.
export function sparkline(name, unit, answer, value) {
  if (!answer || answer.error) {
    return `<div class="spark"><span class="label">${escape(name)}</span><span class="value muted">—</span>` +
      `<div class="empty">${escape(answer?.error ?? 'the route did not answer this series')}</div></div>`;
  }
  const lines = answer.lines.filter((l) => l.points.length);
  if (lines.length === 0) return '';
  const v = value();
  const [number, units] = splitAmount(amount(v, unit));
  const at = Math.max(...lines.map((l) => newest(l)[0]));
  const each = lines.map((l) => `${lineName(l)} ${amount(newest(l)[1], unit)}`).join('\n');
  return `<div class="spark"><span class="label">${escape(name)}</span>` +
    `<span class="value" title="${escape(`the newest point, ${clock(at * 1000)}\n${each}`)}">${escape(number)}<small>${escape(units)}</small></span>` +
    plot(answer, 56, true).svg + '</div>';
}

function splitAmount(text) {
  const at = text.indexOf(' ');
  return at < 0 ? [text, ''] : [text.slice(0, at), text.slice(at + 1)];
}

// plot is the SVG of answer's lines across [from, to], height units high and
// twice the route's points wide. A line breaks wherever Prometheus has no point
// for a step, so a gap reads as a gap and not as a slope; a lone point between
// two gaps is a dot. The scale runs from zero, or from the lowest value when
// one is negative, to the highest, which it returns beside the SVG. A budget
// line is dashed.
function plot(answer, height, baseline) {
  const width = 2 * POINTS;
  const from = Date.parse(answer.from) / 1000;
  const to = Date.parse(answer.to) / 1000;
  const values = answer.lines.flatMap((line) => line.points.map(([, value]) => value));
  const bottom = Math.min(0, ...values);
  const top = Math.max(...values) > bottom ? Math.max(...values) : bottom + 1;
  const x = (t) => (((t - from) / (to - from)) * width).toFixed(1);
  const y = (v) => (height - ((v - bottom) / (top - bottom)) * height).toFixed(1);
  const path = (run) => 'M' + (run.length === 1 ? [run[0], run[0]] : run).map(([t, v]) => `${x(t)},${y(v)}`).join('L');
  const zero = baseline ? `<path class="base" d="M0,${y(0)}L${width},${y(0)}"/>` : '';
  const paths = answer.lines.map((line, i) =>
    `<path class="line-${i % 6}${line.label === 'budget' ? ' budget' : ''}" d="${runs(line.points, answer.step).map(path).join('')}"/>`).join('');
  return { svg: `<svg viewBox="0 0 ${width} ${height}" preserveAspectRatio="none" role="img">${zero}${paths}</svg>`, top, bottom };
}

// groups is the full set of charts under their group headings (§8). With
// leaveOut, a series with no sample over the span is left out and named in
// one line at the end; a series that errors is still drawn as its sentence.
export function groups(title, list, answers, leaveOut) {
  const absent = [];
  const names = [...new Set(list.map((s) => s.group))];
  const html = names.map((group) => {
    const charts = list.filter((s) => s.group === group).map((series) => {
      const answer = answers[series.name];
      if (leaveOut && answer && !answer.error && !answer.lines.some((l) => l.points.length)) {
        absent.push(series.title.replace(/ by \w+$/, ''));
        return '';
      }
      return answer?.error || !answer
        ? `<figure class="trend"><figcaption>${escape(series.title)}</figcaption><p class="explain">${escape(answer?.error ?? `the route did not answer ${series.name}`)}</p></figure>`
        : chart(answer, series);
    }).join('');
    return charts ? `<h3 class="grp">${group}</h3><div class="charts">${charts}</div>` : '';
  }).join('');
  return (title ? `<div class="panel-head"><h2>${escape(title)}</h2><a href="#" data-more>hide</a></div>` : '<div class="node-groups">') +
    html + (absent.length ? `<p class="muted absent">Not on this channel: ${escape(absent.join(', '))}.</p>` : '') +
    (title ? '' : '</div>');
}

// chart draws one answered series: its lines, its scale on the left and its
// legend below.
export function chart(answer, { title, unit }) {
  const caption = `<figcaption title="${escape(answer.query)}">${escape(title)}</figcaption>`;
  const values = answer.lines.flatMap((line) => line.points.map(([, value]) => value));
  if (values.length === 0) {
    const span = (Date.parse(answer.to) - Date.parse(answer.from)) / 1000;
    return `<figure class="trend">${caption}<p class="empty">Prometheus holds no point of this series for the last ${short(span)}.</p></figure>`;
  }
  const { svg, top, bottom } = plot(answer, 110, false);
  const legend = answer.lines.map((line, i) => `<li class="line-${i % 6}">${escape(lineName(line))}</li>`).join('');
  return `<figure class="trend">${caption}${svg}` +
    `<div class="scale"><span>${amount(top, unit)}</span><span>${amount(bottom, unit)}</span></div>` +
    `<ul class="legend">${legend}</ul></figure>`;
}

// runs splits points at each step Prometheus left without one.
export function runs(points, step) {
  const out = [];
  for (const [i, point] of points.entries()) {
    if (i === 0 || Math.round((point[0] - points[i - 1][0]) / step) > 1) out.push([]);
    out[out.length - 1].push(point);
  }
  return out;
}

// amount writes a value with an SI prefix and three significant figures.
export function amount(value, unit) {
  const [divisor, prefix] = [[1e9, 'G'], [1e6, 'M'], [1e3, 'k']].find(([d]) => Math.abs(value) >= d) ?? [1, ''];
  return `${Number((value / divisor).toPrecision(3))} ${prefix}${unit}`.trim();
}
