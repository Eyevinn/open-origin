// The trends (#1510, drawn as #1550's visual spec §7, §8 and §12 have them)
// over the series body the Go test records (internal/monitor/testdata) and
// node answers in the node route's shape (#1553): the sparklines and their
// values, all trends with what is not on the channel left out, the request
// each refresh makes and when it makes the next, and the sentences drawn when
// there is no chart. Run by `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import {
  DEFAULT_SPAN, NODE_SERIES, NODE_SPARKS, SERIES, SPANS, SPARKS, activeBitrate, byName, chart, drawn, groups, mount, mountNode, nextDelay,
  perInstance, runs, seriesURL, sparkline, sparksPanel,
} from './trends.js';

// Six series over [10:00:00Z, 11:00:00Z) at a 15 s step. Only freshness has
// lines: v720 has no point at +45 s and none at +75 s (Prometheus wrote NaN
// there); a-en stops after +15 s. The highest value is v720's newest, 3.25.
const every = JSON.parse(readFileSync(new URL(
  '../../testdata/TestTheSeriesRouteSendsEachNameItsTemplate/every.golden', import.meta.url), 'utf8'));
const answers = byName(every, SERIES);
const freshness = SERIES.find((s) => s.name === 'freshness');

const paths = (html) => [...html.matchAll(/<path class="([^"]+)" d="([^"]*)"\/>/g)].map(([, cls, d]) => ({ cls, d }));
const line = (label, points, instance) => ({ ...(instance ? { instance } : {}), label, points });

// The node route's answer over the same span (TestTheNodeSeriesRouteKeepsEachInstance).
const node = JSON.parse(readFileSync(new URL(
  '../../testdata/TestTheNodeSeriesRouteKeepsEachInstance/node.golden', import.meta.url), 'utf8'));

test('the series named are the ones the routes answer, in their order: 32 channel series in five groups, 16 node series in eight and the sparkline\'s p95', () => {
  assert.deepEqual(SERIES.map((s) => s.name), every.series.map((s) => s.name));
  assert.deepEqual([...NODE_SERIES.map((s) => s.name), 'deliveryp95all'].sort(), node.series.map((s) => s.name).sort());
  assert.equal(SERIES.length, 32);
  assert.deepEqual([...new Set(SERIES.map((s) => s.group))], ['Output', 'Input', 'Timing', 'Pipeline', 'Storage and retention']);
  assert.equal(NODE_SERIES.length, 16);
  assert.deepEqual([...new Set(NODE_SERIES.map((s) => s.group))],
    ['Capacity', 'Delivery', 'Control', 'Ingest doors', 'Preview', 'TLS', 'Clock', 'Process']);
});

test('each channel series is drawn under the group MON-16 names it in', () => {
  // MON-16 (REQUIREMENTS.md) lists each series under one of the five groups;
  // within a group the names are in SERIES' order, which the test above ties
  // to the route's.
  const mon16 = {
    Output: ['freshness', 'produced', 'missed', 'filled', 'refused', 'missing'],
    Input: ['bitrate', 'datagrams', 'jitter', 'muxdelayp95', 'reordered', 'srtlatency', 'srtrtt', 'oneway', 'pullfailures', 'pullhedges', 'active'],
    Timing: ['reanchors', 'avdrift', 'trackoffset', 'unanchorable', 'implausible', 'clockskew'],
    Pipeline: ['dropped', 'queue'],
    'Storage and retention': ['resident', 'evictions', 'spillpacks', 'spillrefused', 'spillreadfailures', 'spillbytes', 'timeshift'],
  };
  assert.deepEqual(SERIES.map((s) => [s.group, s.name]),
    Object.entries(mon16).flatMap(([group, names]) => names.map((name) => [group, name])));
});

