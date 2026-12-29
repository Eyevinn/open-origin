// The timeline (dev-1509, drawn as dev-1550's visual spec §6 has it) and the
// recent-events list over the events body the Go test records
// (internal/monitor/testdata) and a schedule answer in the schedule route's
// shape (dev-1553), and the spans the panel asks both routes for. Run by
// `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { GLYPHS, HISTORY_LIMIT, HISTORY_MS, ZOOMS, bar, list, mount, zoomed } from './timeline.js';

const read = (path) => JSON.parse(readFileSync(new URL(`../../testdata/${path}`, import.meta.url), 'utf8'));

// The events of [10:59:00Z, 11:00:00Z): DEGRADED and Rapport in force, filler
// open; FILLER at :05, Sportnytt at :20, a re-anchor at :30/:31, configuration
// 2 at :50, LIVE and a missing span at :52.
const past = read('TestTheEventsRouteAnswersTheWindowByDefault/window.golden');
const future = {
  from: '2026-08-14T11:00:00Z', to: '2026-08-14T12:00:00Z',
  entries: [
    { title: 'Sportnytt', from: '2026-08-14T10:59:20Z', to: '2026-08-14T11:20:00Z' },
    { title: 'Kulturnyheterna', from: '2026-08-14T11:20:00Z', to: '2026-08-14T12:30:00Z' },
  ],
};
const at = Date.parse('2026-08-14T11:00:00Z');
// At ±1h the bar is [10:00, 12:00): one second is 1/72 of a percent.
const pct = (iso) => (((Date.parse(iso) - (at - 3600e3)) / 7200e3) * 100).toFixed(2);