test('a chart draws each line at its points and breaks it where Prometheus has none', () => {
  const html = chart(answers.freshness, freshness);
  // y is 110 at zero and 0 at 3.25. v720's +60 s is alone between two gaps,
  // so it is a dot (a zero-length segment), and so is +90 s.
  assert.deepEqual(paths(html), [
    { cls: 'line-0', d: 'M0.0,101.5L2.0,84.6' },
    { cls: 'line-1', d: 'M0.0,59.2L2.0,42.3L4.0,93.1M8.0,76.2L8.0,76.2M12.0,0.0L12.0,0.0' },
  ]);
  assert.match(html, /<ul class="legend"><li class="line-0">a-en<\/li><li class="line-1">v720<\/li><\/ul>/);
  assert.match(html, /<div class="scale"><span>3.25 s<\/span><span>0 s<\/span><\/div>/);
  // The PromQL the route sent is the caption's hover.
  assert.match(html, /<figcaption title="max by \(track\) \(open_origin_segment_freshness_seconds\{channel=&#34;ch-a&#34;\}\)">segment freshness by track<\/figcaption>/);
});

test('runs splits at a missing step and keeps consecutive steps together', () => {
  assert.deepEqual(runs([[0, 1], [15, 1], [30, 1], [60, 1], [90, 1], [105, 1]], 15),
    [[[0, 1], [15, 1], [30, 1]], [[60, 1]], [[90, 1], [105, 1]]]);
  assert.deepEqual(runs([], 15), []);
});

test('a sparkline: its label, the current value with its unit, every line over a dashed zero', () => {
  const html = sparkline(SPARKS[0].label, 's', answers.freshness, () => SPARKS[0].value(answers.lines));
  // The stalest track's newest point: v720's 3.25 s at 10:01:30Z.
  assert.match(html, /^<div class="spark"><span class="label">segment freshness · stalest track<\/span><span class="value" title="the newest point, 10:01:30Z\na-en 0.75 s\nv720 3.25 s">3.25<small>s<\/small><\/span>/);
  assert.match(html, /<path class="base" d="M0,56.0L480,56.0"\/>/);
  // The same colour per label as in its full chart.
  assert.deepEqual(paths(html).map((p) => p.cls), ['base', 'line-0', 'line-1']);
});

test('a sparkline with no point is not drawn at all, and a series\' error is its sentence under a muted dash', () => {
  assert.equal(sparkline('ingest bitrate · active input', 'bit/s', answers.bitrate, () => 0), '');
  assert.match(sparkline('x', 's', { error: 'series: Prometheus refused the query' }, () => 0),
    /<span class="value muted">—<\/span><div class="empty">series: Prometheus refused the query<\/div>/);
});

// The router's /api/streams answer (app.js), which it hands every panel: the
// panels read none of their own (NFR-5, #1602).
const snapshot = { node: { at: '2026-08-14T11:00:00Z' } };

// drawPanel mounts draw (mount or mountNode) over one series answer, hands it
// the router's snapshot, and gives back the HTML of the panel it fills.
async function drawPanel(draw, route, series) {
  const fetch = globalThis.fetch;
  const bodies = { [route]: { ...every, series } };
  globalThis.fetch = async (url) => ({ ok: true, json: async () => bodies[url.split('?')[0]] });
  const panel = { innerHTML: '' };
  const element = { innerHTML: '', children: [panel, { hidden: true }], addEventListener() {}, removeEventListener() {} };
  const stop = draw(element, 'ch-a');
  stop.update(snapshot);
  const html = () => panel.innerHTML || (draw === mountNode ? element.innerHTML : '');
  try {
    for (let i = 0; i < 10 && !html(); i++) await new Promise((resolve) => setImmediate(resolve));
    return html();
  } finally {
    stop();
    globalThis.fetch = fetch;
  }
}
const labels = (html) => [...html.matchAll(/<span class="label">([^<]*)<\/span>/g)].map(([, l]) => l);

// A counter absent until its first event, answered with no line, is a flat
// zero across the span: 241 points at the body's 15 s step, all at y 56.
const zeroLine = /<path class="line-0" d="M0\.0,56\.0(L[\d.]+,56\.0){240}"\/>/;

test('an input the node does not meter has no bitrate sparkline, and the others close up; missed deadlines with no series is zero', async () => {
  // hls-pull: no open_origin_ingest_bitrate_bps series, so the route answers bitrate with no line.
  // A healthy channel has never missed a deadline: open_origin_segments_missed_deadline_total is
  // absent until the first, so the route answers missed with no line either.
  const at = (v) => [[1786701600, v]];
  const series = [
    { name: 'freshness', query: '', lines: [line('v1', at(2))] }, { name: 'bitrate', query: '', lines: [] },
    { name: 'missed', query: '', lines: [] }, { name: 'spillbytes', query: '', lines: [line('v1', at(1e9))] },
    { name: 'active', query: '', lines: [line('pull', at(1))] },
  ];
  const html = await drawPanel(mount, '/api/channels/ch-a/series', series);
  assert.deepEqual(labels(html), ['segment freshness · stalest track', 'missed deadlines · all tracks', 'segdir · all tracks']);
  assert.match(html, /<div class="sparks"><div class="spark">/);
  const missed = html.match(/<span class="label">missed deadlines · all tracks<\/span>(.*?)<\/svg>/s)[1];
  assert.match(missed, />0<small>\/s<\/small>/);
  assert.match(missed, zeroLine);
});

test('a node sparkline with no point is not drawn either, but delivery 5xx with no 5xx served is zero', async () => {
  const series = NODE_SPARKS.map((s) => ({ name: s.name, query: '', lines: s.name === 'cpu' ? [] : [line(s.name === 'delivery' ? '200' : 'used', [[1786701600, 1]], 'a:1')] }));
  const html = await drawPanel(mountNode, '/api/node/series', series);
  assert.deepEqual(labels(html), ['units used', 'delivery 5xx', 'delivery p95']);
  assert.match(html.match(/<span class="label">delivery 5xx<\/span>(.*?)<\/svg>/s)[1], zeroLine);
});

test('the segdir sparkline is one line, every track summed at each instant, and its value the sum', () => {
  const spill = SPARKS.find((s) => s.name === 'spillbytes');
  const lines = { spillbytes: [line('v1', [[100, 1e9], [115, 2e9]]), line('a-en', [[100, 0.5e9], [115, 0.21e9]])] };
  const answer = { from: '1970-01-01T00:01:40Z', to: '1970-01-01T00:01:55Z', step: 15, lines: lines.spillbytes };
  const sum = drawn({ spillbytes: answer, lines }, spill);
  assert.deepEqual(sum.lines, [{ instance: undefined, label: 'all tracks', points: [[100, 1.5e9], [115, 2.21e9]] }]);
  const html = sparkline(spill.label, spill.unit, sum, () => spill.value(lines));
  assert.deepEqual(paths(html).map((p) => p.cls), ['base', 'line-0']);
  assert.match(html, />2\.21<small>GB<\/small>/);
});

test('the four sparkline values: the stalest track, the active input\'s bitrate, the summed misses and segdir use', () => {
  const at = (v) => [[100, 1], [115, v]];
  const lines = {
    freshness: [line('v1', at(2)), line('v2', at(5)), line('v3', [])],
    bitrate: [line('primary', at(4.21e6)), line('backup', at(9e6))],
    active: [line('primary', at(1)), line('backup', at(0))],
    missed: [line('v1', at(0.5)), line('v2', at(0.25))],
    spillbytes: [line('v1', at(1e9)), line('v2', at(0.21e9))],
  };
  assert.deepEqual(SPARKS.map((s) => s.value(lines)), [5, 4.21e6, 0.75, 1.21e9]);
  // No active line: the only input's, or with several the highest.
  assert.equal(activeBitrate({ bitrate: [line('only', at(3e6))], active: [] }), 3e6);
  assert.equal(activeBitrate({ bitrate: lines.bitrate, active: [] }), 9e6);
  assert.deepEqual(SPARKS.map((s) => s.label),
    ['segment freshness · stalest track', 'ingest bitrate · active input', 'missed deadlines · all tracks', 'segdir · all tracks']);
});

test('all trends leave out a series with no sample on this channel and name it, and draw an error as its sentence', () => {
  const body = {
    from: '2026-08-14T10:00:00Z', to: '2026-08-14T11:00:00Z', step: 15,
    series: SERIES.map((s) => ({ name: s.name, query: s.name, lines: [line('v1', [[1786701600, 1]])] })),
  };
  for (const name of ['srtlatency', 'pullfailures', 'pullhedges']) body.series.find((s) => s.name === name).lines = [];
  body.series.find((s) => s.name === 'queue').error = 'series: Prometheus timed out';
  const html = groups('All trends · last 15m', SERIES, byName(body, SERIES), true);
  assert.match(html, /^<div class="panel-head"><h2>All trends · last 15m<\/h2><a href="#" data-more>hide<\/a><\/div><h3 class="grp">Output<\/h3>/);
  assert.equal(html.match(/<svg/g).length, 28);
  assert.match(html, /<figcaption>queue depth by edge<\/figcaption><p class="explain">series: Prometheus timed out<\/p>/);
  assert.match(html, /<p class="muted absent">Not on this channel: SRT latency, pull fetch failures, pull hedges\.<\/p>$/);
});