const row = (html, lane) => html.match(new RegExp(`<div class="\\w+" data-lane="${lane}">(.*?)</div>`, 's'))?.[1] ?? '';
const spans = (html) => [...html.matchAll(/<span class="([^"]*)" style="([^"]+)"(?: title="([^"]*)")?/g)]
  .map(([, cls, style, title]) => ({ cls, style, title }));
const escaped = (s) => s.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
const text = (type, nth = 0) => past.events.filter((e) => e.type === type)[nth].text;

test('the head: 1h back and 1h ahead, the state legend and the zoom', () => {
  const html = bar({ at, zoom: 1, past, future });
  assert.match(html, /<h2>Timeline <span class="sub">· 1h back · 1h ahead<\/span><\/h2>/);
  assert.match(html, /<span class="state-filler"><i class="sw"><\/i>FILLER<\/span><span class="state-stopped"><i class="sw"><\/i>STOPPED<\/span><span><i class="sw unknown"><\/i>not known<\/span>/);
  assert.match(html, /<button type="button" data-zoom="1" aria-pressed="true">±1h<\/button><button type="button" data-zoom="6" aria-pressed="false">±6h<\/button>/);
});

test('programmes: those that aired solid with the event\'s sentence, the planned dashed, each once', () => {
  const html = bar({ at, zoom: 1, past, future });
  assert.deepEqual(spans(row(html, 'programme')), [
    { cls: 'aired', style: 'left:48.75%;width:0.69%',
      title: escaped(`10:58:30Z  programme.entry\n${past.in_force.programme.text}`) },
    { cls: 'aired', style: 'left:49.44%;width:17.22%',
      title: escaped(`10:59:20Z  programme.entry\n${text('programme.entry')}`) },
    { cls: 'planned', style: 'left:66.67%;width:33.33%',
      title: 'Kulturnyheterna, planned from 11:20Z' },
  ]);
  // The two that aired play when clicked (dev-1551); the planned one does not.
  assert.deepEqual([...row(html, 'programme').matchAll(/data-play="([^"]+)"/g)].map((m) => m[1]),
    ['2026-08-14T10:58:30Z', '2026-08-14T10:59:20Z']);
});

test('a planned entry inside another is drawn after it, on top, and marked nested (dev-1559)', () => {
  const nested = { entries: [
    { title: 'Film', from: '2026-08-14T11:20:00Z', to: '2026-08-14T12:30:00Z' },
    { title: 'Inner', from: '2026-08-14T11:30:00Z', to: '2026-08-14T11:40:00Z' },
  ] };
  const drawn = spans(row(bar({ at, zoom: 1, past, future: nested }), 'programme')).slice(-2);
  assert.deepEqual(drawn, [
    { cls: 'planned', style: 'left:66.67%;width:33.33%', title: 'Film, planned from 11:20Z' },
    { cls: 'planned nested', style: 'left:75.00%;width:8.33%', title: 'Inner, planned from 11:30Z' },
  ]);
});

test('the schedule route\'s own answer draws its planned entries dashed after now', () => {
  const recorded = read('TestTheScheduleRouteAnswersThePlannedEntriesOverlappingTheSpan/ch-a.golden');
  const html = row(bar({ at, zoom: 1, past, future: recorded }), 'programme');
  assert.match(html, /<span class="planned" style="left:100.00%;width:0.00%" title="Vädret, planned from 12:00Z">Vädret<\/span>/);
  assert.match(html, /<span class="planned" style="left:41.67%;width:[\d.]+%" title="Sportnytt, planned from 10:50Z">Sportnytt<\/span>/);
});

test('the state band runs to the now line, a span per state in force, with a tick at each programme boundary', () => {
  const band = row(bar({ at, zoom: 1, past, future }), 'state');
  assert.deepEqual(spans(band).map(({ cls, style }) => [cls, style]), [
    ['state-degraded', `left:0.00%;width:${pct('2026-08-14T10:59:05Z')}%`],
    ['state-filler', `left:${pct('2026-08-14T10:59:05Z')}%;width:${(pct('2026-08-14T10:59:52Z') - pct('2026-08-14T10:59:05Z')).toFixed(2)}%`],
    ['state-live', `left:${pct('2026-08-14T10:59:52Z')}%;width:${(50 - pct('2026-08-14T10:59:52Z')).toFixed(2)}%`],
  ]);
  assert.deepEqual([...band.matchAll(/<i class="tick" style="left:([\d.]+)%">/g)].map((m) => m[1]),
    [pct('2026-08-14T10:58:30Z'), pct('2026-08-14T10:59:20Z')]);
  // Nothing in force and no state change: hatched to now, never blank.
  assert.match(row(bar({ at, zoom: 1, past: { ...past, in_force: { programme: past.in_force.programme }, events: [] } }), 'state'),
    /^<span class="unknown" style="left:0.00%;width:50.00%" title="the state when this window began is not known"><\/span>/);
});

test('the filler strip: the span open before the window, closed at :52', () => {
  assert.deepEqual(spans(row(bar({ at, zoom: 1, past, future }), 'filler')), [
    { cls: 'filler', style: `left:0.00%;width:${pct('2026-08-14T10:59:52Z')}%`, title: escaped(`${past.in_force.filler[0].text}; ${text('filler.closed', 1)}`) },
  ]);
});

test('every event but programme entries is a glyph of its type; near ones merge into a count listing them all', () => {
  // 100 000 px across two hours: 13.9 px a second, so only events in the same
  // second merge.
  const marks = row(bar({ at, zoom: 1, past, future, width: 100000 }), 'events');
  const glyphs = [...marks.matchAll(/<span class="g ([^"]+)" tabindex="0" style="left:([\d.]+)%" data-text="([^"]*)" aria-label="[^"]*">(\d*)<\/span>/g)]
    .map(([, cls, left, tip, count]) => ({ cls, left, tip, count }));
  assert.deepEqual(glyphs.map((g) => [g.cls, g.left, g.count]), [
    ['cluster', pct('2026-08-14T10:59:05Z'), '2'],
    ['iclose c-degraded', pct('2026-08-14T10:59:30Z'), ''],
    ['iopen', pct('2026-08-14T10:59:31Z'), ''],
    ['fclose', pct('2026-08-14T10:59:40Z'), ''],
    ['fopen', pct('2026-08-14T10:59:45Z'), ''],
    ['config', pct('2026-08-14T10:59:50Z'), ''],
    ['cluster', pct('2026-08-14T10:59:52Z'), '3'],
  ]);
  assert.equal(glyphs[1].tip, escaped(`10:59:30Z  interval.closed\n${text('interval.closed')}`));
  // A format change is a configuration.opened (events.go's describe): its own
  // glyph, carrying the Go route's sentence (dev-1643).
  assert.equal(glyphs[5].tip, escaped(`10:59:50Z  configuration.opened\n${text('configuration.opened')}`));
  assert.equal(glyphs[0].tip, escaped(`10:59:05Z  filler.opened\n${text('filler.opened')}\n\n10:59:05Z  state.change\n${text('state.change')}`));
  // At the bar's own width the whole minute is within 8 px: one count of ten.
  assert.match(row(bar({ at, zoom: 1, past, future }), 'events'), /^<span class="g cluster" [^>]*>10<\/span>$/);
  // Each of the nine types the bar is handed has its glyph: programme entries
  // are drawn as programmes, and the read leaves concealed out (LANE_EXCLUDES).
  assert.equal(Object.keys(GLYPHS).length, 9);
  assert.ok(!('segment.concealed' in GLYPHS));
});

test('the bar lists no event by name: each mark names its own, only in its tooltip', () => {
  // The event legend under the timeline went (dev-1550): the state
  // legend in the head is the bar's only legend.
  const shown = bar({ at, zoom: 1, past, future }).replace(/<[^>]*>/g, ' ');
  assert.doesNotMatch(shown, /opened|closed|change|missing|concealed|PDT|events/);
});

test('no glyph takes a class the page styles or looks up for something else, so no poll hides a mark', () => {
  // The segments-missing glyph was .missing (dev-1550): the stylesheet's
  // "no such channel" rule gave it 48 px margins, and channel.js's poll found
  // it with $('.missing') and hid it, until the timeline's poll drew it again.
  const source = (name) => readFileSync(new URL(name, import.meta.url), 'utf8');
  const css = source('./console.css').replace(/\/\*.*?\*\//gs, '').replace(/\{[^}]*\}/g, ',');
  // A rule on one compound selector of bare classes applies wherever the glyph is drawn.
  const styled = css.split(',').map((s) => s.trim().replace(/:[\w-]+(\([^)]*\))?/g, ''))
    .filter((s) => /^(\.[\w-]+)+$/.test(s) && !/\.g(\.|$)/.test(s)).map((s) => s.slice(1).split('.'));
  const looked = [...source('./channel.js').matchAll(/\$\('\.([\w-]+)'\)/g)].map(([, cls]) => cls);
  for (const cls of Object.values(GLYPHS)) {
    assert.deepEqual(styled.filter((classes) => classes.every((c) => c === cls)), [], `a rule styles .${cls} beside the glyph`);
    assert.ok(!looked.includes(cls), `channel.js looks up .${cls}`);
  }
});

test('a state change takes its state\'s colour, and an interval closed by a stop is grey', () => {
  const change = past.events.find((e) => e.type === 'state.change');
  const stopped = { ...past.events.find((e) => e.type === 'interval.closed') };
  stopped.event = { ...stopped.event, reason: 'channel-stopped' };
  const marks = row(bar({ at, zoom: 1, past: { ...past, events: [change] }, width: 100000 }), 'events') +
    row(bar({ at, zoom: 1, past: { ...past, events: [stopped] }, width: 100000 }), 'events');
  assert.match(marks, /<span class="g state state-filler" /);
  assert.match(marks, /<span class="g iclose c-stopped" /);
});

test('the axis: a tick every 15 min at ±1h and every hour at ±6h, none crowding the now label', () => {
  const ticks = (html) => [...html.match(/<div class="axis">(.*?)<\/div>/)[1].matchAll(/>([^<]+)</g)].map((m) => m[1]);
  assert.deepEqual(ticks(bar({ at, zoom: 1, past, future })),
    ['10:00Z', '10:15Z', '10:30Z', '10:45Z', '11:15Z', '11:30Z', '11:45Z', '12:00Z', 'now 11:00Z']);
  assert.deepEqual(ticks(bar({ at, zoom: 6, past, future })),
    ['05:00Z', '06:00Z', '07:00Z', '08:00Z', '09:00Z', '10:00Z', '12:00Z', '13:00Z', '14:00Z', '15:00Z', '16:00Z', '17:00Z', 'now 11:00Z']);
});

test('a young channel\'s bar starts at its first event, and says since when', () => {
  const young = { ...past, in_force: {}, events: past.events };
  const html = bar({ at, zoom: 1, past: young, future });
  assert.match(html, /<span class="sub">· since 10:59Z · 1h ahead<\/span>/);
  // [10:59:05, 12:00): now is 55 s in, near the left.
  assert.match(html, /<i class="nowline" style="left:1\.50%">/);
});

test('a read that failed is its sentence in its half, and the other half is still drawn', () => {
  const html = bar({ at, zoom: 1, past, pastError: undefined, futureError: 'schedule: the span is too long' });
  assert.match(html, /<p class="explain tl-error" style="left:50.00%;width:50.00%">schedule: the span is too long<\/p>/);
  assert.match(row(html, 'state'), /state-live/);
  const blind = bar({ at, zoom: 1, pastError: 'events: the timeline could not be read', future });
  assert.match(blind, /<p class="explain tl-error" style="left:0%;width:50.00%">events: the timeline could not be read<\/p>/);
  assert.equal(row(blind, 'state'), '');
  assert.match(row(blind, 'programme'), /class="planned"/);
});

test('the recent-events list: the newest 40, newest first, with their sentences', () => {
  const change = past.events.find((e) => e.type === 'state.change');
  const flapping = Array.from({ length: HISTORY_LIMIT + 10 }, (_, i) => ({
    ...change, at: new Date(Date.parse(past.from) + i * 1000).toISOString(), text: `flap ${i}`,
  }));
  const html = list({ events: flapping });
  const rows = [...html.matchAll(/<tr><td>([^<]+)<\/td><td class="kind">state<\/td><td>([^<]+)<\/td><\/tr>/g)];
  assert.equal(HISTORY_LIMIT, 40);
  assert.equal(rows.length, 40);
  assert.deepEqual([rows[0][1], rows[0][2]], ['2026-08-14 10:59:49Z', 'flap 49']);
  assert.equal(rows[39][2], 'flap 10');
  assert.match(list({ events: [] }), /<p class="empty">Nothing has happened on this channel in the last 12h\.<\/p>/);
});

test('the bar reads nothing itself: it draws the zoom\'s part of the reads the channel page hands it, at its poll\'s node instant', () => {
  const asked = [];
  globalThis.fetch = async (url) => {
    asked.push(url);
    throw new Error(`the bar asked for ${url}`);
  };
  const listeners = [];
  const element = { innerHTML: '', clientWidth: 1100, addEventListener: (_, l) => listeners.push(l), removeEventListener() {} };
  const unmount = mount(element);
  try {
    assert.equal(element.innerHTML, '');
    unmount.update('2026-08-14T11:00:00Z', { past, future });
    assert.equal(element.innerHTML, bar({ at, zoom: 6, past, future, width: 1100 }));
    // A zoom picked redraws what the page last handed it.
    const target = { closest: (s) => (s === '[data-zoom]' ? { dataset: { zoom: '1' } } : null) };
    for (const listener of listeners) listener({ target });
    assert.match(element.innerHTML, /<span class="sub">· 1h back · 1h ahead<\/span>/);
    assert.deepEqual(asked, []);
  } finally {
    unmount();
    delete globalThis.fetch;
  }
});

// The window's answer cut to its last 30 s, beside the events route's own
// answer over those 30 s (TestTheEventsRouteAnswersTheWindowByDefault).
test('zoomed cuts a longer read to the zoom as the routes would answer it: in force at its start, its events, its planned entries', () => {
  const route = read('TestTheEventsRouteAnswersTheWindowByDefault/last-30s.golden');
  const cut = zoomed({ at, past, future }, 30 / 3600);
  assert.deepEqual(cut.past.in_force, route.in_force);
  const bare = (events) => events.map(({ text, ...rest }) => rest);
  assert.deepEqual(bare(cut.past.events), bare(route.events));
  // The one difference: :45's filler.opened joins the span open since 10:58,
  // which the longer read sees and a read over the 30 s alone does not.
  const texts = (events) => events.map((e) => e.text);
  const differ = texts(cut.past.events).flatMap((t, i) => (t === texts(route.events)[i] ? [] : [[t, texts(route.events)[i]]]));
  assert.equal(differ.length, 1);
  assert.match(differ[0][0], /^v720 joined the filler span/);
  assert.match(differ[0][1], /^filler opened on configuration 1/);
  // The schedule's entries overlapping [at, at + 30 s): Sportnytt alone.
  assert.deepEqual(cut.future.entries.map((e) => e.title), ['Sportnytt']);
  assert.deepEqual(zoomed({ at, past, future }, 1).future.entries, future.entries);
});

// A read of 09:00 to 11:00 cut to ±1h, so [10:00, 11:00) is drawn: filler
// opened on configuration 1 at 09:40 and v720 left it at 09:50, which leaves it
// open (dev-664); Rapport aired 09:45 to 09:55, over before the zoom.
test('zoomed keeps a span open that a row naming tracks left before the zoom, and no programme that ended before it', () => {
  const row = (at, type, event) => ({ at: `2026-08-14T${at}:00Z`, kind: type.split('.')[0], type, event, text: type });
  const filler = row('09:40', 'state.change', { channelID: 'ch-a', state: 'FILLER' });
  const opened = row('09:40', 'filler.opened', { configID: 1, from: '2026-08-14T09:40:00Z', tracks: ['a-en'] });
  const live = row('10:30', 'state.change', { channelID: 'ch-a', state: 'LIVE' });
  const read = {
    channel: 'ch-a', from: '2026-08-14T09:00:00Z', to: '2026-08-14T11:00:00Z', in_force: {},
    events: [
      filler,
      opened,
      row('09:45', 'programme.entry', { from: '2026-08-14T09:45:00Z', to: '2026-08-14T09:55:00Z', title: 'Rapport' }),
      row('09:50', 'filler.closed', { configID: 1, to: '2026-08-14T09:50:00Z', tracks: ['v720'] }),
      live,
    ],
  };
  const cut = zoomed({ at, past: read }, 1).past;
  assert.deepEqual(cut.in_force, { state: filler, filler: [opened] });
  assert.deepEqual(cut.events, [live]);
  // The span still open is drawn from the zoom's start to now.
  assert.match(bar({ at, zoom: 1, past: cut }), /<span class="filler" style="left:0\.00%;width:50\.00%"/);
});

test('the console\'s history bound is the events route\'s, and holds every zoom', () => {
  const go = readFileSync(new URL('../../events.go', import.meta.url), 'utf8');
  const [, hours] = go.match(/^const historyWindow = (\d+) \* time\.Hour$/m);
  assert.equal(HISTORY_MS, Number(hours) * 3600e3);
  assert.ok(Math.max(...ZOOMS) * 3600e3 <= HISTORY_MS);
});