test('the panel: the spans 1m, 15m, 1h and 12h with 15m pressed by default, the sparklines, and the footer', () => {
  assert.deepEqual(SPANS, [['1m', 60], ['15m', 900], ['1h', 3600], ['12h', 43200]]);
  const html = sparksPanel('Trends', DEFAULT_SPAN, undefined, every, ['<div class="spark"></div>'], 'as Prometheus sees ch-a · max over nodes', 'all trends →');
  assert.deepEqual([...html.matchAll(/data-span="(\d+)" aria-pressed="(\w+)">([^<]+)</g)].map(([, s, p, l]) => [l, Number(s), p]),
    [['1m', 60, 'false'], ['15m', 900, 'true'], ['1h', 3600, 'false'], ['12h', 43200, 'false']]);
  assert.match(html, /<div class="side-foot"><span class="muted">as Prometheus sees ch-a · max over nodes · 1 point per 15\.0s<\/span><a href="#" data-more>all trends →<\/a><\/div>$/);
});

test('no prometheus.url is one box and no link; an unreachable Prometheus is the route\'s sentence and when it is asked again', () => {
  const none = Object.assign(new Error('series: this node names no Prometheus server (prometheus.url), so it draws no trends'), { status: 404 });
  const html = sparksPanel('Trends', 900, none, undefined, [], '', 'all trends →');
  assert.match(html, /<div class="side-explain">Trends need <code>prometheus.url<\/code>, and this node has none: the node keeps no history of its own\.<\/div>$/);
  assert.doesNotMatch(html, /data-more|class="spark"/);
  const down = Object.assign(new Error('series: Prometheus at http://prom:9090 did not answer: connection refused'), { status: 502 });
  assert.match(sparksPanel('Node', 900, down, undefined, [], '', ''),
    /<div class="side-explain">series: Prometheus at http:\/\/prom:9090 did not answer: connection refused Asked again in 15s\.<\/div>$/);
});

test('one request asks for every series drawn, over the span ending at the node\'s now', () => {
  assert.equal(seriesURL('/api/channels/ch%20a/series', [...SPARKS, { name: 'active' }], 900)(Date.parse('2026-08-14T11:00:00Z')),
    '/api/channels/ch%20a/series?name=freshness&name=bitrate&name=missed&name=spillbytes&name=active&' +
    'from=2026-08-14T10%3A45%3A00.000Z&to=2026-08-14T11%3A00%3A00.000Z');
  assert.equal(seriesURL('/api/node/series', NODE_SPARKS, 60)(Date.parse('2026-08-14T11:00:00Z')),
    '/api/node/series?name=units&name=delivery&name=deliveryp95all&name=cpu&from=2026-08-14T10%3A59%3A00.000Z&to=2026-08-14T11%3A00%3A00.000Z');
});

test('the charts are asked again one answered step later, and after a failure no sooner than every 15 s', () => {
  assert.equal(nextDelay(900, every), 15);
  assert.equal(nextDelay(43200, { ...every, step: 180 }), 180);
  assert.equal(nextDelay(60, undefined), 15);
  assert.equal(nextDelay(900, undefined), 15);
  assert.equal(nextDelay(43200, undefined), 180);
});

test('the node sparklines: units used of the budget, 5xx summed per instance, p95 over every kind, CPU', () => {
  const lines = {
    units: [line('budget', [[100, 40]], 'a:1'), line('used', [[100, 12]], 'a:1'), line('used', [[100, 9]], 'b:1')],
    delivery: [line('200', [[100, 50]], 'a:1'), line('503', [[100, 0.5]], 'a:1'), line('500', [[100, 0.25]], 'a:1'), line('502', [[100, 2]], 'b:1')],
    deliveryp95all: [line('', [[100, 38]], 'a:1')],
    cpu: [line('', [[100, 1.42]], 'a:1')],
  };
  assert.equal(NODE_SPARKS[0].label(lines), 'units used · of 40 budget');
  assert.deepEqual(NODE_SPARKS[0].lines(lines).map((l) => l.instance), ['a:1', 'b:1']);
  assert.deepEqual(NODE_SPARKS[1].lines(lines), [
    { instance: 'a:1', label: '', points: [[100, 0.75]] },
    { instance: 'b:1', label: '', points: [[100, 2]] },
  ]);
  assert.deepEqual(NODE_SPARKS.map((s) => s.label(lines)).slice(1), ['delivery 5xx', 'delivery p95', 'CPU']);
  assert.equal(NODE_SPARKS[0].label({ units: [] }), 'units used');
  assert.deepEqual(perInstance([], Math.max), []);
  // Hovering a node value lists every instance.
  const html = sparkline('units used', 'units', { ...every, lines: NODE_SPARKS[0].lines(lines) }, () => 12);
  assert.match(html, /title="the newest point, 00:01:40Z\na:1 used 12 units\nb:1 used 9 units">12<small>units<\/small>/);
});

test('the node sparklines over the node route\'s answer: the budget, used per instance, 5xx summed per instance', () => {
  const lines = byName(node, [...NODE_SERIES, { name: 'deliveryp95all' }]).lines;
  assert.match(NODE_SPARKS[0].label(lines), /^units used · of \S+ budget$/);
  assert.deepEqual(NODE_SPARKS[0].lines(lines).map((l) => [l.instance, l.label]), [['node-a:9090', 'used'], ['node-b:9090', 'used']]);
  assert.deepEqual(NODE_SPARKS[1].lines(lines).map((l) => l.instance), ['node-a:9090']);
  assert.deepEqual(NODE_SPARKS[1].lines(lines)[0].points, node.series.find((s) => s.name === 'delivery').lines.find((l) => l.label === '503').points);
});

test('a budget line is dashed', () => {
  const html = chart({ ...every, lines: [line('budget', [[1786701600, 40]], 'a:1'), line('used', [[1786701600, 12]], 'a:1')] },
    NODE_SERIES[0]);
  assert.match(html, /<path class="line-0 budget" /);
  assert.match(html, /<li class="line-0">a:1 budget<\/li><li class="line-1">a:1 used<\/li>/);
});

test('a node sparkline whose series the route refused keeps its label above the sentence', async () => {
  const fetch = globalThis.fetch;
  const answers = { '/api/node/series': { series: NODE_SPARKS.map((s) => ({ name: s.name, error: 'Prometheus answered 503' })) } };
  globalThis.fetch = async (url) => ({ ok: true, json: async () => answers[url.split('?')[0]] });
  const element = { innerHTML: '', addEventListener() {}, removeEventListener() {} };
  const stop = mountNode(element);
  stop.update(snapshot);
  try {
    for (let i = 0; i < 10 && !element.innerHTML; i++) await new Promise((resolve) => setImmediate(resolve));
    const labels = [...element.innerHTML.matchAll(/<span class="label">([^<]*)<\/span>/g)].map(([, l]) => l);
    assert.deepEqual(labels, ['units used', 'delivery 5xx', 'delivery p95', 'CPU']);
  } finally {
    stop();
    globalThis.fetch = fetch;
  }
});

// shown mounts a panel on a fake element over a fake fetch (answer is the
// series route's, as a Response-shaped object) and a Map-backed localStorage,
// hands it the router's snapshot, lets its first draw land, and hands the
// element, the urls asked, the storage and a click on a span; done() puts the
// globals back.
async function shown(mountPanel, answer, storage = new Map()) {
  const saved = { fetch: globalThis.fetch, storage: Object.getOwnPropertyDescriptor(globalThis, 'localStorage') };
  const asked = [];
  globalThis.fetch = async (url) => {
    asked.push(url);
    return answer;
  };
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
    getItem: (key) => storage.get(key) ?? null, setItem: (key, value) => storage.set(key, value) } });
  const slots = [{ innerHTML: '' }, { innerHTML: '' }];
  const listeners = [];
  const element = { innerHTML: '', children: slots, addEventListener: (_, listener) => listeners.push(listener), removeEventListener() {} };
  const settle = async () => { for (let i = 0; i < 10; i++) await new Promise((resolve) => setImmediate(resolve)); };
  const stop = mountPanel(element);
  await settle();
  const before = asked.length;
  stop.update(snapshot);
  await settle();
  return {
    before, update: stop.update,
    element, slots, asked, storage,
    async click(selector, dataset) {
      const target = { closest: (s) => (s === selector ? { dataset } : null) };
      for (const listener of listeners) listener({ target, preventDefault() {} });
      await settle();
    },
    done() {
      stop();
      globalThis.fetch = saved.fetch;
      if (saved.storage) Object.defineProperty(globalThis, 'localStorage', saved.storage);
      else delete globalThis.localStorage;
    },
  };
}

test('the span an operator picks is kept per browser and read again by the next page', async () => {
  const ok = { ok: true, json: async () => ({ step: 15, from: '', to: '', series: [] }) };
  const storage = new Map();
  const first = await shown((element) => mountNode(element), ok, storage);
  try {
    await first.click('[data-span]', { span: '3600' });
    assert.equal(storage.get('console.span'), '3600');
    assert.match(first.asked.at(-1), /from=2026-08-14T10%3A00%3A00\.000Z&to=2026-08-14T11%3A00%3A00\.000Z$/);
  } finally {
    first.done();
  }
  // A page opened later asks for the hour at once, and not the default 15 m.
  const next = await shown((element) => mountNode(element), ok, storage);
  try {
    assert.match(next.asked.at(-1), /from=2026-08-14T10%3A00%3A00\.000Z&to=/);
  } finally {
    next.done();
  }
});

test('a node with no prometheus.url draws the one box and no link to all trends', async () => {
  // series.go's sentence for a node that names no Prometheus, as the route's 404.
  const sentence = 'series: this node names no Prometheus server (prometheus.url), so it draws no trends';
  const none = { ok: false, status: 404, text: async () => `${sentence}\n` };
  // All trends was left open on this browser, so the panel is asked for and shown
  // hidden only because the series failed.
  const panel = await shown((element) => mount(element, 'news'), none, new Map([['console.allTrends', 'true']]));
  try {
    const [sparks, all] = panel.slots;
    assert.match(sparks.innerHTML, /<div class="side-explain">Trends need <code>prometheus\.url<\/code>, and this node has none: the node keeps no history of its own\.<\/div>$/);
    assert.doesNotMatch(sparks.innerHTML, /data-more|Asked again|class="spark"/);
    assert.equal(all.hidden, true);
  } finally {
    panel.done();
  }
});

test('the trends read no /api/streams: they ask nothing until the router hands them its answer, then end each span at its node instant', async () => {
  const ok = { ok: true, json: async () => ({ step: 15, from: '', to: '', series: [] }) };
  const panel = await shown((element) => mountNode(element), ok);
  try {
    assert.equal(panel.before, 0);
    assert.equal(panel.asked.length, 1);
    assert.match(panel.asked[0], /^\/api\/node\/series\?.*&to=2026-08-14T11%3A00%3A00\.000Z$/);
    // A later answer moves the next span's end; the panel still asks no /api/streams.
    panel.update({ node: { at: '2026-08-14T11:00:05Z' } });
    await panel.click('[data-span]', { span: '60' });
    assert.match(panel.asked.at(-1), /from=2026-08-14T10%3A59%3A05\.000Z&to=2026-08-14T11%3A00%3A05\.000Z$/);
    assert.equal(panel.asked.filter((url) => url.startsWith('/api/streams')).length, 0);
  } finally {
    panel.done();
  }
});

test('a Prometheus the route could not ask is its 200\'s sentence in the one box, asked again no sooner than every 15 s', async () => {
  // series.go answers an unreachable, slow or young Prometheus as a 200 with
  // the reason (user decision D1, #1602), so the control port counts no 5xx.
  const sentence = 'node series: Prometheus at http://prom:9090: it could not be reached: connection refused';
  const down = { ok: true, json: async () => ({ from: '', to: '', error: sentence, series: [] }) };
  const panel = await shown((element) => mountNode(element), down);
  try {
    assert.match(panel.element.innerHTML, new RegExp(`<div class="side-explain">${sentence} Asked again in 15s\\.</div>$`));
    assert.doesNotMatch(panel.element.innerHTML, /class="spark"/);
  } finally {
    panel.done();
  }
});
